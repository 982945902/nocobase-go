package authentication

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

var errTestGenerateID = errors.New("test ID generator failure")

func assertGeneratedIDRows(t *testing.T, db *sql.DB, table string, want int) {
	t.Helper()
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM ` + table).Scan(&count); err != nil || count != want {
		t.Fatalf("%s row count = %d, want %d (error: %v)", table, count, want, err)
	}
}

func TestGeneratedAuthenticationIDsForRegistration(t *testing.T) {
	for _, tc := range []struct {
		name   string
		failAt int
	}{{"user", 1}, {"account", 2}, {"session", 3}, {"success", 0}} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			_, db, mux := setup(t, Options{GenerateID: func() (string, error) {
				calls++
				if calls == tc.failAt {
					return "", errTestGenerateID
				}
				return "assigned-" + strconv.Itoa(calls), nil
			}})
			const body = `{"name":"Generated IDs","email":"generated@example.org","password":"new password 123"}`
			w := fetch(mux, "POST", "/api/auth/sign-up/email", body, testOrigin)
			if tc.failAt != 0 {
				checkResponse(t, w, 500, "")
				if calls != tc.failAt || len(w.Result().Cookies()) != 0 || strings.Contains(w.Body.String(), errTestGenerateID.Error()) {
					t.Fatalf("sign-up failure made %d ID calls and returned %s", calls, w.Body)
				}
				assertGeneratedIDRows(t, db, "user", 1)
				assertGeneratedIDRows(t, db, "account", 0)
				assertGeneratedIDRows(t, db, "authorization_permission_set_assignments", 0)
				assertGeneratedIDRows(t, db, "session", 0)
				return
			}
			checkResponse(t, w, 200, `"id":"assigned-1"`)
			var accountID, sessionID, token, membershipID string
			err := db.QueryRow(`SELECT a.id, s.id, s.token, p.id FROM account a
				JOIN session s USING (user_id)
				JOIN authorization_permission_set_assignments p ON p.subject_id = a.user_id
				WHERE a.user_id = 'assigned-1'`).Scan(&accountID, &sessionID, &token, &membershipID)
			if err != nil || calls != 3 || accountID != "assigned-2" || sessionID != "assigned-3" ||
				len(token) != 32 || membershipID != "user:assigned-1:member" {
				t.Fatalf("generated IDs = (%q, %q, %q), calls = %d, token length = %d, error = %v", accountID, sessionID, membershipID, calls, len(token), err)
			}
		})
	}
}

func TestGeneratedAuthenticationIDFailurePreservesPasswordAndSession(t *testing.T) {
	fail := false
	s, db, mux := setup(t, Options{
		GenerateID: func() (string, error) {
			if fail {
				return "", errTestGenerateID
			}
			return "original-session", nil
		},
		OnSignOut: func(context.Context, Identity) { t.Error("rolled-back session was disconnected") },
	})
	credentialFixture(t, db)
	const signIn = `{"email":"person@example.org","password":"Foo password 123"}`
	initial := fetch(mux, "POST", "/api/auth/sign-in/email", signIn, testOrigin)
	checkResponse(t, initial, 200, `"token"`)
	cookies := initial.Result().Cookies()
	execFixture(t, db, `INSERT INTO verification VALUES ('existing-reset', 'reset-password:existing', ?, ?, ?, ?)`, fixtureUser,
		s.dateValue(s.now().Add(time.Hour)), s.dateValue(s.now()), s.dateValue(s.now()))
	fail = true
	failed := fetch(mux, "POST", "/api/auth/change-password", `{"currentPassword":"Foo password 123","newPassword":"another password","revokeOtherSessions":true}`, testOrigin, cookies...)
	checkResponse(t, failed, 500, "")
	if len(failed.Result().Cookies()) != 0 {
		t.Fatal("rolled-back password change set cookies")
	}
	checkResponse(t, fetch(mux, "GET", "/api/auth/get-session", "", "", cookies...), 200, `"id":"original-session"`)
	assertGeneratedIDRows(t, db, "verification", 1)
	_, hash, err := s.findCredentials(t.Context(), db, false, "person@example.org")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := s.verifyPassword(t.Context(), hash, "Foo password 123"); err != nil || !ok {
		t.Fatalf("rolled-back password change replaced the password: %v", err)
	}
}

func TestGeneratedAuthenticationIDFailureRollsBackResetAndExternalSignIn(t *testing.T) {
	s, db, _ := setup(t, Options{
		GenerateID: func() (string, error) { return "", errTestGenerateID },
		SendPasswordReset: func(context.Context, AccountEmail) error {
			t.Error("rolled-back reset queued email")
			return nil
		},
	})
	credentialFixture(t, db)
	execFixture(t, db, `INSERT INTO verification VALUES ('expired', 'reset-password:expired', ?, ?, ?, ?)`, fixtureUser,
		s.dateValue(s.now().Add(-time.Minute)), s.dateValue(s.now()), s.dateValue(s.now()))
	r := httptest.NewRequest("POST", testOrigin, nil)
	w := httptest.NewRecorder()
	if err := s.issueReset(w, r, "person@example.org", ""); !errors.Is(err, errTestGenerateID) {
		t.Fatalf("reset error = %v, want injected error", err)
	}
	var id string
	if err := db.QueryRow(`SELECT id FROM verification`).Scan(&id); err != nil || id != "expired" {
		t.Fatalf("rolled-back reset changed verification rows: id = %q, error = %v", id, err)
	}
	assertGeneratedIDRows(t, db, "verification", 1)
	result, err := s.FinishExternalSignIn(w, r, fixtureUser, true)
	if result != nil || !errors.Is(err, errTestGenerateID) || len(w.Result().Cookies()) != 0 {
		t.Fatalf("external sign-in returned %v, %v and %d cookies", result, err, len(w.Result().Cookies()))
	}
	assertGeneratedIDRows(t, db, "session", 0)
}

func TestGeneratedAuthenticationIDFailurePreservesUnverifiedEmail(t *testing.T) {
	s, db, _ := setup(t, Options{
		SignInAfterVerification: true,
		GenerateID: func() (string, error) { return "", errTestGenerateID },
	})
	execFixture(t, db, `UPDATE user SET email_verified = FALSE WHERE id = ?`, fixtureUser)
	r := httptest.NewRequest(http.MethodGet, testOrigin, nil)
	w := httptest.NewRecorder()
	err := s.markEmailVerified(w, r, loginPolicy{expiresIn: time.Hour}, user{ID: fixtureUser, Email: "person@example.org"}, "")
	if !errors.Is(err, errTestGenerateID) || len(w.Result().Cookies()) != 0 {
		t.Fatalf("email verification returned %v and %d cookies", err, len(w.Result().Cookies()))
	}
	var verified bool
	if err := db.QueryRow(`SELECT email_verified FROM user WHERE id = ?`, fixtureUser).Scan(&verified); err != nil || verified {
		t.Fatalf("rolled-back email verification left verified = %t, error = %v", verified, err)
	}
	assertGeneratedIDRows(t, db, "session", 0)
}

func TestGeneratedAuthenticationIDFailureDoesNotCreateLegacyAPIKey(t *testing.T) {
	db := deviceTestDB(t, false)
	fail := true
	s, err := New(db, Options{Secret: fixtureSecret, GenerateID: func() (string, error) {
		if fail {
			return "", errTestGenerateID
		}
		return "generated-key-row", nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	s.SetLegacyKeyPolicy(func(context.Context, string) (bool, bool, int, error) { return true, true, 0, nil })
	execFixture(t, db, `INSERT INTO "user" (id, name, email, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`,
		fixtureUser, "Key Owner", "key@example.org", s.dateValue(s.now()), s.dateValue(s.now()))
	r := httptest.NewRequest(http.MethodPost, testOrigin, nil)
	name := "Generated key"
	input := legacyKeyInput{name: &name}
	if key, err := s.createLegacyKey(r, fixtureUser, input); key != nil || !errors.Is(err, errTestGenerateID) {
		t.Fatalf("legacy key creation returned a key = %t, error = %v", key != nil, err)
	}
	assertGeneratedIDRows(t, db, "apikey", 0)
	fail = false
	if _, err := s.createLegacyKey(r, fixtureUser, input); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := db.QueryRow(`SELECT id FROM apikey`).Scan(&id); err != nil || id != "generated-key-row" {
		t.Fatalf("generated API key ID = %q, error = %v", id, err)
	}
}

func TestGeneratedAuthenticationIDFailureLeavesApprovedDeviceGrant(t *testing.T) {
	db := deviceTestDB(t, false)
	now := time.Date(2026, 10, 29, 11, 0, 0, 0, time.UTC)
	calls := 0
	s, err := New(db, Options{Secret: fixtureSecret, PublicOrigin: testOrigin,
		GenerateID: func() (string, error) {
			calls++
			if calls != 2 {
				return "", errTestGenerateID
			}
			return "generated-device-row", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return now }
	execFixture(t, db, `INSERT INTO "user" (id, name, email, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`,
		fixtureUser, "Device Owner", "device@example.org", s.dateValue(now), s.dateValue(now))
	policy := &devicePolicy{clients: []string{"test-client"}, lifetime: time.Minute, interval: time.Second}
	issue := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, testOrigin, strings.NewReader(`{"client_id":"test-client"}`))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.issueDeviceCode(w, r, policy)
		return w
	}
	checkResponse(t, issue(), 500, `"error":"server_error"`)
	assertGeneratedIDRows(t, db, "device_code", 0)
	checkResponse(t, issue(), 200, `"device_code"`)
	var id, code string
	if err := db.QueryRow(`SELECT id, device_code FROM device_code`).Scan(&id, &code); err != nil || id != "generated-device-row" || len(code) != 40 {
		t.Fatalf("issued device row %q, code length %d, error = %v", id, len(code), err)
	}
	execFixture(t, db, `UPDATE device_code SET status = 'approved', user_id = ? WHERE id = ?`, fixtureUser, id)
	r := httptest.NewRequest(http.MethodPost, testOrigin, nil)
	value, _, fault, err := s.redeemDeviceCode(r, code, "test-client")
	if value != nil || fault != nil || !errors.Is(err, errTestGenerateID) || calls != 3 {
		t.Fatalf("redeeming approved grant called generator %d times, returned fault %v and error %v", calls, fault, err)
	}
	var status string
	var lastPoll sql.NullString
	if err := db.QueryRow(`SELECT status, last_polled_at FROM device_code WHERE id = ?`, id).Scan(&status, &lastPoll); err != nil || status != "approved" || lastPoll.Valid {
		t.Fatalf("rolled-back redemption left status %q, last poll %v, error %v", status, lastPoll, err)
	}
	assertGeneratedIDRows(t, db, "session", 0)
}
