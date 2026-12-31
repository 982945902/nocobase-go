package parity

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/secrets"
)

func TestPostgresModelsMutationParity(t *testing.T) {
	upstream, nativeDist := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	if upstream == "" || nativeDist == "" {
		t.Skip("requires original and native model service distributions")
	}
	requirePairedPlugin(t, upstream, nativeDist, "@nocobase/app-plugin-agents")
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		t.Fatal("could not generate fixture sealing key")
	}
	sealingKey := hex.EncodeToString(key[:])
	box, err := secrets.New([]config.SecretKey{{Version: 7, Key: sealingKey}}, "@nocobase/app-plugin-agents/model-service-keys")
	if err != nil {
		t.Fatal("could not configure fixture keyring")
	}
	original, native, password, databases := postgresMutationPairWithConfig(t, nil, "7:"+sealingKey)
	initial, replacement := rand.Text(), rand.Text()
	var results [2]map[string]record
	for i, app := range []testApp{original, native} {
		t.Run([]string{"original", "native"}[i], func(t *testing.T) {
			db, err := sql.Open("pgx", databases[i].String())
			if err != nil {
				t.Fatal("could not open disposable model database")
			}
			defer db.Close()
			results[i] = exerciseModelsMutations(t, app, db, box, password, initial, replacement)
		})
	}
	if results[0] == nil || results[1] == nil {
		return
	}
	var steps []string
	for step := range results[0] {
		steps = append(steps, step)
	}
	slices.Sort(steps)
	if len(results[0]) != len(results[1]) {
		t.Error("different numbers of model service observations")
	}
	for _, step := range steps {
		want, got := results[0][step], results[1][step]
		if left, ok := want["error"].(record); ok {
			want, got = left, mutationObject(t, got, "error")
		}
		var fields []string
		for field, value := range want {
			if actual, exists := got[field]; !exists || !reflect.DeepEqual(value, actual) {
				fields = append(fields, field)
			}
		}
		for field := range got {
			if _, exists := want[field]; !exists {
				fields = append(fields, field)
			}
		}
		if len(fields) > 0 {
			slices.Sort(fields)
			t.Errorf("%s: differs from original in %v", step, fields)
		}
	}
}

