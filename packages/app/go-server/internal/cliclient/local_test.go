package cliclient

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type archiveTestEntry struct{ name, body string }

func localTestArchive(t *testing.T, entries ...archiveTestEntry) []byte {
	t.Helper()
	var result bytes.Buffer
	zip := gzip.NewWriter(&result)
	archive := tar.NewWriter(zip)
	for _, entry := range entries {
		if err := archive.WriteHeader(&tar.Header{Name: entry.name, Mode: 0600, Size: int64(len(entry.body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := archive.Write([]byte(entry.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(archive.Close(), zip.Close()); err != nil {
		t.Fatal(err)
	}
	return result.Bytes()
}

func privateCLITestDir(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func TestLocalLogTimelineSortRedactAndFilter(t *testing.T) {
	options := testOptions(t, nil)
	bundle := localTestArchive(t,
		archiveTestEntry{"z/runner.log", `{"time":"2025-01-01T03:00:00Z","level":"error","requestId":"keep","apiKey":"private-value"}` + "\nbad line\n"},
		archiveTestEntry{"a/server.jsonl", `{"time":"2025-01-01T01:00:00Z","level":"info","requestId":"keep","msg":"start"}` + "\n" + `{"time":"2025-01-01T00:00:00Z","level":"warn","requestId":"ignore"}` + "\n"})
	if err := os.WriteFile(filepath.Join(options.Cwd, "logs.tar.gz"), bundle, 0600); err != nil {
		t.Fatal(err)
	}
	out, _ := invocation(t, options, 0, "logs", "timeline", "logs.tar.gz", "--level", "info", "--request-id", "keep", "--out", "timeline.jsonl", "--json")
	if fmt.Sprint(envelopeValue(t, out, "result.data.entries")) != "2" || fmt.Sprint(envelopeValue(t, out, "result.data.omitted")) != "1" {
		t.Fatal(out)
	}
	actual, err := os.ReadFile(filepath.Join(options.Cwd, "timeline.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(actual)), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "a/server.jsonl") || !strings.Contains(lines[1], "z/runner.log") || strings.Contains(lines[1], "private-value") {
		t.Fatal(string(actual))
	}
	invocation(t, options, exitValidation, "logs", "timeline", "logs.tar.gz", "--out", "timeline.jsonl", "--json")
}

func TestLogsExportThroughSwagger(t *testing.T) {
	bundle := localTestArchive(t, archiveTestEntry{"manifest.json", `{"sources":[{"name":"app","status":"complete","bytes":4}]}`})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "private-key" {
			t.Error("missing export credentials")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /sub/api/swagger":
			writeResponse(w, map[string]any{"paths": map[string]any{"/api/logs:export": map[string]any{"post": map[string]any{"operationId": "logsExport"}}}})
		case "POST /sub/api/logs:export":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["appLog"] != true || body["requestLog"] != false || body["exportId"] == nil {
				t.Errorf("unexpected export request %v (%v)", body, err)
			}
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(bundle)
		default:
			t.Errorf("unexpected endpoint %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	options := testOptions(t, map[string]string{"NOCOBASE_APP_SERVER": server.URL + "/sub", "NOCOBASE_APP_API_KEY": "private-key"})
	invocation(t, options, 0, "logs", "export", "--days", "2", "--out", "logs.tar.gz", "--app-log", "--json")
	raw, err := os.ReadFile(filepath.Join(options.Cwd, "logs.tar.gz"))
	if err != nil || !bytes.Equal(raw, bundle) {
		t.Fatalf("export contents changed: %v", err)
	}
}

func TestBrandedSkillInstallAndOutdatedStatus(t *testing.T) {
	root := privateCLITestDir(t)
	options := testOptions(t, nil)
	options.Home, options.UserHome, options.PackageRoot = filepath.Join(root, "state"), filepath.Join(root, "user"), filepath.Join(root, "pkg")
	options.Bin, options.SourceBin, options.Version = "example-app", "nocobase-app", "1.0.0"
	source := filepath.Join(options.PackageRoot, "skills", "nocobase-app-cli")
	if err := os.MkdirAll(source, 0700); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(source, "SKILL.md"), "name: nocobase-app-cli\nRun nocobase-app with NOCOBASE_APP_PROFILE.\n")
	destination := filepath.Join(options.UserHome, ".agents", "skills", "example-app-cli", "SKILL.md")
	invocation(t, options, 0, "skills", "install", "--tool", "codex", "--dry-run", "--json")
	if _, err := os.Stat(destination); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry run wrote a skill: %v", err)
	}
	invocation(t, options, 0, "skills", "install", "--tool", "codex", "--json")
	data, err := os.ReadFile(destination)
	if err != nil || string(data) != "name: example-app-cli\nRun example-app with EXAMPLE_APP_PROFILE.\n" {
		t.Fatalf("unexpected Skill %s (%v)", data, err)
	}
	mustWrite(t, destination, "local edits\n")
	out, _ := invocation(t, options, 0, "skills", "status", "--tool", "codex", "--json")
	targets, _ := envelopeValue(t, out, "result.data.targets").([]any)
	if len(targets) != 1 || valueAt(targets[0], "upToDate") != false || valueAt(targets[0], "registered") != true {
		t.Fatal(out)
	}
	if data, err = os.ReadFile(destination); err != nil || string(data) != "local edits\n" {
		t.Fatalf("status altered modified Skill: %s (%v)", data, err)
	}
}

func TestNativeUpdateRejectsArchiveAndRenamesSameVersion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test installation needs symlink privileges")
	}
	root := privateCLITestDir(t)
	version := filepath.Join(root, "install", "versions", "1.0.0")
	prefix := filepath.Dir(filepath.Dir(version))
	if err := os.MkdirAll(filepath.Join(version, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	current := filepath.Join(prefix, "current")
	if err := os.Symlink("versions/1.0.0", current); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(version, "bin", "nocobase-app"), "old executable")
	if err := writeAtomic(filepath.Join(prefix, "install.json"), map[string]string{"mode": "cli", "binLink": filepath.Join(root, "nocobase-app")}); err != nil {
		t.Fatal(err)
	}
	archive := localTestArchive(t, archiveTestEntry{"nocobase-app/bin/nocobase-app", "#!/bin/sh\nexit 0\n"})
	var latest, brand string
	var resolutions atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "key" {
			t.Error("missing distribution credentials")
		}
		switch {
		case strings.HasPrefix(r.URL.Path, "/studio"+distBase+"/products/nocobase-app/targets/"):
			resolutions.Add(1)
			writeResponse(w, map[string]any{"data": map[string]any{"version": latest, "product": "nocobase-app", "url": distBase + "/archive", "sha256": fmt.Sprintf("%x", sha256.Sum256(archive)), "size": len(archive)}})
		case r.URL.Path == "/studio/api/cli/manifest":
			publish(w, []command{testCommand("items:list", "GET", "/studio/api/items")}, identity{Kind: "person"})
		case r.URL.Path == "/studio/api/items":
			writeResponse(w, map[string]any{"data": []any{}})
		case r.URL.Path == "/studio"+distBase+"/archive":
			_, _ = w.Write(archive)
		case r.URL.Path == "/studio/api/agents/cli/info":
			writeResponse(w, map[string]any{"data": map[string]any{"bin": brand, "displayName": "NocoBase", "envPrefix": "NOCOBASE_APP"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	options := testOptions(t, map[string]string{"NOCOBASE_APP_SERVER": server.URL + "/studio", "NOCOBASE_APP_API_KEY": "key"})
	options.PackageRoot, options.UserHome, options.SourceBin = version, filepath.Join(root, "user"), "nocobase-app"
	options.Home = filepath.Join(root, "state")
	latest, brand = "2.0.0", "nocobase-app"
	for range 2 {
		out, notice := invocation(t, options, 0, "items", "list", "--json")
		if envelopeValue(t, out, "ok") != true || !strings.Contains(notice, "A newer nocobase-app (2.0.0) is available") {
			t.Fatalf("missing update notice or command result: %s %s", out, notice)
		}
	}
	if resolutions.Load() != 1 {
		t.Fatalf("update notice did not reuse its cached release: %d requests", resolutions.Load())
	}
	invocation(t, options, 0, "update", "--check", "--json")
	invocation(t, options, exitGeneral, "update", "--json")
	if link, err := os.Readlink(current); err != nil || link != "versions/1.0.0" {
		t.Fatalf("rejected archive activated: %s (%v)", link, err)
	}
	latest, brand = "1.0.0", "example-app"
	out, _ := invocation(t, options, 0, "update", "--json")
	if envelopeValue(t, out, "result.renamed.to") != "example-app" {
		t.Fatal(out)
	}
	if data, err := os.ReadFile(filepath.Join(root, "example-app")); err != nil || string(data) != "old executable" {
		t.Fatalf("new command broken: %s (%v)", data, err)
	}
	usage, _ := invocation(t, options, 0, "--help")
	if !strings.Contains(usage, "Usage: example-app ") {
		t.Fatal(usage)
	}
}

func TestACPWarmsDiscoveryAndClaimsBeforePrompt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test adapter uses a POSIX shell")
	}
	root := privateCLITestDir(t)
	program := filepath.Join(root, "cursor-agent")
	script := `#!/bin/sh
while IFS= read -r message; do
  case "$message" in
    *'"method":"initialize"'*) printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentInfo":{"name":"test-agent"}}}' ;;
    *'"method":"session/new"'*)
      printf 'opened\n' >> opens
      printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"sessionId":"native-session","modes":{"currentModeId":"default","availableModes":[{"id":"default","name":"Default"}]}}}' ;;
    *'"method":"session/prompt"'*)
      printf '%s\n' "$message" > prompt
      printf '%s\n' '{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}' ;;
  esac
done
`
	if err := os.WriteFile(program, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	study := filepath.Join(root, "skills", studioSkill)
	if err := os.MkdirAll(study, 0700); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(study, "SKILL.md"), "Private Studio instructions")
	var polls atomic.Int32
	var replied, prompted, ended atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		var data any = map[string]any{}
		switch r.URL.Path {
		case bridgeRoute + "register":
			data = map[string]any{"computerId": "computer", "key": "key"}
		case bridgeRoute + "poll":
			commands := []any{}
			if ended.Load() {
				http.NotFound(w, r)
				return
			}
			if polls.Add(1) == 1 {
				commands = append(commands, map[string]any{"type": "discoverChoices", "requestId": "choices", "sessionId": "session", "agentId": "cursor", "cwd": root, "settings": map[string]any{}})
			} else if replied.Load() && prompted.CompareAndSwap(false, true) {
				commands = append(commands, map[string]any{"type": "prompt", "session": acpTestTarget("session", "cursor", root), "promptId": "prompt", "seq": 1, "content": []any{map[string]any{"type": "text", "text": "hello"}}})
			}
			data = map[string]any{"commands": commands}
		case bridgeRoute + "reply":
			if valueAt(body, "discovery.status") != "available" {
				t.Errorf("unexpected ACP discovery reply: %v", body)
			}
			replied.Store(true)
		case bridgeRoute + "claim":
			if _, err := os.Stat(filepath.Join(root, "prompt")); !errors.Is(err, os.ErrNotExist) || body["promptId"] != "prompt" {
				t.Error("the agent received a prompt before it was claimed")
			}
			data = map[string]any{"execute": true}
		case bridgeRoute + "report":
			for _, event := range acpArray(body["events"]) {
				if valueAt(event, "kind") == "turnEnded" {
					if valueAt(event, "stopReason") != "end_turn" {
						t.Errorf("unexpected ACP outcome: %v", event)
					}
					ended.Store(true)
				}
			}
			data = map[string]any{"open": true}
		default:
			t.Errorf("unexpected bridge route: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		writeResponse(w, map[string]any{"data": data})
	}))
	defer server.Close()
	options := testOptions(t, map[string]string{"PATH": root})
	options.UserHome, options.Home, options.PackageRoot = root, filepath.Join(root, "state"), root
	var stdout, stderr bytes.Buffer
	options.Out, options.Err = &stdout, &stderr
	if err := writeAtomic(filepath.Join(options.Home, "config.json"), profileConfig{Current: "test", Profiles: map[string]profileRecord{"test": {Server: server.URL, Auth: authRecord{Kind: "apiKey", Storage: "file", Key: "profile-key"}}}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if code := Run(ctx, []string{"acp", "start", "--service", "--root", root}, options); code != 0 || !ended.Load() {
		t.Fatalf("ACP did not end its turn (%d)\n%s\n%s", code, &stdout, &stderr)
	}
	if opened, err := os.ReadFile(filepath.Join(root, "opens")); err != nil || string(opened) != "opened\n" {
		t.Fatalf("ACP did not reuse the warm agent: %q (%v)", opened, err)
	}
	if prompt, err := os.ReadFile(filepath.Join(root, "prompt")); err != nil || !strings.Contains(string(prompt), "Private Studio instructions") {
		t.Fatalf("ACP omitted the packaged instructions: %v", err)
	}
}

func acpTestTarget(id, agent, cwd string) map[string]any {
	return map[string]any{"id": id, "agentId": agent, "cwd": cwd, "acpSessionId": nil, "settings": map[string]any{}}
}

// ACP traffic stays on in-process pipes so tests can control both ends and use a virtual clock.
func acpTestPipe(t *testing.T, s *bridgeSession, allowAll bool) (*acpProcess, func(string), func() acpWire) {
	t.Helper()
	incoming, agentOut := io.Pipe()
	agentIn, outgoing := io.Pipe()
	proc := &acpProcess{input: outgoing, done: make(chan struct{}), pending: map[float64]chan acpWire{}, onMessage: s.handle, allowAll: allowAll}
	proc.cancel = func() { _ = agentOut.Close() }
	go func() {
		defer close(proc.done)
		proc.read(incoming)
	}()
	t.Cleanup(func() {
		_ = agentIn.Close()
		proc.stop()
	})
	write := func(message string) {
		t.Helper()
		if _, err := io.WriteString(agentOut, message+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	decoder := json.NewDecoder(agentIn)
	read := func() acpWire {
		t.Helper()
		var message acpWire
		if err := decoder.Decode(&message); err != nil {
			t.Fatal(err)
		}
		return message
	}
	return proc, write, read
}

func acpTestPermission(t *testing.T, msg acpWire, id, outcome, option string) {
	t.Helper()
	var result map[string]any
	if json.Unmarshal(msg.Result, &result) != nil || string(msg.ID) != id || valueAt(result, "outcome.outcome") != outcome || textOf(valueAt(result, "outcome.optionId")) != option {
		t.Fatalf("permission %s did not return %s %s", id, outcome, option)
	}
}

func acpTestNoEvent(t *testing.T, s *bridgeSession) {
	t.Helper()
	synctest.Wait()
	select {
	case event := <-s.events:
		t.Fatalf("unexpected bridge event: %v", event["kind"])
	default:
	}
}

func TestACPInProcessPermissionDeadline(t *testing.T) {
	for _, test := range []struct{ name, extra, outcome, option string }{
		{"rejectOnce", `,{"optionId":"no","name":"Reject once","kind":"reject_once"}`, "selected", "no"},
		{"noRejectOnce", `,{"optionId":"never","name":"Reject always","kind":"reject_always"}`, "cancelled", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := &acpBridge{ctx: context.Background()}
				s := b.newSession("session")
				defer s.cancel()
				s.reporting.Store(true)
				_, write, read := acpTestPipe(t, s, false)
				write(`{"jsonrpc":"2.0","id":"timeout","method":"session/request_permission","params":{"options":[{"optionId":"yes","name":"Allow once","kind":"allow_once"}` + test.extra + `]}}`)
				asked := <-s.events
				if asked["kind"] != "permissionRequested" {
					t.Fatal("expected a permission request")
				}
				time.Sleep(30*time.Minute - time.Nanosecond)
				acpTestNoEvent(t, s)
				time.Sleep(time.Nanosecond)
				resolved := <-s.events
				if resolved["kind"] != "permissionResolved" || resolved["requestId"] != asked["requestId"] || resolved["optionId"] != nil || resolved["reason"] != "timedOut" {
					t.Fatal("expected the original permission to time out")
				}
				acpTestPermission(t, read(), `"timeout"`, test.outcome, test.option)
				s.answerPermission(textOf(asked["requestId"]), "yes")
				acpTestNoEvent(t, s)
			})
		})
	}
}

func TestACPInProcessPermissionPolicy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &acpBridge{ctx: context.Background()}
		s := b.newSession("session")
		defer s.cancel()
		s.reporting.Store(true)
		_, write, read := acpTestPipe(t, s, true)
		const request = `{"jsonrpc":"2.0","id":"auto","method":"session/request_permission","params":{"options":[{"optionId":"once","name":"Allow once","kind":"allow_once"},{"optionId":"always","name":"Allow always","kind":"allow_always"}]}}`
		s.discovering.Store(true)
		write(request)
		acpTestPermission(t, read(), `"auto"`, "cancelled", "")
		s.discovering.Store(false)
		write(request)
		acpTestPermission(t, read(), `"auto"`, "selected", "always")
		acpTestNoEvent(t, s)
	})
}

func TestACPInProcessPermissionCorrelation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &acpBridge{ctx: context.Background(), sessions: map[string]*bridgeSession{}}
		s := b.newSession("session")
		defer s.cancel()
		b.sessions[s.id] = s
		s.reporting.Store(true)
		proc, write, read := acpTestPipe(t, s, false)
		result := make(chan string, 1)
		go func() {
			answer, err := proc.call(s.ctx, "session/prompt", map[string]any{"sessionId": "native"})
			if err != nil {
				result <- err.Error()
				return
			}
			result <- textOf(answer["stopReason"])
		}()
		if prompt := read(); prompt.Method != "session/prompt" || string(prompt.ID) != "1" {
			t.Fatal("expected outgoing numeric prompt ID 1")
		}
		ask := func(id string) {
			write(`{"jsonrpc":"2.0","id":` + id + `,"method":"session/request_permission","params":{"options":[{"optionId":"yes","name":"Allow once","kind":"allow_once"}]}}`)
		}
		ask(`"1"`)
		first := <-s.events
		ask(`1`)
		second := <-s.events
		if first["requestId"] == second["requestId"] {
			t.Fatal("concurrent permissions reused a bridge request ID")
		}
		target := acpTestTarget(s.id, "cursor", "/work")
		answer := func(request, option any) {
			b.dispatch(map[string]any{"type": "permission", "session": target, "requestId": request, "optionId": option})
		}
		b.dispatch(map[string]any{"type": "permission", "session": target, "requestId": second["requestId"]})
		answer(second["requestId"], true)
		answer("unknown", "yes")
		answer(second["requestId"], "yes")
		acpTestPermission(t, read(), "1", "selected", "yes")
		answer(second["requestId"], nil)
		answer(first["requestId"], "unoffered")
		acpTestPermission(t, read(), `"1"`, "cancelled", "")
		ask(`"decline"`)
		answer((<-s.events)["requestId"], nil)
		acpTestPermission(t, read(), `"decline"`, "cancelled", "")
		write(`{"jsonrpc":"2.0","id":1}`)
		write(`{"jsonrpc":"2.0","id":1,"result":{},"error":{"code":-32603,"message":"ambiguous"}}`)
		write(`{"jsonrpc":"2.0","id":"1","result":{"stopReason":"wrong_type"}}`)
		write(`{"jsonrpc":"2.0","id":2,"result":{"stopReason":"wrong_id"}}`)
		write(`{"jsonrpc":"2.0","id":1.0,"result":{"stopReason":"end_turn"}}`)
		if stop := <-result; stop != "end_turn" {
			t.Fatalf("wrong response completed the prompt: %s", stop)
		}
		acpTestNoEvent(t, s)
	})
}

type acpTestTransport func(*http.Request) (*http.Response, error)

func (transport acpTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func TestACPInProcessCancelTurn(t *testing.T) {
	for _, phase := range []string{"claiming", "running"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, stop := context.WithCancel(context.Background())
				defer stop()
				server, err := url.Parse("http://bridge.invalid")
				if err != nil {
					t.Fatal(err)
				}
				claims := make(chan string, 1)
				withdrawals := make(chan string, 1)
				release := make(chan struct{})
				transport := acpTestTransport(func(req *http.Request) (*http.Response, error) {
					var claim map[string]any
					if err := json.NewDecoder(req.Body).Decode(&claim); err != nil {
						return nil, err
					}
					id := textOf(claim["promptId"])
					switch req.URL.Path {
					case bridgeRoute + "withdrawn":
						withdrawals <- id
					case bridgeRoute + "claim":
						claims <- id
						if id == "first" && phase == "claiming" {
							select {
							case <-release:
							case <-ctx.Done():
								return nil, ctx.Err()
							}
						}
					default:
						return nil, errors.New("unexpected bridge route")
					}
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"data":{"execute":true}}`))}, nil
				})
				b := &acpBridge{ctx: ctx, session: &session{server: server}, c: &client{Options: Options{HTTPClient: &http.Client{Transport: transport}}}, sessions: map[string]*bridgeSession{}}
				s := b.newSession("session")
				s.reporting.Store(true)
				b.sessions[s.id] = s
				proc, write, read := acpTestPipe(t, s, false)
				s.proc, s.acpID = proc, "native"
				b.task(s.work)
				target := acpTestTarget(s.id, skillTools[0], "/work")
				prompt := func(id, seq string) {
					b.dispatch(map[string]any{"type": "prompt", "session": target, "promptId": id, "seq": json.Number(seq), "content": []any{map[string]any{"type": "text", "text": id}}})
				}
				expectEvent := func(kind, id, reason string) {
					t.Helper()
					event := <-s.events
					if event["kind"] != kind || (id != "" && event["promptId"] != id) || (reason != "" && event["stopReason"] != reason) {
						t.Fatalf("expected %s for %s, got %v", kind, id, event["kind"])
					}
				}
				b.dispatch(map[string]any{"type": "prompt", "session": target, "promptId": "legacy", "content": []any{map[string]any{"type": "text", "text": "legacy"}}})
				expectEvent("notice", "", "")
				expectEvent("turnEnded", "legacy", "cancelled")
				prompt("first", "1")
				if <-claims != "first" {
					t.Fatal("the first prompt was not claimed")
				}
				if phase == "running" {
					expectEvent("turnStarted", "first", "")
					if read().Method != "session/prompt" {
						t.Fatal("the running turn did not reach the agent")
					}
					write(`{"jsonrpc":"2.0","id":"ask","method":"session/request_permission","params":{"options":[]}}`)
					expectEvent("permissionRequested", "", "")
				}
				prompt("queued", "2")
				prompt("withdrawn", "3")
				b.dispatch(map[string]any{"type": "withdrawPrompt", "sessionId": s.id, "promptId": "withdrawn", "seq": json.Number("3")})
				if <-withdrawals != "withdrawn" {
					t.Fatal("expected acknowledgement for the withdrawn prompt")
				}
				b.dispatch(map[string]any{"type": "cancel", "session": target})
				if phase == "claiming" {
					expectEvent("turnEnded", "first", "cancelled")
					expectEvent("turnEnded", "queued", "cancelled")
					close(release)
				} else {
					expectEvent("turnEnded", "queued", "cancelled")
					expectEvent("permissionResolved", "", "")
					for _, message := range []acpWire{read(), read()} {
						if message.Method == "session/cancel" {
							if message.Params["sessionId"] != "native" || len(message.ID) != 0 {
								t.Fatal("incorrect cancellation notification")
							}
						} else {
							acpTestPermission(t, message, `"ask"`, "cancelled", "")
						}
					}
					acpTestNoEvent(t, s)
					write(`{"jsonrpc":"2.0","id":1,"result":{"stopReason":"cancelled"}}`)
					expectEvent("turnEnded", "first", "cancelled")
				}
				prompt("queued", "2")
				prompt("withdrawn", "3")
				prompt("next", "4")
				if <-claims != "next" {
					t.Fatal("a cancelled prompt was claimed again")
				}
				expectEvent("turnStarted", "next", "")
				message := read()
				if message.Method != "session/prompt" || valueAt(acpArray(message.Params["prompt"])[0], "text") != "next" {
					t.Fatal("the next prompt did not run in the same session")
				}
				write(`{"jsonrpc":"2.0","id":` + string(message.ID) + `,"result":{"stopReason":"end_turn"}}`)
				expectEvent("turnEnded", "next", "end_turn")
				stop()
				b.wg.Wait()
			})
		})
	}
}

func TestACPInProcessSessionContinuation(t *testing.T) {
	for _, test := range []struct {
		name, method, sessionID string
		code                    int
	}{
		{"resume precedes load", "session/resume", "previous", 0},
		{"load suppresses replay", "session/load", "previous", 0},
		{"missing session starts new", "session/load", "new", -32002},
		{"other failure is returned", "session/load", "", -32603},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := &acpBridge{ctx: context.Background()}
				s := b.newSession("session")
				defer s.cancel()
				s.reporting.Store(true)
				proc, write, read := acpTestPipe(t, s, false)
				caps := map[string]any{"loadSession": true}
				if test.method == "session/resume" {
					caps["sessionCapabilities"] = map[string]any{"resume": map[string]any{}}
				}
				proc.initialized = map[string]any{"agentCapabilities": caps}
				result := make(chan error, 1)
				go func() {
					state, err := s.openNativeSession(s.ctx, proc, "/work", "previous", false)
					if textOf(state["sessionId"]) != test.sessionID {
						result <- errors.New("unexpected native session ID")
						return
					}
					result <- err
				}()
				message := read()
				if message.Method != test.method || message.Params["sessionId"] != "previous" || message.Params["cwd"] != "/work" {
					t.Fatal("incorrect continuation request")
				}
				if test.name == "load suppresses replay" {
					write(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"previous","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"history"}}}}`)
					acpTestNoEvent(t, s)
				}
				if test.code == 0 {
					write(`{"jsonrpc":"2.0","id":` + string(message.ID) + `,"result":{}}`)
				} else {
					write(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":%d,"message":"session error"}}`, message.ID, test.code))
					if test.code == -32002 {
						message = read()
						if message.Method != "session/new" || message.Params["sessionId"] != nil {
							t.Fatal("expected a fresh session without the previous ID")
						}
						write(`{"jsonrpc":"2.0","id":` + string(message.ID) + `,"result":{"sessionId":"new"}}`)
					}
				}
				err := <-result
				if test.sessionID == "" {
					var rpc *acpRPCError
					if !errors.As(err, &rpc) || rpc.Code != test.code {
						t.Fatal("expected the original ACP error")
					}
				} else if err != nil {
					t.Fatal(err)
				}
				acpTestNoEvent(t, s)
			})
		})
	}
}

func TestACPInProcessPromptValidation(t *testing.T) {
	for _, test := range []struct {
		name    string
		content map[string]any
		valid   bool
	}{
		{"text at UTF-16 limit", map[string]any{"type": "text", "text": strings.Repeat("😀", 50_000)}, true},
		{"text over UTF-16 limit", map[string]any{"type": "text", "text": strings.Repeat("😀", 50_000) + "x"}, false},
		{"image MIME", map[string]any{"type": "image", "mimeType": "image/svg+xml", "data": "aW1hZ2U="}, true},
		{"invalid image MIME", map[string]any{"type": "image", "mimeType": "image/png; foo=bar", "data": "aW1hZ2U="}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			b := &acpBridge{ctx: context.Background(), sessions: map[string]*bridgeSession{}}
			s := b.newSession("session")
			defer s.cancel()
			b.sessions[s.id] = s
			target := acpTestTarget(s.id, "cursor", "/work")
			cmd := map[string]any{"type": "prompt", "session": target, "promptId": "prompt", "seq": json.Number("1.0"), "content": []any{test.content}}
			delete(target, "acpSessionId")
			b.dispatch(cmd)
			if len(s.pending) != 0 {
				t.Fatal("accepted a session envelope without the required nullable ACP session ID")
			}
			target["acpSessionId"] = nil
			b.dispatch(cmd)
			if (len(s.pending) == 1) != test.valid {
				t.Fatal("prompt admission differs from the public content schema")
			}
		})
	}
}

