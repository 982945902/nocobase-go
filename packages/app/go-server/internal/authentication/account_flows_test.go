package authentication

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"

	"nocobase.local/server/internal/caching"
)

const testOrigin = "https://app.example.org:8443"

func TestEmailSignUpPersistsCredentialsMembershipAndSession(t *testing.T) {
	_, db, mux := setup(t, Options{})
	const body = `{"name":"New Person","email":"New@Example.org","username":"New.Person","password":"new password 123","rememberMe":false}`
	w := fetch(mux, "POST", "/api/auth/sign-up/email", body, "https://untrusted.example")
	checkResponse(t, w, 403, `"code":"INVALID_ORIGIN"`)
	w = fetch(mux, "POST", "/api/auth/sign-up/email", body, testOrigin)
	checkResponse(t, w, 200, `"username":"new.person"`)
	cookies := w.Result().Cookies()
	if len(cookies) != 2 || cookies[0].MaxAge != 0 {
		t.Fatal("sign-up did not issue a non-remembered session")
	}
	var id, assigned string
	if err := db.QueryRow(`SELECT u.id, p.permission_set_key FROM user u
		JOIN account a ON a.user_id = u.id AND a.account_id = u.id AND a.provider_id = 'credential'
		JOIN authorization_permission_set_assignments p ON p.subject_id = u.id AND p.subject_type = 'user'
		WHERE u.email = 'new@example.org'`).Scan(&id, &assigned); err != nil || id == "" || assigned != "member" {
		t.Fatalf("registration did not persist credentials and membership: %v", err)
	}
	w = fetch(mux, "GET", "/api/auth/get-session", "", "", cookies...)
	checkResponse(t, w, 200, id)
	w = fetch(mux, "POST", "/api/auth/is-username-available", `{"username":"NEW.PERSON"}`, "")
	checkResponse(t, w, 200, `"available":false`)
	w = fetch(mux, "POST", "/api/auth/sign-in/username", `{"username":"NEW.PERSON","password":"new password 123"}`, "")
	checkResponse(t, w, 200, id)
	w = fetch(mux, "POST", "/api/auth/sign-up/email", `{"name":"Second","email":"new@example.org","password":"another password"}`, "")
	checkResponse(t, w, 422, `"code":"USER_ALREADY_EXISTS_USE_ANOTHER_EMAIL"`)
	execFixture(t, db, `INSERT INTO config_entries (path, value) VALUES ('auth.emailAndPassword.disableSignUp', 'true')`)
	w = fetch(mux, "POST", "/api/auth/sign-up/email", body, "")
	checkResponse(t, w, 400, `"code":"EMAIL_PASSWORD_SIGN_UP_DISABLED"`)
	w = fetch(mux, "POST", "/api/auth/is-username-available", `{"username":"new.name"}`, "")
	checkResponse(t, w, 401, `"code":"UNAUTHORIZED"`)
	w = fetch(mux, "POST", "/api/auth/is-username-available", `{"username":"new.name"}`, testOrigin, cookies...)
	checkResponse(t, w, 200, `"available":true`)
}

