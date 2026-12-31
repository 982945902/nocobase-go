package cliclient

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func invocation(t *testing.T, options Options, code int, args ...string) (string, string) {
	t.Helper()
	var out, stderr bytes.Buffer
	options.Out, options.Err = &out, &stderr
	if options.In == nil {
		options.In = strings.NewReader("")
	}
	if status := Run(context.Background(), args, options); status != code {
		t.Fatalf("%v exited %d, want %d\nstdout: %s\nstderr: %s", args, status, code, out.String(), stderr.String())
	}
	return out.String(), stderr.String()
}

func writeResponse(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(data)
}

func publish(w http.ResponseWriter, commands []command, who identity, withheld ...withheld) {
	writeResponse(w, answer{Data: manifest{Version: 4, ETag: "test-etag", Identity: who, Commands: commands, Withheld: withheld}})
}

func testCommand(id, method, path string, params ...parameter) command {
	if params == nil {
		params = []parameter{}
	}
	return command{ID: id, Summary: "Test " + id, Method: method, Path: path, Parameters: params, Output: outputSpec{Kind: "data"}, Identities: []string{"person", "run"}}
}

func testOptions(t *testing.T, env map[string]string) Options {
	t.Helper()
	return Options{Home: t.TempDir(), Cwd: t.TempDir(), LookupEnv: func(name string) (string, bool) { value, ok := env[name]; return value, ok }}
}

func mustWrite(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
}

func envelopeValue(t *testing.T, raw, path string) any {
	t.Helper()
	var value any
	if err := decodeJSON([]byte(raw), &value); err != nil {
		t.Fatalf("invalid output: %s (%v)", raw, err)
	}
	return valueAt(value, path)
}

