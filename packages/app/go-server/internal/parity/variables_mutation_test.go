package parity

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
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
)

func TestPostgresVariablesMutationParity(t *testing.T) {
	upstream, packaged := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	host, user := os.Getenv("NB_DATABASE_TEST_PG_HOST"), os.Getenv("NB_DATABASE_TEST_PG_USERNAME")
	if upstream == "" || packaged == "" || host == "" || user == "" {
		t.Skip("requires both Agents distributions and a private PostgreSQL Unix socket")
	}
	requirePairedPlugin(t, upstream, packaged, "@nocobase/app-plugin-agents")
	if !filepath.IsAbs(host) {
		t.Fatal("PostgreSQL host must be an absolute Unix socket directory")
	}
	if info, err := os.Stat(filepath.Join(host, ".s.PGSQL.5432")); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatal("private PostgreSQL Unix socket unavailable")
	}
	open := func(name string) *sql.DB {
		t.Helper()
		dsn := url.URL{Scheme: "postgresql", User: url.User(user), Path: "/" + name, RawQuery: url.Values{
			"host": {host}, "port": {"5432"}, "sslmode": {"disable"},
		}.Encode()}
		db, err := sql.Open("pgx", dsn.String())
		if err != nil {
			t.Fatal("could not configure variable test database")
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	adminDB := open("postgres")
	create := func() (string, *sql.DB) {
		t.Helper()
		name := "nb_variables_" + strings.ToLower(rand.Text())
		if _, err := adminDB.ExecContext(t.Context(), "CREATE DATABASE "+name+" TEMPLATE template0"); err != nil {
			t.Fatal("could not create disposable variable database")
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := adminDB.ExecContext(ctx, "DROP DATABASE "+name); err != nil {
				t.Error("could not drop disposable variable database")
			}
		})
		return name, open(name)
	}
	originalName, originalDB := create()
	nativeName, nativeDB := create()
	password, secret, seals := rand.Text(), rand.Text()+rand.Text(), "1:"+rand.Text()+rand.Text()
	original := startOriginalMailExample(t, upstream, password, secret, seals, record{
		"database": record{"default": "main", "connections": record{"main": record{
			"dialect": "postgres", "database": originalName, "username": user, "host": host, "port": 5432, "ssl": false,
		}}},
	})
	cfg, err := config.Load(config.Options{Root: t.TempDir(), CodeDir: packaged, BaseEnv: map[string]string{
		"DB_DIALECT": "postgres", "DB_DATABASE": nativeName, "DB_USERNAME": user, "DB_HOST": host, "DB_PORT": "5432", "DB_SSL": "false",
		"AUTH_SECRET": secret, "SECRETS_KEYS": seals, "INITIAL_ADMIN_USERNAME": "parityroot", "INITIAL_ADMIN_PASSWORD": password,
	}})
	if err != nil {
		t.Fatal("could not load native variable test configuration")
	}
	app, err := application.Start(t.Context(), cfg)
	if err != nil {
		t.Fatal("could not start native variable test application")
	}
	t.Cleanup(func() {
		if err := app.Close(); err != nil {
			t.Error("could not close native variable test application")
		}
	})
	server := httptest.NewServer(app)
	t.Cleanup(server.Close)
	native := newTestApp(t, server.URL)

	inputs := variableInputs{scopeID: strings.ToLower(rand.Text()), initial: rand.Text(), replacement: rand.Text()}
	var want, got map[string]record
	originalOK := t.Run("original", func(t *testing.T) { want = exerciseVariableMutations(t, original, originalDB, password, inputs, "") })
	nativeOK := t.Run("native", func(t *testing.T) { got = exerciseVariableMutations(t, native, nativeDB, password, inputs, "no-store") })
	if originalOK && nativeOK {
		if len(want) != len(got) {
			t.Fatal("different numbers of structured error responses")
		}
		for step, expected := range want {
			actual := got[step]
			if !reflect.DeepEqual(expected, actual) {
				wantError := mutationObject(t, expected, "error")
				gotError := mutationObject(t, actual, "error")
				var fields []string
				for _, key := range []string{"code", "status", "reason", "domain", "message", "requestId", "details"} {
					if !reflect.DeepEqual(wantError[key], gotError[key]) {
						fields = append(fields, key)
					}
				}
				t.Errorf("%s: structured error differs from reference (fields: %s)", step, strings.Join(fields, ", "))
			}
		}
	}
}

