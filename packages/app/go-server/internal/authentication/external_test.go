package authentication

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func TestExternalSignInKeepsOriginRateLimitAndAccountGuards(t *testing.T) {
	s, db, mux := setup(t, Options{PasswordDisabled: true, RequireEmailVerification: true, RateLimitMax: 3, RateLimitWindow: time.Minute})
	mux.HandleFunc("POST /api/auth/sign-in/external", func(w http.ResponseWriter, r *http.Request) {
		if !s.PrepareExternalSignIn(w, r) {
			return
		}
		u, err := s.FinishExternalSignIn(w, r, fixtureUser, false)
		if err != nil {
			t.Error(err)
			return
		}
		if u != nil {
			respond(w, 200, map[string]any{"user": u})
		}
	})
	const path = "/api/auth/sign-in/external"
	const origin = "https://app.example.org:8443"
	checkResponse(t, fetch(mux, "POST", path, "{}", "https://attacker.example.org"), 403, "INVALID_ORIGIN")
	execFixture(t, db, `UPDATE "user" SET email_verified = FALSE, two_factor_enabled = TRUE WHERE id = ?`, fixtureUser)
	checkResponse(t, fetch(mux, "POST", path, "{}", origin), 403, "TWO_FACTOR_REQUIRED")
	execFixture(t, db, `UPDATE "user" SET disabled_at = ?, two_factor_enabled = FALSE WHERE id = ?`, fixtureTime, fixtureUser)
	checkResponse(t, fetch(mux, "POST", path, "{}", origin), 403, "ACCOUNT_DISABLED")
	execFixture(t, db, `UPDATE "user" SET disabled_at = NULL WHERE id = ?`, fixtureUser)
	w := fetch(mux, "POST", path, "{}", origin)
	checkResponse(t, w, 200, fixtureUser)
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body["token"] != nil {
		t.Fatal("external response includes session token or is malformed")
	}
	cookies := w.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("missing session cookies")
	}
	checkResponse(t, fetch(mux, "GET", "/api/auth/get-session", "", "", cookies...), 200, fixtureUser)
	checkResponse(t, fetch(mux, "POST", path, "{}", origin), 429, "Too many requests. Please try again later.")
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM session`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("sessions: %d %v", count, err)
	}
}