func TestRegistrationVerificationDeliveryAndCallback(t *testing.T) {
	var delivered AccountEmail
	s, db, mux := setup(t, Options{RequireEmailVerification: true, SendEmailVerification: func(_ context.Context, email AccountEmail) error {
		delivered = email
		return nil
	}})
	w := fetch(mux, "POST", "/api/auth/sign-up/email", `{"name":"Second Person","email":"second@example.org","password":"new password 123","callbackURL":"/main/welcome?next=1"}`, "")
	checkResponse(t, w, 200, `"token":null`)
	if len(w.Result().Cookies()) != 0 || delivered.Email != "second@example.org" || delivered.Token == "" {
		t.Fatal("verification-required sign-up issued a session or failed to send the verification link")
	}
	link, err := url.Parse(delivered.URL)
	if err != nil || link.Scheme+"://"+link.Host != testOrigin || link.Path != "/main/api/auth/verify-email" {
		t.Fatalf("unexpected verification link: %v", err)
	}
	w = fetch(mux, "POST", "/api/auth/sign-in/email", `{"email":"second@example.org","password":"new password 123"}`, "")
	checkResponse(t, w, 403, `"code":"EMAIL_NOT_VERIFIED"`)
	w = fetch(mux, "POST", "/api/auth/sign-up/email", `{"name":"Duplicate","email":"second@example.org","password":"new password 123"}`, "")
	checkResponse(t, w, 200, `"token":null`)
	var result userSessionResponse
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.User.ID == delivered.UserID || result.User.EmailVerified {
		t.Fatal("duplicate response disclosed the enrolled identity")
	}
	w = fetch(mux, "GET", "/api/auth/verify-email?token="+delivered.Token+"&callbackURL=%2F%2Fevil.example", "", "")
	checkResponse(t, w, 403, `"code":"INVALID_CALLBACK_URL"`)
	w = fetch(mux, "GET", "/api/auth/verify-email?token="+delivered.Token+"x", "", "")
	checkResponse(t, w, 401, `"code":"INVALID_TOKEN"`)
	w = fetch(mux, "GET", "/api/auth/verify-email?"+link.RawQuery, "", "")
	if w.Code != 302 || w.Header().Get("Location") != "/main/welcome?next=1" {
		t.Fatalf("expected verified redirect, status %d body %s", w.Code, w.Body)
	}
	var verified bool
	if err := db.QueryRow(`SELECT email_verified FROM user WHERE id = ?`, delivered.UserID).Scan(&verified); err != nil || !verified {
		t.Fatalf("verification did not update the user: %v", err)
	}
	w = fetch(mux, "POST", "/api/auth/sign-in/email", `{"email":"second@example.org","password":"new password 123"}`, "")
	checkResponse(t, w, 200, `"emailVerified":true`)
	now := s.now()
	s.now = func() time.Time { return now.Add(time.Hour) }
	w = fetch(mux, "GET", "/api/auth/verify-email?token="+delivered.Token, "", "")
	checkResponse(t, w, 401, `"code":"TOKEN_EXPIRED"`)
}

func TestVerifyEmailAcceptsBetterAuthToken(t *testing.T) {
	_, db, mux := setup(t, Options{})
	execFixture(t, db, `UPDATE user SET email_verified = 0 WHERE id = ?`, fixtureUser)
	// Captured from Better Auth's createEmailVerificationToken with the synthetic fixture secret.
	const token = "eyJhbGciOiJIUzI1NiJ9.eyJlbWFpbCI6InBlcnNvbkBleGFtcGxlLm9yZyIsInVzZXJJZCI6InRlc3QtcGVyc29uIiwiaWF0IjoxNzk4Mzc1MjYxLCJleHAiOjE3OTMyNzUyMDB9.pun2bAnXENbh2a1UlVOIC1lpRf0uLW6Hg1XVcklB_Bg"
	path := "/api/auth/verify-email?token=" + token
	checkResponse(t, fetch(mux, "HEAD", path, "", ""), 405, "")
	var verified bool
	if err := db.QueryRow(`SELECT email_verified FROM user WHERE id = ?`, fixtureUser).Scan(&verified); err != nil || verified {
		t.Fatalf("HEAD changed verification state: %v", err)
	}
	checkResponse(t, fetch(mux, "GET", path, "", ""), 200, `"status":true`)
	if err := db.QueryRow(`SELECT email_verified FROM user WHERE id = ?`, fixtureUser).Scan(&verified); err != nil || !verified {
		t.Fatalf("Better Auth token did not verify the user: %v", err)
	}
}

