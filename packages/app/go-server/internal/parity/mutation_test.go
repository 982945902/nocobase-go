package parity

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/application"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/foundation"
	"nocobase.local/server/internal/provider"
)

func requirePairedPlugin(t *testing.T, upstream, packaged, name string) {
	t.Helper()
	original, err := os.ReadFile(filepath.Join(upstream, "server", "plugins.js"))
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(packaged, foundation.CatalogFilename))
	if err != nil {
		t.Fatal(err)
	}
	var catalog struct {
		Plugins []struct {
			PackageName string
			Server      bool
		}
	}
	if err := json.Unmarshal(data, &catalog); err != nil {
		t.Fatal(err)
	}
	var enabled bool
	for _, plugin := range catalog.Plugins {
		if plugin.PackageName == name && plugin.Server {
			enabled = true
			break
		}
	}
	if bytes.Contains(original, []byte(name)) != enabled {
		t.Fatalf("%s is enabled in only one of the two profiles", name)
	}
	if !enabled {
		t.Skipf("selected profiles do not include %s", name)
	}
}

func postgresMutationPair(t *testing.T) (testApp, testApp, string) {
	t.Helper()
	original, native, password, _ := postgresMutationPairWithConfig(t, nil, "")
	return original, native, password
}

func postgresMutationPairWithConfig(t *testing.T, settings record, secretsKeys string) (testApp, testApp, string, [2]url.URL) {
	t.Helper()
	return postgresPairSettings(t, settings, settings, secretsKeys)
}

func postgresPairSettings(t *testing.T, originalSettings, settings record, secretsKeys string, extensions ...provider.Provider) (testApp, testApp, string, [2]url.URL) {
	t.Helper()
	upstream, packaged := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	host, username := os.Getenv("NB_DATABASE_TEST_PG_HOST"), os.Getenv("NB_DATABASE_TEST_PG_USERNAME")
	if upstream == "" || packaged == "" || host == "" || username == "" {
		t.Skip("requires original and native dist directories and a private PostgreSQL Unix socket")
	}
	if !filepath.IsAbs(host) {
		t.Fatal("PostgreSQL host must be an absolute Unix socket directory")
	}
	if info, err := os.Stat(filepath.Join(host, ".s.PGSQL.5432")); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatal("private PostgreSQL Unix socket unavailable")
	}
	dsn := url.URL{Scheme: "postgresql", User: url.User(username), Path: "/postgres", RawQuery: url.Values{
		"host": {host}, "port": {"5432"}, "sslmode": {"disable"},
	}.Encode()}
	admin, err := sql.Open("pgx", dsn.String())
	if err != nil {
		t.Fatal("could not configure PostgreSQL test connection")
	}
	t.Cleanup(func() { admin.Close() })
	createDatabase := func() string {
		t.Helper()
		name := "nb_mutation_" + strings.ToLower(rand.Text())
		if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+name+" TEMPLATE template0"); err != nil {
			t.Fatal("could not create disposable PostgreSQL database")
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := admin.ExecContext(ctx, "DROP DATABASE "+name); err != nil {
				t.Error("could not drop disposable PostgreSQL database")
			}
		})
		return name
	}
	originalDB, candidateDB := createDatabase(), createDatabase()
	password, secret := rand.Text(), rand.Text()+rand.Text()
	original := originalExampleWithConfig(t, upstream, password, secret, record{
		"dialect": "postgres", "database": originalDB, "username": username, "host": host, "port": 5432, "ssl": false,
	}, originalSettings, secretsKeys)
	root := t.TempDir()
	var configPath string
	if settings != nil {
		configPath = filepath.Join(root, "config.json")
		writeParityConfig(t, configPath, settings)
	}
	env := map[string]string{
		"DB_DIALECT": "postgres", "DB_DATABASE": candidateDB, "DB_USERNAME": username, "DB_HOST": host, "DB_PORT": "5432", "DB_SSL": "false",
		"AUTH_SECRET": secret, "INITIAL_ADMIN_USERNAME": "parityroot", "INITIAL_ADMIN_PASSWORD": password,
	}
	if secretsKeys != "" {
		env["SECRETS_KEYS"] = secretsKeys
	}
	cfg, err := config.Load(config.Options{Root: root, CodeDir: packaged, ConfigPath: configPath, BaseEnv: env})
	if err != nil {
		t.Fatal("could not load native test config")
	}
	app, err := application.Start(t.Context(), cfg, extensions...)
	if err != nil {
		t.Fatal("could not start native test application")
	}
	t.Cleanup(func() {
		if err := app.Close(); err != nil {
			t.Error("could not close native test application")
		}
	})
	server := httptest.NewServer(app)
	t.Cleanup(server.Close)
	originalDSN, candidateDSN := dsn, dsn
	originalDSN.Path, candidateDSN.Path = "/"+originalDB, "/"+candidateDB
	return original, newTestApp(t, server.URL), password, [2]url.URL{originalDSN, candidateDSN}
}

