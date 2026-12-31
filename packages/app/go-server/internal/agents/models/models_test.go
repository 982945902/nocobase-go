package models

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/stockdb"
	"nocobase.local/server/internal/stockmysql"
)

func openModelsDB(t *testing.T, pg bool) *sql.DB {
	t.Helper()
	cfg := config.Database{Dialect: "sqlite", Filename: filepath.Join(t.TempDir(), "models.sqlite")}
	if path := os.Getenv("NB_MODELS_TEST_MYSQL_DSN_FILE"); path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		opts, err := mysql.ParseDSN(strings.TrimSpace(string(raw)))
		if err != nil || opts.Net != "unix" {
			t.Fatal("expected a private MySQL test socket")
		}
		cfg = config.Database{Name: "main", Connections: map[string]map[string]any{"main": {"dialect": "mysql", "username": opts.User, "password": opts.Passwd, "socketPath": opts.Addr, "database": opts.DBName}}}
	}
	open := func(cfg config.Database) *sql.DB {
		t.Helper()
		manager, err := database.NewManager(cfg, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = manager.Close() })
		db, err := manager.Open(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	if pg && cfg.Dialect == "sqlite" {
		socket := os.Getenv("NB_DATABASE_TEST_PG_HOST")
		if socket == "" {
			t.Skip("requires isolated PostgreSQL")
		}
		cfg = config.Database{Dialect: "postgres", Host: socket, Port: 5432, Username: os.Getenv("NB_DATABASE_TEST_PG_USERNAME"), Database: "postgres"}
		admin := open(cfg)
		cfg.Database = "models_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+cfg.Database+" TEMPLATE nocobase_reference"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := admin.ExecContext(context.Background(), "DROP DATABASE "+cfg.Database); err != nil {
				t.Error(err)
			}
		})
	}
	db := open(cfg)
	if database.IsMySQL(db) {
		if _, err := stockmysql.Install(t.Context(), db); err != nil {
			t.Fatal(err)
		}
	} else if cfg.Dialect == "sqlite" {
		if _, err := stockdb.Install(t.Context(), db); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func TestModelRoutes(t *testing.T) {
	if os.Getenv("NB_MODELS_TEST_MYSQL_DSN_FILE") != "" {
		t.Run("MySQL", func(t *testing.T) { exerciseModelRoutes(t, openModelsDB(t, false)) })
		return
	}
	for _, backend := range []string{"SQLite", "Postgres"} {
		t.Run(backend, func(t *testing.T) { exerciseModelRoutes(t, openModelsDB(t, backend == "Postgres")) })
	}
}

func exerciseModelRoutes(t *testing.T, db *sql.DB) {
	ctx := t.Context()
	var stamp any = now()
	if database.IsPostgres(db) {
		stamp = time.Now().UTC()
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO "user" (id,name,email,created_at,updated_at) VALUES ('model-admin','Model Admin','model-admin@example.invalid',?,?), ('model-member','Model Member','model-member@example.invalid',?,?)`, stamp, stamp, stamp, stamp)
	permission := `INSERT INTO authorization_permission_sets (id,"key",title,grants,created_at,updated_at) VALUES ('model-root','root','Root','[]',?,?) ON CONFLICT ("key") DO NOTHING`
	if database.IsMySQL(db) {
		permission = `INSERT INTO authorization_permission_sets (id,"key",title,grants,created_at,updated_at) VALUES ('model-root','root','Root','[]',?,?) ON DUPLICATE KEY UPDATE id=authorization_permission_sets.id`
	}
	exec(permission, stamp, stamp)
	exec(`INSERT INTO authorization_permission_set_assignments (id,subject_type,subject_id,permission_set_key,created_at,updated_at) VALUES ('model-root-assignment','user','model-admin','root',?,?)`, stamp, stamp)
	az := authorization.New(db)
	for _, resource := range []string{agentsRead, servicesRead, pricesRead} {
		for _, operation := range []string{"read", "manage"} {
			if err := az.Register(authorization.ActionAccess(resource, operation), authorization.ActionOptions{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	principal := func(r *http.Request) (authorization.Principal, error) {
		actor := "model-admin"
		if r.Header.Get("test-member") != "" {
			actor = "model-member"
		}
		return authorization.Principal{Type: authorization.UserPrincipal, ID: actor}, nil
	}
	h := &host.Host{DB: db, Authz: az, Config: config.Config{SecretKeys: []config.SecretKey{{Version: 1, Key: strings.Repeat("ab", 32)}}}, Principal: principal,
		Permissions: func(r *http.Request) (*authorization.Permissions, error) {
			actor, _ := principal(r)
			return az.Resolve(r.Context(), actor)
		},
	}
	mux := http.NewServeMux()
	if err := Register(mux, h); err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string, status int, member bool) map[string]json.RawMessage {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if member {
			r.Header.Set("test-member", "1")
		}
		mux.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s status %d, want %d: %s", method, path, w.Code, status, w.Body.String())
		}
		result := map[string]json.RawMessage{}
		if status != http.StatusNoContent {
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
		}
		return result
	}
	providers := call("GET", "/api/agents/modelProviders", "", 200, false)
	var providerList []Provider
	if err := json.Unmarshal(providers["data"], &providerList); err != nil || len(providerList) < 9 || providerList[0].Name != "openai" {
		t.Fatalf("unexpected provider catalog: %v, %v", providerList, err)
	}
	call("GET", "/api/agents/services", "", 403, true)
	key := uuid.NewString()
	create := fmt.Sprintf(`{"title":"Parity Model Service","provider":"openai-compatible","baseUrl":"https://llm.example.invalid/v1/","apiKey":%q,"models":[{"value":"chat-a"},{"value":"embed-a","kind":"embedding","dimensions":10}],"addChatAgents":true}`, key)
	data := call("POST", "/api/agents/services", create, 201, false)
	var saved serviceView
	if err := json.Unmarshal(data["data"], &saved); err != nil {
		t.Fatal(err)
	}
	slug := "parity-model-service"
	if saved.Name != slug || !saved.APIKeySet || saved.BaseURL == nil || *saved.BaseURL != "https://llm.example.invalid/v1" || saved.ChatAgents == nil || len(saved.ChatAgents.Added) != 1 || saved.ChatAgents.Added[0] != "chat-a" {
		t.Fatalf("unexpected service output: %s", data["data"])
	}
	if strings.Contains(string(data["data"]), key) {
		t.Fatal("API response exposed the submitted key")
	}
	var encrypted string
	if err := db.QueryRowContext(ctx, `SELECT api_key_encrypted FROM ag_model_services WHERE name = ?`, slug).Scan(&encrypted); err != nil {
		t.Fatal(err)
	}
	box, err := keyring(h)
	if err != nil {
		t.Fatal(err)
	}
	if reopened, err := box.Open(encrypted, slug); err != nil || reopened != key || encrypted == key {
		t.Fatal("stored model service key did not round trip as encrypted data")
	}
	if _, err := box.Open(encrypted, "other-service"); err == nil {
		t.Fatal("service binding was not authenticated")
	}
	if selected, err := Select(ctx, h, "model-admin", "", ""); err != nil || selected != (Selection{slug, "chat-a"}) {
		t.Fatalf("default selection = %#v, %v", selected, err)
	}
	path := "/api/agents/services/" + slug
	call("PATCH", path, `{"addModels":[{"value":"chat-b","label":"Second"},{"value":"chat-a","label":"Do not overwrite"}],"addChatAgents":true}`, 200, false)
	raw := call("GET", "/api/agents/models", "", 200, true)
	var panel []map[string]json.RawMessage
	if err := json.Unmarshal(raw["data"], &panel); err != nil || len(panel) != 1 || len(panel[0]) != 2 {
		t.Fatalf("unexpected panel projection: %s", raw["data"])
	}
	var options []modelOption
	if err := json.Unmarshal(panel[0]["models"], &options); err != nil || len(options) != 2 || options[0].Agent == nil || options[0].Label != "Parity Model Service · chat-a" {
		t.Fatalf("unexpected panel model options: %s", panel[0]["models"])
	}
	id := options[0].Agent.ID
	call("PATCH", "/api/agents/chatSettings", fmt.Sprintf(`{"defaultAgentId":%q}`, id), 200, false)
	if raw := call("GET", "/api/agents/chatSettings", "", 200, true); !strings.Contains(string(raw["data"]), id) {
		t.Fatal("effective default did not resolve")
	}
	exec(`UPDATE ag_agents SET chat_roles = '["private-set"]' WHERE id = ?`, id)
	if raw := call("GET", "/api/agents/chatSettings", "", 200, true); string(raw["data"]) != `{"defaultAgentId":null}` {
		t.Fatal("personal settings exposed a role-limited default")
	}
	call("PATCH", "/api/agents/chatSettings", fmt.Sprintf(`{"defaultAgentId":%q}`, id), 400, false)
	raw = call("GET", "/api/settings/agents/models?kind=embedding", "", 200, false)
	if !strings.Contains(string(raw["data"]), `"dimensions":10`) || strings.Contains(string(raw["data"]), "chat-a") {
		t.Fatalf("invalid embedding catalog: %s", raw["data"])
	}
	raw = call("POST", "/api/agents/checkModel", `{"modelService":"missing","model":"chat-a"}`, 200, false)
	if !strings.Contains(string(raw["data"]), `"ok":false`) {
		t.Fatal("missing model service should produce an unsuccessful check")
	}
	raw = call("POST", "/api/agents/checkConnection", `{"provider":"openai","model":"not-a-model"}`, 200, false)
	if !strings.Contains(string(raw["data"]), `"reason":"noApiKey"`) {
		t.Fatalf("missing key check: %s", raw["data"])
	}
	raw = call("POST", "/api/agents/discoverModels", `{"provider":"openai-compatible","baseUrl":"http://169.254.169.254"}`, 200, false)
	if !strings.Contains(string(raw["data"]), `"reason":"unreachable"`) {
		t.Fatalf("private destination check: %s", raw["data"])
	}
	raw = call("GET", "/api/agents/prices", "", 200, false)
	var book priceBook
	if err := json.Unmarshal(raw["data"], &book); err != nil || book.Revision == "" {
		t.Fatalf("cannot read price revision: %v", err)
	}
	replace := fmt.Sprintf(`{"revision":%q,"prices":[{"tool":"online","modelService":%q,"model":"chat-a","inputPerM":0.125,"outputPerM":0.75}],"subscriptions":["codex"]}`, book.Revision, slug)
	const priceID = "700000000000000021"
	h.GenerateID = func() (string, error) { return priceID, nil }
	raw = call("PUT", "/api/agents/prices", replace, 200, false)
	if err := json.Unmarshal(raw["data"], &book); err != nil || len(book.Items) != 1 || len(book.Subscriptions) != 1 || book.Items[0].InputPerM != 0.125 || book.Items[0].ID != priceID {
		t.Fatalf("invalid price replacement: %s", raw["data"])
	}
	h.GenerateID = func() (string, error) { return "", fmt.Errorf("ID source unavailable") }
	update := fmt.Sprintf(`{"revision":%q,"prices":[{"tool":"online","modelService":%q,"model":"chat-a","inputPerM":1,"outputPerM":1},{"tool":"online","modelService":%q,"model":"chat-b","inputPerM":1,"outputPerM":1}],"subscriptions":[]}`, book.Revision, slug, slug)
	call("PUT", "/api/agents/prices", update, http.StatusInternalServerError, false)
	var unchanged priceBook
	raw = call("GET", "/api/agents/prices", "", 200, false)
	if err := json.Unmarshal(raw["data"], &unchanged); err != nil || unchanged.Revision != book.Revision || len(unchanged.Items) != 1 || unchanged.Items[0].InputPerM != 0.125 {
		t.Fatalf("failed price replacement changed the price book: %s", raw["data"])
	}
	call("PUT", "/api/agents/prices", replace, 409, false)
	h.GenerateID = nil
	call("DELETE", path, "", 204, false)
	raw = call("GET", "/api/agents/prices", "", 200, false)
	if err := json.Unmarshal(raw["data"], &book); err != nil || len(book.Online) != 1 || book.Online[0].ServiceStatus != "deleted" {
		t.Fatalf("deleted services lost their pricing: %s", raw["data"])
	}
	tools := `[{"kind":"codex","authenticated":true,"status":"ready","models":[{"id":"gpt-6-sol","name":"Codex Sol"}]}]`
	exec(`INSERT INTO ag_runners (id,name,hostname,os,arch,version,protocol_version,tools,status,created_at,updated_at) VALUES ('model-runtime','Parity Runtime','host','linux','arm64','1',13,?,'online',?,?)`, tools, stamp, stamp)
	raw = call("GET", "/api/agents/availableModels?tool=codex&status=available", "", 200, false)
	var models []availableModel
	if err := json.Unmarshal(raw["data"], &models); err != nil || len(models) != 1 || models[0].Runners.Ready != 1 || models[0].Suggestion == nil || models[0].DisplayModel != "Codex Sol" {
		t.Fatalf("unexpected available models: %s", raw["data"])
	}
}

func TestProviderStreamingToolAndUsage(t *testing.T) {
	payload := "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"think\"}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"answer\",\"tool_calls\":[{\"index\":0,\"id\":\"call1\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{\"}}]}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"} \"}}]},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":20,\"prompt_tokens_details\":{\"cached_tokens\":9},\"completion_tokens\":5}}\n\n" +
		"data: [DONE]\n\n"
	var text, thought string
	state := streamState{emit: func(e StreamEvent) error { text += e.Text; thought += e.Reasoning; return nil }}
	if err := streamProvider(t.Context(), strings.NewReader(payload), "openai-compatible", &state); err != nil {
		t.Fatal(err)
	}
	if text != "answer" || thought != "think" || len(state.calls) != 1 || state.calls[0] != (ToolCall{"call1", "lookup", "{} "}) || !state.finished || state.usage != (Usage{InputTokens: 11, OutputTokens: 5, CacheReadTokens: 9}) {
		t.Fatalf("unexpected stream result: %s, %s, %#v", text, thought, state.calls)
	}
}

func TestNativeProviderStreaming(t *testing.T) {
	fixtures := []struct {
		provider string
		frames   []string
		usage    Usage
	}{
		{"openai", []string{
			`{"type":"response.output_text.delta","delta":"reply"}`,
			`{"type":"response.completed","response":{"usage":{"input_tokens":10,"output_tokens":5,"input_tokens_details":{"cached_tokens":2}}}}`,
		}, Usage{InputTokens: 8, OutputTokens: 5, CacheReadTokens: 2}},
		{"anthropic", []string{
			`{"type":"message_start","message":{"usage":{"input_tokens":8,"cache_read_input_tokens":2,"cache_creation_input_tokens":3}}}`,
			`{"type":"content_block_delta","delta":{"type":"text_delta","text":"reply"}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
			`{"type":"message_stop"}`,
		}, Usage{InputTokens: 8, OutputTokens: 5, CacheReadTokens: 2, CacheWriteTokens: 3}},
		{"google", []string{
			`{"candidates":[{"content":{"parts":[{"text":"reply"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"cachedContentTokenCount":2,"candidatesTokenCount":4,"thoughtsTokenCount":1}}`,
		}, Usage{InputTokens: 8, OutputTokens: 5, CacheReadTokens: 2, ReasoningTokens: 1}},
		{"ollama", []string{
			`{"message":{"content":"reply"},"done":false}`,
			`{"done":true,"done_reason":"stop","prompt_eval_count":8,"eval_count":5}`,
		}, Usage{InputTokens: 8, OutputTokens: 5}},
		{"cohere", []string{
			`{"type":"content-delta","delta":{"message":{"content":{"type":"text","text":"reply"}}}}`,
			`{"type":"message-end","delta":{"finish_reason":"COMPLETE","usage":{"tokens":{"input_tokens":8,"output_tokens":5}}}}`,
		}, Usage{InputTokens: 8, OutputTokens: 5}},
	}
	for _, fixture := range fixtures {
		t.Run(fixture.provider, func(t *testing.T) {
			var response strings.Builder
			for _, frame := range fixture.frames {
				if fixture.provider == "ollama" {
					fmt.Fprintln(&response, frame)
				} else {
					fmt.Fprintf(&response, "data: %s\n\n", frame)
				}
			}
			var text string
			state := streamState{emit: func(e StreamEvent) error { text += e.Text; return nil }}
			if err := streamProvider(t.Context(), strings.NewReader(response.String()), fixture.provider, &state); err != nil {
				t.Fatal(err)
			}
			if text != "reply" || !state.finished || state.usage != fixture.usage || normalizedFinish(state.finish, false) != "stop" {
				t.Fatalf("unexpected stream result: %q, finished=%v, usage=%+v", text, state.finished, state.usage)
			}
		})
	}
}