func TestPasswordResetCallbackConsumptionAndSessionRevocation(t *testing.T) {
	mail := make(chan AccountEmail, 1)
	var revoked []Identity
	_, db, mux := setup(t, Options{SendPasswordReset: func(_ context.Context, email AccountEmail) error {
		mail <- email
		return nil
	}, OnSignOut: func(_ context.Context, identity Identity) { revoked = append(revoked, identity) }})
	credentialFixture(t, db)
	w := fetch(mux, "POST", "/api/auth/sign-in/email", `{"email":"person@example.org","password":"Foo password 123"}`, "")
	checkResponse(t, w, 200, `"user"`)
	cookies := w.Result().Cookies()
	w = fetch(mux, "GET", "/api/authentication/capabilities", "", "")
	checkResponse(t, w, 200, `"passwordResetAvailable":true`)
	missing := fetch(mux, "POST", "/api/auth/request-password-reset", `{"email":"absent@example.org"}`, "")
	checkResponse(t, missing, 200, resetResponse)
	w = fetch(mux, "POST", "/api/auth/request-password-reset", `{"email":"person@example.org","redirectTo":"/main/reset?keep=1"}`, "")
	if w.Body.String() != missing.Body.String() {
		t.Fatal("reset request response discloses whether an account exists")
	}
	checkResponse(t, w, 200, resetResponse)
	var delivered AccountEmail
	select {
	case delivered = <-mail:
	case <-time.After(time.Second):
		t.Fatal("reset email was not delivered")
	}
	if delivered.UserID != fixtureUser || delivered.Token == "" {
		t.Fatal("reset email was not bound to its recipient")
	}
	link, err := url.Parse(delivered.URL)
	if err != nil || link.Path != "/main/api/auth/reset-password/"+delivered.Token {
		t.Fatalf("expected a public reset callback URL: %v", err)
	}
	path := "/api/auth/reset-password/" + delivered.Token
	w = fetch(mux, "GET", path+"?callbackURL=https%3A%2F%2Funtrusted.example", "", "")
	checkResponse(t, w, 403, `"code":"INVALID_CALLBACK_URL"`)
	w = fetch(mux, "GET", path+"?"+link.RawQuery, "", "")
	if w.Code != 302 || w.Header().Get("Location") != testOrigin+"/main/reset?keep=1&token="+delivered.Token {
		t.Fatalf("invalid reset redirect, status %d", w.Code)
	}
	w = fetch(mux, "POST", "/api/auth/reset-password?token="+delivered.Token, `{"newPassword":"changed password 123"}`, "")
	checkResponse(t, w, 200, `"status":true`)
	w = fetch(mux, "POST", "/api/auth/reset-password?token="+delivered.Token, `{"newPassword":"another password"}`, "")
	checkResponse(t, w, 400, `"code":"INVALID_TOKEN"`)
	w = fetch(mux, "GET", "/api/auth/get-session", "", "", cookies...)
	checkResponse(t, w, 200, "null")
	if len(revoked) != 1 || revoked[0].UserID != fixtureUser {
		t.Fatal("reset did not disconnect the revoked session")
	}
	w = fetch(mux, "POST", "/api/auth/sign-in/email", `{"email":"person@example.org","password":"Foo password 123"}`, "")
	checkResponse(t, w, 401, `"code":"INVALID_EMAIL_OR_PASSWORD"`)
	w = fetch(mux, "POST", "/api/auth/sign-in/email", `{"email":"person@example.org","password":"changed password 123"}`, "")
	checkResponse(t, w, 200, `"user"`)
}

func TestSharedAuthenticationRateLimits(t *testing.T) {
	path := os.Getenv("NOCOBASE_TEST_CACHE_REDIS_SOCKET")
	if path == "" {
		t.Skip("requires an isolated Redis Unix socket")
	}
	scope := t.TempDir()
	section := map[string]any{"default": "remote", "providers": map[string]any{
		"remote": map[string]any{"driver": "redis", "connection": map[string]any{"path": path}},
	}}
	open := func() *http.ServeMux {
		t.Helper()
		cache, err := caching.New(section, scope)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cache.Close() })
		_, _, mux := setup(t, Options{Caching: cache, Production: true, SendPasswordReset: func(context.Context, AccountEmail) error { return nil }})
		return mux
	}
	a, b := open(), open()
	const login = "/api/auth/sign-in/email"
	const loginBody = `{"email":"absent@example.org","password":"unmatched"}`
	const reset = "/api/auth/request-password-reset"
	const resetBody = `{"email":"absent@example.org"}`
	for _, mux := range []*http.ServeMux{a, b, a} {
		checkResponse(t, fetch(mux, "POST", login, loginBody, testOrigin), 401, "INVALID_EMAIL_OR_PASSWORD")
		checkResponse(t, fetch(mux, "POST", reset, resetBody, testOrigin), 200, resetResponse)
	}
	checkResponse(t, fetch(b, "POST", login, loginBody, testOrigin), 429, "Too many requests. Please try again later.")
	checkResponse(t, fetch(b, "POST", reset, resetBody, testOrigin), 429, "Too many requests. Please try again later.")
}

