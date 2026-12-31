package authentication

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"

	"nocobase.local/server/internal/caching"
)

func sessionTestCache(t *testing.T, scope string) *caching.Service {
	t.Helper()
	path := os.Getenv("NOCOBASE_TEST_CACHE_REDIS_SOCKET")
	if path == "" {
		t.Skip("requires an isolated Redis Unix socket")
	}
	cache, err := caching.New(map[string]any{"default": "remote", "providers": map[string]any{
		"remote": map[string]any{"driver": "redis", "connection": map[string]any{"path": path}},
	}}, scope)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cache.Close() })
	return cache
}

func TestPostgresSharedSessionVisibility(t *testing.T) {
	for _, mode := range []string{"cache", "hybrid", "preserve"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			db := liveAccountDB(t, "postgres")
			scope := t.TempDir()
			now := time.Now().UTC().Truncate(time.Millisecond)
			open := func() (*Service, *http.ServeMux) {
				t.Helper()
				cache := sessionTestCache(t, scope)
				s, err := New(db, Options{Secret: fixtureSecret, PublicOrigin: testOrigin, Caching: cache, secondaryOnlySessions: mode == "cache", preserveSessionInDatabase: mode == "preserve"})
				if err != nil {
					t.Fatal(err)
				}
				s.now = func() time.Time { return now }
				mux := http.NewServeMux()
				s.Register(mux)
				return s, mux
			}
			a, first := open()
			b, second := open()
			resp := fetch(first, "POST", "/api/auth/sign-up/email", `{"name":"Shared Person","email":"shared@example.test","username":"sharedperson","password":"Private test password 45"}`, testOrigin)
			if resp.Code != 200 || len(resp.Result().Cookies()) == 0 {
				t.Fatalf("signup HTTP %d", resp.Code)
			}
			cookie := resp.Result().Cookies()[0]
			r := httptest.NewRequest("GET", "/", nil)
			r.AddCookie(cookie)
			token := b.signedRequestCookie(r.Header, "session_token")
			found, err := b.findSession(ctx, token)
			if err != nil || found == nil || !found.cached {
				t.Fatal("second service did not resolve the cached session", err)
			}
			id, userID := found.Session.ID, found.User.ID
			check := func(want bool) {
				t.Helper()
				identity, err := b.Identity(ctx, r.Header)
				if err != nil || (identity != nil) != want || want && (identity.SessionID != id || identity.UserID != userID) {
					t.Fatal("unexpected shared browser identity", err)
				}
				ok, err := b.HasActiveSession(ctx, userID, id)
				if err != nil || ok != want {
					t.Fatal("OAuth session proof disagrees with browser", err)
				}
			}
			check(true)
			if ok, err := b.HasActiveSession(ctx, "someone-else", id); err != nil || ok {
				t.Fatal("session proof crossed user boundary", err)
			}
			if w := fetch(second, "POST", "/api/auth/update-user", `{"name":"Updated Person"}`, testOrigin, cookie); w.Code != 200 {
				t.Fatalf("update-user HTTP %d", w.Code)
			}
			if current, err := a.findSession(ctx, token); err != nil || current == nil || current.User.Name != "Updated Person" {
				t.Fatal("stale cached profile", err)
			}
			begin := func() *sql.Tx {
				t.Helper()
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { tx.Rollback() })
				return tx
			}
			tx := begin()
			if err := a.RevokeCachedSessions(ctx, tx, userID); err != nil {
				t.Fatal(err)
			}
			candidate, err := a.newSession(r, userID, true, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			if err := a.storeSession(ctx, tx, *candidate); err != nil {
				t.Fatal(err)
			}
			check(true)
			if issued, err := b.findSession(ctx, candidate.Token); err != nil || issued != nil {
				t.Fatal("uncommitted rotation exposed new token", err)
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			check(true)
			if issued, err := b.findSession(ctx, candidate.Token); err != nil || issued != nil {
				t.Fatal("rolled back rotation exposed new token", err)
			}
			now = now.Add(25 * time.Hour)
			if ok, err := a.refreshSession(ctx, found, now, 7*24*time.Hour); err != nil || !ok {
				t.Fatal("refresh failed", err)
			}
			fresh, err := b.findSession(ctx, token)
			if err != nil || fresh == nil || !fresh.Session.UpdatedAt.Equal(now) || !fresh.Session.ExpiresAt.Equal(now.Add(7*24*time.Hour)) {
				t.Fatal("refresh did not propagate", err)
			}
			execFixture(t, db, `UPDATE "user" SET disabled_at=CURRENT_TIMESTAMP WHERE id=?`, userID)
			check(false)
			execFixture(t, db, `UPDATE "user" SET disabled_at=NULL WHERE id=?`, userID)
			if _, err := a.sessionCache.Delete(ctx, "token-"+token); err != nil {
				t.Fatal(err)
			}
			check(mode == "hybrid")
			if err := a.sessionCache.Set(ctx, "token-"+token, []byte(userID), time.Hour); err != nil {
				t.Fatal(err)
			}
			check(true)
			if _, err := a.deleteSession(ctx, token); err != nil {
				t.Fatal(err)
			}
			check(false)
			if ok, err := b.refreshSession(ctx, fresh, now.Add(time.Hour), 7*24*time.Hour); err != nil || ok {
				t.Fatal("a stale refresh restored revoked access", err)
			}
			check(false)
			var count, live int
			if err := db.QueryRow(`SELECT COUNT(*),COUNT(*) FILTER (WHERE expires_at>?) FROM "session" WHERE user_id=?`, a.dateValue(now), userID).Scan(&count, &live); err != nil || live != 0 || (mode == "preserve" && count != 1) || (mode != "preserve" && count != 0) {
				t.Fatal("unexpected SQL retention after revocation", count, live, err)
			}
			tx = begin()
			issued, err := a.newSession(r, userID, true, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			if err := a.storeSession(ctx, tx, *issued); err != nil {
				t.Fatal(err)
			}
			if _, err := a.revokeUserSessions(ctx, tx, userID); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if leaked, err := b.findSession(ctx, issued.Token); err != nil || leaked != nil {
				t.Fatal("same-transaction revocation exposed a session", err)
			}
		})
	}
}

