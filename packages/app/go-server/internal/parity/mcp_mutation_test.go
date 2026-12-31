package parity

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPostgresMCPMutationParity(t *testing.T) {
	upstream, packaged := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	if upstream != "" && packaged != "" {
		requirePairedPlugin(t, upstream, packaged, "@nocobase/app-plugin-agents")
	}
	original, native, password := postgresMutationPair(t)
	want, got := map[string]record{}, map[string]record{}
	originalOK := t.Run("original", func(t *testing.T) { exerciseMCPMutations(t, original, password, want) })
	nativeOK := t.Run("native", func(t *testing.T) { exerciseMCPMutations(t, native, password, got) })
	steps := make([]string, 0, len(want))
	for step := range want {
		steps = append(steps, step)
	}
	slices.Sort(steps)
	for _, step := range steps {
		if actual, ok := got[step]; ok || originalOK && nativeOK {
			compareMCPObservation(t, step, want[step], actual)
		}
	}
	if originalOK && nativeOK && len(want) != len(got) {
		t.Error("different MCP observation counts")
	}
}

func compareMCPObservation(t *testing.T, path string, want, got any) {
	t.Helper()
	switch want := want.(type) {
	case record:
		actual, ok := got.(record)
		if !ok || len(actual) != len(want) {
			t.Errorf("%s: different object shape", path)
		}
		if !ok {
			return
		}
		fields := make([]string, 0, len(want))
		for field := range want {
			fields = append(fields, field)
		}
		slices.Sort(fields)
		for _, field := range fields {
			if value, present := actual[field]; present {
				compareMCPObservation(t, path+"."+field, want[field], value)
			} else {
				t.Errorf("%s: missing %s", path, field)
			}
		}
	case []any:
		actual, ok := got.([]any)
		if !ok || len(actual) != len(want) {
			t.Errorf("%s: different array shape", path)
			if strings.HasSuffix(path, ".text.modules") {
				for _, entry := range want {
					module, _ := entry.(record)
					if !slices.ContainsFunc(actual, func(item any) bool {
						candidate, _ := item.(record)
						return candidate["module"] == module["module"]
					}) {
						t.Errorf("%s: missing public module %q", path, module["module"])
					}
				}
			}
			return
		}
		for i := range want {
			compareMCPObservation(t, fmt.Sprintf("%s[%d]", path, i), want[i], actual[i])
		}
	default:
		if !reflect.DeepEqual(want, got) {
			t.Errorf("%s differs from reference", path)
		}
	}
}

