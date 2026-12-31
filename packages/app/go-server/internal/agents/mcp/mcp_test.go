package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"nocobase.local/server/internal/agents/distribution"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/apikeys"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/stockdb"
	"nocobase.local/server/internal/testpg"
)

func TestApplicationMCP(t *testing.T) {
	root := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(root, "test.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := stockdb.Install(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	exerciseApplicationMCP(t, root, db)
}

func TestPostgresApplicationMCP(t *testing.T) {
	exerciseApplicationMCP(t, t.TempDir(), testpg.Open(t))
}

func exerciseApplicationMCP(t *testing.T, root string, db *sql.DB) {
	t.Helper()
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Auth.Authenticators = map[string]map[string]any{"api-key": {"type": "api-key", "enabled": true}}
	for _, query := range []string{
		`INSERT INTO "user" (id,name,email,created_at,updated_at) VALUES ('tester','Tester','tester@example.test','2026-01-01','2026-01-01')`,
		`INSERT INTO authorization_permission_sets (id,key,grants,created_at,updated_at) VALUES ('test-root','root','[]','2026-01-01','2026-01-01') ON CONFLICT(key) DO NOTHING`,
		`INSERT INTO authorization_permission_set_assignments (id,subject_type,subject_id,permission_set_key,created_at,updated_at) VALUES ('test-assignment','user','tester','root','2026-01-01','2026-01-01')`,
	} {
		if _, err := db.ExecContext(t.Context(), query); err != nil {
			t.Fatal(err)
		}
	}
	const sameAsMe = "apiKeys.allowSameAsMe"
	snapshot, err := config.LoadStore(t.Context(), db, []string{sameAsMe})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := config.UpdateStore(t.Context(), db, []string{sameAsMe}, snapshot.Revision, "tester", func(config.StoreSnapshot) (map[string]json.RawMessage, error) {
		return map[string]json.RawMessage{sameAsMe: json.RawMessage("true")}, nil
	}); err != nil {
		t.Fatal(err)
	}
	acl := authorization.New(db)
	for _, key := range []string{"agents.mcpClient/use", "agents.mcp/read", "agents.mcp/manage", "agents.cliAccess/manage"} {
		resource, action, _ := strings.Cut(key, "/")
		if err := acl.Register(authorization.ActionAccess(resource, action), authorization.ActionOptions{CredentialAllowed: true}); err != nil {
			t.Fatal(err)
		}
	}
	keys := apikeys.New(db, acl, cfg)
	mux := http.NewServeMux()
	principal := func(r *http.Request) (authorization.Principal, error) {
		if r.Header.Get("Cookie") == "session=tester" {
			return authorization.Principal{Type: authorization.UserPrincipal, ID: "tester"}, nil
		}
		return authorization.Principal{}, apierror.NewHTTP(http.StatusUnauthorized, "Sign in.")
	}
	if err := keys.Register(mux, principal); err != nil {
		t.Fatal(err)
	}
	h := &host.Host{DB: db, Config: cfg, Authz: acl, Principal: principal}
	h.Permissions = func(r *http.Request) (*authorization.Permissions, error) {
		key, err := keys.Resolve(r)
		if err != nil {
			return nil, err
		}
		if key != nil {
			return key.ACL, nil
		}
		p, err := principal(r)
		if err != nil {
			return nil, err
		}
		return acl.Resolve(r.Context(), p)
	}
	mcpTestCatalog(t, cfg.Paths.Code)
	if err := distribution.Register(mux, h); err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(http.StripPrefix("/live", Wrap(h, keys.Resolve, distribution.ExternalCLI(h, apierror.ServeMux(mux)), func(r *http.Request) string {
		_, pattern := mux.Handler(r)
		return pattern
	})))
	defer api.Close()
	call := func(method, path, payload string, headers map[string]string, status int) []byte {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, api.URL+"/live"+path, strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		for name, value := range headers {
			req.Header.Set(name, value)
		}
		res, err := api.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != status || res.Header.Get("Mcp-Session-Id") != "" {
			t.Fatalf("%s %s: status %d, want %d, read error %v", method, path, res.StatusCode, status, err)
		}
		return raw
	}
	cookie := map[string]string{"Cookie": "session=tester"}
	mint := func(permissions string) string {
		t.Helper()
		body := `{"name":"MCP client","expiresInDays":10` + permissions + `}`
		var result struct{ Data struct{ Secret string } }
		if raw := call("POST", "/api/apiKeys", body, cookie, 201); json.Unmarshal(raw, &result) != nil || result.Data.Secret == "" {
			t.Fatal("key issuance failed")
		}
		return result.Data.Secret
	}
	key := mint("")
	limited := mint(`,"permissions":{"grants":[{"resource":{"type":"resource","id":"agents.mcpClient"},"actions":[{"action":"use"}]},{"resource":{"type":"resource","id":"agents.mcp"},"actions":[{"action":"read"}]}]}`)
	denied := mint(`,"permissions":{"grants":[{"resource":{"type":"resource","id":"agents.mcp"},"actions":[{"action":"read"}]}]}`)
	bearer := map[string]string{"Authorization": "Bearer " + key, "Cookie": "session=different"}
	scoped := map[string]string{apikeys.Header: limited, "Cookie": "session=tester"}
	listModules := rpcCall("list_modules", `{}`)
	call("POST", endpoint, listModules, bearer, 404)
	settings := "/api/agents/mcp/settings"
	call("PATCH", settings, `{"enabled":true}`, cookie, 200)
	call("GET", endpoint, "", nil, 405)
	call("DELETE", endpoint, "", nil, 405)
	call("POST", endpoint, listModules, cookie, 401)
	call("POST", endpoint, listModules, map[string]string{apikeys.Header: denied, "Cookie": "session=tester"}, 403)
	call("POST", endpoint, listModules, map[string]string{apikeys.Header: key, "Origin": "https://untrusted.example"}, 403)
	call("POST", endpoint, listModules, map[string]string{apikeys.Header: key, "X-Nocobase-Run-Token": "issued"}, 403)
	call("POST", endpoint, listModules, map[string]string{apikeys.Header: key, "Accept": "application/json"}, 406)
	call("POST", endpoint, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, bearer, 202)
	initialized := call("POST", endpoint, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`, bearer, 200)
	if !strings.Contains(string(initialized), `"protocolVersion":"2025-03-26"`) {
		t.Fatalf("protocol negotiation: %s", initialized)
	}
	list := rpcCall("list_actions", `{"modules":["mcp"]}`)
	full := readResult(t, call("POST", endpoint, list, bearer, 200))
	if !strings.Contains(full, "mcp:write") || !strings.Contains(full, "mcp:public") || strings.Contains(full, "mcp:browser") || strings.Contains(full, `"status"`) || !strings.Contains(full, `"enabled"`) {
		t.Fatalf("inaccurate Same as me action schemas: %s", full)
	}
	listed := readResult(t, call("POST", endpoint, list, scoped, 200))
	if strings.Contains(listed, "mcp:write") || strings.Contains(listed, "mcp:public") || strings.Contains(listed, "mcp:browser") || !strings.Contains(listed, "mcp:read") {
		t.Fatalf("inaccurate scoped action list: %s", listed)
	}
	read := readResult(t, call("POST", endpoint, rpcCall("invoke_action", `{"actionId":"mcp:read"}`), scoped, 200))
	if !strings.Contains(read, `"enabled":true`) {
		t.Fatalf("native settings invocation: %s", read)
	}
	write := rpcCall("invoke_action", `{"actionId":"mcp:write","input":{"readOnly":true}}`)
	forbidden := readResult(t, call("POST", endpoint, write, scoped, 200))
	if !strings.Contains(forbidden, "MCP_ACTION_FORBIDDEN") {
		t.Fatalf("scoped key invoked a forbidden action: %s", forbidden)
	}
	updated := readResult(t, call("POST", endpoint, write, bearer, 200))
	if !strings.Contains(updated, `"readOnly":true`) {
		t.Fatalf("native settings write: %s", updated)
	}
	readonly := call("POST", endpoint, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, bearer, 200)
	if !strings.Contains(string(readonly), `"destructiveHint":false`) {
		t.Fatalf("live read-only annotation: %s", readonly)
	}
	blocked := readResult(t, call("POST", endpoint, rpcCall("invoke_action", `{"actionId":"mcp:write","input":{"enabled":false}}`), bearer, 200))
	if !strings.Contains(blocked, "MCP_READ_ONLY") {
		t.Fatalf("write in read-only mode: %s", blocked)
	}
	call("PATCH", settings, `{"readOnly":false,"excludedModules":["mcp"]}`, cookie, 200)
	blocked = readResult(t, call("POST", endpoint, rpcCall("invoke_action", `{"actionId":"mcp:read"}`), bearer, 200))
	if !strings.Contains(blocked, "MCP_MODULE_CLOSED") {
		t.Fatalf("excluded module invocation: %s", blocked)
	}
	call("PATCH", settings, `{"excludedModules":[]}`, cookie, 200)
	call("PATCH", "/api/agents/cli/settings", `{"excludedModules":["mcp"]}`, cookie, 200)
	result := readResult(t, call("POST", endpoint, rpcCall("invoke_action", `{"actionId":"mcp:read"}`), bearer, 200))
	if !strings.Contains(result, `"readOnly":false`) {
		t.Fatalf("HTTP CLI settings affected MCP invocation: %s", result)
	}
}

func rpcCall(name, arguments string) string {
	return `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":` + quoted(name) + `,"arguments":` + arguments + `}}`
}

func readResult(t *testing.T, raw []byte) string {
	t.Helper()
	var result struct{ Result toolResult }
	if json.Unmarshal(raw, &result) != nil || len(result.Result.Content) != 1 {
		t.Fatalf("invalid tool response: %s", raw)
	}
	return result.Result.Content[0].Text
}

func mcpTestCatalog(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for file, data := range map[string]string{
		"agents-cli.json": `{
			"version":4,"cliModules":[],"commands":[
				{"id":"mcp:read","operationId":"read","method":"GET","path":"/build/api/agents/mcp/settings","action":"agents.mcp/read","identities":["person"]},
				{"id":"mcp:write","operationId":"write","method":"PATCH","path":"/build/api/agents/mcp/settings","action":"agents.mcp/manage","identities":["person"],"body":{"media":"application/json"}},
				{"id":"mcp:public","operationId":"manifest","method":"GET","path":"/build/api/agents/dist/manifest","identities":["person"]},
				{"id":"mcp:browser","operationId":"browser","method":"GET","path":"/build/api/agents/mcp/info","identities":["person"]}
			],"mcpModules":[{"module":"mcp","name":"MCP","category":"system","actions":[{"actionId":"mcp:read","method":"GET","readOnly":true},{"actionId":"mcp:write","method":"PATCH"},{"actionId":"mcp:public","method":"GET","readOnly":true},{"actionId":"mcp:browser","method":"GET","readOnly":true}]}]}`,
		"openapi.json": `{"paths":{
			"/api/agents/mcp/settings":{"get":{"operationId":"read","security":[{"apiKeyAuth":[]}]},"patch":{"operationId":"write","requestBody":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/Options"}}}}}},
			"/api/agents/dist/manifest":{"get":{"operationId":"manifest"}},
			"/api/agents/mcp/info":{"get":{"operationId":"browser","security":[{"cookieAuth":[]}]}}
		},"components":{"schemas":{"Options":{"type":"object","properties":{"readOnly":{"type":"boolean"},"enabled":{"type":["boolean","null"]},"status":{"type":"string","readOnly":true}},"required":["status"]}}}}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestActionRouteAndResponseBoundary(t *testing.T) {
	for _, value := range []string{"+500", " 500 ", "5e2", "0x400", "1e500"} {
		if capped := capPage("pageSize", value); capped != "50" {
			t.Errorf("page size %q remained uncapped: %v", value, capped)
		}
	}
	for _, value := range []string{".", "..", "../other", "a/b", "a\\b", ""} {
		if _, invalid := fillPath("/api/items/{id}", func(string) (any, bool) { return value, true }); invalid == "" {
			t.Errorf("unsafe path parameter accepted: %q", value)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/items/{otherName}", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("GET /api/items/settings", func(http.ResponseWriter, *http.Request) {})
	for input, want := range map[string]bool{"a b": true, "settings": false, "%2e%2e": true} {
		const path = "/api/items/{id}"
		concrete, invalid := fillPath(path, func(string) (any, bool) { return input, true })
		_, pattern := mux.Handler(httptest.NewRequest("GET", concrete, nil))
		if invalid != "" || matchesRoute(pattern, "GET", path) != want {
			t.Errorf("route for %q: %q, %q", input, pattern, invalid)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	capture := &captured{cancel: cancel}
	_, _ = capture.Write([]byte(strings.Repeat("界", maxResponseChars-1) + "a🔑"))
	if !capture.truncated || ctx.Err() == nil || strings.HasSuffix(capture.body.String(), "🔑") {
		t.Fatal("response did not stop at its UTF-16 size limit")
	}
	secret := "fgk_h7mdR6T8fj2F3y9av4bs"
	if got := redact(secret+" Bearer random123456789012345", "unrelated", false); got != "[REDACTED] Bearer [REDACTED]" {
		t.Errorf("unexpected redaction %s", got)
	}
}