func TestACPRegistersAndPollsWithComputerKey(t *testing.T) {
	var registered atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch r.URL.Path {
		case bridgeRoute + "register":
			registered.Store(true)
			if r.Header.Get("X-API-Key") != "profile-key" || body["protocol"] != float64(4) || valueAt(body, "computer.name") != "isolated" {
				t.Errorf("invalid bridge registration: %v", body)
			}
			writeResponse(w, map[string]any{"data": map[string]string{"computerId": "test-computer", "key": "computer-key"}})
		case bridgeRoute + "poll":
			if !registered.Load() || r.Header.Get("X-Nocobase-Computer-Key") != "computer-key" || r.Header.Get("X-API-Key") != "" || body["computerId"] != "test-computer" {
				t.Errorf("invalid bridge poll: %v", body)
			}
			w.WriteHeader(http.StatusNotFound)
			writeResponse(w, map[string]any{"error": map[string]string{"reason": "AGENT_SESSIONS_COMPUTER_NOT_FOUND", "message": "removed"}})
		default:
			t.Errorf("unexpected bridge endpoint %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	root := privateCLITestDir(t)
	options := testOptions(t, map[string]string{"PATH": filepath.Join(root, "empty-path")})
	options.UserHome, options.Home = root, filepath.Join(root, "state")
	if err := writeAtomic(filepath.Join(options.Home, "config.json"), profileConfig{Current: "test", Profiles: map[string]profileRecord{"test": {Server: server.URL, Auth: authRecord{Kind: "apiKey", Storage: "file", Key: "profile-key"}}}}); err != nil {
		t.Fatal(err)
	}
	invocation(t, options, 0, "acp", "start", "--service", "--name", "isolated", "--root", root)
	states, err := filepath.Glob(filepath.Join(options.Home, "acp", "*.json"))
	if err != nil || len(states) != 1 {
		t.Fatalf("bridge did not persist private state: %v (%v)", states, err)
	}
	raw, err := os.ReadFile(states[0])
	if err != nil || !strings.Contains(string(raw), "computer-key") {
		t.Fatalf("invalid bridge state: %v", err)
	}
}