func exerciseMCPMutations(t *testing.T, admin testApp, password string, observed map[string]record) {
	t.Helper()
	const settings = "agents/mcp/settings"
	const initialName = "MCP Parity Fixture"
	const updatedName = "MCP Parity Renamed"
	const hiddenName = "MCP Parity Hidden"
	mutationRequest(t, admin, "administrator sign-in", http.MethodPost, "auth/sign-in/username", record{
		"username": "parityroot", "password": password,
	}, "", "", 200)
	fixture := func(name, email string) string {
		t.Helper()
		response := mutationRequest(t, admin, "create isolated fixture", http.MethodPost, "users", record{
			"name": name, "email": email, "password": password,
		}, fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString()), "", 201)
		return mutationString(t, mutationObject(t, response, "data"), "id")
	}
	visible := fixture(initialName, "mcp-visible@example.test")
	hidden := fixture(hiddenName, "mcp-hidden@example.test")
	assertName := func(step, id, name string) {
		t.Helper()
		response := mutationRequest(t, admin, step, http.MethodGet, "users/"+url.PathEscape(id), nil, "", "", 200)
		if mutationObject(t, response, "data")["name"] != name {
			t.Fatalf("%s: unexpected persisted user name", step)
		}
	}
	grant := func(resource string, actions ...record) record {
		return record{"resource": record{"type": "resource", "id": resource}, "actions": actions}
	}
	use := grant("agents.mcpClient", record{"action": "use"})
	view := record{"action": "view", "policy": record{
		"type": "composite", "scopes": record{"user": record{"type": "records", "ids": []string{visible}}},
	}}
	mint := func(name string, grants ...record) (string, string) {
		t.Helper()
		response := mutationRequest(t, admin, "issue "+name, http.MethodPost, "apiKeys", record{
			"name": name, "expiresInDays": 10, "permissions": record{"grants": grants},
		}, "", "", 201)
		data := mutationObject(t, response, "data")
		return mutationString(t, data, "secret"), mutationString(t, mutationObject(t, data, "key"), "id")
	}
	denied, _ := mint("MCP parity without access", grant("users", view))
	reader, _ := mint("MCP parity reader", use, grant("users", view))
	writer, writerID := mint("MCP parity writer", use, grant("users", view, record{"action": "edit", "policy": view["policy"]}))
	key := func(secret string) http.Header { return http.Header{"X-Api-Key": {secret}} }
	bearer := http.Header{"Authorization": {"Bearer " + writer}}
	client := newTestApp(t, admin.url)
	post := func(step string, request record, headers http.Header, status int) record {
		t.Helper()
		return mcpParityRequest(t, client, step, http.MethodPost, request, headers, status)
	}
	rpc := func(method string, params record) record {
		request := record{"jsonrpc": "2.0", "id": "parity", "method": method}
		if params != nil {
			request["params"] = params
		}
		return request
	}
	ping := rpc("ping", nil)
	checkAPIError := func(step string, body record, reason string, status int) {
		t.Helper()
		problem := mutationObject(t, body, "error")
		if problem["reason"] != reason || problem["code"] != float64(status) || problem["requestId"] != mutationRequestID {
			t.Fatalf("%s: expected structured %s response", step, reason)
		}
		observed[step] = body
	}
	checkAPIError("disabled endpoint", post("disabled endpoint", ping, key(writer), 404), "ROUTE_NOT_FOUND", 404)
	mutationRequest(t, admin, "enable MCP", http.MethodPatch, settings, record{"enabled": true}, "", "", 200)
	checkAPIError("anonymous", post("anonymous", ping, nil, 401), "MCP_API_KEY_REQUIRED", 401)
	checkAPIError("cookie only", mcpParityRequest(t, admin, "cookie only", http.MethodPost, ping, nil, 401), "MCP_API_KEY_REQUIRED", 401)
	invalidKey := writer[:len(writer)-1] + "x"
	if invalidKey == writer {
		invalidKey = writer[:len(writer)-1] + "y"
	}
	checkAPIError("invalid key", post("invalid key", ping, key(invalidKey), 401), "INVALID_API_KEY", 401)
	checkAPIError("missing grant", mcpParityRequest(t, admin, "missing grant", http.MethodPost, ping, key(denied), 403), "MCP_FORBIDDEN", 403)
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		observed[method] = mcpParityRequest(t, client, method, method, nil, nil, 405)
	}
	initialize := func(step, requested string) {
		t.Helper()
		body := post(step, rpc("initialize", record{
			"protocolVersion": requested, "clientInfo": record{"name": "parity", "version": "1"}, "capabilities": record{},
		}), bearer, 200)
		result := mutationObject(t, body, "result")
		if requested == "2025-03-26" && result["protocolVersion"] != requested {
			t.Fatal("initialize did not retain the supported protocol version")
		}
		mutationString(t, mutationObject(t, result, "serverInfo"), "name")
		mutationObject(t, mutationObject(t, result, "capabilities"), "tools")
		observed[step] = body
	}
	initialize("initialize with bearer", "2025-03-26")
	initialize("initialize unknown version", "1900-01-01")
	post("initialized notification", record{"jsonrpc": "2.0", "method": "notifications/initialized"}, key(writer), 202)
	observed["invalid initialize"] = post("invalid initialize", rpc("initialize", record{}), key(writer), 200)
	observed["unknown method"] = post("unknown method", rpc("not_an_mcp_method", nil), key(writer), 200)
	observed["requires both media types"] = post("requires both media types", ping, http.Header{
		"X-Api-Key": {writer}, "Accept": {"application/json"},
	}, 406)

	toolList := post("tools list", rpc("tools/list", nil), key(writer), 200)
	tools, ok := mutationObject(t, toolList, "result")["tools"].([]any)
	if !ok || len(tools) != 3 {
		t.Fatal("expected the three MCP catalog and invocation tools")
	}
	for index, name := range []string{"list_modules", "list_actions", "invoke_action"} {
		if tool, ok := tools[index].(record); !ok || tool["name"] != name {
			t.Fatalf("missing MCP tool %s", name)
		}
	}
	observed["tools list"] = toolList
	tool := func(step, secret, name string, args record, failed bool) record {
		t.Helper()
		response := post(step, rpc("tools/call", record{"name": name, "arguments": args}), key(secret), 200)
		result := mutationObject(t, response, "result")
		content, ok := result["content"].([]any)
		if !ok || len(content) != 1 {
			t.Fatalf("%s: expected one tool content block", step)
		}
		part, ok := content[0].(record)
		if !ok || part["type"] != "text" {
			t.Fatalf("%s: expected text tool content", step)
		}
		text := mutationString(t, part, "text")
		if strings.Contains(text, secret) || strings.Contains(text, password) {
			t.Fatalf("%s: tool result leaked a credential", step)
		}
		var nested record
		if err := json.Unmarshal([]byte(text), &nested); err != nil || nested == nil {
			t.Fatalf("%s: expected JSON tool text", step)
		}
		if result["isError"] != nil && result["isError"] != failed || failed && result["isError"] != true {
			problem, _ := nested["error"].(record)
			for _, reason := range []string{"USER_ACTION_DENIED", "USER_NOT_FOUND", "AUTHORIZATION_DENIED", "INVALID_ARGUMENT", "VALIDATION_FAILED", "INTERNAL_ERROR", "IDEMPOTENCY_KEY_REQUIRED", "PRINCIPAL_REQUIRED"} {
				if problem["reason"] == reason || problem["code"] == reason {
					t.Fatalf("%s: unexpected tool result with %s", step, reason)
				}
			}
			status, _ := problem["code"].(float64)
			t.Fatalf("%s: unexpected tool result status (%g)", step, status)
		}
		part["text"] = normalizeMCPObservation(t, nested, visible, hidden)
		observed[step] = response
		return nested
	}
	assertFailure := func(step, secret, name string, args record, code string, status int) {
		t.Helper()
		problem := mutationObject(t, tool(step, secret, name, args, true), "error")
		if problem["code"] != code || status != 0 && problem["status"] != float64(status) {
			t.Fatalf("%s: expected tool failure %s", step, code)
		}
	}
	modules := tool("scoped modules", reader, "list_modules", record{}, false)
	moduleList, ok := modules["modules"].([]any)
	if !ok || !slices.ContainsFunc(moduleList, func(entry any) bool {
		module, _ := entry.(record)
		return module["module"] == "user"
	}) {
		t.Fatal("reader catalog did not include the user module")
	}
	checkActions := func(step, secret string, canWrite bool) {
		t.Helper()
		body := tool(step, secret, "list_actions", record{"modules": []string{"user"}}, false)
		actions, ok := body["actions"].([]any)
		if !ok || body["total"] != float64(len(actions)) || body["truncated"] != false {
			t.Fatalf("%s: invalid catalog result", step)
		}
		found := map[string]record{}
		for _, item := range actions {
			action := mutationObject(t, record{"entry": item}, "entry")
			found[mutationString(t, action, "actionId")] = action
		}
		if found["user:get"]["readOnly"] != true || (found["user:update"] != nil) != canWrite {
			t.Fatalf("%s: user action availability differs from key grants", step)
		}
		if canWrite {
			schema := mutationObject(t, found["user:update"], "inputSchema")
			fields := mutationObject(t, schema, "properties")
			for _, field := range []string{"userId", "name"} {
				mutationObject(t, fields, field)
			}
		}
	}
	checkActions("reader actions", reader, false)
	checkActions("writer actions", writer, true)
	mutationRequest(t, admin, "close the user module in the HTTP CLI", http.MethodPatch, "agents/cli/settings", record{"excludedModules": []string{"user"}}, "", "", 200)
	checkActions("MCP catalog independent of the HTTP CLI", writer, true)
	mutationRequest(t, admin, "restore the HTTP CLI settings", http.MethodPatch, "agents/cli/settings", record{"excludedModules": []string{}}, "", "", 200)
	assertFailure("missing catalog filter", reader, "list_actions", record{}, "INVALID_ARGUMENT", 0)
	assertFailure("unknown tool", reader, "unknown_tool", record{}, "INVALID_ARGUMENT", 0)
	invoke := func(action string, input record) record { return record{"actionId": action, "input": input} }
	get := func(id string) record { return invoke("user:get", record{"userId": id}) }
	update := invoke("user:update", record{"userId": visible, "name": updatedName})
	assertFailure("unknown action", reader, "invoke_action", invoke("parity:absent", record{}), "MCP_ACTION_NOT_FOUND", 404)
	assertFailure("unknown argument", writer, "invoke_action", invoke("user:update", record{"userId": visible, "unexpected": true}), "INVALID_ARGUMENT", 0)
	assertFailure("invalid path segment", reader, "invoke_action", get(".."), "INVALID_ARGUMENT", 0)
	assertFailure("missing path parameter", reader, "invoke_action", invoke("user:get", record{}), "INVALID_ARGUMENT", 0)
	assertFailure("reader cannot update", reader, "invoke_action", update, "MCP_ACTION_FORBIDDEN", 403)
	assertName("denied invocation left user intact", visible, initialName)
	read := tool("read allowed record", reader, "invoke_action", get(visible), false)
	if data := mutationObject(t, read, "data"); data["id"] != visible || data["name"] != initialName {
		t.Fatal("read returned the wrong user")
	}
	rejected := tool("record scope enforced downstream", reader, "invoke_action", get(hidden), true)
	if mutationObject(t, rejected, "error")["reason"] != "USER_NOT_FOUND" {
		t.Fatal("reader discovered a user outside its record scope")
	}
	rejected = tool("write outside record scope denied", writer, "invoke_action", invoke("user:update", record{"userId": hidden, "name": updatedName}), true)
	if problem := mutationObject(t, rejected, "error"); problem["reason"] != "USER_NOT_FOUND" || problem["code"] != float64(404) || problem["message"] != "User not found." {
		t.Fatal("writer did not receive the generic scoped not-found error")
	}
	assertName("out-of-scope write left target intact", hidden, hiddenName)
	invalid := tool("invalid mutation rejected downstream", writer, "invoke_action", invoke("user:update", record{"userId": visible, "name": ""}), true)
	if mutationObject(t, invalid, "error")["code"] != float64(400) {
		t.Fatal("expected downstream input validation")
	}
	assertName("invalid invocation left user intact", visible, initialName)
	assertUpdate := func(step string) {
		t.Helper()
		updated := tool(step, writer, "invoke_action", update, false)
		if data := mutationObject(t, updated, "data"); data["id"] != visible || data["name"] != updatedName {
			t.Fatalf("%s: update returned the wrong user", step)
		}
		assertName(step+" persisted", visible, updatedName)
	}
	assertUpdate("update isolated record")
	mutationRequest(t, admin, "reset the name between calls", http.MethodPatch, "users/"+url.PathEscape(visible), record{"name": initialName}, fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString()), "", 200)
	assertName("administrator reset persisted", visible, initialName)
	assertUpdate("repeat identical update")
	mutationRequest(t, admin, "switch MCP to read-only", http.MethodPatch, settings, record{"readOnly": true}, "", "", 200)
	checkActions("read-only catalog", writer, false)
	assertFailure("read-only mode blocks update", writer, "invoke_action", invoke("user:update", record{"userId": visible, "name": initialName}), "MCP_READ_ONLY", 403)
	assertName("read-only mode left user intact", visible, updatedName)
	mutationRequest(t, admin, "revoke writer key", http.MethodDelete, "apiKeys/"+url.PathEscape(writerID), nil, "", "", 204)
	checkAPIError("revoked key", post("revoked key", ping, key(writer), 401), "INVALID_API_KEY", 401)
}