func TestPostgresScopedAPIKeyMutationParity(t *testing.T) {
	original, candidate, password := postgresMutationPair(t)
	var want, got map[string]record
	originalPassed := t.Run("original", func(t *testing.T) { want = exerciseScopedKeyMutations(t, original, password) })
	candidatePassed := t.Run("native", func(t *testing.T) { got = exerciseScopedKeyMutations(t, candidate, password) })
	if originalPassed && candidatePassed {
		for step, originalBody := range want {
			candidateBody := got[step]
			if reflect.DeepEqual(originalBody, candidateBody) {
				continue
			}
			if originalBody["error"] == nil {
				t.Errorf("%s: credential snapshot mismatch", step)
				continue
			}
			originalError := mutationObject(t, originalBody, "error")
			candidateError := mutationObject(t, candidateBody, "error")
			var fields []string
			for _, field := range []string{"code", "status", "reason", "domain", "message", "localizedMessage", "requestId", "details", "violations"} {
				if !reflect.DeepEqual(originalError[field], candidateError[field]) {
					fields = append(fields, field)
				}
			}
			if len(fields) == 0 {
				t.Errorf("%s error envelope differs from reference", step)
			} else {
				t.Errorf("%s error body differs from reference in %s", step, strings.Join(fields, ", "))
			}
		}
	}
}

const mutationRequestID = "parity-scoped-mutations"

func mutationRequest(t *testing.T, app testApp, step, method, path string, payload record, operationKey, apiKey string, status int) record {
	t.Helper()
	var data []byte
	if payload != nil {
		var err error
		data, err = json.Marshal(payload)
		if err != nil {
			t.Fatalf("%s: could not encode request", step)
		}
	}
	req, err := http.NewRequestWithContext(t.Context(), method, app.url+"/main/api/"+path, bytes.NewReader(data))
	if err != nil {
		t.Fatalf("%s: could not create request", step)
	}
	req.Header.Set("Origin", app.url)
	req.Header.Set("X-Request-Id", mutationRequestID)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if operationKey != "" {
		req.Header.Set("Idempotency-Key", operationKey)
	}
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	res, err := app.client.Do(req)
	if err != nil {
		t.Fatalf("%s: request failed", step)
	}
	defer res.Body.Close()
	if res.StatusCode != status {
		t.Fatalf("%s: HTTP %d, want %d", step, res.StatusCode, status)
	}
	if status == http.StatusNoContent {
		data, err := io.ReadAll(res.Body)
		if err != nil || len(data) != 0 {
			t.Fatalf("%s: expected empty response", step)
		}
		return nil
	}
	media, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		t.Fatalf("%s: expected JSON response", step)
	}
	decoder := json.NewDecoder(res.Body)
	var body record
	if err := decoder.Decode(&body); err != nil || body == nil || decoder.Decode(new(any)) != io.EOF {
		t.Fatalf("%s: expected a JSON object", step)
	}
	return body
}