func TestPasswordResetRejectsStaleLinkAfterAccountWasDisabled(t *testing.T) {
	mail := make(chan AccountEmail, 1)
	s, db, mux := setup(t, Options{SendPasswordReset: func(_ context.Context, email AccountEmail) error {
		mail <- email
		return nil
	}})
	credentialFixture(t, db)
	w := fetch(mux, "POST", "/api/auth/request-password-reset", `{"email":"person@example.org"}`, "")
	checkResponse(t, w, 200, resetResponse)
	var delivered AccountEmail
	select {
	case delivered = <-mail:
	case <-time.After(time.Second):
		t.Fatal("reset email was not delivered")
	}
	execFixture(t, db, `UPDATE user SET last_disabled_at = ? WHERE id = ?`, storedDate(s.now().Add(time.Second)), fixtureUser)
	w = fetch(mux, "POST", "/api/auth/reset-password?token="+delivered.Token, `{"newPassword":"changed password 123"}`, "")
	checkResponse(t, w, 400, `"code":"INVALID_TOKEN"`)
}

func TestAccountChangesRequireStoredSessionAndTrustedOrigin(t *testing.T) {
	var delivered AccountEmail
	_, db, mux := setup(t, Options{ChangeEmailEnabled: true, SendEmailVerification: func(_ context.Context, email AccountEmail) error {
		delivered = email
		return nil
	}})
	credentialFixture(t, db)
	const changePassword = `{"currentPassword":"Foo password 123","newPassword":"changed password 123","revokeOtherSessions":true}`
	const changeEmail = `{"newEmail":"changed@example.org"}`
	w := fetch(mux, "POST", "/api/auth/change-password", changePassword, "")
	checkResponse(t, w, 401, `"code":"UNAUTHORIZED"`)
	w = fetch(mux, "POST", "/api/auth/change-email", changeEmail, "")
	checkResponse(t, w, 401, `"code":"UNAUTHORIZED"`)
	w = fetch(mux, "POST", "/api/auth/sign-in/email", `{"email":"person@example.org","password":"Foo password 123"}`, "")
	checkResponse(t, w, 200, `"token"`)
	cookies := w.Result().Cookies()
	w = fetch(mux, "POST", "/api/auth/change-password", changePassword, "https://untrusted.example", cookies...)
	checkResponse(t, w, 403, `"code":"INVALID_ORIGIN"`)
	w = fetch(mux, "POST", "/api/auth/change-password", changePassword, testOrigin, cookies...)
	checkResponse(t, w, 200, `"token":"`)
	w = fetch(mux, "POST", "/api/auth/change-email", changeEmail, testOrigin, cookies...)
	checkResponse(t, w, 401, `"code":"UNAUTHORIZED"`)
	w = fetch(mux, "POST", "/api/auth/sign-in/email", `{"email":"person@example.org","password":"changed password 123"}`, "")
	checkResponse(t, w, 200, `"token"`)
	cookies = w.Result().Cookies()
	w = fetch(mux, "POST", "/api/auth/change-email", changeEmail, testOrigin, cookies...)
	checkResponse(t, w, 200, `"status":true`)
	if delivered.Email != "changed@example.org" || delivered.Token == "" {
		t.Fatal("email change failed to deliver proof to the new address")
	}
	path := "/api/auth/verify-email?token=" + delivered.Token
	w = fetch(mux, "GET", path, "", "")
	checkResponse(t, w, http.StatusOK, `"email":"changed@example.org"`)
	w = fetch(mux, "GET", path, "", "")
	checkResponse(t, w, http.StatusUnauthorized, `"code":"USER_NOT_FOUND"`)
	w = fetch(mux, "POST", "/api/auth/sign-in/email", `{"email":"changed@example.org","password":"changed password 123"}`, "")
	checkResponse(t, w, 200, `"emailVerified":true`)
}
