package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/models"
	"nocobase.local/server/internal/agents/online"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
)

func TestNativeMultiToolApprovals(t *testing.T) {
	t.Run("postgres", func(t *testing.T) {
		if os.Getenv("NOCOBASE_CHAT_TEST_PG_HOST") == "" || os.Getenv("NB_CHAT_TEST_MYSQL_DSN_FILE") != "" {
			t.Skip("requires the PostgreSQL chat fixture")
		}
		for _, decisions := range [][2]bool{{true, true}, {true, false}, {false, true}, {false, false}} {
			t.Run(fmt.Sprintf("%t-%t", decisions[0], decisions[1]), func(t *testing.T) {
				testNativeMultiToolApprovals(t, decisions)
			})
		}
	})
}

func testNativeMultiToolApprovals(t *testing.T, decisions [2]bool) {
	const owner, foreign = "approval-author", "approval-foreign"
	ctx := t.Context()
	db := chatDatabase(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, user := range []string{owner, foreign} {
		exec(`INSERT INTO "user" (id,name,email,created_at,updated_at) VALUES (?,?,?,?,?)`, user, user, user+"@example.test", now(), now())
	}
	// The in-process OpenAI-compatible fixture is the only permitted model destination.
	const modelKey = "deterministic-local-fixture"
	exec(`CREATE TABLE IF NOT EXISTS demo_mode_model (id text PRIMARY KEY, model_key text NOT NULL, model_service text)`)
	exec(`CREATE TABLE IF NOT EXISTS demo_mode_configuration (id text PRIMARY KEY, value jsonb)`)
	exec(`INSERT INTO demo_mode_model (id,model_key) VALUES ('default',?) ON CONFLICT (id) DO UPDATE SET model_key=excluded.model_key`, modelKey)
	exec(`INSERT INTO demo_mode_configuration (id,value) VALUES ('default','{}') ON CONFLICT (id) DO UPDATE SET value=excluded.value`)
	prompts := make(chan []object, 8)
	effects := make(chan string, 8)
	var modelPath string
	var modelRequests atomic.Int32
	model := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Messages []object
		}
		modelRequests.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != modelPath || json.NewDecoder(r.Body).Decode(&request) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		prompts <- request.Messages
		delta := object{"content": "Continued once"}
		finish := "stop"
		if !slices.ContainsFunc(request.Messages, func(message object) bool { return message["role"] == "tool" }) {
			calls := []object{}
			for index, id := range []string{"review-first", "review-second"} {
				calls = append(calls, object{"index": index, "id": id, "function": object{"name": "review", "arguments": encode(object{"value": id, "private": "private-argument"})}})
			}
			delta, finish = object{"tool_calls": calls}, "tool_calls"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", encode(object{"choices": []object{{"index": 0, "delta": delta, "finish_reason": finish}}}))
	}))
	t.Cleanup(model.Close)
	root := t.TempDir()
	catalog := `{"plugins":[{"packageName":"agents","server":true},{"packageName":"demo-mode","server":true}]}`
	if err := os.WriteFile(filepath.Join(root, "foundation-plugins.json"), []byte(catalog), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{Root: root, CodeDir: root, StorageDir: root, BaseEnv: map[string]string{}, Env: map[string]string{"NOCOBASE_DEMO_MODE": "true"}})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Setting("demoMode.enabled").Value != true {
		t.Fatal("local demo model transport is disabled")
	}
	modelPath = strings.TrimRight(cfg.App.PublicBasePath, "/") + "/api/demoMode/models/v1/chat/completions"
	model.Start()
	address := model.Listener.Addr().(*net.TCPAddr)
	cfg.Server.Host, cfg.Server.Port = address.IP.String(), address.Port
	cfg.SecretKeys = []config.SecretKey{{Version: 1, Key: "test-key-for-local-model-fixture-only"}}
	h := &host.Host{DB: db, Config: cfg, Authz: authorization.New(db), Principal: func(r *http.Request) (authorization.Principal, error) {
		return authorization.Principal{Type: authorization.UserPrincipal, ID: r.Header.Get("X-Actor")}, nil
	}}
	baseURL, _, err := models.DemoEndpoint(h)
	if err != nil {
		t.Fatal(err)
	}
	provider, err := models.ProvisionDemoService(ctx, h, "approval-fixture", baseURL, modelKey, true)
	if err != nil {
		t.Fatal(err)
	}
	start := func() (http.Handler, *online.Service) {
		t.Helper()
		mux := http.NewServeMux()
		runtime := online.New(h, online.Options{Handler: mux})
		t.Cleanup(func() {
			if err := runtime.Shutdown(context.Background()); err != nil {
				t.Error(err)
			}
		})
		options := Options{Online: runtime, Tools: map[string]ChatTool{"review": {
			Definition: models.Tool{Name: "review"}, Approval: true,
			PublicInput:  func(args object) (any, error) { return object{"value": args["value"]}, nil },
			PublicOutput: func(_ any) (any, error) { return object{"saved": true}, nil },
			Execute: func(_ context.Context, user string, args object) (any, error) {
				if user != owner || args["private"] != "private-argument" {
					return nil, fmt.Errorf("the restored tool received the wrong author or arguments")
				}
				effects <- text(args["value"])
				return object{"private": "private-result"}, nil
			},
		}}}
		if err := RegisterWithOptions(mux, h, options); err != nil {
			t.Fatal(err)
		}
		return apierror.ServeMux(mux), runtime
	}
	handler, runtime := start()
	serve := func(target http.Handler, user, method, path string, payload object) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/api/agents"+path, strings.NewReader(encode(payload)))
		r.Header.Set("X-Actor", user)
		r.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		target.ServeHTTP(response, r)
		return response
	}
	request := func(user, method, path string, payload object, want int) string {
		t.Helper()
		response := serve(handler, user, method, path, payload)
		if response.Code != want {
			t.Fatalf("%s %s returned %d, want %d", method, path, response.Code, want)
		}
		return response.Body.String()
	}
	decode := func(response string) object {
		t.Helper()
		var result object
		if err := json.Unmarshal([]byte(response), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	created := request(owner, "POST", "/conversations", object{"agentId": "online", "selectedModel": object{"modelService": provider, "model": "demo-chat"}}, http.StatusCreated)
	id := text(obj(decode(created)["data"])["id"])
	path := "/conversations/" + id
	history := func(revision int) (object, []object) {
		t.Helper()
		response := request(owner, "GET", path+"/messages", nil, http.StatusOK)
		if strings.Contains(response, "private-argument") || strings.Contains(response, "private-result") {
			t.Fatal("chat history exposed private tool data")
		}
		rows, _ := decode(response)["data"].([]any)
		if len(rows) != 2 || obj(rows[0])["role"] != "user" || obj(rows[1])["role"] != "assistant" {
			t.Fatalf("expected one user message and the same assistant reply, got %d messages", len(rows))
		}
		reply := obj(rows[1])
		if got := nativeRevision(obj(reply["metadata"])); got != revision {
			t.Fatalf("history revision = %d, want %d", got, revision)
		}
		var tools []object
		parts, _ := reply["parts"].([]any)
		for _, part := range parts {
			if legacyToolName(obj(part)) != "" {
				tools = append(tools, obj(part))
			}
		}
		if len(tools) != 2 {
			t.Fatalf("history has %d approval tools, want two", len(tools))
		}
		return reply, tools
	}
	initial := request(owner, "POST", path+"/messages", object{"message": object{"id": "approval-user-message", "role": "user", "parts": []object{{"type": "text", "text": "Request two checks"}}}}, http.StatusOK)
	if strings.Count(initial, `"type":"tool-approval-request"`) != 2 {
		t.Fatalf("initial stream did not request both approvals, HTTP model requests=%d, valid prompts=%d, model error=%t, save error=%t", modelRequests.Load(), len(prompts), strings.Contains(initial, "The model could not complete"), strings.Contains(initial, "The response could not be saved"))
	}
	reply, tools := history(1)
	messageID, executionID := reply["id"], obj(reply["metadata"])["executionId"]
	for _, part := range tools {
		if part["state"] != "approval-requested" {
			t.Fatal("a tool was already resolved before approval")
		}
	}
	answer := func(index, revision int) object {
		return object{"messageId": messageID, "executionId": executionID, "revision": revision, "approval": object{
			"id": obj(tools[index]["approval"])["id"], "approved": decisions[index], "reason": fmt.Sprintf("choice-%d", index),
		}}
	}
	first := answer(0, 1)
	request(foreign, "POST", path+"/approval", first, http.StatusNotFound)
	current, err := owned(ctx, db, id, owner)
	if err != nil {
		t.Fatal(err)
	}
	metadata, _, call := onlineMetadata(current)
	if call["actorId"] != owner {
		t.Fatal("the execution did not record the approval author")
	}
	call["actorId"] = foreign
	exec(`UPDATE "ag_conversations" SET "metadata"=? WHERE "id"=?`, encode(metadata), id)
	request(owner, "POST", path+"/approval", first, http.StatusConflict)
	exec(`UPDATE "ag_conversations" SET "metadata"=? WHERE "id"=?`, current.metadata.String, id)
	partial := request(owner, "POST", path+"/approval", first, http.StatusOK)
	if !strings.Contains(partial, `"type":"tool-approval-response"`) || !strings.Contains(partial, `"revision":2`) || strings.Contains(partial, "Continued once") {
		t.Fatal("the partial stream did not report only its persisted decision")
	}
	request(owner, "POST", path+"/approval", answer(0, 2), http.StatusConflict)
	request(owner, "POST", path+"/approval", answer(1, 1), http.StatusConflict)
	if modelRequests.Load() != 1 || len(prompts) != 1 || len(effects) != 0 {
		t.Fatalf("before the final decision got %d model requests, %d valid prompts and %d effects", modelRequests.Load(), len(prompts), len(effects))
	}
	if err := runtime.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	handler, _ = start()
	partialReply, partialTools := history(2)
	if partialReply["id"] != messageID || partialTools[0]["state"] != "approval-responded" || obj(partialTools[0]["approval"])["approved"] != decisions[0] || partialTools[1]["state"] != "approval-requested" {
		t.Fatal("reopened history did not preserve the partial decision")
	}
	state := func() object {
		return obj(obj(decode(request(owner, "GET", path, nil, http.StatusOK))["data"])["execution"])
	}
	if state()["waitingApproval"] != true {
		t.Fatal("execution did not remain waiting after restart")
	}
	last := answer(1, 2)
	delete(last, "revision")
	stale := answer(1, 2)
	stale["executionId"] = "previous-execution"
	request(owner, "POST", path+"/approval", stale, http.StatusConflict)
	stale = answer(1, 2)
	stale["messageId"] = "previous-message"
	request(owner, "POST", path+"/approval", stale, http.StatusConflict)
	results := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { results <- serve(handler, owner, "POST", path+"/approval", last) }()
	}
	var statuses []int
	for range 2 {
		response := <-results
		statuses = append(statuses, response.Code)
		if response.Code == http.StatusOK && (!strings.Contains(response.Body.String(), "Continued once") || !strings.Contains(response.Body.String(), `"revision":4`)) {
			t.Fatal("final stream did not report the continuation and final revision")
		}
	}
	slices.Sort(statuses)
	if !slices.Equal(statuses, []int{http.StatusOK, http.StatusConflict}) {
		t.Fatalf("concurrent final decisions returned %v", statuses)
	}
	request(owner, "POST", path+"/approval", last, http.StatusConflict)
	completedReply, completedTools := history(4)
	if completedReply["id"] != messageID || state()["status"] != "idle" || state()["waitingApproval"] == true {
		t.Fatal("completed turn changed its message identity or did not return to idle")
	}
	var wantEffects []string
	for index, decision := range decisions {
		want := "output-denied"
		if decision {
			want = "output-available"
			wantEffects = append(wantEffects, text(tools[index]["toolCallId"]))
		}
		part := completedTools[index]
		approval := obj(part["approval"])
		if part["state"] != want || approval["approved"] != decision || approval["reason"] != fmt.Sprintf("choice-%d", index) {
			t.Fatalf("tool %d did not retain its decision and final state %s", index, want)
		}
	}
	if modelRequests.Load() != 2 || len(prompts) != 2 || len(effects) != len(wantEffects) {
		t.Fatalf("got %d model requests, %d valid prompts and %d effects, want 2, 2 and %d", modelRequests.Load(), len(prompts), len(effects), len(wantEffects))
	}
	<-prompts
	continuation := <-prompts
	var modelToolIDs []string
	for _, message := range continuation {
		if message["role"] == "tool" {
			modelToolIDs = append(modelToolIDs, text(message["tool_call_id"]))
		}
	}
	if !slices.Equal(modelToolIDs, []string{"review-first", "review-second"}) {
		t.Fatalf("the resumed prompt's tool results are out of order or incomplete: %v", modelToolIDs)
	}
	for _, want := range wantEffects {
		if got := <-effects; got != want {
			t.Fatalf("executed %q, want %q", got, want)
		}
	}
}