func TestManifestDiscoveryAndCommand(t *testing.T) {
	var requests, cached atomic.Int32
	position := 0
	cmd := testCommand("records:show", "GET", "/app/api/records/{id}",
		parameter{Name: "id", Field: "id", In: "path", Type: "string", Position: &position, Required: true},
		parameter{Name: "tag", Field: "tags", In: "query", Type: "string[]", Alias: "t"},
		parameter{Name: "archived", Field: "archived", In: "query", Type: "boolean"})
	cmd.Output = outputSpec{Kind: "list", Columns: []string{"owner.name", "url"}}
	details := testCommand("records:details", "GET", "/app/api/fields")
	longURL := "https://copy.example/invitations/" + strings.Repeat("a", 90)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "test-key" || r.Header.Get(clientHeader) != "cli" {
			t.Errorf("wrong auth headers: %v", r.Header)
		}
		switch r.URL.EscapedPath() {
		case "/app/api/cli/manifest":
			if r.Header.Get("If-None-Match") == `"test-etag"` {
				cached.Add(1)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			publish(w, []command{cmd, details}, identity{Kind: "person", UserID: "u1", DisplayName: "Test user"}, withheld{ID: "records:remove", Reason: "action", Action: "records/delete", Identities: []string{"person"}})
		case "/app/api/fields":
			_, _ = io.WriteString(w, `{"data":{"title":"First in the response","count":7}}`)
		case "/app/api/records/a%2Fb":
			requests.Add(1)
			if got := r.URL.Query()["tags"]; len(got) != 2 || got[0] != "one" || got[1] != "two" || r.URL.Query().Get("archived") != "false" {
				t.Errorf("wrong query: %s", r.URL.RawQuery)
			}
			writeResponse(w, answer{Data: []any{map[string]any{"owner": map[string]any{"name": "Ada"}, "url": longURL, "large": json.Number("9007199254740993")}}, Meta: map[string]any{"nextPageToken": "abc"}})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	env := map[string]string{"NOCOBASE_APP_SERVER": server.URL + "/app", "NOCOBASE_APP_API_KEY": "test-key"}
	options := testOptions(t, env)
	help, _ := invocation(t, options, 0, "records", "--help")
	if !strings.Contains(help, "records show") {
		t.Fatal(help)
	}
	result, _ := invocation(t, options, 0, "records:show", "a/b", "-t", "one", "--tag=two", "--no-archived", "--json")
	if !strings.Contains(result, "9007199254740993") || envelopeValue(t, result, "result.meta.nextPageToken") != "abc" {
		t.Fatal(result)
	}
	text, _ := invocation(t, options, 0, "records", "show", "a/b", "--tag", "one", "--tag", "two", "--archived=false")
	if !strings.Contains(text, "OWNER.NAME") || !strings.Contains(text, longURL) || !strings.Contains(text, "--page-token abc") {
		t.Fatal(text)
	}
	text, _ = invocation(t, options, 0, "records", "details")
	if text != "title  First in the response\ncount  7\n" {
		t.Fatal(text)
	}
	denied, _ := invocation(t, options, exitAuth, "records", "remove", "--json")
	if envelopeValue(t, denied, "error.code") != "ACTION_REQUIRED" || envelopeValue(t, denied, "error.details.action") != "records/delete" {
		t.Fatal(denied)
	}
	who, _ := invocation(t, options, 0, "whoami", "--missing", "--json")
	if envelopeValue(t, who, "result.source") != "env" || envelopeValue(t, who, "result.commands") != json.Number("2") || envelopeValue(t, who, "result.missing.length") != 1 {
		t.Fatal(who)
	}
	server.Close()
	docs, _ := invocation(t, options, 0, "docs", "records", "show", "--json")
	if envelopeValue(t, docs, "result.command.id") != "records:show" {
		t.Fatal(docs)
	}
	complete, _ := invocation(t, options, 0, "__complete", "--", "records", "s")
	if strings.TrimSpace(complete) != "show" {
		t.Fatal(complete)
	}
	invocation(t, options, exitNetwork, "records", "show", "a/b", "--json")
	if requests.Load() != 2 || cached.Load() != 5 {
		t.Fatalf("business calls=%d conditional manifest calls=%d", requests.Load(), cached.Load())
	}
}

func TestRunAndBridgeIdentity(t *testing.T) {
	var requestCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		switch r.URL.Path {
		case "/run-manifest":
			if r.Header.Get(runTokenHeader) != "run-key" || r.Header.Get("X-API-Key") != "" || r.Header.Get("Authorization") != "" {
				t.Error(r.Header)
			}
			publish(w, []command{}, identity{Kind: "run", RunID: "r1", UserID: "u1"})
		case "/api/cli/manifest":
			if r.Header.Get(runTokenHeader) != "" || r.Header.Get("X-API-Key") != "profile-key" || r.Header.Get("X-Nb-Agent-Session") != "session-id" {
				t.Error(r.Header)
			}
			publish(w, []command{}, identity{Kind: "person", UserID: "u2"})
		default:
			t.Errorf("unexpected %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	env := map[string]string{"NOCOBASE_APP_SERVER": "http://127.0.0.1:1", "NOCOBASE_APP_API_KEY": "env-key"}
	options := testOptions(t, env)
	if err := writeAtomic(filepath.Join(options.Home, "config.json"), profileConfig{Current: "chosen", Profiles: map[string]profileRecord{"chosen": {Server: server.URL, Auth: authRecord{Kind: "apiKey", Storage: "file", Key: "profile-key"}}}}); err != nil {
		t.Fatal(err)
	}
	credentials := filepath.Join(options.Cwd, "work", ".nocobase-app", "run.json")
	if err := writeAtomic(credentials, map[string]string{"server": server.URL, "token": "run-key", "runId": "r1", "expiresAt": "2099-01-01", "manifestUrl": "/run-manifest"}); err != nil {
		t.Fatal(err)
	}
	options.Cwd = filepath.Join(options.Cwd, "work", "child")
	out, _ := invocation(t, options, 0, "whoami", "--json")
	if envelopeValue(t, out, "result.source") != "run" || envelopeValue(t, out, "result.runId") != "r1" {
		t.Fatal(out)
	}
	env["NOCOBASE_APP_PROFILE"], env["NOCOBASE_APP_AGENT_SESSION"] = "chosen", "session-id"
	out, _ = invocation(t, options, 0, "whoami", "--json")
	if envelopeValue(t, out, "result.source") != "profile" || envelopeValue(t, out, "result.profile") != "chosen" {
		t.Fatal(out)
	}
	invocation(t, options, exitAuth, "whoami", "--profile", "another", "--json")
	delete(env, "NOCOBASE_APP_AGENT_SESSION")
	if err := os.Remove(credentials); err != nil {
		t.Fatal(err)
	}
	env[runCredentialsEnv] = credentials
	invocation(t, options, exitAuth, "whoami", "--json")
	if requestCount.Load() != 2 {
		t.Fatalf("unexpected HTTP calls: %d", requestCount.Load())
	}
}

func TestLoginDeviceAndProfiles(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /app/api/auth/device/code":
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["client_id"] != "nocobase-cli" {
				t.Errorf("device request: %v, %v", body, err)
			}
			writeResponse(w, map[string]any{"device_code": "device-test", "user_code": "USERTEST", "verification_uri": "/app/device", "expires_in": 5, "interval": 0})
		case "POST /app/api/auth/device/token":
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["device_code"] != "device-test" || body["grant_type"] != "urn:ietf:params:oauth:grant-type:device_code" {
				t.Errorf("token request: %v, %v", body, err)
			}
			writeResponse(w, map[string]string{"access_token": "device-bearer"})
		case "GET /app/api/cli/manifest":
			if r.Header.Get("Authorization") != "Bearer device-bearer" && r.Header.Get("X-API-Key") != "stdin-key" {
				t.Error(r.Header)
			}
			publish(w, []command{}, identity{Kind: "person", UserID: "u1", DisplayName: "Test user"})
		case "GET /app/api/auth/get-session":
			if r.Header.Get("Authorization") != "Bearer device-bearer" {
				t.Error(r.Header)
			}
			writeResponse(w, map[string]any{"session": map[string]string{"expiresAt": "2099-01-01T00:00:00Z"}})
		case "POST /app/api/auth/sign-out":
			if r.Header.Get("Authorization") != "Bearer device-bearer" {
				t.Error(r.Header)
			}
			writeResponse(w, map[string]bool{"success": true})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	options := testOptions(t, map[string]string{"NOCOBASE_APP_KEYCHAIN": "off"})
	out, stderr := invocation(t, options, 0, "login", "--server", server.URL+"/app", "--profile", "browser", "--no-browser", "--json")
	if envelopeValue(t, out, "result.method") != "browser" || !strings.Contains(stderr, "USERTEST") || strings.Contains(out+stderr, "device-bearer") {
		t.Fatal(out, stderr)
	}
	info, err := os.Stat(filepath.Join(options.Home, "config.json"))
	if err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0600) {
		t.Fatalf("profile file mode: %v (%v)", info, err)
	}
	out, _ = invocation(t, options, 0, "whoami", "--json")
	if envelopeValue(t, out, "result.expiresAt") != "2099-01-01T00:00:00.000Z" {
		t.Fatal(out)
	}
	options.In = strings.NewReader("stdin-key\n")
	invocation(t, options, 0, "login", "--server", server.URL+"/app", "--profile", "ci", "--api-key-stdin", "--json")
	out, _ = invocation(t, options, 0, "profile", "list", "--json")
	if envelopeValue(t, out, "result.profiles.length") != 2 || strings.Contains(out, "stdin-key") {
		t.Fatal(out)
	}
	invocation(t, options, 0, "profile", "use", "browser")
	out, _ = invocation(t, options, 0, "logout", "--dry-run", "--json")
	if envelopeValue(t, out, "status") != "success-noop" {
		t.Fatal(out)
	}
	out, _ = invocation(t, options, 0, "logout", "--json")
	if envelopeValue(t, out, "result.revoked") != true {
		t.Fatal(out)
	}
	out, _ = invocation(t, options, 0, "whoami", "--json")
	if envelopeValue(t, out, "result.profile") != "ci" {
		t.Fatal(out)
	}
}

func TestOperationKeyAndReadBinding(t *testing.T) {
	var operations, bindings atomic.Int32
	op := testCommand("item:write", "POST", "/api/write", parameter{Name: "value", Field: "value", In: "body", Type: "json", Required: true})
	op.Body = &bodySpec{Media: "application/json", File: "file"}
	op.Idempotency = &operationSpec{Header: "Idempotency-Key", Flag: "operation-key", MinLength: 1}
	op.Confirm = "Apply changes?"
	position := 0
	binding := testCommand("item:decide", "PATCH", "/api/decide/{id}", parameter{Name: "id", Field: "id", In: "path", Type: "string", Position: &position, Required: true})
	binding.ReadBinding = &bindingSpec{Path: "/api/read/{id}", Params: map[string]string{"id": "id"}, ResponseField: "data.revision", BodyField: "expectedRevision"}
	binding.Body = &bodySpec{Media: "application/json"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/api/cli/manifest":
			publish(w, []command{op, binding}, identity{Kind: "person"})
		case "/api/write":
			operations.Add(1)
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["extra"] != "from-file" || body["value"] != "replace" {
				t.Errorf("incorrect body %v: %v", body, err)
			}
			switch r.Header.Get("Idempotency-Key") {
			case "first-key":
				writeResponse(w, answer{Data: true})
			case "error-key":
				w.WriteHeader(http.StatusConflict)
				writeResponse(w, map[string]any{"error": map[string]any{"status": "ABORTED", "reason": "OPERATION_CONFLICT", "message": "Conflict", "metadata": map[string]any{"suggestions": []map[string]string{{"message": "Read first."}}}}})
			case "redirect-key":
				http.Redirect(w, r, "/never", http.StatusTemporaryRedirect)
			default:
				key := r.Header.Get("Idempotency-Key")
				if !regexp.MustCompile(`^[0-9]{13}\.[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(key) {
					t.Errorf("unexpected operation key: %q", key)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				writeResponse(w, answer{Data: key})
			}
		case "/api/read/a%2Fb":
			bindings.Add(1)
			writeResponse(w, answer{Data: map[string]int{"revision": 7}})
		case "/api/decide/a%2Fb":
			var body map[string]int
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["expectedRevision"] != 7 {
				t.Errorf("wrong revision: %v (%v)", body, err)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	options := testOptions(t, map[string]string{"NOCOBASE_APP_SERVER": server.URL, "NOCOBASE_APP_API_KEY": "key"})
	mustWrite(t, filepath.Join(options.Cwd, "body.json"), `{"value":"before","extra":"from-file"}`)
	out, _ := invocation(t, options, 0, "item", "write", "--file", "body.json", "--dry-run", "--json")
	if envelopeValue(t, out, "result.meta.requestStatus") != "not-sent" || operations.Load() != 0 {
		t.Fatal(out)
	}
	out, _ = invocation(t, options, exitValidation, "item", "write", "--file", "body.json", "--json")
	if envelopeValue(t, out, "error.code") != "CONFIRMATION_REQUIRED" || operations.Load() != 0 {
		t.Fatal(out)
	}
	args := []string{"item", "write", "--file", "body.json", "--value", `"replace"`, "--yes", "--json", "--operation-key"}
	out, stderr := invocation(t, options, 0, append(args, "first-key")...)
	if envelopeValue(t, out, "result.meta.operationKey") != "first-key" || !strings.Contains(stderr, "Operation key: first-key") {
		t.Fatal(out, stderr)
	}
	out, _ = invocation(t, options, exitConflict, append(args, "error-key")...)
	if envelopeValue(t, out, "error.details.requestStatus") != "responded" || envelopeValue(t, out, "error.suggestions.length") != 1 {
		t.Fatal(out)
	}
	out, _ = invocation(t, options, exitGeneral, append(args, "redirect-key")...)
	if envelopeValue(t, out, "error.details.requestStatus") != "unknown" || operations.Load() != 3 {
		t.Fatal(out)
	}
	out, stderr = invocation(t, options, 0, args[:len(args)-1]...)
	key := envelopeValue(t, out, "result.meta.operationKey")
	if key != envelopeValue(t, out, "result.data") || !strings.Contains(stderr, "Operation key: "+textOf(key)) {
		t.Fatal(out, stderr)
	}
	invocation(t, options, 0, "item", "decide", "a/b", "--json")
	if bindings.Load() != 1 {
		t.Fatal("expected one read binding request")
	}
}

func TestFileTransportAndDownload(t *testing.T) {
	var ticketCalls, deleted atomic.Int32
	var uploadServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ticketCalls.Add(1)
		data, _ := io.ReadAll(r.Body)
		if r.Method != "PUT" || r.Header.Get("Authorization") != "ticket-key" || r.Header.Get("X-API-Key") != "" || r.Header.Get(clientHeader) != "" || string(data) != "attachment" {
			t.Errorf("unexpected ticket request: %s %v %q", r.Method, r.Header, data)
		}
		writeResponse(w, answer{Data: "ticket uploaded"})
	}))
	defer uploadServer.Close()
	multi := testCommand("files:add", "POST", "/api/add", parameter{Name: "asset", Field: "related", In: "file", Type: "string", Required: true, Upload: &uploadSpec{Method: "POST", Path: "/api/blob", Part: "upload"}}, parameter{Name: "binary", Field: "binary", In: "body", Type: "string", Binary: true})
	multi.Body = &bodySpec{Media: "multipart/form-data"}
	ticket := testCommand("files:ticket", "POST", "/api/ticket", parameter{Name: "file", Field: "name", In: "file", Type: "string", Ticket: &ticketSpec{MaxBytes: 500, Optional: true}})
	ticket.Body = &bodySpec{Media: "application/json"}
	download := testCommand("files:download", "GET", "/api/download")
	download.Output.Kind = "download"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/cli/manifest":
			publish(w, []command{multi, ticket, download}, identity{Kind: "person"})
		case "POST /api/blob", "POST /api/add":
			if r.ContentLength < 1 {
				t.Error("missing multipart Content-Length")
			}
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Errorf("multipart: %v", err)
				w.WriteHeader(400)
				return
			}
			part := "upload"
			if r.URL.Path == "/api/add" {
				part = "binary"
			}
			file, header, err := r.FormFile(part)
			if err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			data, _ := io.ReadAll(file)
			file.Close()
			if header.Filename != "input.txt" || string(data) != "attachment" {
				t.Errorf("wrong parts: %s %s", header.Filename, data)
			}
			if part == "upload" {
				writeResponse(w, answer{Data: map[string]string{"id": "file-id"}})
			} else {
				if r.FormValue("related") != "file-id" {
					t.Error("missing uploaded file ID")
				}
				w.WriteHeader(http.StatusConflict)
			}
		case "DELETE /api/blob/file-id":
			deleted.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case "POST /api/ticket":
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["name"] != "input.txt" {
				t.Errorf("ticket body %v %v", body, err)
			}
			writeResponse(w, answer{Data: map[string]any{"url": uploadServer.URL, "method": "PUT", "headers": map[string]string{"Authorization": "ticket-key"}}})
		case "GET /api/download":
			w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''..%2Fexport.txt")
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = io.WriteString(w, "export data")
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	options := testOptions(t, map[string]string{"NOCOBASE_APP_SERVER": server.URL, "NOCOBASE_APP_API_KEY": "key"})
	mustWrite(t, filepath.Join(options.Cwd, "input.txt"), "attachment")
	invocation(t, options, exitConflict, "files", "add", "--asset", "input.txt", "--binary", "input.txt", "--json")
	if deleted.Load() != 1 {
		t.Fatal("failed command did not clean up the pre-upload")
	}
	out, _ := invocation(t, options, 0, "files", "ticket", "--file", "input.txt", "--json")
	if envelopeValue(t, out, "result.data") != "ticket uploaded" || ticketCalls.Load() != 1 {
		t.Fatal(out)
	}
	mustWrite(t, filepath.Join(options.Cwd, "export.txt"), "previous")
	out, _ = invocation(t, options, 0, "files", "download", "--json")
	file := filepath.Join(options.Cwd, "export (2).txt")
	data, err := os.ReadFile(file)
	if err != nil || string(data) != "export data" || envelopeValue(t, out, "result.data.path") != file {
		t.Fatalf("download: %s %v %s", data, err, out)
	}
	original, _ := os.ReadFile(filepath.Join(options.Cwd, "export.txt"))
	if string(original) != "previous" {
		t.Fatal("download overwrote the existing file")
	}
}

func TestChangedFilesAndArgumentDefaults(t *testing.T) {
	var calls atomic.Int32
	cmd := testCommand("knowledge:sync", "POST", "/api/sync",
		parameter{Name: "changed", Field: "files", In: "body", Type: "boolean", Changed: &changedSpec{Dir: "knowledge", Manifest: ".manifest.json", MaxBytes: 100, MaxFiles: 2, Accept: []string{".md"}}},
		parameter{Name: "repo", Field: "repo", In: "body", Type: "string", Required: true, Env: []json.RawMessage{json.RawMessage(`{"file":"BUILD_EVENT","path":"repository.name"}`)}},
		parameter{Name: "token-name", Field: "variable", In: "body", Type: "string"},
		parameter{Name: "secret", Field: "secret", In: "body", Type: "string", FromEnv: "variable"},
		parameter{Name: "message", Field: "message", In: "body", Type: "string", ContentFile: true, ContentFileNonEmpty: true})
	cmd.Body = &bodySpec{Media: "application/json", File: "file"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/cli/manifest" {
			publish(w, []command{cmd}, identity{Kind: "person"})
			return
		}
		calls.Add(1)
		reader, err := r.MultipartReader()
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		got := make(map[string]string)
		for {
			part, err := reader.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Error(err)
				return
			}
			raw, err := io.ReadAll(part)
			if err != nil {
				t.Error(err)
				return
			}
			got[part.FormName()] = string(raw)
			if part.FormName() == "files" && !strings.Contains(part.Header.Get("Content-Disposition"), `filename="nested/changed.md"`) {
				t.Errorf("missing relative file name: %s", part.Header)
			}
		}
		if got["files"] != "changed bytes" || got["repo"] != "env-repo" || got["message"] != "line one\nline two\n" || got["secret"] != "request-only" {
			t.Errorf("incorrect multipart body fields")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	options := testOptions(t, map[string]string{"NOCOBASE_APP_SERVER": server.URL, "NOCOBASE_APP_API_KEY": "key", "BUILD_EVENT": "event.json", "TEST_INPUT": "request-only"})
	root := filepath.Join(options.Cwd, "knowledge")
	if err := os.MkdirAll(filepath.Join(root, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, "unchanged.md"), "known")
	mustWrite(t, filepath.Join(root, "nested", "changed.md"), "changed bytes")
	mustWrite(t, filepath.Join(root, "ignored.txt"), "ignored")
	if err := writeAtomic(filepath.Join(root, ".manifest.json"), []map[string]string{{"path": "unchanged.md", "hash": hashText("known")}}); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(options.Cwd, "event.json"), `{"repository":{"name":"env-repo"}}`)
	mustWrite(t, filepath.Join(options.Cwd, "message.txt"), "line one\nline two\n")
	out, stderr := invocation(t, options, 0, "knowledge", "sync", "--changed", "--token-name", "TEST_INPUT", "--from-env", "--message-file", "message.txt", "--json")
	if calls.Load() != 1 || strings.Contains(out+stderr, "request-only") {
		t.Fatal(out, stderr)
	}
	out, _ = invocation(t, options, exitValidation, "knowledge", "sync", "--dry-run", "--json")
	if envelopeValue(t, out, "error.code") != "DRY_RUN_UNSUPPORTED" || calls.Load() != 1 {
		t.Fatal(out)
	}
}
