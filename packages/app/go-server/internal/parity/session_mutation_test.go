package parity

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPostgresSessionMutationParity(t *testing.T) {
	original, candidate, adminPassword := postgresMutationPair(t)
	runSessionMutationParity(t, func(t *testing.T, originalSide bool) map[string]record {
		app := candidate
		if originalSide {
			app = original
		}
		return exerciseSessionMutations(t, app, adminPassword, nil)
	})
}

func exerciseSessionMutations(t *testing.T, admin testApp, adminPassword string, observe func(string, string, ...string)) map[string]record {
	t.Helper()
	password, next := rand.Text(), rand.Text()
	out := make(map[string]record)
	post := func(app testApp, path string, data record, status int) record {
		t.Helper()
		return mutationRequest(t, app, path, http.MethodPost, "auth/"+path, data, "", "", status)
	}
	get := func(app testApp, path string, dest any) {
		t.Helper()
		res, err := app.client.Get(app.url + "/main/api/auth/" + path)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != 200 || json.NewDecoder(res.Body).Decode(dest) != nil {
			t.Fatalf("GET %s returned HTTP %d or invalid JSON", path, res.StatusCode)
		}
	}
	const email = "session-parity@example.test"
	rootLogin := post(admin, "sign-in/username", record{"username": "parityroot", "password": adminPassword}, 200)
	rootToken := mutationString(t, rootLogin, "token")
	user := mutationRequest(t, admin, "create session owner", "POST", "users", record{
		"email": email, "name": "Session Owner", "password": password,
	}, fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString()), "", 201)
	id := mutationString(t, mutationObject(t, user, "data"), "id")
	login := func(secret string) (testApp, string) {
		t.Helper()
		client := newTestApp(t, admin.url)
		body := post(client, "sign-in/email", record{"email": email, "password": secret}, 200)
		if mutationObject(t, body, "user")["id"] != id {
			t.Fatal("login changed the account identity")
		}
		return client, mutationString(t, body, "token")
	}
	check := func(client testApp, token string) {
		t.Helper()
		var body record
		get(client, "get-session", &body)
		if token == "" {
			if body != nil {
				t.Fatal("revoked session still accepted")
			}
			return
		}
		session := mutationObject(t, body, "session")
		if session["token"] != token || session["userId"] != id || mutationObject(t, body, "user")["id"] != id {
			t.Fatal("wrong session identity")
		}
	}
	checkpoint := func(step string, client testApp, tokens ...string) {
		t.Helper()
		if len(tokens) != 0 {
			var sessions []record
			get(client, "list-sessions", &sessions)
			if len(sessions) != len(tokens) {
				t.Fatalf("%s: active session count = %d, want %d", step, len(sessions), len(tokens))
			}
			for _, token := range tokens {
				matches := 0
				for _, session := range sessions {
					if session["userId"] == id && session["token"] == token {
						matches++
					}
				}
				if matches != 1 {
					t.Fatalf("%s: active sessions differ from the expected set", step)
				}
			}
		}
		if observe != nil {
			observe(step, id, tokens...)
		}
	}
	first, a := login(password)
	second, b := login(password)
	if a == b {
		t.Fatal("expected distinct session tokens")
	}
	check(first, a)
	check(second, b)
	checkpoint("after sign-in", first, a, b)
	third, c := login(password)
	out["single revoke"] = post(first, "revoke-session", record{"token": c}, 200)
	check(third, "")
	checkpoint("after single revoke", first, a, b)
	out["foreign revoke"] = post(first, "revoke-session", record{"token": rootToken}, 200)
	var retained record
	get(admin, "get-session", &retained)
	if mutationObject(t, retained, "session")["token"] != rootToken {
		t.Fatal("revocation affected a different account")
	}
	out["bad verification"] = post(first, "verify-password", record{"password": next}, 400)
	out["bad password change"] = post(first, "change-password", record{"currentPassword": next, "newPassword": password, "revokeOtherSessions": true}, 400)
	check(first, a)
	check(second, b)
	out["verification"] = post(first, "verify-password", record{"password": password}, 200)
	getSessionURL, err := url.Parse(first.url + "/main/api/auth/get-session")
	if err != nil {
		t.Fatal("could not resolve session endpoint")
	}
	beforeRotation := newTestApp(t, first.url)
	beforeRotation.client.Jar.SetCookies(getSessionURL, first.client.Jar.Cookies(getSessionURL))
	changed := post(first, "change-password", record{"currentPassword": password, "newPassword": next, "revokeOtherSessions": true}, 200)
	rotated := mutationString(t, changed, "token")
	if rotated == a || rotated == b || mutationObject(t, changed, "user")["id"] != id {
		t.Fatal("rotation did not return a new session for the same user")
	}
	check(first, rotated)
	check(beforeRotation, "")
	check(second, "")
	checkpoint("after password rotation", first, rotated)
	out["stale login"] = post(second, "sign-in/email", record{"email": email, "password": password}, 401)
	third, c = login(next)
	check(third, c)
	checkpoint("before revoke others", first, rotated, c)
	out["others"] = post(first, "revoke-other-sessions", record{}, 200)
	check(third, "")
	check(first, rotated)
	checkpoint("after revoke others", first, rotated)
	out["sign out"] = post(first, "sign-out", record{}, 200)
	check(first, "")
	checkpoint("after sign-out", first)
	first, a = login(next)
	second, b = login(next)
	checkpoint("before revoke all", first, a, b)
	out["all"] = post(first, "revoke-sessions", record{}, 200)
	check(first, "")
	check(second, "")
	checkpoint("after revoke all", first)
	return out
}

func runSessionMutationParity(t *testing.T, exercise func(*testing.T, bool) map[string]record) {
	t.Helper()
	var want, got map[string]record
	originalOK := t.Run("original", func(t *testing.T) { want = exercise(t, true) })
	nativeOK := t.Run("native", func(t *testing.T) { got = exercise(t, false) })
	if !originalOK || !nativeOK || want == nil || got == nil {
		return
	}
	for step, result := range want {
		if !reflect.DeepEqual(result, got[step]) {
			t.Errorf("%s response differs from original", step)
		}
	}
}
