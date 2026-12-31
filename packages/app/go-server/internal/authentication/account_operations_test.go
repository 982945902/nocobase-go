package authentication

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/stockdb"
)

func liveAccountDB(t *testing.T, engine string) *sql.DB {
	t.Helper()
	open := func(cfg config.Database) (*database.Manager, *sql.DB) {
		manager, err := database.NewManager(cfg, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = manager.Close() })
		db, err := manager.Open(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		return manager, db
	}
	if engine == "sqlite" {
		_, db := open(config.Database{Dialect: "sqlite", Filename: "account-operations.sqlite"})
		if _, err := stockdb.Install(t.Context(), db); err != nil {
			t.Fatal(err)
		}
		return db
	}
	host := os.Getenv("NB_DATABASE_TEST_PG_HOST")
	if host == "" {
		t.Skip("NB_DATABASE_TEST_PG_HOST is unset")
	}
	cfg := config.Database{Dialect: "postgres", Database: "postgres", Host: host, Port: 5432, Username: os.Getenv("NB_DATABASE_TEST_PG_USERNAME")}
	_, admin := open(cfg)
	cfg.Database = fmt.Sprintf("nb_account_ops_%d", time.Now().UnixNano())
	execFixture(t, admin, `CREATE DATABASE `+cfg.Database+` TEMPLATE nocobase_reference`)
	t.Cleanup(func() { execFixture(t, admin, `DROP DATABASE `+cfg.Database) })
	_, db := open(cfg)
	return db
}

func TestPostgresAppRateLimits(t *testing.T) {
	db := liveAccountDB(t, "postgres")
	now := time.Now()
	open := func(env, rules string) *http.ServeMux {
		t.Helper()
		cfg, err := config.PreviewYAML(config.Options{Root: t.TempDir(), BaseEnv: map[string]string{
			"NODE_ENV": env, "AUTH_SECRET": fixtureSecret,
		}}, "config.yaml", []byte("auth:\n  rateLimit: "+rules+"\n"))
		if err != nil {
			t.Fatal(err)
		}
		opts, err := FromConfig(cfg)
		if err != nil {
			t.Fatal(err)
		}
		s, err := New(db, opts)
		if err != nil {
			t.Fatal(err)
		}
		s.now = func() time.Time { return now }
		mux := http.NewServeMux()
		s.Register(mux)
		s.RegisterExternalSignIn(mux, "POST /api/auth/sign-in/directory", func(w http.ResponseWriter, r *http.Request) {
			if s.PrepareExternalSignIn(w, r) {
				w.WriteHeader(http.StatusNoContent)
			}
		})
		return mux
	}
	check := func(mux *http.ServeMux, path string, retry string) {
		t.Helper()
		method, body := "POST", "{}"
		if path == "ok" {
			method, body = "GET", ""
		}
		w := fetch(mux, method, "/api/auth/"+path, body, testOrigin)
		if retry != "" {
			checkResponse(t, w, 429, `{"message":"Too many requests. Please try again later."}`)
			if v := w.Header().Get("X-Retry-After"); v != retry {
				t.Fatalf("%s retry %q, want %q", path, v, retry)
			}
		} else if w.Code == 429 || w.Code >= 500 || path == "ok" && w.Code != 200 || path == "sign-in/directory" && w.Code != 204 {
			t.Fatalf("%s unexpected status %d", path, w.Code)
		}
	}
	for _, mux := range []*http.ServeMux{open("development", "{}"), open("production", "{enabled: false}")} {
		for range 4 {
			check(mux, "sign-in/email", "")
		}
	}
	for _, mux := range []*http.ServeMux{open("production", "{}"), open("development", "{enabled: true, max: 1, window: 2}")} {
		for _, path := range []string{"sign-in/email", "sign-in/directory", "sign-up/email", "change-password", "change-email", "two-factor/verify-totp", "request-password-reset", "send-verification-email"} {
			for range 3 {
				check(mux, path, "")
			}
			retry := "10"
			if path == "request-password-reset" || path == "send-verification-email" {
				retry = "60"
			}
			check(mux, path, retry)
		}
	}
	mux := open("development", "{enabled: true, max: 2, window: 4}")
	check(mux, "ok", "")
	now = now.Add(3 * time.Second)
	check(mux, "ok", "")
	now = now.Add(2 * time.Second)
	check(mux, "ok", "2")
	now = now.Add(2 * time.Second)
	check(mux, "ok", "")
	live, err := New(db, Options{Secret: fixtureSecret, Production: true})
	if err != nil {
		t.Fatal(err)
	}
	mux = http.NewServeMux()
	live.Register(mux)
	execFixture(t, db, `INSERT INTO config_entries (path,value,updated_at) VALUES ('auth.rateLimit.max','1',?), ('auth.rateLimit.window','7',?)`, live.dateValue(now), live.dateValue(now))
	check(mux, "ok", "")
	check(mux, "ok", "7")
	execFixture(t, db, `INSERT INTO config_entries (path,value,updated_at) VALUES ('auth.rateLimit.enabled','false',?)`, live.dateValue(now))
	check(mux, "ok", "")
}