func TestProviderRegistrationUsesGuardedAdapter(t *testing.T) {
	p := Provider{Name: "test-provider", Title: "Test Provider", DefaultBaseURL: new("https://example.invalid/v1"), Kinds: []string{chat}}
	unregister, err := RegisterProvider(p, "openai-compatible")
	if err != nil {
		t.Fatal(err)
	}
	defer unregister()
	if _, err := RegisterProvider(p, "openai-compatible"); err == nil {
		t.Fatal("duplicate provider registered")
	}
	catalog := listProviders()
	if catalog[len(catalog)-1].Name != p.Name || providerOf(p.Name).protocol != "openai-compatible" {
		t.Fatal("registered provider not available through its adapter")
	}
	unregister()
	if providerOf(p.Name).Name != "" {
		t.Fatal("provider remained registered after removal")
	}
}

func TestProviderPrivateAddresses(t *testing.T) {
	for _, addr := range []string{"127.0.0.1", "10.1.2.3", "169.254.169.254", "168.63.129.16", "100.100.100.200", "2002:a9fe:a9fe::1", "64:ff9b::a9fe:a9fe", "::1", "fd00:ec2::254"} {
		if allowedIP(netip.MustParseAddr(addr)) {
			t.Errorf("private provider destination %s was admitted", addr)
		}
	}
	if !allowedIP(netip.MustParseAddr("8.8.8.8")) || !allowedIP(netip.MustParseAddr("2606:4700:4700::1111")) {
		t.Fatal("globally routable providers must be admitted")
	}
}
