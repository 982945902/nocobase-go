package authentication

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/config"
)

const fixtureSecret = "synthetic-authentication-test-signing-key"
const fixtureUser = "test-person"
const fixtureToken = "0123456789abcdefghijklmnopqrstuv"
const fixtureTime = "2026-10-29T11:00:00.000Z"

func setup(t *testing.T, options Options) (*Service, *sql.DB, *http.ServeMux) {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	execFixture(t, db, `
	CREATE TABLE user (id TEXT PRIMARY KEY, name TEXT, email TEXT, email_verified INTEGER NOT NULL,
		image TEXT, username TEXT, created_at TEXT, updated_at TEXT, disabled_at TEXT, deleted_at TEXT,
		deleted_by TEXT, kind TEXT NOT NULL, description TEXT, two_factor_enabled INTEGER, last_disabled_at TEXT);
	CREATE UNIQUE INDEX user_email ON user (email);
	CREATE UNIQUE INDEX user_username ON user (username);
	CREATE TABLE account (id TEXT PRIMARY KEY, account_id TEXT, provider_id TEXT, user_id TEXT, password TEXT, created_at TEXT, updated_at TEXT);
	CREATE UNIQUE INDEX account_provider ON account (provider_id, account_id);
	CREATE TABLE verification (id TEXT PRIMARY KEY, identifier TEXT, value TEXT, expires_at TEXT, created_at TEXT, updated_at TEXT);
	CREATE TABLE authorization_permission_set_assignments (id TEXT PRIMARY KEY, subject_type TEXT, subject_id TEXT, permission_set_key TEXT, created_at TEXT, updated_at TEXT);
	CREATE TABLE session (id TEXT PRIMARY KEY, expires_at TEXT, token TEXT UNIQUE, created_at TEXT,
		updated_at TEXT, ip_address TEXT, user_agent TEXT, user_id TEXT);
	CREATE TABLE two_factor (id TEXT PRIMARY KEY, user_id TEXT);
	CREATE TABLE config_entries (path TEXT PRIMARY KEY, value JSON, sealed_value TEXT);`)
	execFixture(t, db, `INSERT INTO user (id,name,email,email_verified,username,created_at,updated_at,kind,last_disabled_at)
		VALUES (?, 'Example Person', 'person@example.org', 1, 'example', ?, ?, 'person', ?)`, fixtureUser, fixtureTime, fixtureTime, fixtureTime)
	options.Secret = fixtureSecret
	options.AppName = "Main"
	options.BasePath = "/main"
	options.PublicOrigin = "https://app.example.org:8443"
	s, err := New(db, options)
	if err != nil {
		t.Fatal(err)
	}
	now, err := time.Parse(time.RFC3339, fixtureTime)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return now }
	mux := http.NewServeMux()
	s.Register(mux)
	return s, db, mux
}

func execFixture(t *testing.T, db *sql.DB, statement string, args ...any) {
	t.Helper()
	if _, err := db.Exec(statement, args...); err != nil {
		t.Fatal(err)
	}
}

func credentialFixture(t *testing.T, db *sql.DB) {
	t.Helper()
	hash, err := HashPassword("Foo password 123")
	if err != nil {
		t.Fatal(err)
	}
	execFixture(t, db, `INSERT INTO account VALUES ('some-account', ?, 'credential', ?, ?, ?, ?)`, fixtureUser, fixtureUser, hash, fixtureTime, fixtureTime)
}