func normalizeMCPObservation(t *testing.T, value any, visible, hidden string) any {
	t.Helper()
	switch value := value.(type) {
	case record:
		out := make(record, len(value))
		for key, field := range value {
			switch key {
			case "createdAt", "updatedAt":
				if field != nil {
					if _, err := time.Parse(time.RFC3339Nano, mutationString(t, value, key)); err != nil {
						t.Fatalf("invalid %s timestamp", key)
					}
					field = "<timestamp>"
				}
			case "requestId":
				mutationString(t, value, key)
				field = "<request-id>"
			}
			out[key] = normalizeMCPObservation(t, field, visible, hidden)
		}
		return out
	case []any:
		out := make([]any, len(value))
		for index, entry := range value {
			out[index] = normalizeMCPObservation(t, entry, visible, hidden)
		}
		return out
	case string:
		return strings.NewReplacer(visible, "<visible-user>", hidden, "<hidden-user>").Replace(value)
	default:
		return value
	}
}

func mcpParityRequest(t *testing.T, app testApp, step, method string, payload record, headers http.Header, status int) record {
	t.Helper()
	var data []byte
	if payload != nil {
		var err error
		data, err = json.Marshal(payload)
		if err != nil {
			t.Fatalf("%s: could not encode MCP request", step)
		}
	}
	req, err := http.NewRequestWithContext(t.Context(), method, app.url+"/main/api/mcp", bytes.NewReader(data))
	if err != nil {
		t.Fatalf("%s: could not construct MCP request", step)
	}
	req.Header.Set("Origin", app.url)
	req.Header.Set("X-Request-Id", mutationRequestID)
	req.Header.Set("Accept", "application/json, text/event-stream")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for name, values := range headers {
		req.Header[name] = values
	}
	res, err := app.client.Do(req)
	if err != nil {
		t.Fatalf("%s: MCP request failed", step)
	}
	defer res.Body.Close()
	if res.StatusCode != status {
		t.Fatalf("%s: HTTP %d, want %d", step, res.StatusCode, status)
	}
	if res.Header.Get("Mcp-Session-Id") != "" || status == 405 && res.Header.Get("Allow") != "POST" {
		t.Fatalf("%s: unexpected stateless transport headers", step)
	}
	if status == 202 {
		if _, err := io.Copy(io.Discard, res.Body); err != nil || res.ContentLength > 0 {
			t.Fatalf("%s: expected an empty notification response", step)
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
		t.Fatalf("%s: expected one JSON response object", step)
	}
	if body["jsonrpc"] != nil {
		var id any
		if status == 200 {
			id = payload["id"]
		}
		if body["jsonrpc"] != "2.0" || body["id"] != id {
			t.Fatalf("%s: unexpected JSON-RPC version or response id", step)
		}
	}
	return body
}
