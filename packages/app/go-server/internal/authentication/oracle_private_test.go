package authentication

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pquerna/otp/totp"
	"nocobase.local/server/internal/caching"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
)

func TestNativeOracleAuthentication(t *testing.T) {
	root, passwordFile := os.Getenv("NOCOBASE_ORACLE_AUTH_ROOT"), os.Getenv("NOCOBASE_ORACLE_AUTH_PASSWORD_FILE")
	if root == "" || passwordFile == "" {
		t.Skip("set NOCOBASE_ORACLE_AUTH_ROOT and NOCOBASE_ORACLE_AUTH_PASSWORD_FILE for a dedicated seeded Oracle schema")
	}
	password, err := os.ReadFile(passwordFile)
	if err != nil {
		t.Fatal("read fixture password")
	}
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal("load private Oracle configuration")
	}
	manager, err := database.NewManager(cfg.Database, cfg.Paths.Storage)
	if err != nil {
		t.Fatal("configure private Oracle database")
	}
	defer manager.Close()
	db, err := manager.Open(t.Context(), "")
	if err != nil || !database.IsOracle(db) {
		t.Fatal("open private Oracle database")
	}
	var userID, email string
	if err := db.QueryRow(`SELECT "id", "email" FROM "user" WHERE "username" = 'parityroot'`).Scan(&userID, &email); err != nil {
		t.Fatal(err)
	}
	cache, err := caching.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	defer func() {
		for _, id := range ids {
			if _, err := db.Exec(`DELETE FROM "session" WHERE "id" = ?`, id); err != nil {
				t.Error(err)
			}
		}
	}()
	var signedOut []Identity
	mail := make(chan AccountEmail, 1)
	verificationMail := make(chan AccountEmail, 1)
	verifyOnSignUp := false
	updateAge := time.Millisecond
	keyConfig := config.Config{Auth: config.Auth{Authenticators: map[string]map[string]any{"api-key": {"type": "api-key", "enabled": true}}}}
	s, err := New(db, Options{Secret: fixtureSecret, PublicOrigin: testOrigin, Caching: cache, UpdateAge: &updateAge,
		LegacyAPIKeys:            legacyAPIKeyOptions(keyConfig),
		ChangeEmailEnabled:       true,
		SendVerificationOnSignUp: &verifyOnSignUp,
		factorAuthenticators:     map[string]map[string]any{"private-fixture-factor": {"type": "two-factor", "enabled": true}},
		factorSecrets:            factorSecrets{legacy: fixtureSecret},
		GenerateID: func() (string, error) {
			id := uuid.NewString()
			ids = append(ids, id)
			return id, nil
		},
		OnSignOut:             func(_ context.Context, identity Identity) { signedOut = append(signedOut, identity) },
		SendPasswordReset:     func(_ context.Context, delivery AccountEmail) error { mail <- delivery; return nil },
		SendEmailVerification: func(_ context.Context, delivery AccountEmail) error { verificationMail <- delivery; return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Now().UTC().Truncate(time.Millisecond)
	s.now = func() time.Time { return clock }
	s.SetLegacyKeyPolicy(func(context.Context, string) (bool, bool, int, error) { return true, true, 0, nil })
	mux := http.NewServeMux()
	s.Register(mux)
	signIn := func(field, value string) (*http.Cookie, string) {
		t.Helper()
		body := fmt.Sprintf(`{%q:%q,"password":%q}`, field, value, strings.TrimSpace(string(password)))
		w := fetch(mux, "POST", "/api/auth/sign-in/"+field, body, testOrigin)
		checkResponse(t, w, 200, `"token"`)
		var result struct{ Token string }
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.Token == "" {
			t.Fatal("sign-in response has no token")
		}
		for _, cookie := range w.Result().Cookies() {
			if cookie.Name == s.SessionCookieName() {
				return cookie, result.Token
			}
		}
		t.Fatal("sign-in response has no session cookie")
		return nil, ""
	}
	first, firstToken := signIn("username", "parityroot")
	second, secondToken := signIn("email", email)
	clock = clock.Add(2 * time.Second)
	w := fetch(mux, "GET", "/api/auth/get-session", "", testOrigin, first)
	checkResponse(t, w, 200, ids[0])
	var refreshed time.Time
	if err := db.QueryRow(`SELECT "updated_at" FROM "session" WHERE "id" = ?`, ids[0]).Scan(&refreshed); err != nil || !refreshed.Equal(clock) {
		t.Fatalf("session refresh was not persisted: updated_at=%v err=%v", refreshed, err)
	}
	w = fetch(mux, "GET", "/api/auth/list-sessions", "", testOrigin, first)
	checkResponse(t, w, 200, secondToken)
	w = fetch(mux, "POST", "/api/auth/revoke-session", fmt.Sprintf(`{"token":%q}`, secondToken), testOrigin, first)
	checkResponse(t, w, 200, `true`)
	w = fetch(mux, "GET", "/api/auth/get-session", "", testOrigin, second)
	checkResponse(t, w, 200, `null`)
	w = fetch(mux, "POST", "/api/auth/sign-out", "", testOrigin, first)
	checkResponse(t, w, 200, `true`)
	w = fetch(mux, "GET", "/api/auth/get-session", "", testOrigin, first)
	checkResponse(t, w, 200, `null`)
	if len(signedOut) != 2 || signedOut[0] != (Identity{UserID: userID, SessionID: ids[1]}) || signedOut[1] != (Identity{UserID: userID, SessionID: ids[0]}) {
		t.Fatalf("wrong session invalidation events: %v", signedOut)
	}
	if found, err := s.findIdentity(t.Context(), firstToken, time.Now()); err != nil || found != nil {
		t.Fatalf("revoked session still authenticates: %v", err)
	}

	originalEmail, newEmail := uuid.NewString()+"@example.org", uuid.NewString()+"@example.org"
	defer func() {
		var id string
		if err := db.QueryRow(`SELECT "id" FROM "user" WHERE "email" IN (?, ?)`, originalEmail, newEmail).Scan(&id); err != nil {
			if err != sql.ErrNoRows {
				t.Error(err)
			}
			return
		}
		for _, query := range []string{
			`DELETE FROM "verification" WHERE DBMS_LOB.COMPARE("value", TO_CLOB(?)) = 0`,
			`DELETE FROM "session" WHERE "user_id" = ?`,
			`DELETE FROM "apikey" WHERE "reference_id" = ?`,
			`DELETE FROM "two_factor" WHERE "user_id" = ?`,
			`DELETE FROM "account" WHERE "user_id" = ?`,
			`DELETE FROM "authorization_permission_set_assignments" WHERE "subject_id" = ?`,
			`DELETE FROM "user" WHERE "id" = ?`,
		} {
			if _, err := db.Exec(query, id); err != nil {
				t.Error(err)
			}
		}
	}()
	body := fmt.Sprintf(`{"name":"Native Auth","email":%q,"password":"old password 123"}`, originalEmail)
	w = fetch(mux, "POST", "/api/auth/sign-up/email", body, testOrigin)
	checkResponse(t, w, 200, `"user"`)
	cookies := w.Result().Cookies()
	checkResponse(t, fetch(mux, "POST", "/api/auth/sign-up/email", body, testOrigin), 422, `USER_ALREADY_EXISTS_USE_ANOTHER_EMAIL`)
	checkResponse(t, fetch(mux, "POST", "/api/auth/update-user", `{"name":"Updated Auth"}`, testOrigin, cookies...), 200, `true`)
	w = fetch(mux, "GET", "/api/auth/list-accounts", "", testOrigin, cookies...)
	checkResponse(t, w, 200, `credential`)
	var accountID, newUserID string
	if err := db.QueryRow(`SELECT a."id", u."id" FROM "account" a JOIN "user" u ON u."id" = a."user_id" WHERE u."email" = ?`, originalEmail).Scan(&accountID, &newUserID); err != nil {
		t.Fatal(err)
	}
	if removed, last, err := s.deleteLinkedAccount(t.Context(), newUserID, accountID, nil); err != nil || removed || !last {
		t.Fatalf("last credential guard: removed=%v last=%v err=%v", removed, last, err)
	}
	checkResponse(t, fetch(mux, "POST", "/api/auth/change-email", fmt.Sprintf(`{"newEmail":%q}`, newEmail), testOrigin, cookies...), 200, `"status":true`)
	select {
	case verification := <-verificationMail:
		if verification.Email != newEmail || verification.Token == "" {
			t.Fatal("email change verification addressed to the wrong account")
		}
		checkResponse(t, fetch(mux, "GET", "/api/auth/verify-email?token="+verification.Token, "", testOrigin), 200, newEmail)
	case <-time.After(2 * time.Second):
		t.Fatal("email change verification was not sent")
	}
	checkResponse(t, fetch(mux, "POST", "/api/auth/request-password-reset", fmt.Sprintf(`{"email":%q,"redirectTo":"/reset"}`, newEmail), testOrigin), 200, `"status":true`)
	var delivery AccountEmail
	select {
	case delivery = <-mail:
	case <-time.After(2 * time.Second):
		t.Fatal("password reset email was not sent")
	}
	resetURL := "/api/auth/reset-password?token=" + delivery.Token
	checkResponse(t, fetch(mux, "POST", resetURL, `{"newPassword":"new password 123"}`, testOrigin), 200, `"status":true`)
	if w := fetch(mux, "POST", resetURL, `{"newPassword":"new password 123"}`, testOrigin); w.Code < 400 || w.Code >= 500 {
		t.Fatalf("password reset replay returned %d", w.Code)
	}
	checkResponse(t, fetch(mux, "GET", "/api/auth/get-session", "", testOrigin, cookies...), 200, `null`)
	body = fmt.Sprintf(`{"email":%q,"password":"new password 123"}`, newEmail)
	w = fetch(mux, "POST", "/api/auth/sign-in/email", body, testOrigin)
	checkResponse(t, w, 200, `"user"`)
	cookies = w.Result().Cookies()
	t.Run("legacy keys", func(t *testing.T) {
		w := fetch(mux, "POST", legacyKeyPath+"create", `{"name":"Fixture key"}`, testOrigin, cookies...)
		checkResponse(t, w, 200, `"key"`)
		var created struct{ ID string }
		if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.ID == "" {
			t.Fatal("missing created key ID")
		}
		checkResponse(t, fetch(mux, "GET", legacyKeyPath+"list?limit=1&sortBy=name", "", testOrigin, cookies...), 200, created.ID)
		second := fetch(mux, "POST", legacyKeyPath+"create", `{"name":"Second key"}`, testOrigin, cookies...)
		checkResponse(t, second, 200, `"key"`)
		var other struct{ ID string }
		if err := json.Unmarshal(second.Body.Bytes(), &other); err != nil || other.ID == "" {
			t.Fatal("missing second key ID")
		}
		for id, suffix := range map[string]string{created.ID: "b", other.ID: "a"} {
			metadata := fmt.Sprintf(`{"label":%q}`, strings.Repeat("x", 1200)+suffix)
			if _, err := db.Exec(`UPDATE "apikey" SET "metadata" = ? WHERE "id" = ?`, metadata, id); err != nil {
				t.Fatal(err)
			}
		}
		checkResponse(t, fetch(mux, "GET", legacyKeyPath+"list?limit=1&sortBy=metadata&sortDirection=asc", "", testOrigin, cookies...), 200, other.ID)
		checkResponse(t, fetch(mux, "GET", legacyKeyPath+"list?limit=1&sortBy=metadata&sortDirection=desc", "", testOrigin, cookies...), 200, created.ID)
		change := fmt.Sprintf(`{"keyId":%q,"name":"Updated key","enabled":false}`, created.ID)
		checkResponse(t, fetch(mux, "POST", legacyKeyPath+"update", change, testOrigin, cookies...), 200, `"enabled":false`)
		checkResponse(t, fetch(mux, "POST", legacyKeyPath+"delete", fmt.Sprintf(`{"keyId":%q}`, created.ID), testOrigin, cookies...), 200, `true`)
	})
	t.Run("second factor", func(t *testing.T) {
		const proof = `{"password":"new password 123"}`
		w := fetch(mux, "POST", "/api/auth/two-factor/enable", proof, testOrigin, cookies...)
		checkResponse(t, w, 200, `"method":"totp"`)
		var enrollment struct{ TOTPURI string }
		if err := json.Unmarshal(w.Body.Bytes(), &enrollment); err != nil {
			t.Fatal(err)
		}
		uri, err := url.Parse(enrollment.TOTPURI)
		if err != nil {
			t.Fatal(err)
		}
		code, err := totp.GenerateCode(uri.Query().Get("secret"), s.now())
		if err != nil {
			t.Fatal(err)
		}
		verify := fmt.Sprintf(`{"code":%q}`, code)
		w = fetch(mux, "POST", "/api/auth/two-factor/verify-totp", verify, testOrigin, cookies...)
		checkResponse(t, w, 200, `"token"`)
		w = fetch(mux, "POST", "/api/auth/sign-in/email", body, testOrigin)
		checkResponse(t, w, 200, `"twoFactorRedirect":true`)
		w = fetch(mux, "POST", "/api/auth/two-factor/verify-totp", verify, testOrigin, w.Result().Cookies()...)
		checkResponse(t, w, 200, `"token"`)
		checkResponse(t, fetch(mux, "POST", "/api/auth/two-factor/disable", proof, testOrigin, w.Result().Cookies()...), 200, `true`)
	})
	t.Run("device grants", func(t *testing.T) { testDeviceGrantLifecycle(t, db) })
}