func fetch(mux *http.ServeMux, method, path, body, origin string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "https://app.example.org:8443"+path, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	for _, cookie := range cookies {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w
}

func checkResponse(t *testing.T, w *httptest.ResponseRecorder, status int, content string) {
	t.Helper()
	if w.Code != status || !strings.Contains(w.Body.String(), content) {
		t.Fatalf("response status = %d, expected %d with expected content: %t", w.Code, status, strings.Contains(w.Body.String(), content))
	}
}

func TestBetterAuthCryptoVectors(t *testing.T) {
	// Independent vectors from Node's crypto implementation, with synthetic keys and password.
	const testMaster = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	const derivedVector = "c5458c484dcca721680ffd91668d98bda61dada8edf95ddd42763a4f60656806"
	const signatureVector = "a06ac8e771c3f91f3a56fef5fe4892ba6f8595472265cd8c0a0910ccd612a2fe"
	const passwordVector = "2e9b5ba525c9aa81d2a4c3fac322b8b677ee4527a75bf24e176efbe6b3aeb1281bfa764b6ba0850a1d790684cfe7c5e1bace61c2a2904a9f3498d58e9becd1ed"

	secret, err := resolveSecret(fixtureSecret, nil, []config.SecretKey{{Version: 3, Key: testMaster}})
	if err != nil {
		t.Fatal(err)
	}
	material, err := base64.RawURLEncoding.DecodeString(secret)
	if err != nil || hex.EncodeToString(material) != derivedVector {
		t.Fatal("master key derivation differs from Node")
	}
	mac, err := hex.DecodeString(signatureVector)
	if err != nil {
		t.Fatal(err)
	}
	signed := url.QueryEscape("fixture-token." + base64.StdEncoding.EncodeToString(mac))
	if signCookie(secret, "fixture-token") != signed || verifyCookie(secret, signed) != "fixture-token" {
		t.Fatal("signed cookie encoding differs from Better Auth")
	}
	key, err := derivePassword("ﬁxture", "000102030405060708090a0b0c0d0e0f")
	if err != nil || hex.EncodeToString(key) != passwordVector {
		t.Fatal("normalized password hash differs from Better Auth")
	}
}

func TestPasswordLoginAndNonRememberedSession(t *testing.T) {
	s, db, mux := setup(t, Options{BearerEnabled: true})
	credentialFixture(t, db)
	stockDate := s.now().Local().Format("2006-01-02T15:04:05.000")
	execFixture(t, db, `UPDATE user SET created_at = ?, updated_at = ?`, stockDate, stockDate)
	w := fetch(mux, "POST", "/api/auth/sign-in/email", `{"email":"Person@EXAMPLE.org","password":"wrong"}`, "")
	checkResponse(t, w, 401, `"code":"INVALID_EMAIL_OR_PASSWORD"`)
	w = fetch(mux, "POST", "/api/auth/sign-in/email", `{"email":"Person@EXAMPLE.org","password":"Ｆｏｏ password 123","callbackURL":"/main"}`, "")
	checkResponse(t, w, 200, `"redirect":true`)
	if w.Header().Get("Location") != "/main" || strings.Contains(w.Body.String(), "lastDisabledAt") {
		t.Fatal("sign-in redirect or public user fields are incorrect")
	}
	issued := w.Result().Cookies()
	if len(issued) != 1 || issued[0].Name != "__Secure-main-8443__%2Fmain.session_token" || issued[0].MaxAge != 604800 || issued[0].Path != "/main" || !issued[0].HttpOnly || !issued[0].Secure {
		t.Fatal("persistent cookie attributes differ from Better Auth")
	}
	w = fetch(mux, "POST", "/api/auth/sign-in/username", `{"username":"EXAMPLE","password":"Foo password 123","rememberMe":false}`, "")
	checkResponse(t, w, 200, `"redirect":false`)
	issued = w.Result().Cookies()
	if len(issued) != 2 || issued[0].MaxAge != 0 || !strings.HasSuffix(issued[1].Name, ".dont_remember") {
		t.Fatal("non-remembered sign-in did not set browser-lifetime cookies")
	}
	w = fetch(mux, "GET", "/api/auth/get-session", "", "", issued...)
	checkResponse(t, w, 200, `"expiresAt":"2026-10-30T11:00:00.000Z"`)
	if len(w.Result().Cookies()) != 0 {
		t.Fatal("non-remembered session was refreshed")
	}
	headers := http.Header{"Authorization": {"Bearer " + issued[0].Value}}
	identity, err := s.Identity(context.Background(), headers)
	if err != nil || identity == nil || identity.UserID != fixtureUser || identity.SessionID == "" {
		t.Fatal("signed bearer session did not resolve the stored principal")
	}
}

func TestEstablishedSessionRefreshAndLogout(t *testing.T) {
	var disconnected Identity
	s, db, mux := setup(t, Options{OnSignOut: func(_ context.Context, identity Identity) { disconnected = identity }})
	stockExpires := s.now().Add(5 * 24 * time.Hour).Local().Format("2006-01-02T15:04:05.000")
	execFixture(t, db, `INSERT INTO session VALUES ('old-session',?,?,
		'2026-10-27T11:00:00.000Z','2026-10-27T11:00:00.000Z',NULL,NULL,?)`, stockExpires, fixtureToken, fixtureUser)
	cookie := &http.Cookie{Name: s.SessionCookieName(), Value: signCookie(fixtureSecret, fixtureToken)}
	tampered := &http.Cookie{Name: cookie.Name, Value: "x" + cookie.Value}
	w := fetch(mux, "GET", "/api/auth/get-session", "", "", tampered)
	checkResponse(t, w, 200, "null")
	r := httptest.NewRequest("GET", "/ws", nil)
	r.AddCookie(cookie)
	identity, err := s.Identity(r.Context(), r.Header)
	if err != nil || identity == nil || *identity != (Identity{UserID: fixtureUser, SessionID: "old-session"}) {
		t.Fatal("original signed cookie did not resolve to its stored session")
	}
	w = fetch(mux, "GET", "/api/auth/get-session?disableRefresh=true", "", "", cookie)
	checkResponse(t, w, 200, `"expiresAt":"2026-11-03T11:00:00.000Z"`)
	if w.Header().Get("Set-Cookie") != "" {
		t.Fatal("read-only session lookup refreshed the cookie")
	}
	w = fetch(mux, "GET", "/api/auth/get-session", "", "", cookie)
	checkResponse(t, w, 200, `"expiresAt":"2026-11-05T11:00:00.000Z"`)
	if fresh := w.Result().Cookies(); len(fresh) != 1 || fresh[0].Value != cookie.Value || fresh[0].MaxAge != 604800 {
		t.Fatal("persistent session did not return its rolling cookie")
	}
	w = fetch(mux, "POST", "/api/auth/sign-out", "", "https://evil.example.org", cookie)
	checkResponse(t, w, 403, `"code":"INVALID_ORIGIN"`)
	w = fetch(mux, "POST", "/api/auth/sign-out", "", "https://app.example.org:8443", cookie)
	checkResponse(t, w, 200, `"success":true`)
	if len(w.Result().Cookies()) != 3 || disconnected != *identity {
		t.Fatal("sign-out did not clear browser cookies and notify the socket integration")
	}
	for _, cleared := range w.Result().Cookies() {
		if cleared.MaxAge != -1 {
			t.Fatal("sign-out issued a non-expired cookie")
		}
	}
	if found, err := s.Identity(r.Context(), r.Header); err != nil || found != nil {
		t.Fatal("revoked cookie still authenticates")
	}
}

func TestPasswordLoginFailsClosed(t *testing.T) {
	cases := []struct {
		name, state, code string
		status            int
	}{
		{"non-credential", `UPDATE account SET provider_id = 'google'`, "INVALID_EMAIL_OR_PASSWORD", 401},
		{"disabled", `UPDATE user SET disabled_at = updated_at`, "ACCOUNT_DISABLED", 403},
		{"deleted", `UPDATE user SET deleted_at = updated_at`, "ACCOUNT_DISABLED", 403},
		{"service account", `UPDATE user SET kind = 'service'`, "SERVICE_ACCOUNT_NO_LOGIN", 403},
		{"enrolled factor", `UPDATE user SET two_factor_enabled = 1`, "TWO_FACTOR_REQUIRED", 403},
		{"orphaned enrollment", `INSERT INTO two_factor VALUES ('factor','test-person')`, "TWO_FACTOR_REQUIRED", 403},
		{"saved email verification", `UPDATE user SET email_verified = 0; INSERT INTO config_entries VALUES ('auth.emailAndPassword.requireEmailVerification','true',NULL)`, "EMAIL_NOT_VERIFIED", 403},
		{"saved password off", `INSERT INTO config_entries VALUES ('auth.emailAndPassword.enabled','false',NULL)`, "EMAIL_PASSWORD_DISABLED", 400},
		{"invalid session storage policy", `INSERT INTO config_entries VALUES ('auth.session.storeSessionInDatabase','"false"',NULL)`, "AUTHENTICATION_POLICY_UNSUPPORTED", 403},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, db, mux := setup(t, Options{})
			credentialFixture(t, db)
			execFixture(t, db, tc.state)
			w := fetch(mux, "POST", "/api/auth/sign-in/email", `{"email":"person@example.org","password":"Foo password 123"}`, "")
			checkResponse(t, w, tc.status, tc.code)
			var count int
			if err := db.QueryRow(`SELECT COUNT(*) FROM session`).Scan(&count); err != nil || count != 0 || w.Header().Get("Set-Cookie") != "" {
				t.Fatal("a refused login created a session or a cookie")
			}
		})
	}
}

