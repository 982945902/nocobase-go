package parity

import (
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
)

func operationKey() string { return fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString()) }

func TestPostgresAuthSettingsMutationParity(t *testing.T) {
	original, native, password := postgresMutationPair(t)
	var want, got map[string]record
	t.Run("original", func(t *testing.T) { want = exerciseAuthSettingsMutations(t, original, password) })
	t.Run("native", func(t *testing.T) { got = exerciseAuthSettingsMutations(t, native, password) })
	for step, expected := range want {
		if actual := got[step]; got != nil && !reflect.DeepEqual(expected, actual) {
			var fields []string
			for field, value := range expected {
				if !reflect.DeepEqual(value, actual[field]) {
					fields = append(fields, field)
				}
			}
			for field := range actual {
				if _, ok := expected[field]; !ok {
					fields = append(fields, field)
				}
			}
			t.Errorf("%s differs from stock (fields: %v)", step, fields)
		}
	}
	t.Run("configured before startup", func(t *testing.T) {
		original, native, password, _ := postgresMutationPairWithConfig(t, record{
			"auth":   record{"session": record{"storeSessionInDatabase": false}},
			"config": record{"locked": []string{"auth.emailAndPassword.autoSignIn"}},
		}, "")
		var want, got record
		originalOK := t.Run("original", func(t *testing.T) { want = exerciseAuthSettingsDeployment(t, original, password) })
		nativeOK := t.Run("native", func(t *testing.T) { got = exerciseAuthSettingsDeployment(t, native, password) })
		if originalOK && nativeOK && !reflect.DeepEqual(want, got) {
			t.Error("locked preference rejection differs from stock")
		}
	})
}