func TestAccountOperationsLive(t *testing.T) {
	for _, engine := range []string{"sqlite", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			db := liveAccountDB(t, engine)
			var disconnected []Identity
			service, err := New(db, Options{Secret: fixtureSecret, PublicOrigin: testOrigin, BearerEnabled: true, DisabledPaths: []string{"/ok"},
				OnSignOut: func(_ context.Context, identity Identity) { disconnected = append(disconnected, identity) }})
			if err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			service.Register(mux)
			call := func(method, path, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
				return fetch(mux, method, "/api/auth/"+path, body, testOrigin, cookies...)
			}
			checkResponse(t, call("GET", "ok", ""), 404, "")
			createUser := func(email, username string) (*http.Cookie, *Identity) {
				t.Helper()
				response := call("POST", "sign-up/email", fmt.Sprintf(`{"name":"Parity Person","email":%q,"username":%q,"password":"Example password 123"}`, email, username))
				checkResponse(t, response, 200, `"token"`)
				cookie := response.Result().Cookies()[0]
				request := httptest.NewRequest("GET", "/", nil)
				request.AddCookie(cookie)
				identity, err := service.BrowserOnly(request)
				if err != nil {
					t.Fatal(err)
				}
				return cookie, identity
			}
			cookie, identity := createUser("account-ops@example.org", "parityuser")
			otherCookie, other := createUser("account-ops-other@example.org", "otheruser")
			var credentialID string
			if err := db.QueryRow(`SELECT id FROM account WHERE user_id = ?`, identity.UserID).Scan(&credentialID); err != nil {
				t.Fatal(err)
			}
			checkResponse(t, call("GET", "list-accounts", "", cookie), 200, `"scopes":[]`)
			checkResponse(t, call("POST", "unlink-account", fmt.Sprintf(`{"accountId":%q}`, credentialID), cookie), 400, "FAILED_TO_UNLINK_LAST_ACCOUNT")
			now := service.now()
			execFixture(t, db, `INSERT INTO account (id, account_id, provider_id, user_id, scope, access_token, refresh_token, id_token, created_at, updated_at)
				VALUES ('local-link', 'upstream-id', 'example-provider', ?, ' read, ,write ', 'never-expose-access', 'never-expose-refresh', 'never-expose-id', ?, ?)`, identity.UserID, service.dateValue(now), service.dateValue(now))
			body := call("GET", "list-accounts", "", cookie)
			checkResponse(t, body, 200, `"scopes":["read","write"]`)
			if strings.Contains(body.Body.String(), "never-expose-") {
				t.Fatal("linked account secrets appeared in account listing")
			}
			selection := fmt.Sprintf(`{"accountId":"local-link","userId":%q}`, other.UserID)
			checkResponse(t, call("POST", "get-access-token", selection, cookie), 400, "PROVIDER_NOT_SUPPORTED")
			checkResponse(t, call("POST", "refresh-token", selection, cookie), 400, "PROVIDER_NOT_SUPPORTED")
			checkResponse(t, call("GET", "account-info?accountId=local-link", "", cookie), 400, "disableCookieCache")
			checkResponse(t, call("POST", "get-access-token", selection, otherCookie), 400, "ACCOUNT_NOT_FOUND")
			checkResponse(t, call("POST", "get-access-token", selection), 401, "")
			checkResponse(t, call("POST", "get-access-token", `{"useAccountCookie":true}`, cookie), 400, "ACCOUNT_NOT_FOUND")
			checkResponse(t, call("POST", "unlink-account", `{"accountId":"upstream-id"}`, cookie), 400, "ACCOUNT_NOT_FOUND")
			execFixture(t, db, `INSERT INTO config_entries (path, value, updated_at) VALUES ('auth.emailAndPassword.enabled', 'false', ?)`, service.dateValue(now))
			checkResponse(t, call("POST", "unlink-account", `{"accountId":"local-link"}`, cookie), 400, "FAILED_TO_UNLINK_LAST_ACCOUNT")
			execFixture(t, db, `DELETE FROM config_entries WHERE path = 'auth.emailAndPassword.enabled'`)
			checkResponse(t, call("POST", "unlink-account", `{"accountId":"local-link"}`, cookie), 200, `"status":true`)
			checkResponse(t, fetch(mux, "POST", "/api/auth/update-user", `{"name":"Forged"}`, "https://untrusted.example.org", cookie), 403, "INVALID_ORIGIN")
			checkResponse(t, call("POST", "update-user", `{"name":"Updated Name","image":"https://example.org/profile.png","username":"NewUser"}`, cookie), 200, `"status":true`)
			checkResponse(t, call("GET", "get-session", "", cookie), 200, `"username":"newuser"`)
			checkResponse(t, call("POST", "update-user", `{"username":"otheruser"}`, cookie), 400, "USERNAME_IS_ALREADY_TAKEN")
			checkResponse(t, call("POST", "update-user", `{"kind":"service"}`, cookie), 400, "FIELD_NOT_ALLOWED")
			checkResponse(t, call("POST", "update-user", `{"email":"wrong@example.org"}`, cookie), 400, "EMAIL_CAN_NOT_BE_UPDATED")
			checkResponse(t, call("POST", "update-session", `{"expiresAt":"2999-01-01"}`, cookie), 400, "No fields to update")
			checkResponse(t, call("POST", "verify-password", `{"password":"wrong"}`, cookie), 400, "INVALID_PASSWORD")
			checkResponse(t, call("POST", "verify-password", `{"password":"Example password 123"}`, cookie), 200, `"status":true`)
			checkResponse(t, call("POST", "delete-user", `{}`, cookie), 404, "")
			checkResponse(t, call("GET", "delete-user/callback?token=fake", ""), 404, "NOT_FOUND")
			bearer := httptest.NewRequest("GET", "/", nil)
			bearer.Header.Set("Authorization", "Bearer "+cookie.Value)
			if _, err := service.Required(bearer); err != nil {
				t.Fatal("ordinary authentication refused session bearer", err)
			}
			if _, err := service.BrowserOnly(bearer); err == nil {
				t.Fatal("browser-only authentication accepted bearer")
			}
			for _, session := range []struct {
				id, owner string
				expires   time.Time
			}{
				{"delete-single", identity.UserID, now.Add(time.Hour)},
				{"delete-other", identity.UserID, now.Add(time.Hour)},
				{"expired-session", identity.UserID, now.Add(-time.Hour)},
				{"foreign-session", other.UserID, now.Add(time.Hour)},
			} {
				execFixture(t, db, `INSERT INTO session (id,user_id,token,expires_at,created_at,updated_at) VALUES (?,?,?,?,?,?)`,
					session.id, session.owner, session.id, service.dateValue(session.expires), service.dateValue(now), service.dateValue(now))
			}
			body = call("GET", "list-sessions", "", cookie)
			checkResponse(t, body, 200, `"id":"delete-other"`)
			if strings.Contains(body.Body.String(), "expired-session") || strings.Contains(body.Body.String(), "foreign-session") {
				t.Fatal("another user's or expired session appeared in the list")
			}
			checkResponse(t, call("POST", "revoke-session", `{"token":"foreign-session"}`, cookie), 200, `"status":true`)
			checkResponse(t, call("POST", "revoke-session", `{"token":"delete-single"}`, cookie), 200, `"status":true`)
			checkResponse(t, call("POST", "revoke-other-sessions", ``, cookie), 200, `"status":true`)
			checkResponse(t, call("GET", "get-session", "", otherCookie), 200, other.UserID)
			execFixture(t, db, `UPDATE session SET created_at = ? WHERE id = ?`, service.dateValue(now.Add(-25*time.Hour)), identity.SessionID)
			checkResponse(t, call("GET", "list-sessions", "", cookie), 403, "SESSION_NOT_FRESH")
			checkResponse(t, call("POST", "revoke-sessions", ``, cookie), 200, `"status":true`)
			checkResponse(t, call("GET", "get-session", "", cookie), 200, "null")
			if len(disconnected) != 4 || disconnected[0].SessionID != "delete-single" || disconnected[1].SessionID != "delete-other" {
				t.Fatalf("unexpected disconnects: %#v", disconnected)
			}
		})
	}
}