func TestExpiredAndDisabledSessions(t *testing.T) {
	s, db, mux := setup(t, Options{})
	cookie := &http.Cookie{Name: s.SessionCookieName(), Value: signCookie(fixtureSecret, fixtureToken)}
	execFixture(t, db, `INSERT INTO session VALUES ('old-session',?,?,?, ?,NULL,NULL,?)`, fixtureTime, fixtureToken, fixtureTime, fixtureTime, fixtureUser)
	w := fetch(mux, "GET", "/api/auth/get-session", "", "", cookie)
	checkResponse(t, w, 200, "null")
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM session`).Scan(&count); err != nil || count != 0 {
		t.Fatal("expired session was not removed")
	}
	execFixture(t, db, `INSERT INTO session VALUES ('old-session','2026-11-03T11:00:00.000Z',?,?,?,NULL,NULL,?)`, fixtureToken, fixtureTime, fixtureTime, fixtureUser)
	execFixture(t, db, `UPDATE user SET disabled_at = updated_at`)
	w = fetch(mux, "GET", "/api/auth/get-session", "", "", cookie)
	checkResponse(t, w, 200, "null")
}

func TestPasswordPolicy(t *testing.T) {
	s, db, _ := setup(t, Options{})
	ctx := context.Background()
	if minimum, maximum, err := s.PasswordPolicy(ctx); err != nil || minimum != 8 || maximum != 128 {
		t.Fatalf("default password bounds are %d–%d (%v)", minimum, maximum, err)
	}
	execFixture(t, db, `INSERT INTO config_entries VALUES
		('auth.emailAndPassword.minPasswordLength','12',NULL),
		('auth.emailAndPassword.maxPasswordLength','40',NULL)`)
	if minimum, maximum, err := s.PasswordPolicy(ctx); err != nil || minimum != 12 || maximum != 40 {
		t.Fatalf("stored password bounds are %d–%d (%v)", minimum, maximum, err)
	}
}

func TestRequiredSessionErrors(t *testing.T) {
	s, _, _ := setup(t, Options{})
	tests := []struct {
		name, method, origin, reason, message string
		status                                int
	}{
		{"missing", "GET", "", "AUTHENTICATION_REQUIRED", "Authentication required.", 401},
		{"cross-origin cookie", "POST", "https://outside.example.org", "INVALID_CSRF_ORIGIN", "The request origin is not trusted for a cookie-authenticated write.", 403},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, "https://app.example.org:8443/api/authorization/permissions", nil)
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
				r.AddCookie(&http.Cookie{Name: s.SessionCookieName(), Value: signCookie(fixtureSecret, fixtureToken)})
			}
			identity, err := s.Required(r)
			if identity != nil || err == nil {
				t.Fatal("protected request was not refused")
			}
			w := httptest.NewRecorder()
			apierror.Write(w, r, err)
			checkResponse(t, w, tc.status, `"reason":"`+tc.reason+`","domain":"authentication"`)
			checkResponse(t, w, tc.status, `"message":"`+tc.message+`"`)
		})
	}
}

func TestPublicAuthenticationRoutes(t *testing.T) {
	_, _, mux := setup(t, Options{})
	for path, expected := range map[string]string{
		"/api/auth/ok":                     `{"ok":true}`,
		"/api/authentication/signIn":       `{"data":[],"meta":{"total":0}}`,
		"/api/authentication/capabilities": `{"data":{"passwordResetAvailable":false,"passwordSignInAvailable":true,"trustDeviceDays":0}}`,
	} {
		w := fetch(mux, "GET", path, "", "")
		if !json.Valid(w.Body.Bytes()) {
			t.Fatal("expected JSON response")
		}
		checkResponse(t, w, 200, expected)
	}
}
