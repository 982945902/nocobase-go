package authentication

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"
)

func TestTwoFactorBetterAuthFixture(t *testing.T) {
	previous, db, _ := setup(t, Options{RateLimitMax: 50})
	credentialFixture(t, db)
	execFixture(t, db, `DROP TABLE two_factor;
 CREATE TABLE two_factor (id TEXT PRIMARY KEY, user_id TEXT, secret TEXT NOT NULL, backup_codes TEXT NOT NULL,
 verified BOOLEAN, failed_verification_count INTEGER DEFAULT 0, locked_until TEXT);`)
	opts := previous.options
	calls, failAt := 0, 0
	opts.GenerateID = func() (string, error) {
		calls++
		if calls == failAt {
			return "", errTestGenerateID
		}
		return "generated-factor-" + strconv.Itoa(calls), nil
	}
	opts.factorAuthenticators = map[string]map[string]any{"two-factor": {"type": "two-factor", "enabled": false, "issuer": "Acme", "trustDeviceDays": 7}}
	opts.factorSecrets = factorSecrets{legacy: fixtureSecret, keys: map[int]string{2: fixtureSecret}, active: 2}
	s, err := New(db, opts)
	if err != nil {
		t.Fatal(err)
	}
	now := previous.now()
	s.now = func() time.Time { return now }
	mux := http.NewServeMux()
	s.Register(mux)
	const origin = "https://app.example.org:8443"
	post := func(path, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		return fetch(mux, "POST", "/api/auth/"+path, body, origin, cookies...)
	}
	signIn := func(cookies ...*http.Cookie) *httptest.ResponseRecorder {
		return post("sign-in/email", `{"email":"person@example.org","password":"Foo password 123"}`, cookies...)
	}
	cookie := func(response *httptest.ResponseRecorder, kind string) *http.Cookie {
		t.Helper()
		for _, c := range response.Result().Cookies() {
			if c.Name == s.cookies.names[kind] && c.MaxAge >= 0 {
				return c
			}
		}
		t.Fatalf("%s cookie missing from status %d (%s)", kind, response.Code, response.Body.String())
		return nil
	}
	set := func(path, value string) {
		execFixture(t, db, `INSERT INTO config_entries(path,value) VALUES (?,?) ON CONFLICT(path) DO UPDATE SET value=excluded.value`, "auth.authenticators.two-factor."+path, value)
	}
	who := func(response *httptest.ResponseRecorder) {
		t.Helper()
		checkResponse(t, fetch(mux, "GET", "/api/auth/get-session", "", "", cookie(response, "session_token")), 200, `"email":"person@example.org"`)
	}
	checkResponse(t, fetch(mux, "GET", "/api/authentication/capabilities", "", ""), 200, `"trustDeviceDays":0`)
	session := cookie(signIn(), "session_token")
	const password = `{"password":"Foo password 123"}`
	checkResponse(t, post("two-factor/enable", password, session), 404, "404")
	set("enabled", "true")
	checkResponse(t, fetch(mux, "GET", "/api/authentication/capabilities", "", ""), 200, `"trustDeviceDays":7`)
	checkResponse(t, post("two-factor/enable", `{"password":"wrong"}`, session), 400, "INVALID_PASSWORD")
	failAt = calls + 1
	checkResponse(t, post("two-factor/enable", password, session), 500, "")
	assertGeneratedIDRows(t, db, "two_factor", 0)
	enabled := post("two-factor/enable", password, session)
	checkResponse(t, enabled, 200, `"method":"totp"`)
	var factorID string
	if err := db.QueryRow(`SELECT id FROM two_factor`).Scan(&factorID); err != nil || factorID != "generated-factor-"+strconv.Itoa(calls) {
		t.Fatalf("generated factor ID = %q, error = %v", factorID, err)
	}
	var enrollment struct {
		TOTPURI     string
		BackupCodes []string
	}
	if err := json.Unmarshal(enabled.Body.Bytes(), &enrollment); err != nil {
		t.Fatal(err)
	}
	uri, err := url.Parse(enrollment.TOTPURI)
	if err != nil || uri.Query().Get("issuer") != "Acme" || len(enrollment.BackupCodes) != 10 {
		t.Fatalf("invalid enrollment response: %s", enabled.Body.String())
	}
	totpBody := func(key string, trust bool) string {
		t.Helper()
		code, err := totp.GenerateCode(key, now.UTC())
		if err != nil {
			t.Fatal(err)
		}
		if trust {
			return `{"code":"` + code + `","trustDevice":true}`
		}
		return `{"code":"` + code + `"}`
	}
	checkResponse(t, post("two-factor/verify-totp", `{"code":"wrong"}`, session), 401, "INVALID_CODE")
	who(signIn())
	verified := post("two-factor/verify-totp", totpBody(uri.Query().Get("secret"), false), session)
	who(verified)
	checkResponse(t, fetch(mux, "GET", "/api/auth/get-session", "", "", session), 200, "null")

	// These payloads were encrypted by Better Auth 1.7.21's symmetricEncrypt with fixtureSecret.
	const originalSecret = "7fe7c17a7c5bd86c3bb9af5d240b9067adebc3e5218f5da83f39c23bd3bd7291d63a16df2d73eb6138bad596db5d993e31a9280cf40bba9e4039295a49a0b24f7faa1806c621caac"
	const originalBackup = "$ba$2$06c9835e2bb100379c50b2d6f284cc6da2dfb3d78c437d2e353a9b09c20b4737b1a4336adcbb3e6267829bed83f547da18cfcc2b01c361652ab40f62319e888dbe0d493891"
	execFixture(t, db, `UPDATE two_factor SET secret = ?, backup_codes = ?`, originalSecret, originalBackup)
	key := factorBase32.EncodeToString([]byte("SyntheticFixtureTOTPSecret12345_"))
	ask := func(cookies ...*http.Cookie) *http.Cookie {
		t.Helper()
		w := signIn(cookies...)
		checkResponse(t, w, 200, `"twoFactorRedirect":true`)
		return cookie(w, "two_factor")
	}
	failAt = calls + 2
	failedChallenge := signIn()
	checkResponse(t, failedChallenge, 500, "")
	if len(failedChallenge.Result().Cookies()) != 0 || calls != failAt {
		t.Fatalf("failed challenge emitted cookies or made %d calls, want %d", calls, failAt)
	}
	assertGeneratedIDRows(t, db, "verification", 0)
	challenge := ask()
	checkResponse(t, fetch(mux, "GET", "/api/auth/get-session", "", "", challenge), 200, "null")
	// Fail the trust record after the session was inserted and the challenge was consumed.
	failAt = calls + 2
	r := httptest.NewRequest("POST", origin+"/api/auth/two-factor/verify-totp", nil)
	r.AddCookie(challenge)
	var proof factorInput
	if err := json.Unmarshal([]byte(totpBody(key, true)), &proof); err != nil {
		t.Fatal(err)
	}
	if err := s.verifyFactor(httptest.NewRecorder(), r, false, proof); !errors.Is(err, errTestGenerateID) || calls != failAt {
		t.Fatalf("failed factor verification made %d calls (want %d), error = %v", calls, failAt, err)
	}
	trusted := post("two-factor/verify-totp", totpBody(key, true), challenge)
	who(trusted)
	var trustID, trustIdentifier string
	if err := db.QueryRow(`SELECT id, identifier FROM verification WHERE identifier LIKE 'trust-device-%'`).Scan(&trustID, &trustIdentifier); err != nil ||
		trustID != "generated-factor-"+strconv.Itoa(calls) || !factorIdentifier(trustIdentifier, "trust-device-", 32) {
		t.Fatalf("generated trust row ID = %q, identifier format valid = %t, error = %v", trustID, factorIdentifier(trustIdentifier, "trust-device-", 32), err)
	}
	checkResponse(t, post("two-factor/verify-totp", totpBody(key, false), challenge), 401, "INVALID_TWO_FACTOR_COOKIE")
	const backup = `{"code":"aB2cd-Ef3Gh"}`
	who(post("two-factor/verify-backup-code", backup, ask()))
	checkResponse(t, post("two-factor/verify-backup-code", backup, ask()), 401, "INVALID_BACKUP_CODE")
	rotated := signIn(cookie(trusted, "trust_device"))
	who(rotated)
	ask(cookie(trusted, "trust_device"))
	set("trustDeviceDays", "0")
	ask(cookie(rotated, "trust_device"))
	set("enabled", "false")
	who(signIn())
	checkResponse(t, post("two-factor/disable", password, cookie(verified, "session_token")), 404, "404")
	set("enabled", "true")
	ask()

	// Better Auth challenge identifiers allow URL-safe punctuation and store only the user and attempts.
	originalID := "2fa-A_bc-DeFgHiJkLmNoPqR"
	execFixture(t, db, `INSERT INTO verification VALUES ('original-a', ?, ?, ?, ?, ?), ('original-b', ?, '0', ?, ?, ?)`, originalID, fixtureUser, s.dateValue(now.Add(time.Minute)), s.dateValue(now), s.dateValue(now), "2fa-attempts-"+originalID, s.dateValue(now.Add(time.Minute)), s.dateValue(now), s.dateValue(now))
	imported := s.cookies.cookie(s.cookies.names["two_factor"], signCookie(fixtureSecret, originalID), 60)
	who(post("two-factor/verify-totp", totpBody(key, false), imported))

	guess := func(c *http.Cookie) {
		t.Helper()
		for range 5 {
			checkResponse(t, post("two-factor/verify-totp", `{"code":"wrong"}`, c), 401, "INVALID_CODE")
		}
	}
	signInUsername := func() *http.Cookie {
		w := post("sign-in/username", `{"username":"example","password":"Foo password 123"}`)
		checkResponse(t, w, 200, `"twoFactorRedirect":true`)
		return cookie(w, "two_factor")
	}
	first := signInUsername()
	guess(first)
	checkResponse(t, post("two-factor/verify-totp", totpBody(key, false), first), 400, "TOO_MANY_ATTEMPTS_REQUEST_NEW_CODE")
	guess(ask())
	checkResponse(t, post("two-factor/verify-totp", totpBody(key, false), ask()), 429, "ACCOUNT_TEMPORARILY_LOCKED")
	now = now.Add(16 * time.Minute)
	who(post("two-factor/verify-totp", totpBody(key, false), ask()))
	stale := ask()
	execFixture(t, db, `UPDATE account SET password = password || ? WHERE user_id = ?`, "stale", fixtureUser)
	checkResponse(t, post("two-factor/verify-totp", totpBody(key, false), stale), 401, "INVALID_TWO_FACTOR_COOKIE")
}