func mutationObject(t *testing.T, body record, field string) record {
	t.Helper()
	value, ok := body[field].(record)
	if !ok {
		t.Fatalf("expected %s object", field)
	}
	return value
}

func mutationString(t *testing.T, body record, field string) string {
	t.Helper()
	value, ok := body[field].(string)
	if !ok || value == "" {
		t.Fatalf("expected nonempty %s field", field)
	}
	return value
}

func exerciseScopedKeyMutations(t *testing.T, admin testApp, password string) map[string]record {
	t.Helper()
	request := func(step, method, path string, payload record, operationKey string, status int) record {
		t.Helper()
		return mutationRequest(t, admin, step, method, path, payload, operationKey, "", status)
	}
	operationKey := func() string { return fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString()) }
	request("administrator sign-in", http.MethodPost, "auth/sign-in/username", record{"username": "parityroot", "password": password}, "", 200)
	problems := map[string]record{}
	checkError := func(step string, body record, status int, reason, id string) {
		t.Helper()
		problem := mutationObject(t, body, "error")
		if problem["reason"] != reason || problem["code"] != float64(status) || problem["requestId"] != mutationRequestID {
			t.Fatalf("%s: expected %s in the structured error envelope", step, reason)
		}
		message := mutationString(t, problem, "message")
		if id != "" {
			problem["message"] = strings.ReplaceAll(message, id, "<local-id>")
		}
		problems[step] = body
	}
	user := func(name string, key string, expected int) record {
		t.Helper()
		return request("create user", http.MethodPost, "users", record{
			"name": name, "email": strings.ReplaceAll(strings.ToLower(name), " ", "-") + "@example.test", "password": password,
		}, key, expected)
	}
	const visibleName = "Parity Visible"
	visible := mutationObject(t, user(visibleName, operationKey(), 201), "data")
	visibleID := mutationString(t, visible, "id")
	hidden := mutationObject(t, user("Parity Hidden", operationKey(), 201), "data")
	hiddenID := mutationString(t, hidden, "id")
	checkError("duplicate user email", user(visibleName, operationKey(), 409), 409, "USER_EMAIL_CONFLICT", "")

	permissions := record{"grants": []any{record{
		"resource": record{"type": "resource", "id": "users"},
		"actions": []any{record{"action": "view", "policy": record{
			"type": "composite", "scopes": record{"user": record{"type": "records", "ids": []any{visibleID}}},
		}}},
	}}}
	const keyName = "Parity restricted reader"
	issued := mutationObject(t, request("issue scoped key", http.MethodPost, "apiKeys", record{
		"name": keyName, "expiresInDays": 10, "permissions": permissions,
	}, "", 201), "data")
	secret := mutationString(t, issued, "secret")
	key := mutationObject(t, issued, "key")
	keyID := mutationString(t, key, "id")
	keyPath := "apiKeys/" + url.PathEscape(keyID)
	assertKey := func(step string, body record) {
		t.Helper()
		if body["id"] != keyID || body["name"] != keyName || body["enabled"] != true || !reflect.DeepEqual(body["permissions"], permissions) {
			t.Fatalf("%s: key metadata or permissions differ from the requested key", step)
		}
	}
	assertKey("issue scoped key", key)
	const inspectorBase = "authorization/inspector/"
	sub := record{"type": "apiKey", "id": keyID}
	resource := record{"type": "resource", "id": "users"}
	configured := mutationObject(t, request("inspect key scope", "GET", inspectorBase+"configuredAccess?subjectType=apiKey&subjectId="+url.QueryEscape(keyID), nil, "", 200), "data")
	credential := mutationObject(t, configured, "credential")
	if credential["state"] != "active" || credential["keyId"] != keyID || !reflect.DeepEqual(credential["permissions"], permissions["grants"]) {
		t.Fatal("inspected key scope does not match issued permissions")
	}
	for _, scope := range []string{"user", "wrong"} {
		result := mutationObject(t, request("inspect reached records", "POST", inspectorBase+"records", record{"subject": sub, "resource": resource, "action": "view", "scope": scope, "ids": []string{hiddenID, visibleID, visibleID, "missing"}}, "", 200), "data")
		want := []any{}
		if scope == "user" {
			want = append(want, visibleID)
		}
		if !reflect.DeepEqual(result["reached"], want) {
			t.Fatal("credential record scope was not enforced")
		}
	}
	request("oversized inspection", "POST", inspectorBase+"records", record{"subject": sub, "resource": resource, "action": "view", "scope": "user", "ids": strings.Split(strings.Repeat("a", 101), "")}, "", 400)
	inspected := request("inspect human-only page access", http.MethodPost, "authorization/inspector/decide", record{
		"subject": record{"type": "apiKey", "id": keyID}, "resource": record{"type": "page", "id": "inspect-public"}, "action": "access",
	}, operationKey(), 200)
	wantDenial := record{"effect": "deny", "reasons": []any{record{
		"code": "KEY_HUMAN_ONLY", "message": "page:inspect-public.access is a person's only; the credential " + keyID + " may not take it",
		"details": record{"keyId": keyID, "reason": "Page access requires a person"},
	}}}
	if !reflect.DeepEqual(mutationObject(t, inspected, "data"), wantDenial) {
		t.Fatal("inspector did not return the human-only denial for the issued key")
	}
	detail := request("read key metadata", http.MethodGet, keyPath, nil, "", 200)
	assertKey("read key metadata", mutationObject(t, detail, "data"))
	encodedDetail, err := json.Marshal(detail)
	if err != nil || bytes.Contains(encodedDetail, []byte(secret)) {
		t.Fatal("key metadata must keep the issued secret private")
	}

	keyClient := newTestApp(t, admin.url)
	usingKey := func(step, method, path string, payload record, operationKey string, status int) record {
		t.Helper()
		return mutationRequest(t, keyClient, step, method, path, payload, operationKey, secret, status)
	}
	for i, client := range []testApp{keyClient, admin} {
		label := []string{"key only", "key with cookie"}[i]
		snap := mutationObject(t, mutationRequest(t, client, "credential snapshot", http.MethodGet, "authorization/permissions", nil, "", secret, 200), "data")
		if snap["unrestricted"] != false {
			t.Fatal("key inherited unrestricted access")
		}
		problems[label+" snapshot"] = snap
		for _, tc := range []struct{ route, reason string }{{"grantableOptions", "API_KEY_SESSION_FORBIDDEN"}, {"options", "AUTHORIZATION_DENIED"}} {
			step := label + " denied " + tc.route
			checkError(step, mutationRequest(t, client, step, http.MethodGet, "authorization/permissionSets/"+tc.route, nil, "", secret, 403), 403, tc.reason, keyID)
		}
	}
	list := usingKey("list scoped users", http.MethodGet, "users?q=Parity", nil, "", 200)
	items, ok := list["data"].([]any)
	if !ok || len(items) != 1 || mutationObject(t, list, "meta")["total"] != float64(1) {
		t.Fatal("scoped user list must contain one record")
	}
	listed, ok := items[0].(record)
	if !ok || listed["id"] != visibleID {
		t.Fatal("scoped user list must contain the allowed user")
	}
	visiblePath, hiddenPath := "users/"+url.PathEscape(visibleID), "users/"+url.PathEscape(hiddenID)
	view := mutationObject(t, usingKey("read allowed user", http.MethodGet, visiblePath, nil, "", 200), "data")
	if view["id"] != visibleID || view["name"] != visibleName {
		t.Fatal("scoped detail must return the allowed user")
	}
	checkError("read outside record scope", usingKey("read outside record scope", http.MethodGet, hiddenPath, nil, "", 404), 404, "USER_NOT_FOUND", hiddenID)
	checkError("write with read-only key", usingKey("write with read-only key", http.MethodPatch, visiblePath, record{"name": "Forbidden edit"}, operationKey(), 403), 403, "AUTHORIZATION_DENIED", "")
	if user := mutationObject(t, request("verify denied write", http.MethodGet, visiblePath, nil, "", 200), "data"); user["name"] != visibleName {
		t.Fatal("denied write changed the allowed user")
	}
	editPolicy := record{"type": "composite", "scopes": record{"user": record{"type": "records", "ids": []any{visibleID}}}}
	writer := mutationObject(t, request("issue scoped editor", http.MethodPost, "apiKeys", record{
		"name": "Parity restricted editor", "expiresInDays": 10, "permissions": record{"grants": []any{record{
			"resource": record{"type": "resource", "id": "users"},
			"actions":  []any{record{"action": "view", "policy": editPolicy}, record{"action": "edit", "policy": editPolicy}},
		}}},
	}, "", 201), "data")
	editor := mutationString(t, writer, "secret")
	edit := func(step, path, name, op string, status int) record {
		t.Helper()
		return mutationRequest(t, keyClient, step, http.MethodPatch, path, record{"name": name}, op, editor, status)
	}
	checkError("empty editor name", edit("empty name", visiblePath, "  ", operationKey(), 400), 400, "INVALID_INPUT", "")
	checkError("edit hidden record", edit("hidden record", hiddenPath, "Invisible", operationKey(), 404), 404, "USER_NOT_FOUND", hiddenID)
	op := operationKey()
	updated := edit("edit visible record", visiblePath, "Parity Edited", op, 200)
	if !reflect.DeepEqual(updated, usingKey("read edited record", http.MethodGet, visiblePath, nil, "", 200)) || mutationObject(t, updated, "data")["name"] != "Parity Edited" {
		t.Fatal("editor response did not match its persisted directory view")
	}
	if !reflect.DeepEqual(updated, edit("replay edit", visiblePath, "Parity Edited", op, 200)) {
		t.Fatal("scoped edit did not replay the original receipt")
	}
	checkError("reader replay", usingKey("reader replay", http.MethodPatch, visiblePath, record{"name": "Parity Edited"}, op, 403), 403, "AUTHORIZATION_DENIED", "")
	checkError("editor conflict", edit("conflicting edit", visiblePath, "Other edit", op, 409), 409, "OPERATION_CONFLICT", "")
	if mutationObject(t, request("unchanged hidden account", http.MethodGet, hiddenPath, nil, "", 200), "data")["name"] != "Parity Hidden" {
		t.Fatal("out-of-scope edit changed the hidden account")
	}
	request("revoke editor", http.MethodDelete, "apiKeys/"+url.PathEscape(mutationString(t, mutationObject(t, writer, "key"), "id")), nil, "", 204)
	checkError("revoked editor replay", edit("revoked editor replay", visiblePath, "Parity Edited", op, 401), 401, "INVALID_API_KEY", "")
	request("revoke key", http.MethodDelete, keyPath, nil, "", 204)
	checkError("inspect revoked key", request("inspect revoked key", "POST", inspectorBase+"decide", record{"subject": sub, "resource": resource, "action": "view"}, "", 404), 404, "INSPECTOR_SUBJECT_NOT_FOUND", keyID)
	checkError("read revoked metadata", request("read revoked metadata", http.MethodGet, keyPath, nil, "", 404), 404, "KEY_NOT_FOUND", keyID)
	checkError("revoke key twice", request("revoke key twice", http.MethodDelete, keyPath, nil, "", 404), 404, "KEY_NOT_FOUND", keyID)
	checkError("authenticate after revocation", usingKey("authenticate after revocation", http.MethodGet, visiblePath, nil, "", 401), 401, "INVALID_API_KEY", "")
	return problems
}