func exerciseAuthSettingsMutations(t *testing.T, admin testApp, password string) map[string]record {
	t.Helper()
	const settingsPath = "authentication/settings"
	mutationRequest(t, admin, "anonymous settings read", http.MethodGet, settingsPath, nil, "", "", 401)
	mutationRequest(t, admin, "administrator sign-in", http.MethodPost, "auth/sign-in/username", record{"username": "parityroot", "password": password}, "", "", 200)
	read := func(t *testing.T, key string) record {
		t.Helper()
		return mutationObject(t, mutationRequest(t, admin, "read authentication settings", http.MethodGet, settingsPath, nil, "", key, 200), "data")
	}
	revision := func(t *testing.T, settings record) string {
		t.Helper()
		return mutationString(t, mutationObject(t, settings, "configuration"), "revision")
	}
	initial := read(t, "")
	initialRevision := revision(t, initial)
	if mutationObject(t, initial, "configuration")["canConfigure"] != true {
		t.Fatal("administrator cannot configure authentication settings")
	}
	preferences := record{
		"revision": initialRevision, "selfSignUp": false, "autoSignIn": false,
		"minPasswordLength": 12, "maxPasswordLength": 72, "passwordResetEnabled": false,
		"sessionExpiresIn": 1800, "sessionUpdateAge": 0, "storeSessionInDatabase": false, "cookieCache": true,
	}
	saved := mutationObject(t, mutationRequest(t, admin, "save authentication preferences", http.MethodPatch, settingsPath, preferences, operationKey(), "", 200), "data")
	current := read(t, "")
	currentRevision := revision(t, current)
	if currentRevision == initialRevision || !reflect.DeepEqual(mutationObject(t, saved, "settings"), current) {
		t.Fatal("saved settings were not returned with a new revision and effective readback")
	}
	change := mutationObject(t, saved, "change")
	if change["takesEffect"] != "now" || !reflect.DeepEqual(change["shadowed"], []any{}) {
		t.Fatal("expected the preferences to apply immediately")
	}
	results := map[string]record{"change": change}
	results["authentication catalogue"] = record{"methods": current["methods"], "issues": current["issues"], "security": current["security"], "cookie": mutationObject(t, current, "session")["cookie"]}
	for section, fields := range map[string]record{
		"registration":  {"selfSignUp": false, "autoSignIn": false},
		"password":      {"minLength": float64(12), "maxLength": float64(72)},
		"passwordReset": {"enabled": false},
		"session":       {"expiresIn": float64(1800), "updateAge": float64(0), "storage": "database", "cookieCache": true},
	} {
		for field, expected := range fields {
			setting := mutationObject(t, mutationObject(t, current, section), field)
			if setting["value"] != expected || setting["editable"] != true || mutationObject(t, setting, "origin")["source"] != "store" {
				t.Errorf("%s.%s did not reflect the stored preference", section, field)
			}
			results[section+"."+field] = setting
		}
	}
	results["sign-in page"] = mutationObject(t, current, "signInPage")
	if page := results["sign-in page"]; page["password"] != true || page["signUp"] != false || page["forgotPassword"] != false {
		t.Fatal("sign-in page does not reflect the effective preferences")
	}

	for _, test := range []struct {
		name, reason string
		input        record
		status       int
	}{
		{"invalid field types and unknown field", "INVALID_INPUT", record{"autoSignIn": "true", "sessionExpiresIn": 300.5, "unknown": true}, 400},
		{"out of range", "INVALID_INPUT", record{"sessionExpiresIn": 299, "minPasswordLength": 257}, 400},
		{"password bounds", "CONFIG_INVALID", record{"minPasswordLength": 73, "selfSignUp": true}, 400},
		{"session bounds", "CONFIG_INVALID", record{"sessionUpdateAge": 1801, "cookieCache": false}, 400},
		{"last sign-in method", "AUTHENTICATION_LAST_SIGN_IN_METHOD", record{"passwordSignIn": false}, 400},
		{"reset without a sender", "CONFIG_INVALID", record{"passwordResetEnabled": true}, 400},
		{"verification without a sender", "CONFIG_INVALID", record{"requireEmailVerification": true}, 400},
		{"unknown mailers", "CONFIG_INVALID", record{"passwordResetMailer": "missing-parity-mailer", "invitationMailer": "missing-parity-mailer", "selfSignUp": true}, 400},
		{"stale revision", "CONFIG_REVISION_CONFLICT", record{"revision": initialRevision, "selfSignUp": true}, 409},
		{"unchanged settings with stale revision", "CONFIG_REVISION_CONFLICT", record{"revision": initialRevision, "autoSignIn": false}, 409},
		{"invalid field with stale revision", "INVALID_INPUT", record{"revision": initialRevision, "autoSignIn": 1}, 400},
		{"invalid policy with stale revision", "CONFIG_INVALID", record{"revision": initialRevision, "sessionUpdateAge": 1801}, 400},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := record{"revision": currentRevision}
			maps.Copy(input, test.input)
			body := mutationObject(t, mutationRequest(t, admin, test.name, http.MethodPatch, settingsPath, input, operationKey(), "", test.status), "error")
			if body["reason"] != test.reason {
				t.Errorf("error reason = %v, want %s", body["reason"], test.reason)
			}
			if test.status == http.StatusConflict {
				metadata := mutationObject(t, body, "metadata")
				if metadata["current"] != currentRevision {
					t.Fatal("conflict did not report the current revision")
				}
				metadata["current"] = "current revision"
			}
			results[test.name] = body
			if !reflect.DeepEqual(read(t, ""), current) {
				t.Fatal("rejected change altered the revision or authentication settings")
			}
		})
	}

	reader := mutationObject(t, mutationRequest(t, admin, "issue scoped authentication reader", http.MethodPost, "apiKeys", record{
		"name": "Authentication settings reader", "expiresInDays": 10,
		"permissions": record{"grants": []any{record{
			"resource": record{"type": "resource", "id": "authentication.settings"},
			"actions":  []any{record{"action": "read"}},
		}}},
	}, operationKey(), "", 201), "data")
	key := mutationString(t, reader, "secret")
	scoped := newTestApp(t, admin.url)
	const catalog = settingsPath + "/authenticators"
	mutationRequest(t, scoped, "anonymous catalog", http.MethodGet, catalog, nil, "", "", 401)
	for _, test := range []struct {
		name   string
		client testApp
	}{{"key alone", scoped}, {"key and administrator cookie", admin}} {
		denied := mutationObject(t, mutationRequest(t, test.client, test.name, http.MethodGet, catalog, nil, "", key, 403), "error")
		if denied["reason"] != "SCOPED_KEY_FORBIDDEN" {
			t.Errorf("%s: catalog rejection reason = %v", test.name, denied["reason"])
		}
		results["catalog "+test.name] = denied
		denied = mutationObject(t, mutationRequest(t, test.client, "providers "+test.name, http.MethodGet, "authentication/providers", nil, "", key, 403), "error")
		if denied["reason"] != "SCOPED_KEY_FORBIDDEN" {
			t.Errorf("%s: provider rejection reason = %v", test.name, denied["reason"])
		}
		results["providers "+test.name] = denied
	}
	listing := mutationRequest(t, admin, "browser catalog", http.MethodGet, catalog, nil, "", "", 200)
	meta := mutationObject(t, listing, "meta")
	policy := mutationObject(t, meta, "configuration")
	if policy["revision"] != currentRevision || policy["canConfigure"] != true {
		t.Fatal("catalog did not use the browser's current revision and grants")
	}
	results["authenticator catalog"] = record{"entries": listing["data"], "types": meta["authenticatorTypes"]}
	readback := mutationObject(t, mutationRequest(t, scoped, "read with scoped key", http.MethodGet, settingsPath, nil, "", key, 200), "data")
	if mutationObject(t, readback, "configuration")["canConfigure"] != false || revision(t, readback) != currentRevision {
		t.Fatal("read-only key did not receive the current revision without configure permission")
	}
	for section, value := range current {
		if section != "configuration" && !reflect.DeepEqual(value, readback[section]) {
			t.Errorf("scoped read differs in %s", section)
		}
	}
	input := record{"revision": currentRevision, "selfSignUp": true}
	denied := mutationObject(t, mutationRequest(t, scoped, "read-only key cannot configure", http.MethodPatch, settingsPath, input, operationKey(), key, 403), "error")
	if denied["message"] != "Authorization denied" {
		t.Fatal("authentication guard exposed a detailed denial")
	}
	results["read-only key"] = denied
	results["anonymous"] = mutationObject(t, mutationRequest(t, scoped, "anonymous caller cannot configure", http.MethodPatch, settingsPath, input, operationKey(), "", 401), "error")
	if !reflect.DeepEqual(read(t, ""), current) {
		t.Fatal("unauthorized changes altered the revision or authentication settings")
	}

	for _, input := range []record{
		{"revision": currentRevision, "autoSignIn": false},
		{"revision": currentRevision, "passwordResetMailer": nil, "invitationMailer": nil},
	} {
		data := mutationObject(t, mutationRequest(t, admin, "save unchanged settings", http.MethodPatch, settingsPath, input, operationKey(), "", 200), "data")
		if mutationObject(t, data, "change")["hint"] != "Nothing changed." || !reflect.DeepEqual(mutationObject(t, data, "settings"), current) || !reflect.DeepEqual(read(t, ""), current) {
			t.Error("an unchanged preference advanced the revision or changed effective settings")
			current = read(t, "")
			currentRevision = revision(t, current)
		}
	}
	assertAuthSettingsDatabaseSessions(t, admin, password)
	writer := mutationObject(t, mutationRequest(t, admin, "issue scoped authentication writer", http.MethodPost, "apiKeys", record{
		"name": "Authentication settings writer", "expiresInDays": 10,
		"permissions": record{"grants": []any{record{
			"resource": record{"type": "resource", "id": "authentication.settings"},
			"actions":  []any{record{"action": "read"}, record{"action": "configure"}},
		}}},
	}, operationKey(), "", 201), "data")
	writeKey := mutationString(t, writer, "secret")
	changeStorage := record{"revision": currentRevision, "storeSessionInDatabase": true}
	scopedSave := mutationObject(t, mutationRequest(t, scoped, "restore storage using configure key", http.MethodPatch, settingsPath, changeStorage, operationKey(), writeKey, 200), "data")
	if !reflect.DeepEqual(mutationObject(t, scopedSave, "settings"), read(t, "")) {
		t.Fatal("scoped settings change differs from effective policy")
	}
	mutationRequest(t, scoped, "reject stale scoped repeat", http.MethodPatch, settingsPath, changeStorage, operationKey(), writeKey, 409)
	restored := read(t, "")
	if revision(t, restored) == currentRevision || mutationObject(t, mutationObject(t, restored, "session"), "storage")["value"] != "database" {
		t.Fatal("restored session storage did not keep the database in use")
	}
	assertAuthSettingsDatabaseSessions(t, admin, password)
	return results
}