func TestAccountDemoPasswordSessionProof(t *testing.T) {
	s, db, mux := setup(t, Options{EnableDemoPasswordSessions: true, BearerEnabled: true})
	credentialFixture(t, db)
	w := fetch(mux, "POST", "/api/auth/sign-in/email", `{"email":"person@example.org","password":"Foo password 123"}`, testOrigin)
	checkResponse(t, w, 200, demoPasswordSessionPrefix)
	cookie := w.Result().Cookies()[0]
	token := verifyCookie(s.options.Secret, cookie.Value)
	bearer := httptest.NewRequest("GET", "/", nil)
	bearer.Header.Set("Authorization", "Bearer "+token)
	browser := httptest.NewRequest("GET", "/", nil)
	browser.AddCookie(cookie)
	if !s.IsDemoPasswordSession(browser) || !s.IsDemoPasswordSession(bearer) {
		t.Fatal("demo password sign-in did not produce usable proof")
	}
	bearer.Header.Set("Authorization", "Bearer "+demoPasswordSessionPrefix+fixtureToken)
	if s.IsDemoPasswordSession(bearer) {
		t.Fatal("an unstored demo bearer was accepted")
	}
	w = fetch(mux, "POST", "/api/auth/revoke-sessions", "", testOrigin, cookie)
	checkResponse(t, w, 200, `"status":true`)
	if s.IsDemoPasswordSession(browser) {
		t.Fatal("a revoked demo cookie was accepted")
	}
}