func TestPostgresSharedSessionIsolation(t *testing.T) {
	ctx := t.Context()
	db := liveAccountDB(t, "postgres")
	scope := t.TempDir()
	open := func() *Service {
		t.Helper()
		s, err := New(db, Options{Secret: fixtureSecret, Caching: sessionTestCache(t, scope), secondaryOnlySessions: true})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	const userID = "shared-isolation"
	execFixture(t, db, `INSERT INTO "user" (id,name,email,created_at,updated_at) VALUES (?,?,'isolation@example.test',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, userID, userID)
	a, b := open(), open()
	start := make(chan struct{})
	created := make(chan error, 2)
	for _, service := range []*Service{a, b} {
		go func() {
			<-start
			_, err := service.FinishExternalSignIn(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, "POST", "/", nil), userID, true)
			created <- err
		}()
	}
	close(start)
	if one, two := <-created, <-created; one != nil || two != nil {
		t.Fatal("concurrent issuance failed", one, two)
	}
	issued, err := b.activeCachedSessions(ctx, db, userID)
	if err != nil || len(issued) != 2 || issued[0].ID == issued[1].ID {
		t.Fatal("lost concurrent login", err)
	}
	first, second := &issued[0], &issued[1]
	check := func(service *Service, value *session, want bool) {
		t.Helper()
		found, err := service.findSession(ctx, value.Token)
		if err != nil || (found != nil) != want || want && found.Session.ID != value.ID {
			t.Fatal("unexpected token visibility", err)
		}
		ok, err := service.HasActiveSession(ctx, userID, value.ID)
		if err != nil || ok != want {
			t.Fatal("unexpected OAuth proof", err)
		}
	}
	check(a, first, true)
	check(b, second, true)
	if _, err := a.deleteSession(ctx, first.Token); err != nil {
		t.Fatal(err)
	}
	check(b, first, false)
	check(b, second, true)
	if _, err := a.sessionCache.Delete(ctx, "active-sessions-"+userID); err != nil {
		t.Fatal(err)
	}
	check(b, second, false)
	w := httptest.NewRecorder()
	if _, err := b.FinishExternalSignIn(w, httptest.NewRequest("POST", "/", nil), userID, true); err != nil {
		t.Fatal(err)
	}
	check(a, first, false)
	check(a, second, false)
	values, err := a.activeCachedSessions(ctx, db, userID)
	if err != nil || len(values) != 1 {
		t.Fatal("new session after index eviction", err)
	}
	check(open(), &values[0], true)
	execFixture(t, db, `ALTER TABLE "user" RENAME TO previous_users`)
	execFixture(t, db, `CREATE TABLE "user" AS TABLE previous_users`)
	check(open(), &values[0], false)
}

func TestPostgresSharedFactorRotation(t *testing.T) {
	db := liveAccountDB(t, "postgres")
	scope := t.TempDir()
	now := time.Now().UTC().Truncate(time.Minute)
	open := func() (*Service, *http.ServeMux) {
		t.Helper()
		s, err := New(db, Options{Secret: fixtureSecret, PublicOrigin: testOrigin, Caching: sessionTestCache(t, scope), secondaryOnlySessions: true, factorAuthenticators: map[string]map[string]any{"totp": {"type": "two-factor", "enabled": true}}})
		if err != nil {
			t.Fatal(err)
		}
		s.now = func() time.Time { return now }
		mux := http.NewServeMux()
		s.Register(mux)
		return s, mux
	}
	s, first := open()
	_, second := open()
	post := func(mux *http.ServeMux, action, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		resp := fetch(mux, "POST", "/api/auth/"+action, body, testOrigin, cookies...)
		if resp.Code != 200 {
			t.Fatalf("%s returned HTTP %d", action, resp.Code)
		}
		return resp
	}
	cookie := func(resp *httptest.ResponseRecorder, kind string) *http.Cookie {
		t.Helper()
		for _, v := range resp.Result().Cookies() {
			if v.Name == s.cookies.names[kind] && v.MaxAge >= 0 {
				return v
			}
		}
		t.Fatalf("missing %s cookie", kind)
		return nil
	}
	before := cookie(post(first, "sign-up/email", `{"email":"factor@example.test","username":"factorperson","name":"Factor User","password":"Local factor fixture 84"}`), "session_token")
	enabled := post(second, "two-factor/enable", `{"password":"Local factor fixture 84"}`, before)
	var enrollment struct{ TOTPURI string }
	if json.Unmarshal(enabled.Body.Bytes(), &enrollment) != nil {
		t.Fatal("invalid enrollment")
	}
	uri, err := url.Parse(enrollment.TOTPURI)
	if err != nil || uri.Query().Get("secret") == "" {
		t.Fatal("missing enrollment key")
	}
	verify := func(mux *http.ServeMux, c *http.Cookie) *http.Cookie {
		t.Helper()
		code, err := totp.GenerateCode(uri.Query().Get("secret"), now)
		if err != nil {
			t.Fatal(err)
		}
		return cookie(post(mux, "two-factor/verify-totp", `{"code":"`+code+`"}`, c), "session_token")
	}
	after := verify(first, before)
	check := func(c *http.Cookie, want bool) {
		t.Helper()
		request := httptest.NewRequest("GET", "/", nil)
		request.AddCookie(c)
		id, err := s.Identity(t.Context(), request.Header)
		if err != nil || (id != nil) != want {
			t.Fatal("unexpected factor session state", err)
		}
	}
	check(before, false)
	check(after, true)
	now = now.Add(time.Minute)
	challenge := cookie(post(first, "sign-in/email", `{"email":"factor@example.test","password":"Local factor fixture 84"}`), "two_factor")
	check(challenge, false)
	loggedIn := verify(second, challenge)
	check(loggedIn, true)
	post(first, "two-factor/disable", `{"password":"Local factor fixture 84"}`, loggedIn)
	check(loggedIn, false)
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM "session" s JOIN "user" u ON u.id=s.user_id WHERE u.email='factor@example.test'`).Scan(&count); err != nil || count != 0 {
		t.Fatal("cache-only two-factor flow persisted a SQL session", err)
	}
}