func exerciseModelsMutations(t *testing.T, admin testApp, db *sql.DB, box secrets.Keyring, password, initial, replacement string) map[string]record {
	t.Helper()
	const (
		services  = "agents/services"
		catalog   = "settings/agents/models"
		providers = "agents/modelProviders"
		name      = "parity-local-models"
		path      = services + "/" + name
		endpoint  = "http://127.0.0.1:1/local"
		role      = "parity-model-service-read"
	)
	observed := map[string]record{}
	var ciphertexts []string
	call := func(app testApp, step, method, path string, payload record, status int) record {
		t.Helper()
		body := mutationRequest(t, app, step, method, path, payload, "", "", status)
		wire, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("%s: could not inspect model response", step)
		}
		for _, secret := range append([]string{initial, replacement}, ciphertexts...) {
			if strings.Contains(string(wire), secret) {
				t.Fatalf("%s: response exposed a model secret", step)
			}
		}
		if status >= 400 {
			problem := mutationObject(t, body, "error")
			if problem["code"] != float64(status) || problem["requestId"] != mutationRequestID {
				t.Fatalf("%s: malformed error envelope", step)
			}
			mutationString(t, problem, "reason")
			mutationString(t, problem, "message")
		}
		observed[step] = body
		return body
	}
	fields := func(step string, value, want record) {
		t.Helper()
		for key, expected := range want {
			if got, exists := value[key]; !exists || !reflect.DeepEqual(got, expected) {
				t.Errorf("%s: unexpected %s", step, key)
			}
		}
	}
	login := func(app testApp, username string) {
		t.Helper()
		mutationRequest(t, app, "sign in "+username, "POST", "auth/sign-in/username", record{"username": username, "password": password}, "", "", 200)
	}
	operation := func() string { return fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString()) }
	login(admin, "parityroot")
	newUser := func(username string) (testApp, string) {
		t.Helper()
		user := mutationObject(t, mutationRequest(t, admin, "create "+username, "POST", "users", record{
			"name": username, "username": username, "email": username + "@example.test", "password": password,
		}, operation(), "", 201), "data")
		app := newTestApp(t, admin.url)
		login(app, username)
		return app, mutationString(t, user, "id")
	}
	member, _ := newUser("paritymodelmember")
	reader, readerID := newUser("paritymodelreader")
	const permissionSets = "authorization/permissionSets"
	mutationRequest(t, admin, "create service reader role", "POST", permissionSets, record{
		"key": role, "title": "Parity service reader", "grants": []any{record{
			"resource": record{"type": "resource", "id": "agents.services"}, "actions": []any{record{"action": "read"}},
		}},
	}, operation(), "", 201)
	mutationRequest(t, admin, "assign service reader role", "POST", permissionSets+"/"+role+"/assignments", record{
		"id": "parity-model-reader-assignment", "subject": record{"type": "user", "id": readerID},
	}, "", "", 201)
	assertKey := func(want string) sql.NullString {
		t.Helper()
		var sealed sql.NullString
		if err := db.QueryRowContext(t.Context(), `SELECT api_key_encrypted FROM ag_model_services WHERE name = $1`, name).Scan(&sealed); err != nil {
			t.Fatal("could not query sealed fixture key")
		}
		if sealed.Valid != (want != "") {
			t.Fatal("unexpected presence of sealed fixture key")
		}
		if sealed.Valid {
			plain, err := box.Open(sealed.String, name)
			if err != nil || plain != want || strings.Contains(sealed.String, want) {
				t.Fatal("stored key did not authenticate as the expected sealed fixture")
			}
			if !slices.Contains(ciphertexts, sealed.String) {
				ciphertexts = append(ciphertexts, sealed.String)
			}
		}
		return sealed
	}
	assertDefault := func() {
		t.Helper()
		var service, model string
		err := db.QueryRowContext(t.Context(), `SELECT value->'chat'->>'modelService', value->'chat'->>'model' FROM ag_settings WHERE key = 'models'`).Scan(&service, &model)
		if err != nil || service != name || model != "parity-chat" {
			t.Fatal("unexpected stored model default")
		}
	}
	assertList := func(step string, body record, total int) []any {
		t.Helper()
		items, ok := body["data"].([]any)
		if !ok || len(items) != total || mutationObject(t, body, "meta")["total"] != float64(total) {
			t.Fatalf("%s: unexpected list length", step)
		}
		return items
	}
	providerList := call(reader, "reader can list providers", "GET", providers, nil, 200)
	providerItems, ok := providerList["data"].([]any)
	if !ok || !slices.ContainsFunc(providerItems, func(item any) bool {
		p, ok := item.(record)
		return ok && p["name"] == "openai-compatible" && p["defaultBaseUrl"] == nil
	}) {
		t.Fatal("offline compatible provider is missing")
	}
	call(member, "member cannot list providers", "GET", providers, nil, 403)
	call(member, "member cannot list services", "GET", services, nil, 403)
	input := record{
		"title": "  Parity Local Models  ", "provider": "openai-compatible", "baseUrl": " " + endpoint + "/// ",
		"apiKey": " " + initial + " ", "models": []any{
			record{"value": " parity-chat ", "label": " Parity Chat "},
			record{"value": "parity-chat", "label": "Duplicate"},
			record{"value": "parity-embedding", "kind": "embedding", "dimensions": 128},
		},
	}
	call(reader, "reader cannot create", "POST", services, input, 403)
	call(admin, "unknown provider", "POST", services, record{"title": "Rejected", "provider": "parity-unknown"}, 400)
	call(admin, "required provider endpoint", "POST", services, record{"title": "Rejected", "provider": "openai-compatible"}, 400)
	call(admin, "invalid endpoint", "POST", services, record{"title": "Rejected", "provider": "openai-compatible", "baseUrl": "not-a-url"}, 400)
	call(admin, "unsupported model kind", "POST", services, record{
		"title": "Rejected", "provider": "ollama", "baseUrl": endpoint, "apiKey": replacement,
		"models": []any{record{"value": "parity-rerank", "kind": "rerank"}},
	}, 400)
	assertList("rejected creates", call(admin, "rejected creates", "GET", services, nil, 200), 0)
	var defaults int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM ag_settings WHERE key = 'models'`).Scan(&defaults); err != nil || defaults != 0 {
		t.Fatal("rejected creates persisted a default")
	}

	// The service only points to a loopback address. The test never calls discovery,
	// connection checks, inference, or any endpoint that invokes a provider.
	created := mutationObject(t, call(admin, "create service", "POST", services, input, 201), "data")
	fields("created service", created, record{"name": name, "title": "Parity Local Models", "provider": "openai-compatible", "baseUrl": endpoint, "apiKeySet": true, "enabled": true})
	models, ok := created["models"].([]any)
	if !ok || len(models) != 2 {
		t.Fatal("service did not normalize duplicate models")
	}
	fields("normalized chat model", models[0].(record), record{"value": "parity-chat", "label": "Parity Chat", "kind": "chat", "dimensions": nil})
	fields("normalized embedding model", models[1].(record), record{"value": "parity-embedding", "label": "parity-embedding", "kind": "embedding", "dimensions": float64(128)})
	first := assertKey(initial)
	assertDefault()
	listed := assertList("reader services", call(reader, "reader services", "GET", services, nil, 200), 1)
	if !reflect.DeepEqual(listed[0], created) {
		t.Error("saved service differs from reader view")
	}
	call(reader, "reader cannot change service", "PATCH", path, record{"apiKey": replacement}, 403)
	call(reader, "reader cannot delete service", "DELETE", path, nil, 403)
	call(admin, "provider is immutable", "PATCH", path, record{"provider": "ollama"}, 400)
	call(admin, "null model options and wrong field types", "PATCH", path, record{
		"title": nil, "baseUrl": false, "models": []any{nil, record{"value": " ", "kind": nil, "dimensions": 8193}},
		"addModels": nil, "addChatAgents": "yes",
	}, 400)
	call(admin, "embedded dimensions rejected for chat", "PATCH", path, record{
		"title": "Should roll back", "apiKey": replacement, "enabled": false,
		"addModels": []any{record{"value": "invalid-chat", "kind": "chat", "dimensions": 128}},
	}, 400)
	call(admin, "required endpoint cannot be cleared", "PATCH", path, record{"baseUrl": nil, "apiKey": replacement}, 400)
	if first != assertKey(initial) {
		t.Fatal("a rejected mutation changed the sealed key")
	}
	listed = assertList("service after rejection", call(admin, "service after rejection", "GET", services, nil, 200), 1)
	if !reflect.DeepEqual(listed[0], created) {
		t.Error("a rejected mutation changed the service")
	}
	assertDefault()

	// Use the same title to verify the second provider gets a distinct name.
	secondPath := path + "-2"
	second := mutationObject(t, call(admin, "create second provider", "POST", services, record{
		"title": "Parity Local Models", "provider": "ollama", "baseUrl": endpoint,
		"models": []any{record{"value": "second-chat"}},
	}, 201), "data")
	fields("second service", second, record{"name": name + "-2", "provider": "ollama", "apiKeySet": false})
	call(admin, "unsupported appended kind rolls back update", "PATCH", secondPath, record{
		"title": "Should roll back", "apiKey": replacement, "enabled": false,
		"addModels": []any{record{"value": "parity-rerank", "kind": "rerank"}},
	}, 400)
	listed = assertList("service after provider rejection", call(admin, "service after provider rejection", "GET", services, nil, 200), 2)
	if !reflect.DeepEqual(listed[1], second) {
		t.Error("provider rejection changed the service")
	}
	assertDefault()
	call(admin, "delete second service", "DELETE", secondPath, nil, 204)

	updated := mutationObject(t, call(admin, "append models and rename", "PATCH", path, record{
		"title": " Parity Updated ", "addModels": []any{
			record{"value": "parity-chat", "label": "Should stay unchanged"},
			record{"value": "parity-rerank", "kind": "rerank"},
		},
	}, 200), "data")
	fields("updated service", updated, record{"name": name, "title": "Parity Updated", "apiKeySet": true})
	updatedModels, ok := updated["models"].([]any)
	if !ok || len(updatedModels) != 3 || !reflect.DeepEqual(updatedModels[:2], models) {
		t.Fatal("append did not preserve existing model settings")
	}
	if first != assertKey(initial) {
		t.Fatal("omitting the API key changed the sealed key")
	}
	call(admin, "rotate key", "PATCH", path, record{"apiKey": replacement}, 200)
	if first == assertKey(replacement) {
		t.Fatal("rotation reused the previous sealed key")
	}
	assertList("embedding catalog", call(admin, "embedding catalog", "GET", catalog+"?kind=embedding", nil, 200), 1)
	assertList("rerank catalog", call(admin, "rerank catalog", "GET", catalog+"?kind=rerank", nil, 200), 1)
	fields("disabled service", mutationObject(t, call(admin, "disable and clear key", "PATCH", path, record{"enabled": false, "apiKey": nil, "addChatAgents": true}, 200), "data"), record{
		"enabled": false, "apiKeySet": false,
		"chatAgents": record{"status": "serviceOff", "added": []any{}, "existing": []any{}, "failed": []any{}},
	})
	assertKey("")
	assertList("disabled service hidden from catalog", call(admin, "disabled service hidden from catalog", "GET", catalog, nil, 200), 0)
	reenabled := mutationObject(t, call(admin, "reenable and replace models", "PATCH", path, record{
		"enabled": true, "models": []any{record{"value": "other-chat"}},
		"addModels": []any{record{"value": "fallback-chat"}}, "addChatAgents": true,
	}, 200), "data")
	fields("reenabled service", reenabled, record{"chatAgents": record{
		"status": "done", "added": []any{"other-chat", "fallback-chat"}, "existing": []any{}, "failed": []any{},
	}})
	panel := assertList("provisioned models appear in chat", call(member, "provisioned models appear in chat", "GET", "agents/models", nil, 200), 1)
	chatService, ok := panel[0].(record)
	if !ok {
		t.Fatal("expected chat model service")
	}
	chatModels, ok := chatService["models"].([]any)
	if !ok || len(chatModels) != 2 || chatService["name"] != name {
		t.Fatal("chat does not offer both provisioned models")
	}
	assertList("removed embedding no longer offered", call(admin, "removed embedding no longer offered", "GET", catalog+"?kind=embedding", nil, 200), 0)
	assertList("reenabled catalog", call(admin, "reenabled catalog", "GET", catalog, nil, 200), 1)
	assertDefault()
	call(admin, "delete service", "DELETE", path, nil, 204)
	call(admin, "delete missing service", "DELETE", path, nil, 404)
	call(admin, "patch missing service", "PATCH", path, record{"enabled": true}, 404)
	call(admin, "long absent service name", "DELETE", services+"/"+strings.Repeat("x", 65), nil, 404)
	call(admin, "oversized service name", "DELETE", services+"/"+strings.Repeat("x", 201), nil, 400)
	assertList("service removed from settings", call(reader, "service removed from settings", "GET", services, nil, 200), 0)
	assertList("service removed from catalog", call(admin, "service removed from catalog", "GET", catalog, nil, 200), 0)
	assertList("deleted service no longer offered in chat", call(member, "deleted service no longer offered in chat", "GET", "agents/models", nil, 200), 0)
	var remaining int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM ag_model_services WHERE name = $1`, name).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatal("deleted service still exists in storage")
	}
	assertDefault()
	return observed
}