type variableInputs struct{ scopeID, initial, replacement string }

func exerciseVariableMutations(t *testing.T, admin testApp, db *sql.DB, password string, inputs variableInputs, revealCacheControl string) map[string]record {
	t.Helper()
	const name, runnerName = "PARITY_VALUE", "_PARITY_RUNNER"
	const settings = "settings/agents/variables/"
	base := settings + "agent/" + inputs.scopeID
	variable := base + "/" + name
	request := func(step, method, path string, data record, expected int) record {
		t.Helper()
		body := mutationRequest(t, admin, step, method, path, data, "", "", expected)
		if method == http.MethodPut && expected == http.StatusOK && len(body) != 1 {
			t.Fatalf("%s: unexpected metadata envelope", step)
		}
		return body
	}
	request("administrator sign-in", http.MethodPost, "auth/sign-in/username", record{"username": "parityroot", "password": password}, 200)
	var adminID, adminName string
	if err := db.QueryRowContext(t.Context(), `SELECT "id", "name" FROM "user" WHERE "username" = 'parityroot'`).Scan(&adminID, &adminName); err != nil {
		t.Fatal("could not identify test administrator")
	}
	// The target is a local database fixture so no runners or model services are needed.
	if _, err := db.ExecContext(t.Context(), `INSERT INTO "ag_agents" ("id", "name", "source", "owner_user_id", "created_at", "updated_at") VALUES ($1, 'Parity agent', 'runner', $2, now(), now())`, inputs.scopeID, adminID); err != nil {
		if pg, ok := err.(interface{ SQLState() string }); ok {
			t.Fatalf("could not seed an offline variable scope (SQLSTATE %s)", pg.SQLState())
		}
		t.Fatal("could not seed an offline variable scope")
	}

	ordinary, anonymous := newTestApp(t, admin.url), newTestApp(t, admin.url)
	email := strings.ToLower(rand.Text()) + "@example.test"
	ordinaryPassword := rand.Text()
	operation := fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString())
	mutationRequest(t, admin, "create separate user", http.MethodPost, "users", record{"name": "Variable outsider", "email": email, "password": ordinaryPassword}, operation, "", 201)
	mutationRequest(t, ordinary, "sign in as separate user", http.MethodPost, "auth/sign-in/email", record{"email": email, "password": ordinaryPassword}, "", "", 200)
	permissions := record{"grants": []any{record{
		"resource": record{"type": "settings", "id": "agents.agents"},
		"actions":  []any{record{"action": "read"}},
	}}}
	key := mutationString(t, mutationObject(t, request("issue read-only scoped key", http.MethodPost, "apiKeys", record{
		"name": "Variable metadata reader", "expiresInDays": 10, "permissions": permissions,
	}, 201), "data"), "secret")

	problems := map[string]record{}
	checkError := func(client testApp, apiKey, step, method, path string, input record, status int, reason string) {
		t.Helper()
		body := mutationRequest(t, client, step, method, path, input, "", apiKey, status)
		problem := mutationObject(t, body, "error")
		if problem["code"] != float64(status) || problem["requestId"] != mutationRequestID || (reason != "" && problem["reason"] != reason) {
			t.Fatalf("%s: unexpected structured error identity (reason %v)", step, problem["reason"])
		}
		mutationString(t, problem, "domain")
		mutationString(t, problem, "message")
		problems[step] = body
	}
	checkError(anonymous, "", "anonymous list", http.MethodGet, base, nil, 401, "")
	checkError(anonymous, "", "anonymous write", http.MethodPut, variable, record{"value": inputs.initial}, 401, "")
	checkError(ordinary, "", "ordinary user list", http.MethodGet, base, nil, 403, "FORBIDDEN")
	checkError(ordinary, "", "ordinary user write", http.MethodPut, variable, record{"value": inputs.initial}, 403, "FORBIDDEN")
	personal := "me/agents/variables/agent/" + inputs.scopeID
	checkError(admin, "", "personal agent scope", http.MethodGet, personal, nil, 404, "SCOPE_NOT_FOUND")
	checkError(admin, "", "personal agent scope write", http.MethodPut, personal+"/"+name, record{"value": inputs.initial}, 404, "SCOPE_NOT_FOUND")
	checkError(admin, "", "unknown settings scope kind", http.MethodGet, settings+"unknown/"+inputs.scopeID, nil, 404, "SCOPE_NOT_FOUND")
	checkError(admin, "", "missing agent target", http.MethodGet, settings+"agent/missing", nil, 404, "AGENT_NOT_FOUND")

	metadata := func(step string, item any, variableName string, flag string, flagValue bool) {
		t.Helper()
		entry, ok := item.(record)
		if !ok {
			t.Fatalf("%s: expected variable metadata", step)
		}
		updated := mutationString(t, entry, "updatedAt")
		if _, err := time.Parse(time.RFC3339Nano, updated); err != nil {
			t.Fatalf("%s: invalid variable timestamp", step)
		}
		if !reflect.DeepEqual(entry, record{"name": variableName, flag: flagValue, "updatedAt": updated, "updatedById": adminID, "updatedByName": adminName}) {
			t.Fatalf("%s: unexpected metadata fields or values", step)
		}
	}
	list := func(step string, client testApp, apiKey string, total int) []any {
		t.Helper()
		body := mutationRequest(t, client, step, http.MethodGet, base, nil, "", apiKey, 200)
		items, ok := body["data"].([]any)
		if !ok || len(items) != total || !reflect.DeepEqual(body["meta"], record{"total": float64(total)}) || len(body) != 2 {
			t.Fatalf("%s: list does not match expected size and envelope", step)
		}
		return items
	}
	reveal := func(step string, expected ...record) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, admin.url+"/main/api/"+base+"/reveal", nil)
		if err != nil {
			t.Fatalf("%s: could not construct reveal request", step)
		}
		req.Header.Set("Origin", admin.url)
		response, err := admin.client.Do(req)
		if err != nil {
			t.Fatalf("%s: reveal request failed", step)
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("%s: HTTP %d, want 200", step, response.StatusCode)
		}
		if response.Header.Get("Cache-Control") != revealCacheControl {
			t.Fatalf("%s: unexpected reveal cache policy", step)
		}
		media, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
		if err != nil || media != "application/json" {
			t.Fatalf("%s: expected JSON response", step)
		}
		var result record
		if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
			t.Fatalf("%s: expected reveal JSON", step)
		}
		items, ok := result["data"].([]any)
		if !ok || len(items) != len(expected) || len(result) != 1 {
			t.Fatalf("%s: unexpected reveal envelope", step)
		}
		for i, item := range items {
			if !reflect.DeepEqual(item, expected[i]) {
				t.Fatalf("%s: revealed data differs", step)
			}
		}
	}
	state := func(step, variableName string, valued, runner int) string {
		t.Helper()
		var values, runners int
		var sealed string
		err := db.QueryRowContext(t.Context(), `SELECT COUNT(*), COALESCE(MAX("value_encrypted"), '') FROM "ag_secrets" WHERE "scope" = 'agent' AND "scope_id" = $1 AND "name" = $2`, inputs.scopeID, variableName).Scan(&values, &sealed)
		if err != nil || values != valued {
			t.Fatalf("%s: wrong number of stored variable rows", step)
		}
		err = db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM "ag_runner_variables" WHERE "scope" = 'agent' AND "scope_id" = $1 AND "name" = $2`, inputs.scopeID, variableName).Scan(&runners)
		if err != nil || runners != runner {
			t.Fatalf("%s: wrong number of runner variable rows", step)
		}
		if valued > 0 && (sealed == "" || strings.Contains(sealed, inputs.initial) || strings.Contains(sealed, inputs.replacement)) {
			t.Fatalf("%s: stored value is empty or plaintext", step)
		}
		return sealed
	}

	list("initial empty list", admin, "", 0)
	body := request("create valued variable", http.MethodPut, variable, record{"value": inputs.initial}, 200)
	metadata("create valued variable", body["data"], name, "teamRunnersOnly", false)
	originalSeal := state("create valued variable", name, 1, 0)
	body = request("create runner variable", http.MethodPut, base+"/"+runnerName, record{"fromRunner": true}, 200)
	metadata("create runner variable", body["data"], runnerName, "fromRunner", true)
	state("create runner variable", runnerName, 0, 1)
	items := list("read-only scoped key sees redacted metadata", anonymous, key, 2)
	metadata("first listed variable", items[0], name, "teamRunnersOnly", false)
	metadata("second listed variable", items[1], runnerName, "fromRunner", true)

	checkError(anonymous, key, "read-only key update", http.MethodPut, variable, record{"value": inputs.replacement}, 403, "FORBIDDEN")
	checkError(anonymous, key, "read-only key reveal", http.MethodPost, base+"/reveal", nil, 403, "FORBIDDEN")
	checkError(anonymous, key, "read-only key audits", http.MethodGet, base+"/audits", nil, 403, "FORBIDDEN")
	checkError(ordinary, "", "ordinary user delete", http.MethodDelete, variable, nil, 403, "FORBIDDEN")
	for _, tc := range []struct {
		step, name, reason string
		input              record
	}{
		{"missing value on new variable", "NEW_VALUE", "INVALID_REQUEST", record{}},
		{"missing value on runner variable", runnerName, "INVALID_REQUEST", record{}},
		{"invalid variable name", "bad-name", "INVALID_REQUEST", record{"value": inputs.initial}},
		{"invalid Unicode variable name", strings.Repeat("😀", 101), "INVALID_REQUEST", record{"value": inputs.initial}},
		{"oversized variable name", strings.Repeat("A", 201), "INVALID_INPUT", record{"value": inputs.initial}},
		{"reserved variable name", "PATH", "INVALID_REQUEST", record{"value": inputs.initial}},
		{"oversized UTF-8 value", name, "INVALID_REQUEST", record{"value": strings.Repeat("é", 4097)}},
		{"oversized UTF-8 value within schema limit", name, "INVALID_REQUEST", record{"value": strings.Repeat("😀", 50_001)}},
		{"oversized schema value", name, "INVALID_INPUT", record{"value": strings.Repeat("😀", 100_001)}},
		{"runner variable with a value", name, "INVALID_REQUEST", record{"fromRunner": true, "value": inputs.replacement}},
		{"runner variable with team-only flag", name, "INVALID_REQUEST", record{"fromRunner": true, "teamRunnersOnly": true}},
		{"invalid flag type", name, "INVALID_INPUT", record{"teamRunnersOnly": "true"}},
		{"unknown field", name, "INVALID_INPUT", record{"unknown": true}},
		{"multiple invalid fields", name, "INVALID_INPUT", record{"value": 42, "teamRunnersOnly": "true", "fromRunner": nil, "extra": true, "unknown": true}},
	} {
		checkError(admin, "", tc.step, http.MethodPut, base+"/"+tc.name, tc.input, 400, tc.reason)
	}
	body = request("update flag only", http.MethodPut, variable, record{"teamRunnersOnly": true}, 200)
	metadata("update flag only", body["data"], name, "teamRunnersOnly", true)
	if state("update flag only", name, 1, 0) != originalSeal {
		t.Fatal("metadata update replaced the stored value")
	}
	reveal("reveal retained value", record{"name": name, "value": inputs.initial})
	body = request("replace value", http.MethodPut, variable, record{"value": inputs.replacement}, 200)
	metadata("replace value with flag retained", body["data"], name, "teamRunnersOnly", true)
	if state("replace value", name, 1, 0) == originalSeal {
		t.Fatal("value replacement retained the old ciphertext")
	}
	reveal("reveal replacement", record{"name": name, "value": inputs.replacement})
	body = request("switch value to runner", http.MethodPut, variable, record{"fromRunner": true}, 200)
	metadata("switch value to runner", body["data"], name, "fromRunner", true)
	state("switch value to runner", name, 0, 1)
	reveal("runner variables have no values here")
	body = request("switch runner back to valued", http.MethodPut, variable, record{"value": inputs.replacement}, 200)
	metadata("switch runner back to valued", body["data"], name, "teamRunnersOnly", false)
	state("switch runner back to valued", name, 1, 0)

	request("delete stored variable", http.MethodDelete, variable, nil, 204)
	request("delete runner variable", http.MethodDelete, base+"/"+runnerName, nil, 204)
	checkError(admin, "", "repeat stored variable delete", http.MethodDelete, variable, nil, 404, "VARIABLE_NOT_FOUND")
	checkError(admin, "", "repeat runner variable delete", http.MethodDelete, base+"/"+runnerName, nil, 404, "VARIABLE_NOT_FOUND")
	state("confirm deleted valued row", name, 0, 0)
	state("confirm deleted runner row", runnerName, 0, 0)
	list("deleted values are not listed", admin, "", 0)
	reveal("deleted values cannot be revealed")

	audits := request("read persisted audits", http.MethodGet, base+"/audits", nil, 200)
	expectedActions := []string{"delete", "delete", "set", "set", "reveal", "set", "reveal", "set", "set", "set"}
	entries, ok := audits["data"].([]any)
	if !ok || len(entries) != len(expectedActions) || !reflect.DeepEqual(audits["meta"], record{}) {
		t.Fatal("unexpected audit count or pagination envelope")
	}
	for i, item := range entries {
		entry, ok := item.(record)
		if !ok {
			t.Fatal("expected audit object")
		}
		id, at := mutationString(t, entry, "id"), mutationString(t, entry, "at")
		if _, err := time.Parse(time.RFC3339Nano, at); err != nil {
			t.Fatalf("audit %d: invalid timestamp", i)
		}
		auditedName := name
		if i == 0 || i == 8 {
			auditedName = runnerName
		}
		expected := record{"id": id, "at": at, "action": expectedActions[i], "names": []any{auditedName}, "userId": adminID, "userName": adminName, "runnerId": nil, "runId": nil, "jobId": nil}
		if !reflect.DeepEqual(entry, expected) {
			t.Fatalf("audit %d: unexpected fields or values", i)
		}
	}
	rows, err := db.QueryContext(t.Context(), `SELECT "action", "actor_user_id", "changes" FROM "ag_agent_changes" WHERE "agent_id" = $1 ORDER BY "created_at", "id"`, inputs.scopeID)
	if err != nil {
		t.Fatal("could not query agent variable history")
	}
	defer rows.Close()
	changes := []string{"added", "added", "changed", "changed", "changed", "changed", "removed", "removed"}
	for i, change := range changes {
		if !rows.Next() {
			t.Fatalf("history is missing entry %d", i)
		}
		var action, actor string
		var raw []byte
		if err := rows.Scan(&action, &actor, &raw); err != nil {
			t.Fatalf("history entry %d could not be read", i)
		}
		var fields []record
		historyName := name
		if i == 1 || i == 7 {
			historyName = runnerName
		}
		expected := []record{{"field": "variable", "name": historyName, "change": change}}
		if action != "variables" || actor != adminID || json.Unmarshal(raw, &fields) != nil || !reflect.DeepEqual(fields, expected) {
			t.Fatalf("history entry %d has unexpected fields or values", i)
		}
	}
	if rows.Next() || rows.Err() != nil {
		t.Fatal("unexpected trailing history entries or query error")
	}
	return problems
}