func exerciseAuthSettingsDeployment(t *testing.T, app testApp, password string) record {
	t.Helper()
	const settingsPath = "authentication/settings"
	assertAuthSettingsDatabaseSessions(t, app, password)
	mutationRequest(t, app, "administrator sign-in", http.MethodPost, "auth/sign-in/username", record{"username": "parityroot", "password": password}, "", "", 200)
	read := func() record {
		t.Helper()
		return mutationObject(t, mutationRequest(t, app, "read deployment settings", http.MethodGet, settingsPath, nil, "", "", 200), "data")
	}
	initial := read()
	autoSignIn := mutationObject(t, mutationObject(t, initial, "registration"), "autoSignIn")
	if autoSignIn["value"] != true || autoSignIn["editable"] != nil {
		t.Fatal("deployment-locked automatic sign-in should be read-only")
	}
	input := record{
		"revision":   mutationString(t, mutationObject(t, initial, "configuration"), "revision"),
		"autoSignIn": false, "selfSignUp": false,
	}
	key := fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString())
	problem := mutationObject(t, mutationRequest(t, app, "reject deployment-locked preference", http.MethodPatch, settingsPath, input, key, "", 400), "error")
	if problem["reason"] != "CONFIG_PATH_NOT_WRITABLE" || !reflect.DeepEqual(initial, read()) {
		t.Fatal("locked setting was not rejected atomically")
	}
	return problem
}

func assertAuthSettingsDatabaseSessions(t *testing.T, app testApp, password string) {
	t.Helper()
	const settingsPath = "authentication/settings"
	owner, other := newTestApp(t, app.url), newTestApp(t, app.url)
	login := record{"username": "parityroot", "password": password}
	mutationRequest(t, owner, "open session to revoke another session", http.MethodPost, "auth/sign-in/username", login, "", "", 200)
	second := mutationRequest(t, other, "open another database session", http.MethodPost, "auth/sign-in/username", login, "", "", 200)
	storage := mutationObject(t, mutationObject(t, mutationObject(t, mutationRequest(t, other, "read settings from new session", http.MethodGet, settingsPath, nil, "", "", 200), "data"), "session"), "storage")
	if storage["value"] != "database" {
		t.Fatal("expected the database to back sessions on the stock application")
	}
	mutationRequest(t, owner, "revoke other database session", http.MethodPost, "auth/revoke-session", record{"token": mutationString(t, second, "token")}, "", "", 200)
	mutationRequest(t, other, "revoked session cannot read settings", http.MethodGet, settingsPath, nil, "", "", 401)
	mutationRequest(t, owner, "revoking session remains active", http.MethodGet, settingsPath, nil, "", "", 200)
}
