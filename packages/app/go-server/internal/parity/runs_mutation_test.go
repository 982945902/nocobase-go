package parity

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPostgresRunsMutationParity(t *testing.T) {
	original, native, password, databases := postgresMutationPairWithConfig(t, record{"agents": record{"runners": record{"sweepIntervalMs": 250}, "runs": record{"retryBaseDelayMs": 4200}}}, "")
	var want, got map[string]record
	ok := t.Run("original", func(t *testing.T) { want = exerciseRuns(t, original, password, databases[0].String()) })
	if !ok || !t.Run("native", func(t *testing.T) { got = exerciseRuns(t, native, password, databases[1].String()) }) {
		return
	}
	for step, expected := range want {
		if !reflect.DeepEqual(got[step], expected) {
			for field, value := range expected {
				if !reflect.DeepEqual(got[step][field], value) {
					t.Errorf("%s differs in %s", step, field)
				}
			}
			if len(got[step]) != len(expected) {
				t.Errorf("%s response field count differs", step)
			}
		}
	}
}

type runHeaders http.Header

func (h runHeaders) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for key, values := range h {
		r.Header[key] = values
	}
	return http.DefaultTransport.RoundTrip(r)
}

func exerciseRuns(t *testing.T, admin testApp, password, dsn string) map[string]record {
	t.Helper()
	const personal = "me/agents/runners"
	const runners = "agents/runners"
	const current = "agents/runs/current"
	const model = "gpt-5.4-latest"
	observed := map[string]record{}
	call := func(app testApp, step, path string, payload record, status int) record {
		t.Helper()
		method := http.MethodPost
		if payload == nil {
			method = http.MethodGet
		}
		body := mutationRequest(t, app, step, method, path, payload, "", "", status)
		if status >= 400 {
			problem := mutationObject(t, body, "error")
			mutationString(t, problem, "reason")
			if problem["requestId"] != mutationRequestID {
				t.Fatalf("%s lost request ID", step)
			}
			observed[step] = problem
			return problem
		}
		if status == 204 {
			return nil
		}
		return mutationObject(t, body, "data")
	}
	anonymous := newTestApp(t, admin.url)
	call(anonymous, "anonymous registration token", personal+"/registrationTokens", record{}, 401)
	call(anonymous, "anonymous claim", runners+"/claim", record{"free": 1}, 401)
	call(anonymous, "no run credential", current, nil, 401)
	mutationRequest(t, admin, "sign in", "POST", "auth/sign-in/username", record{"username": "parityroot", "password": password}, "", "", 200)
	agent := call(admin, "create coding agent", "agents/runnerAgents", record{"tool": "codex", "model": model, "displayModel": "Offline run"}, 201)
	agentID := mutationString(t, agent, "id")
	token := call(admin, "registration token", personal+"/registrationTokens", record{"slots": 2}, 201)
	tools := []record{{"kind": "codex", "version": "1.0.0", "authenticated": true, "models": []record{{"id": model, "name": "Offline run"}}}}
	registration := record{"registrationToken": mutationString(t, token, "token"), "name": "Local PG runner", "hostname": "runner.example.test", "os": "linux", "arch": "x64", "version": "1.0.0", "protocolVersion": 18, "features": []string{"input", "checkout", "secrets", "outputBlocks"}, "tools": tools}
	enrolled := call(anonymous, "register", runners+"/register", registration, 200)
	runnerID := mutationString(t, enrolled, "runnerId")
	if enrolled["slots"] != float64(2) {
		t.Fatal("registration did not preserve capacity")
	}
	call(anonymous, "registration replay", runners+"/register", registration, 401)
	runner := newTestApp(t, admin.url)
	runner.client.Transport = runHeaders{"X-Nocobase-Runner-Key": {mutationString(t, enrolled, "runnerKey")}, "X-Nocobase-Protocol": {"18"}}
	heartbeat := record{"version": "1.0.0", "features": registration["features"], "tools": tools, "active": []any{}, "load": record{"slots": 2, "free": 2}}
	beat := call(runner, "heartbeat", runners+"/heartbeat", heartbeat, 200)
	if beat["gzipRequests"] != true || beat["compatibility"] != nil {
		t.Fatal("runner rejected or missing compression support")
	}
	open := func(messageID, pin string) (string, *http.Response) {
		t.Helper()
		conversation := call(admin, "open conversation", "agents/conversations", record{"agentId": agentID}, 201)
		conversationID := mutationString(t, conversation, "id")
		message := record{"id": messageID, "role": "user", "parts": []record{{"type": "text", "text": "Local parity task"}}}
		body := record{"message": message}
		if pin != "" {
			body["runnerId"] = pin
		}
		payload, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(t.Context(), "POST", admin.url+"/main/api/agents/conversations/"+conversationID+"/messages", bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", admin.url)
		stream, err := admin.client.Do(req)
		if err != nil {
			t.Fatal("could not start conversation stream")
		}
		t.Cleanup(func() { stream.Body.Close() })
		if stream.StatusCode != 200 || !strings.HasPrefix(stream.Header.Get("Content-Type"), "text/event-stream") {
			t.Fatalf("conversation stream HTTP %d", stream.StatusCode)
		}
		return conversationID, stream
	}
	conversationID, stream := open("offline-initial", runnerID)
	conversationPath := "agents/conversations/" + conversationID
	claimFrom := func(claimant testApp, step string, free, count int) []any {
		t.Helper()
		result := call(claimant, step, runners+"/claim", record{"free": free}, 200)
		runs, ok := result["runs"].([]any)
		if !ok || len(runs) != count || result["jobs"] != nil {
			t.Fatalf("%s got %d runs, expected %d and no jobs", step, len(runs), count)
		}
		return runs
	}
	claim := func(step string, free, count int) []any {
		t.Helper()
		return claimFrom(runner, step, free, count)
	}
	claim("no free slot", 0, 0)
	claimWithRoom := func(tool string, count int) []any {
		t.Helper()
		result := call(runner, "per-tool capacity", runners+"/claim", record{"free": 1, "tools": record{tool: 0}}, 200)
		runs, ok := result["runs"].([]any)
		if !ok || len(runs) != count {
			t.Fatalf("unexpected dispatch with %s full", tool)
		}
		return runs
	}
	claimWithRoom("codex", 0)
	offer := claimWithRoom("claude", 1)[0].(record)
	claim("no duplicate dispatch", 1, 0)
	run := mutationObject(t, offer, "run")
	id := mutationString(t, run, "id")
	inputs := offer["inputs"].([]any)
	if len(inputs) != 1 || run["attempt"] != float64(1) || run["firstSeq"] != float64(1) {
		t.Fatal("expected first dispatch with one input")
	}
	inputID := mutationString(t, inputs[0].(record), "id")
	credential := mutationObject(t, mutationObject(t, mutationObject(t, offer, "cli"), "credential"), "content")
	if credential["runId"] != id {
		t.Fatal("credential not bound to claimed run")
	}
	actor := newTestApp(t, admin.url)
	actor.client.Transport = runHeaders{"X-Nocobase-Run-Token": {mutationString(t, credential, "token")}}
	if call(actor, "current", current, nil, 200)["runId"] != id {
		t.Fatal("actor did not resolve its own run")
	}
	path := runners + "/runs/" + id + "/"
	state := func(step string, result record, status string) {
		t.Helper()
		if result["status"] != status || result["cancelRequested"] != false {
			t.Fatalf("%s expected %s with no pending cancellation", step, status)
		}
		if lease, err := time.Parse(time.RFC3339Nano, mutationString(t, result, "leaseExpiresAt")); err != nil || !lease.After(time.Now()) {
			t.Fatalf("%s invalid lease", step)
		}
	}
	state("start", call(runner, "start", path+"start", record{"adapter": record{"kind": "codex"}, "workDir": "/offline", "acceptsInput": true}, 200), "running")
	if call(runner, "lease", path+"lease", record{}, 200)["cancelRequested"] != false {
		t.Fatal("unexpected cancellation")
	}
	event := record{"events": []record{{"seq": 1, "at": time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), "type": "text", "content": "local parity result"}}}
	for i, step := range []string{"event", "replayed event"} {
		result := call(runner, step, path+"events", event, 200)
		if result["accepted"] != float64(1-i) || result["duplicates"] != float64(i) {
			t.Fatalf("%s deduplication mismatch", step)
		}
		observed[step] = result
	}
	queued := call(admin, "queue during run", conversationPath+"/queue", record{"message": record{"id": "offline-follow-up", "role": "user", "parts": []record{{"type": "text", "text": "Local follow-up"}}}}, 200)
	if queued["role"] != "user" {
		t.Fatal("queued message was not persisted")
	}
	arrivals := call(runner, "new input on event retry", path+"events", event, 200)
	pending, ok := arrivals["inputs"].([]any)
	if !ok || len(pending) != 2 || pending[0].(record)["id"] != inputID || pending[1].(record)["text"] != "Local follow-up" || arrivals["duplicates"] != float64(1) {
		t.Fatal("new input must deliver all outstanding inputs in order without appending a duplicate event")
	}
	followupID := mutationString(t, pending[1].(record), "id")
	if result := call(runner, "after delivery", path+"events", event, 200); !reflect.DeepEqual(result, observed["replayed event"]) {
		t.Fatal("event retry repeated an already delivered input")
	}
	usage := func(tool, model string, n int) record {
		return record{"tool": tool, "model": model, "inputTokens": n, "outputTokens": 3, "reasoningTokens": 2, "cacheReadTokens": 1}
	}
	publishUsage := func(path string) {
		t.Helper()
		now := time.Now().UTC()
		batch := []record{}
		add := func(kind, tool string, offset time.Duration, meta record) {
			batch = append(batch, record{"at": now.Add(offset).Format("2006-01-02T15:04:05.000Z"), "type": kind, "seq": len(batch) + 2, "tool": tool, "meta": meta})
		}
		add("usage", "codex", 0, record{"usage": []record{usage("codex", "observed", 5), usage("claude", "helper", 6)}})
		add("status", "codex", 0, record{"execution": record{"effort": "high", "source": "reported"}})
		add("status", "codex", -time.Second, record{"execution": record{"effort": "low", "source": "old"}})
		add("usage", "codex", 0, record{"usage": []record{usage("codex", "invalid", -1)}})
		add("usage", "codex", 0, record{"usage": []record{usage("codex", "observed", 19)}})
		for i := range 2 {
			ack := call(runner, "report telemetry", path+"events", record{"events": batch}, 200)
			if ack["accepted"] != float64(len(batch)*(1-i)) || ack["duplicates"] != float64(len(batch)*i) {
				t.Fatal("telemetry replay duplicated an event")
			}
		}
	}
	publishUsage(path)
	active := call(admin, "active telemetry", "me/agents/runs/"+id, nil, 200)
	if !reflect.DeepEqual(active["actualModels"], []any{"observed"}) || active["actualEffort"] != "high" || active["actualEffortSource"] != "reported" || !reflect.DeepEqual(active["usage"], []any{}) {
		t.Fatalf("active telemetry models=%v effort=%v source=%v usageEmpty=%v", active["actualModels"], active["actualEffort"], active["actualEffortSource"], reflect.DeepEqual(active["usage"], []any{}))
	}
	completion := record{"summary": "local parity result", "handledInputIds": []string{inputID}, "usage": []record{usage("codex", "final", 23)}}
	refusal := call(runner, "unhandled input", path+"complete", completion, 400)
	metadata := mutationObject(t, refusal, "metadata")
	if refusal["reason"] != "RUN_INPUT_PENDING" || !reflect.DeepEqual(metadata["inputIds"], []any{followupID}) || !reflect.DeepEqual(metadata["inputs"], pending[1:]) {
		t.Fatal("premature completion must identify exactly the missing input")
	}
	delete(refusal, "metadata")
	poll := call(runner, "after rejected completion", path+"status", nil, 200)
	state("after rejected completion", poll, "running")
	if !reflect.DeepEqual(poll["inputs"], pending) {
		t.Fatal("rejected completion changed outstanding inputs")
	}
	completion["handledInputIds"] = []string{inputID, followupID}
	outcome := call(runner, "complete", path+"complete", completion, 200)
	if outcome["status"] != "completed" {
		t.Fatal("run did not complete")
	}
	observed["completed"] = outcome
	terminal := call(runner, "terminal status", path+"status", nil, 200)
	if terminal["status"] != "completed" || terminal["leaseExpiresAt"] != nil || !reflect.DeepEqual(terminal["inputs"], []any{}) {
		t.Fatal("terminal status exposed a lease or pending input")
	}
	observed["terminal status"] = terminal
	call(actor, "expired run credential", current, nil, 401)
	detail := call(admin, "persisted run", "me/agents/runs/"+id, nil, 200)
	if !reflect.DeepEqual(detail["actualModels"], []any{"observed", "final"}) || len(detail["usage"].([]any)) != 1 || detail["usage"].([]any)[0].(record)["inputTokens"] != float64(23) {
		t.Fatal("terminal usage must replace snapshots and preserve observed models")
	}
	observed["completion telemetry"] = record{"models": detail["actualModels"], "usage": detail["usage"]}
	if detail["status"] != "completed" || detail["runnerId"] != runnerID || detail["summary"] != completion["summary"] {
		t.Fatal("run result was not persisted")
	}
	data, err := io.ReadAll(io.LimitReader(stream.Body, 1<<20))
	if err != nil || !bytes.Contains(data, []byte("local parity result")) || !bytes.Contains(data, []byte("[DONE]")) {
		t.Fatalf("stream did not publish result and terminate (%d bytes)", len(data))
	}
	call(admin, "reset workspace", "me/agents/workspaces/conversation/"+conversationID+"/reset", record{}, 204)
	const personalRun = "me/agents/runs/"
	call(admin, "retry completed", personalRun+id+"/retry", record{}, 400)
	call(admin, "cancel completed", personalRun+id+"/cancel", record{}, 400)
	call(runner, "late failure", path+"fail", record{"reason": "toolProcess"}, 400)
	call(runner, "unknown run", runners+"/runs/999999999/status", nil, 403)
	start := func(step, id string) string {
		t.Helper()
		prefix := runners + "/runs/" + id + "/"
		state(step, call(runner, step, prefix+"start", record{"adapter": record{"kind": "codex"}, "workDir": "/offline", "acceptsInput": true}, 200), "running")
		return prefix
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal("opening isolated run database")
	}
	defer db.Close()
	func() {
		_, live := open("offline-preview", runnerID)
		offer := claim("claim for streaming output", 1, 1)[0].(record)
		if offer["outputBlocks"] != true {
			t.Fatal("missing output negotiation")
		}
		runID := mutationString(t, mutationObject(t, offer, "run"), "id")
		path := start("start live output", runID)
		chunks := make(chan record, 128)
		go func() {
			defer close(chunks)
			scan := bufio.NewScanner(live.Body)
			scan.Buffer(make([]byte, 4096), 1<<20)
			for scan.Scan() {
				line := strings.TrimSpace(strings.TrimPrefix(scan.Text(), "data:"))
				if line == "[DONE]" {
					return
				}
				var v record
				if json.Unmarshal([]byte(line), &v) == nil && v["id"] == "output:local" {
					chunks <- v
				}
			}
		}()
		var value string
		var starts, ends int
		read := func(until string) {
			t.Helper()
			timer := time.NewTimer(5 * time.Second)
			defer timer.Stop()
			for {
				select {
				case piece, ok := <-chunks:
					if !ok {
						if until != "" {
							t.Fatal("early SSE close")
						}
						return
					}
					switch piece["type"] {
					case "text-start":
						starts++
					case "text-end":
						ends++
					case "text-delta":
						value += mutationString(t, piece, "delta")
					}
					if until != "" && value == until {
						return
					}
				case <-timer.C:
					t.Fatal("timed out waiting for output", starts, ends, len(value))
				}
			}
		}
		event := func(seq int, phase, content string) record {
			return record{"seq": seq, "type": "text", "at": time.Now().UTC().Format(time.RFC3339Nano), "content": content, "meta": record{"output": record{"blockId": "local", "phase": phase}}}
		}
		for i, piece := range []string{"预览。", "实时。"} {
			e := event(i+1, "delta", piece)
			ack := call(runner, "repeated live segment", path+"events", record{"events": []record{e, e}}, 200)
			if ack["accepted"] != float64(0) || ack["duplicates"] != float64(0) {
				t.Fatal("preview advanced durable counters")
			}
		}
		read("预览。实时。")
		var count int
		if err := db.QueryRow(`SELECT (SELECT count(*) FROM ag_run_events WHERE run_id=$1)+(SELECT count(*) FROM ag_conversation_messages WHERE run_id=$1 AND role='assistant')`, runID).Scan(&count); err != nil || count != 0 || starts != 1 || ends != 0 {
			t.Fatal("preview became durable or closed prematurely", err, count, starts, ends)
		}
		final := event(1, "end", "预览。实时。完成。")
		for i := 0; i < 2; i++ {
			ack := call(runner, "commit output", path+"events", record{"events": []record{final}}, 200)
			if ack["accepted"] != float64(1-i) || ack["duplicates"] != float64(i) {
				t.Fatal("snapshot sequence collided with preview")
			}
		}
		input := offer["inputs"].([]any)[0].(record)
		call(runner, "complete preview", path+"complete", record{"handledInputIds": []any{input["id"]}, "summary": "done"}, 200)
		read("")
		if starts != 1 || ends != 1 || value != final["content"] {
			t.Fatal("completed snapshot duplicated or lost live output", starts, ends, len(value))
		}
		if err := db.QueryRow(`SELECT count(*) FROM ag_run_events WHERE run_id=$1 AND content=$2 AND meta->'output'->>'phase'='end'`, runID, value).Scan(&count); err != nil || count != 1 {
			t.Fatal("missing canonical output", err, count)
		}
		observed["live output"] = record{"value": value, "starts": starts, "ends": ends, "snapshots": count}
	}()
	failedConversation, failedStream := open("offline-failure", runnerID)
	failed := claim("claim for failure", 1, 1)[0].(record)
	failedID := mutationString(t, mutationObject(t, failed, "run"), "id")
	firstPrompt := mutationObject(t, failed, "prompt")
	if firstPrompt["session"] != "fresh" || failed["session"] != nil || !strings.Contains(mutationString(t, firstPrompt, "turn"), "New in this conversation (1)") {
		t.Fatal("choosing a conversation runner must not force strict session recovery")
	}
	observed["conversation brief"] = record{"system": strings.ReplaceAll(mutationString(t, firstPrompt, "system"), "chat-"+failedConversation, "chat-<id>"), "cli": mutationObject(t, failed, "cli")["name"], "app": failed["app"]}
	failedPath := start("start before failure", failedID)
	first := failed["inputs"].([]any)[0].(record)
	call(admin, "queue for retry", "agents/conversations/"+failedConversation+"/queue", record{"message": record{"id": "retry-pending", "role": "user", "parts": []record{{"type": "text", "text": "Still pending"}}}}, 200)
	pendingBefore := call(runner, "pending before failure", failedPath+"status", nil, 200)["inputs"].([]any)
	if len(pendingBefore) != 2 {
		t.Fatal("missing queued input before failure")
	}
	observed["failed"] = call(runner, "fail", failedPath+"fail", record{"reason": "toolProcess", "detail": "offline exit", "handledInputIds": []any{first["id"]}, "sessionId": "local-resumable"}, 200)
	if observed["failed"]["status"] != "failed" {
		t.Fatal("tool process failure must end the run")
	}
	if end, err := io.ReadAll(io.LimitReader(failedStream.Body, 1<<20)); err != nil || !bytes.Contains(end, []byte("[DONE]")) {
		t.Fatal("failed conversation did not terminate")
	}
	failedRecord := personalRun + failedID
	before := call(admin, "failed detail", failedRecord, nil, 200)
	if before["failureReason"] != "toolProcess" || before["failureDetail"] != "offline exit" || before["retriedRunId"] != nil || before["sessionId"] != "local-resumable" {
		t.Fatal("failed run state mismatch")
	}
	retry := call(admin, "retry failure", failedRecord+"/retry", record{}, 200)
	retryID := mutationString(t, retry, "id")
	if retryID == failedID || retry["retryOfRunId"] != failedID || retry["status"] != "queued" || retry["sessionId"] != "local-resumable" || retry["freshSession"] != false || retry["attempt"] != float64(1) {
		t.Fatal("replacement did not preserve the failed run's session and attribution")
	}
	checkDuplicate := func(step string) {
		t.Helper()
		problem := call(admin, step, failedRecord+"/retry", record{}, 400)
		if problem["reason"] != "RUN_ALREADY_RETRIED" || !reflect.DeepEqual(problem["metadata"], record{"runId": retryID}) {
			t.Fatal("duplicate did not identify the existing retry")
		}
		problem["metadata"].(record)["runId"] = "<replacement>"
	}
	checkDuplicate("duplicate retry")
	if call(admin, "failed after retry", failedRecord, nil, 200)["retriedRunId"] != retryID {
		t.Fatal("failed run missing replacement link")
	}
	replacement := claim("claim retry", 1, 1)[0].(record)
	retryInputs := replacement["inputs"].([]any)
	retryPrompt := mutationObject(t, replacement, "prompt")
	if retryPrompt["session"] != "resume" || retryPrompt["resumeSessionId"] != "local-resumable" || retryPrompt["system"] != firstPrompt["system"] || replacement["session"] != nil {
		t.Fatal("ordinary retry failed to resume its original conversation session")
	}
	if recovery := mutationString(t, retryPrompt, "recoveryContext"); !strings.Contains(recovery, "Local parity task") || strings.Contains(recovery, "Still pending") || strings.Contains(mutationString(t, retryPrompt, "turn"), "Earlier in this conversation") {
		t.Fatal("resume recovery context must include only prior messages")
	}
	var saved, firstFingerprint, retryFingerprint string
	if err := db.QueryRowContext(t.Context(), `SELECT s.fingerprint,a.payload_fingerprint,b.payload_fingerprint FROM ag_sessions s JOIN ag_runs a ON a.id=$1 JOIN ag_runs b ON b.id=$2 WHERE s.subject_id=$3 AND s.session_id='local-resumable'`, failedID, retryID, failedConversation).Scan(&saved, &firstFingerprint, &retryFingerprint); err != nil || len(saved) != 64 || saved != firstFingerprint || saved != retryFingerprint {
		t.Fatal("session and retry must preserve the initial brief fingerprint", err)
	}
	if mutationObject(t, replacement, "run")["id"] != retryID || len(retryInputs) != 2 {
		t.Fatal("retry should copy one pending input and add one retry marker")
	}
	copied, marker := retryInputs[0].(record), retryInputs[1].(record)
	previous := pendingBefore[1].(record)
	for _, field := range []string{"actor", "text", "type", "payload"} {
		if !reflect.DeepEqual(copied[field], previous[field]) {
			t.Fatalf("pending input lost %s", field)
		}
	}
	if copied["id"] == previous["id"] || marker["type"] != "retry" || marker["text"] != "Retry the work of the previous run." || !reflect.DeepEqual(marker["actor"], first["actor"]) || !reflect.DeepEqual(marker["payload"], record{"retryOfRunId": failedID, "source": "runRecord", "failureReason": "toolProcess"}) {
		t.Fatal("retry marker or input identity mismatch")
	}
	retryPath := start("start retry", retryID)
	retryRecord := personalRun + retryID
	cancel := call(admin, "request cancellation", retryRecord+"/cancel", record{}, 200)
	if cancel["status"] != "running" || cancel["cancelRequestedAt"] == nil || cancel["cancelledById"] != before["actorUserId"] {
		t.Fatal("held cancellation ended run before acknowledgement")
	}
	if again := call(admin, "repeat cancellation", retryRecord+"/cancel", record{}, 200); again["cancelRequestedAt"] != cancel["cancelRequestedAt"] {
		t.Fatal("repeat cancellation changed its timestamp")
	}
	if call(runner, "cancellation on lease", retryPath+"lease", record{}, 200)["cancelRequested"] != true {
		t.Fatal("runner missed cancellation")
	}
	missing := call(runner, "completion racing cancellation", retryPath+"complete", record{"summary": "incomplete", "handledInputIds": []any{copied["id"]}}, 400)
	if missing["reason"] != "RUN_INPUT_PENDING" || !reflect.DeepEqual(mutationObject(t, missing, "metadata")["inputs"], retryInputs[1:]) {
		t.Fatal("partial completion bypassed pending-input check")
	}
	delete(missing, "metadata")
	observed["cancel ack"] = call(runner, "acknowledge cancellation", retryPath+"cancelAck", record{"sessionId": "local-cancelled", "handledInputIds": []any{copied["id"], marker["id"]}}, 200)
	observed["cancelled status"] = call(runner, "cancelled status", retryPath+"status", nil, 200)
	if observed["cancel ack"]["status"] != "cancelled" || observed["cancelled status"]["cancelRequested"] != true || len(observed["cancelled status"]["inputs"].([]any)) != 0 {
		t.Fatal("cancellation did not reach terminal state")
	}
	checkDuplicate("duplicate after replacement ended")
	cli := admin
	client := *admin.client
	client.Transport = runHeaders{"X-Nocobase-Client": {"cli"}}
	cli.client = &client
	queuedRetry := call(cli, "CLI retry cancellation", retryRecord+"/retry", record{}, 200)
	queuedPath := personalRun + mutationString(t, queuedRetry, "id")
	queuedDetail := call(admin, "retry with no pending input", queuedPath, nil, 200)
	queuedInputs := queuedDetail["inputs"].([]any)
	if len(queuedInputs) != 1 || !reflect.DeepEqual(queuedInputs[0].(record)["payload"], record{"retryOfRunId": retryID, "source": "cli", "failureReason": "cancelled"}) {
		t.Fatal("CLI retry did not contain exactly its attribution marker")
	}
	stopped := call(admin, "cancel queued", queuedPath+"/cancel", record{}, 200)
	if stopped["status"] != "cancelled" || stopped["cancelRequestedAt"] != nil || stopped["cancelledById"] != before["actorUserId"] {
		t.Fatal("queued cancellation must end immediately without a runner request")
	}
	claim("cancelled cannot dispatch", 1, 0)
	_, _ = open("offline-expired", runnerID)
	expiring := claim("claim expiring run", 1, 1)[0].(record)
	expiringID := mutationString(t, mutationObject(t, expiring, "run"), "id")
	expiringPath := start("start expiring run", expiringID)
	publishUsage(expiringPath)
	if _, err := db.ExecContext(t.Context(), `UPDATE ag_runs SET lease_expires_at=now() - interval '1 minute', max_attempts=2 WHERE id=$1`, expiringID); err != nil {
		t.Fatal("expiring isolated lease")
	}
	waitState := func(runID, status string) record {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for {
			snapshot := call(admin, "await scheduler", personalRun+runID, nil, 200)
			if snapshot["status"] == status {
				return snapshot
			}
			if time.Now().After(deadline) {
				t.Fatalf("scheduler did not reach %s", status)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	rescheduled := waitState(expiringID, "queued")
	if items := rescheduled["usage"].([]any); len(items) != 1 || items[0].(record)["inputTokens"] != float64(19) {
		t.Fatal("scheduler did not recover only the last usage snapshot")
	}
	observed["recovered usage"] = record{"usage": rescheduled["usage"]}
	if rescheduled["attempt"] != float64(2) || rescheduled["failureReason"] != "leaseExpired" || rescheduled["runnerId"] != nil || rescheduled["availableAt"] != nil {
		t.Fatal("expired lease should immediately return to the queue")
	}
	call(runner, "lost lease", expiringPath+"lease", record{}, 409)
	reclaimed := claim("reclaim expired", 1, 1)[0].(record)
	if mutationObject(t, reclaimed, "run")["id"] != expiringID || !reflect.DeepEqual(expiring["inputs"], reclaimed["inputs"]) {
		t.Fatal("lease expiry changed pending work")
	}
	start("start after expiry", expiringID)
	if _, err := db.ExecContext(t.Context(), `UPDATE ag_runs SET lease_expires_at=now() - interval '1 minute' WHERE id=$1`, expiringID); err != nil {
		t.Fatal("expiring final lease")
	}
	if exhausted := waitState(expiringID, "failed"); exhausted["failureReason"] != "leaseExpired" || exhausted["attempt"] != float64(2) || !reflect.DeepEqual(exhausted["usage"], rescheduled["usage"]) {
		t.Fatal("exhausted retry limit did not end run")
	}
	claim("exhausted cannot dispatch", 1, 0)
	_, _ = open("offline-upgrade", "")
	initial := claim("before start timeout", 1, 1)[0].(record)
	interruptedID := mutationString(t, mutationObject(t, initial, "run"), "id")
	interruptedPath := runners + "/runs/" + interruptedID + "/"
	if _, err := db.ExecContext(t.Context(), `UPDATE ag_runs SET dispatched_at=now()-interval '6 minutes',max_attempts=1 WHERE id=$1`, interruptedID); err != nil {
		t.Fatal("aging pre-start attempt")
	}
	interrupted := waitState(interruptedID, "queued")
	if interrupted["failureReason"] != "startTimeout" || interrupted["attempt"] != float64(2) || interrupted["availableAt"] != nil || interrupted["runnerPinId"] != nil {
		t.Fatal("pre-start interruption consumed the retry limit or pinned the runner")
	}
	resumed := claim("after start timeout", 1, 1)[0].(record)
	if !reflect.DeepEqual(initial["inputs"], resumed["inputs"]) {
		t.Fatal("start timeout lost input")
	}
	start("start before upgrade", interruptedID)
	registration["registrationToken"] = mutationString(t, call(admin, "second registration", personal+"/registrationTokens", record{"slots": 2}, 201), "token")
	registration["name"] = "Backup local PG runner"
	registration["hostname"] = "second.example.test"
	backup := call(anonymous, "register second runner", runners+"/register", registration, 200)
	other := newTestApp(t, admin.url)
	other.client.Transport = runHeaders{"X-Nocobase-Runner-Key": {mutationString(t, backup, "runnerKey")}, "X-Nocobase-Protocol": {"18"}}
	call(other, "backup heartbeat", runners+"/heartbeat", heartbeat, 200)
	upgrade := record{"reason": "runnerUpgrade", "handledInputIds": []any{initial["inputs"].([]any)[0].(record)["id"]}}
	if result := call(runner, "upgrade", interruptedPath+"fail", upgrade, 200); result["status"] != "queued" {
		t.Fatal("upgrade consumed failure limit")
	}
	if otherClaim := call(other, "reserved", runners+"/claim", record{"free": 1}, 200); len(otherClaim["runs"].([]any)) != 0 {
		t.Fatal("second runner took work reserved during upgrade")
	}
	afterUpgrade := claim("upgrade recovery", 1, 1)[0].(record)
	if !reflect.DeepEqual(afterUpgrade["inputs"], initial["inputs"]) || !strings.Contains(mutationString(t, mutationObject(t, afterUpgrade, "prompt"), "turn"), "interrupted by a runner upgrade") {
		t.Fatal("upgrade consumed input or lost continuation instruction")
	}
	if _, err := db.ExecContext(t.Context(), `UPDATE ag_runs SET max_attempts=2 WHERE id=$1`, interruptedID); err != nil {
		t.Fatal("setting ordinary retry limit")
	}
	start("start after upgrade", interruptedID)
	backoff := func(reason string, delay time.Duration) {
		t.Helper()
		response := call(runner, "backoff "+reason, interruptedPath+"fail", record{"reason": reason}, 200)
		snapshot := call(admin, "scheduled backoff", personalRun+interruptedID, nil, 200)
		retryAt, err := time.Parse(time.RFC3339Nano, mutationString(t, response, "retryAt"))
		queuedAt, err2 := time.Parse(time.RFC3339Nano, mutationString(t, snapshot, "queueEnteredAt"))
		if err != nil || err2 != nil || response["status"] != "queued" || response["retryAt"] != snapshot["availableAt"] || retryAt.Sub(queuedAt) != delay {
			t.Fatalf("%s delay %s, want %s", reason, retryAt.Sub(queuedAt), delay)
		}
		claim("backoff not due", 1, 0)
		if _, err := db.ExecContext(t.Context(), `UPDATE ag_runs SET available_at=NULL WHERE id=$1`, interruptedID); err != nil {
			t.Fatal("releasing backoff")
		}
		claim("due after backoff", 1, 1)
		start("resume after backoff", interruptedID)
	}
	backoff("workspaceBusy", 30*time.Second)
	backoff("workspaceBusy", 60*time.Second)
	backoff("toolNetwork", 4200*time.Millisecond)
	if result := call(runner, "ordinary limit", interruptedPath+"fail", record{"reason": "toolNetwork"}, 200); result["status"] != "failed" {
		t.Fatal("ordinary failure limit not enforced")
	}

	advance := func(step, statement string, args ...any) {
		t.Helper()
		updated, err := db.ExecContext(t.Context(), statement, args...)
		if err != nil {
			t.Fatalf("%s: updating isolated run database failed", step)
		}
		if count, err := updated.RowsAffected(); err != nil || count != 1 {
			t.Fatalf("%s: expected exactly one isolated run to change", step)
		}
	}
	ageFirstExecution := func(runID, status, field string, age time.Duration) {
		t.Helper()
		at := time.Now().UTC().Add(-age).Truncate(time.Millisecond).Format(time.RFC3339Nano)
		advance("age execution "+field, `UPDATE ag_runs
			SET execution_history=jsonb_set(execution_history::jsonb, ARRAY['0', $3::text], to_jsonb($4::text), false)::json
			WHERE id=$1 AND status=$2 AND execution_history::jsonb #>> ARRAY['0', $3::text] IS NOT NULL`, runID, status, field, at)
	}

	backupID := mutationString(t, backup, "runnerId")
	takeoverConversation, _ := open("offline-upgrade-expiry", "")
	takeoverConversationPath := "agents/conversations/" + takeoverConversation
	takeoverOffer := claim("claim before upgrade expiry", 1, 1)[0].(record)
	takeoverID := mutationString(t, mutationObject(t, takeoverOffer, "run"), "id")
	takeoverPath := start("start before upgrade expiry", takeoverID)
	takeoverInput := takeoverOffer["inputs"].([]any)[0].(record)
	if result := call(runner, "report upgrade before expiry", takeoverPath+"fail", record{"reason": "runnerUpgrade", "handledInputIds": []any{takeoverInput["id"]}}, 200); result["status"] != "queued" {
		t.Fatal("upgrade did not requeue the run")
	}
	// Conversation binding and ordinary runner preference are independent of the upgrade reservation.
	if switched := call(admin, "unbind upgrade conversation", takeoverConversationPath+"/switchRunner", record{}, 200); switched["runner"] != nil {
		t.Fatal("switchRunner did not release the conversation binding")
	}
	call(runner, "original runner at capacity", runners+"/heartbeat", record{"version": "1.0.0", "features": registration["features"], "tools": tools, "active": []any{}, "load": record{"slots": 2, "free": 0}}, 200)
	call(other, "backup ready for takeover", runners+"/heartbeat", heartbeat, 200)
	ageFirstExecution(takeoverID, "queued", "finishedAt", 4*time.Minute+30*time.Second)
	claimFrom(other, "upgrade reservation still active", 1, 0)
	ageFirstExecution(takeoverID, "queued", "finishedAt", 5*time.Minute+30*time.Second)
	taken := claimFrom(other, "take over expired upgrade", 1, 1)[0].(record)
	takenRun := mutationObject(t, taken, "run")
	if takenRun["id"] != takeoverID || takenRun["attempt"] != float64(2) || !reflect.DeepEqual(taken["inputs"], takeoverOffer["inputs"]) {
		t.Fatal("backup runner did not take over the same run and its pending input")
	}
	assigned := call(admin, "run after upgrade takeover", personalRun+takeoverID, nil, 200)
	if assigned["runnerId"] != backupID || assigned["status"] != "dispatched" {
		t.Fatal("expired upgrade was not assigned to the backup runner")
	}
	claimedBinding := mutationObject(t, call(admin, "conversation immediately after takeover claim", takeoverConversationPath, nil, 200), "runner")
	if claimedBinding["id"] != backupID {
		t.Fatal("claim did not bind the conversation to the backup runner before start")
	}
	observed["upgrade takeover claim"] = record{"conversationBoundToBackup": claimedBinding["id"] == backupID}
	state("start upgrade takeover", call(other, "start upgrade takeover", takeoverPath+"start", record{"adapter": record{"kind": "codex"}, "workDir": "/offline", "acceptsInput": true}, 200), "running")
	bound, _ := call(admin, "conversation after upgrade takeover", takeoverConversationPath, nil, 200)["runner"].(record)
	observed["upgrade takeover"] = record{"attempt": takenRun["attempt"], "conversationBoundToBackup": bound["id"] == backupID}
	if outcome := call(other, "complete upgrade takeover", takeoverPath+"complete", record{"summary": "local upgrade recovery", "handledInputIds": []any{takeoverInput["id"]}}, 200); outcome["status"] != "completed" {
		t.Fatal("backup runner could not complete the reclaimed run")
	}
	call(runner, "restore original runner capacity", runners+"/heartbeat", heartbeat, 200)

	_, _ = open("offline-workspace-wait-limit", runnerID)
	busy := claim("claim workspace wait", 1, 1)[0].(record)
	busyID := mutationString(t, mutationObject(t, busy, "run"), "id")
	busyPath := runners + "/runs/" + busyID + "/fail"
	busyFailure := record{"reason": "workspaceBusy"}
	var delays []time.Duration
	for i, expected := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 2 * time.Minute} {
		if i == 2 {
			// The six-hour window starts at the first consecutive busy dispatch.
			ageFirstExecution(busyID, "dispatched", "dispatchedAt", 6*time.Hour-time.Minute)
		}
		result := call(runner, "report workspace busy", busyPath, busyFailure, 200)
		waiting := call(admin, "workspace retry schedule", personalRun+busyID, nil, 200)
		retryAt, retryErr := time.Parse(time.RFC3339Nano, mutationString(t, result, "retryAt"))
		queuedAt, queuedErr := time.Parse(time.RFC3339Nano, mutationString(t, waiting, "queueEnteredAt"))
		delay := retryAt.Sub(queuedAt)
		if retryErr != nil || queuedErr != nil || result["status"] != "queued" || waiting["status"] != "queued" || waiting["failureReason"] != "workspaceBusy" || result["retryAt"] != waiting["availableAt"] || delay != expected {
			t.Fatalf("workspace retry after attempt %d: delay %s, want %s", i+1, delay, expected)
		}
		delays = append(delays, delay)
		claim("workspace retry not due", 1, 0)
		advance("make workspace retry due", `UPDATE ag_runs SET available_at=now()-interval '1 second' WHERE id=$1 AND status='queued' AND available_at IS NOT NULL`, busyID)
		due := mutationObject(t, claim("claim due workspace retry", 1, 1)[0].(record), "run")
		if due["id"] != busyID || due["attempt"] != float64(i+2) {
			t.Fatalf("workspace retry did not claim attempt %d of the same run", i+2)
		}
	}
	claimedBusy := call(admin, "workspace retry after dispatch", personalRun+busyID, nil, 200)
	observed["workspace backoff"] = record{"delays": delays, "availableAtClearedOnDispatch": claimedBusy["availableAt"] == nil}
	ageFirstExecution(busyID, "dispatched", "dispatchedAt", 6*time.Hour+time.Minute)
	observed["workspace wait exhausted"] = call(runner, "workspace busy past six hours", busyPath, busyFailure, 200)
	terminalBusy := call(admin, "expired workspace wait", personalRun+busyID, nil, 200)
	if result := observed["workspace wait exhausted"]; result["status"] != "failed" || result["retryAt"] != nil || terminalBusy["status"] != "failed" || terminalBusy["failureReason"] != "workspaceBusy" || terminalBusy["attempt"] != float64(5) || terminalBusy["availableAt"] != nil || terminalBusy["leaseExpiresAt"] != nil {
		t.Fatal("workspace wait did not end with workspaceBusy after six hours")
	}
	claim("expired workspace wait cannot dispatch", 1, 0)

	_, _ = open("offline-pre-start-limit", runnerID)
	var preStartID string
	const preStartLimit = 10
	for attempt := 1; attempt <= preStartLimit; attempt++ {
		dispatched := mutationObject(t, claim("claim pre-start attempt", 1, 1)[0].(record), "run")
		if attempt == 1 {
			preStartID = mutationString(t, dispatched, "id")
		}
		if dispatched["id"] != preStartID || dispatched["attempt"] != float64(attempt) {
			t.Fatalf("expected pre-start attempt %d of the same run", attempt)
		}
		advance("age unstarted dispatch", `UPDATE ag_runs SET dispatched_at=now()-interval '6 minutes', max_attempts=1 WHERE id=$1 AND status='dispatched' AND started_at IS NULL`, preStartID)
		status, nextAttempt := "queued", attempt+1
		if attempt == preStartLimit {
			status, nextAttempt = "failed", attempt
		}
		snapshot := waitState(preStartID, status)
		if snapshot["attempt"] != float64(nextAttempt) || snapshot["failureReason"] != "startTimeout" || snapshot["availableAt"] != nil || snapshot["leaseExpiresAt"] != nil || snapshot["startedAt"] != nil {
			t.Fatalf("unexpected scheduler outcome for pre-start attempt %d", attempt)
		}
		history, ok := snapshot["executions"].([]any)
		if !ok || len(history) != attempt {
			t.Fatalf("pre-start attempt %d missing execution history", attempt)
		}
		last, ok := history[attempt-1].(record)
		if !ok || last["attempt"] != float64(attempt) || last["failureReason"] != "startTimeout" || last["failureSource"] != "sweeper" || last["finishedAt"] == nil {
			t.Fatalf("pre-start attempt %d missing sweeper outcome", attempt)
		}
		if status == "failed" {
			if snapshot["failureDetail"] != "The runtime did not receive the run in 10 consecutive pre-start attempts." {
				t.Fatal("missing terminal pre-start limit detail")
			}
			observed["pre-start limit"] = record{"attempt": snapshot["attempt"], "reason": snapshot["failureReason"], "source": last["failureSource"], "detail": snapshot["failureDetail"]}
		}
	}
	claim("expired pre-start attempts cannot dispatch", 1, 0)

	sweepOutcome := func(step, runID, status string, attempt int, reason string, detail, source any) record {
		t.Helper()
		snapshot := waitState(runID, status)
		if snapshot["attempt"] != float64(attempt) || snapshot["failureReason"] != reason || snapshot["failureDetail"] != detail || snapshot["failureParams"] != nil || snapshot["availableAt"] != nil || snapshot["leaseExpiresAt"] != nil {
			t.Fatalf("%s: expected %s with %s on attempt %d and no lease or backoff", step, status, reason, attempt)
		}
		history, ok := snapshot["executions"].([]any)
		if !ok || len(history) != 1 {
			t.Fatalf("%s: expected one execution", step)
		}
		last, ok := history[0].(record)
		if !ok || last["attempt"] != float64(1) || last["runnerId"] != runnerID || last["failureReason"] != reason || last["failureSource"] != source || last["finishedAt"] == nil {
			t.Fatalf("%s: incorrect failure in execution history", step)
		}
		observed[step] = record{"status": snapshot["status"], "attempt": snapshot["attempt"], "reason": snapshot["failureReason"], "detail": snapshot["failureDetail"], "source": last["failureSource"]}
		return snapshot
	}

	call(runner, "heartbeat before idle run", runners+"/heartbeat", heartbeat, 200)
	_, _ = open("offline-idle-with-renewals", runnerID)
	idleID := mutationString(t, mutationObject(t, claim("claim idle run", 1, 1)[0].(record), "run"), "id")
	idlePath := start("start idle run", idleID)
	// The default tool policy allows 30 minutes of inactivity. The server sweeps after twice that.
	advance("age below the idle cutoff", `UPDATE ag_runs SET started_at=now()-interval '59 minutes', last_activity_at=now()-interval '59 minutes' WHERE id=$1 AND status='running'`, idleID)
	idle := call(admin, "idle run before renewal", personalRun+idleID, nil, 200)
	lastActivity := mutationString(t, idle, "lastActivityAt")
	var renewedUntil time.Time
	for range 2 {
		advance("shorten lease before renewal", `UPDATE ag_runs SET lease_expires_at=now()+interval '10 seconds' WHERE id=$1 AND status='running'`, idleID)
		lease := call(runner, "renew idle run lease", idlePath+"lease", record{}, 200)
		var err error
		renewedUntil, err = time.Parse(time.RFC3339Nano, mutationString(t, lease, "leaseExpiresAt"))
		if err != nil || !renewedUntil.After(time.Now().Add(20*time.Second)) || lease["cancelRequested"] != false {
			t.Fatal("idle run did not renew its lease")
		}
		if snapshot := call(admin, "idle run after renewal", personalRun+idleID, nil, 200); snapshot["status"] != "running" || snapshot["lastActivityAt"] != lastActivity || snapshot["leaseExpiresAt"] != lease["leaseExpiresAt"] {
			t.Fatal("lease renewal changed activity or failed to persist the lease")
		}
	}
	advance("age past the idle cutoff", `UPDATE ag_runs SET started_at=now()-interval '61 minutes', last_activity_at=now()-interval '61 minutes' WHERE id=$1 AND status='running' AND lease_expires_at>now()`, idleID)
	endedIdle := sweepOutcome("idle with a renewed lease", idleID, "failed", 1, "idleTimeout", "The run reported nothing for too long.", nil)
	idleFinished, err := time.Parse(time.RFC3339Nano, mutationString(t, endedIdle, "finishedAt"))
	if err != nil || !idleFinished.Before(renewedUntil) || endedIdle["runnerId"] != runnerID {
		t.Fatal("idle run did not finish while its assigned runner still had a valid lease")
	}

	_, _ = open("offline-running-and-expired", runnerID)
	offlineRunningID := mutationString(t, mutationObject(t, claim("claim running overlap", 1, 1)[0].(record), "run"), "id")
	start("start running overlap", offlineRunningID)
	_, _ = open("offline-dispatched-and-expired", runnerID)
	offlineDispatchedID := mutationString(t, mutationObject(t, claim("claim dispatched overlap", 1, 1)[0].(record), "run"), "id")
	// Publish both timeouts and the offline status together so a sweep cannot observe only an expired deadline.
	advance("make runner absent and both deadlines overdue", `WITH aged AS (
		UPDATE ag_runs SET
			lease_expires_at=CASE WHEN status='running' THEN now()-interval '1 minute' ELSE lease_expires_at END,
			dispatched_at=CASE WHEN status='dispatched' THEN now()-interval '301 seconds' ELSE dispatched_at END,
			max_attempts=1
		WHERE runner_id=$1 AND ((id=$2 AND status='running') OR (id=$3 AND status='dispatched' AND started_at IS NULL))
		RETURNING id
	) UPDATE ag_runners SET status='offline', last_seen_at=now()-interval '151 seconds'
	WHERE id=$1 AND status='online' AND (SELECT count(*) FROM aged)=2`, runnerID, offlineRunningID, offlineDispatchedID)
	if failed := sweepOutcome("offline running takes priority over lease expiry", offlineRunningID, "failed", 1, "runnerOffline", nil, nil); failed["runnerId"] != runnerID || failed["startedAt"] == nil || failed["finishedAt"] == nil {
		t.Fatal("offline running failure lost the completed execution assignment")
	}
	if queued := sweepOutcome("offline dispatch takes priority over start timeout", offlineDispatchedID, "queued", 2, "runnerOfflineBeforeStart", nil, "sweeper"); queued["runnerId"] != nil || queued["dispatchedAt"] != nil || queued["startedAt"] != nil || queued["finishedAt"] != nil {
		t.Fatal("offline pre-start interruption retained the dispatch")
	}
	if cancelled := call(admin, "cancel offline requeue", personalRun+offlineDispatchedID+"/cancel", record{}, 200); cancelled["status"] != "cancelled" {
		t.Fatal("offline requeue could not be cancelled")
	}

	call(runner, "restore runner after offline sweep", runners+"/heartbeat", heartbeat, 200)
	call(other, "refresh backup for revoke takeover", runners+"/heartbeat", heartbeat, 200)
	revokeConversation, _ := open("offline-upgrade-revoked", "")
	revokeOffer := claim("claim before upgrade and revoke", 1, 1)[0].(record)
	revokeID := mutationString(t, mutationObject(t, revokeOffer, "run"), "id")
	revokePath := start("start before upgrade and revoke", revokeID)
	if result := call(runner, "report upgrade before revoke", revokePath+"fail", record{"reason": "runnerUpgrade"}, 200); result["status"] != "queued" {
		t.Fatal("upgrade did not reserve the requeued run")
	}
	if switched := call(admin, "unbind conversation before revoke", "agents/conversations/"+revokeConversation+"/switchRunner", record{}, 200); switched["runner"] != nil {
		t.Fatal("switchRunner did not release the conversation binding before revoke")
	}
	claimFrom(other, "upgrade reserved before revoke", 1, 0)
	// Stock has no registered job producer. Seed dispatched build jobs and report through the runner API.
	seedJob := func() string {
		t.Helper()
		id := uuid.NewString()
		_, err := db.ExecContext(t.Context(), `INSERT INTO ag_jobs (
			id, kind, executor, actor_user_id, via, spec, status, runner_id, held_by,
			dispatched_at, last_activity_at, lease_expires_at, created_at, updated_at
		) VALUES ($1, 'build', 'build', $2, 'manual', $3, 'dispatched', $4::text, json_build_array($4::text),
			now(), now(), now()+interval '1 minute', now(), now())`, id, mutationString(t, before, "actorUserId"),
			`{"repo":{"url":"https://example.invalid/local.git","ref":"main"},"command":{"argv":["parity-build"]}}`, runnerID)
		if problem, ok := err.(interface{ SQLState() string }); ok {
			t.Fatalf("could not seed dispatched build job (SQLSTATE %s)", problem.SQLState())
		}
		if err != nil {
			t.Fatal("could not seed dispatched build job")
		}
		return id
	}
	jobPath := func(id string) string { return runners + "/jobs/" + id + "/" }
	startJob := func(id string) {
		t.Helper()
		path := jobPath(id)
		state("dispatched job status", call(runner, "dispatched job status", path+"status", nil, 200), "dispatched")
		state("start build job", call(runner, "start build job", path+"start", record{"workDir": "/offline/build"}, 200), "running")
	}
	const buildSHA = "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678"
	buildResult := record{"kind": "build", "sha": buildSHA, "exitCode": float64(0), "durationMs": float64(10), "outputs": []any{}}
	jobCompletion := record{"result": buildResult}
	jobID := seedJob()
	startJob(jobID)
	advance("request cancellation of running job", `UPDATE ag_jobs SET cancel_requested_at=now() WHERE id=$1 AND status='running'`, jobID)
	jobLease := call(runner, "renew pending-cancellation job", jobPath(jobID)+"lease", record{}, 200)
	if jobLease["status"] != "running" || jobLease["cancelRequested"] != true {
		t.Fatal("job lease did not inform the holder of cancellation")
	}
	observed["complete job with pending cancellation"] = call(runner, "complete job with pending cancellation", jobPath(jobID)+"complete", jobCompletion, 200)
	jobStatus := call(runner, "completed job status", jobPath(jobID)+"status", nil, 200)
	if !reflect.DeepEqual(observed["complete job with pending cancellation"], record{"status": "completed"}) ||
		!reflect.DeepEqual(jobStatus, record{"status": "completed", "cancelRequested": true, "leaseExpiresAt": nil}) {
		t.Fatal("completion must record the reported build result despite pending cancellation")
	}
	observed["completed job status"] = jobStatus
	var storedResult []byte
	var completedWorkDir, completedSHA string
	var completedExitCode int
	if err := db.QueryRowContext(t.Context(), `SELECT result, work_dir, sha, exit_code FROM ag_jobs
		WHERE id=$1 AND finished_at IS NOT NULL AND lease_expires_at IS NULL AND failure_reason IS NULL`, jobID).
		Scan(&storedResult, &completedWorkDir, &completedSHA, &completedExitCode); err != nil {
		t.Fatal("could not read completed build facts")
	}
	var savedBuild record
	if json.Unmarshal(storedResult, &savedBuild) != nil || !reflect.DeepEqual(savedBuild, buildResult) || completedWorkDir != "/offline/build" || completedSHA != buildSHA || completedExitCode != 0 {
		t.Fatal("job start and completion did not persist the reported work directory and result")
	}
	if problem := call(runner, "replayed job completion", jobPath(jobID)+"complete", jobCompletion, 400); problem["reason"] != "RUN_NOT_ACTIVE" {
		t.Fatal("completed job still accepted completion reports")
	}

	staleJobID := seedJob()
	startJob(staleJobID)
	advance("expire running job lease", `UPDATE ag_jobs SET lease_expires_at=now()-interval '1 minute' WHERE id=$1 AND status='running'`, staleJobID)
	deadline := time.Now().Add(8 * time.Second)
	for {
		var queued bool
		if err := db.QueryRowContext(t.Context(), `SELECT status='queued' AND attempt=2 AND failure_reason='leaseExpired'
			AND runner_id IS NULL AND lease_expires_at IS NULL AND available_at IS NULL
			AND dispatched_at IS NULL AND started_at IS NULL FROM ag_jobs WHERE id=$1`, staleJobID).Scan(&queued); err != nil {
			t.Fatal("could not read swept job")
		}
		if queued {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("lease sweep did not return the job to the queue for its next attempt")
		}
		time.Sleep(100 * time.Millisecond)
	}
	stalePath := jobPath(staleJobID)
	for _, action := range []string{"lease", "start", "complete"} {
		body := record{}
		if action == "complete" {
			body = jobCompletion
		}
		if problem := call(runner, "stale job "+action, stalePath+action, body, 409); problem["reason"] != "LEASE_LOST" || !reflect.DeepEqual(problem["metadata"], record{"status": "queued"}) {
			t.Fatalf("old holder did not lose permission to %s the requeued job", action)
		}
	}
	if problem := call(other, "job unknown to second runner", stalePath+"status", nil, 403); problem["reason"] != "RUN_NOT_OWNED" {
		t.Fatal("job disclosed its status to a runner that never held it")
	}
	jobBeat := record{"version": heartbeat["version"], "features": heartbeat["features"], "tools": tools, "active": []any{},
		"load": heartbeat["load"], "jobs": []record{{"jobId": staleJobID}}}
	reconciled := mutationObject(t, call(runner, "reconcile expired job", runners+"/heartbeat", jobBeat, 200), "jobs")
	if !reflect.DeepEqual(reconciled, record{"cancelRequested": []any{}, "release": []any{staleJobID}}) {
		t.Fatal("old holder was not told to release its job")
	}
	observed["expired job heartbeat"] = record{"releaseCount": len(reconciled["release"].([]any)), "cancelRequested": reconciled["cancelRequested"]}
	var unchanged bool
	if err := db.QueryRowContext(t.Context(), `SELECT status='queued' AND attempt=2 AND result IS NULL
		AND runner_id IS NULL AND lease_expires_at IS NULL FROM ag_jobs WHERE id=$1`, staleJobID).Scan(&unchanged); err != nil || !unchanged {
		t.Fatal("stale reports changed the requeued job")
	}

	mutationRequest(t, admin, "revoke runner", "POST", personal+"/"+runnerID+"/revoke", record{}, "", "", 200)
	call(runner, "revoked heartbeat", runners+"/heartbeat", heartbeat, 401)
	revokeTakeover := claimFrom(other, "take over reserved run after revoke", 1, 1)[0].(record)
	revokeRun := mutationObject(t, revokeTakeover, "run")
	if revokeRun["id"] != revokeID || revokeRun["attempt"] != float64(2) || !reflect.DeepEqual(revokeTakeover["inputs"], revokeOffer["inputs"]) {
		t.Fatal("revocation did not release the same run and its pending input before the reservation expired")
	}
	if snapshot := call(admin, "reserved run dispatched after revoke", personalRun+revokeID, nil, 200); snapshot["runnerId"] != backupID || snapshot["status"] != "dispatched" {
		t.Fatal("backup did not receive the dispatch after revoke")
	}
	state("start revoke takeover", call(other, "start revoke takeover", revokePath+"start", record{"adapter": record{"kind": "codex"}, "workDir": "/offline", "acceptsInput": true}, 200), "running")
	revokeInputID := mutationString(t, revokeOffer["inputs"].([]any)[0].(record), "id")
	finished := call(other, "complete revoke takeover", revokePath+"complete", record{"summary": "local revoke recovery", "handledInputIds": []string{revokeInputID}}, 200)
	if finished["status"] != "completed" {
		t.Fatal("backup could not complete the run released by revoke")
	}
	observed["upgrade takeover after revoke"] = record{"attempt": revokeRun["attempt"], "status": finished["status"]}

	const requesterName = "parityrunrequester"
	requesterAccount := mutationObject(t, mutationRequest(t, admin, "create conversation requester", http.MethodPost, "users", record{
		"username": requesterName, "name": "Parity Run Requester", "email": requesterName + "@example.test", "password": password,
	}, fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString()), "", 201), "data")
	requesterID := mutationString(t, requesterAccount, "id")
	requester := newTestApp(t, admin.url)
	mutationRequest(t, requester, "sign in conversation requester", http.MethodPost, "auth/sign-in/username", record{"username": requesterName, "password": password}, "", "", 200)
	advance("use an agent owned by the other fixture user", `UPDATE ag_agents SET owner_user_id=$2,access='everyone' WHERE id=$1`, agentID, requesterID)
	commentConversation, _ := open("offline-comment-owner", backupID)
	commentOffer := claimFrom(other, "claim conversation comment", 1, 1)[0].(record)
	commentRunID := mutationString(t, mutationObject(t, commentOffer, "run"), "id")
	commentPath := runners + "/runs/" + commentRunID + "/"
	commentRecord := personalRun + commentRunID
	commentRun := call(admin, "conversation owner before requester change", commentRecord, nil, 200)
	for _, key := range []string{"commentRootRunId", "commentExecution", "commentOwnerKey"} {
		if value, ok := commentRun[key]; !ok || value != nil {
			t.Fatalf("conversation run should expose null %s", key)
		}
	}
	var ownerID, firstMessageID string
	if err := db.QueryRowContext(t.Context(), `SELECT c.user_id, m.id
		FROM ag_conversations c JOIN ag_conversation_messages m ON m.conversation_id=c.id
		WHERE c.id=$1 AND m.seq=1 AND m.role='user'`, commentConversation).Scan(&ownerID, &firstMessageID); err != nil {
		t.Fatalf("read conversation owner and first message: %v", err)
	}
	if ownerID == requesterID || commentRun["actorUserId"] != ownerID || commentRun["ownerUserId"] != ownerID || commentRun["requestedByUserId"] != ownerID {
		t.Fatal("the conversation owner must own and request its run")
	}
	state("start conversation comment", call(other, "start conversation comment", commentPath+"start", record{"adapter": record{"kind": "codex"}, "workDir": "/offline", "acceptsInput": true}, 200), "running")
	// Conversation chat always submits as its owner. Seed alternate requester attribution on the held run.
	advance("change only the stored requester", `UPDATE ag_runs SET requested_by_user_id=$2 WHERE id=$1 AND status='running'`, commentRunID, requesterID)
	call(requester, "requester alone cannot cancel conversation run", commentRecord+"/cancel", record{}, 404)
	const followupText = "A comment from the conversation owner"
	commentMessage := call(admin, "queue comment after requester change", "agents/conversations/"+commentConversation+"/queue", record{"message": record{
		"id": "offline-comment-followup", "role": "user", "parts": []record{{"type": "text", "text": followupText}},
	}}, 200)
	firstComment := commentOffer["inputs"].([]any)[0].(record)
	checkComment := func(input record, messageID string, seq int, value string) {
		t.Helper()
		payload := record{"trigger": "message", "conversationId": commentConversation, "messageId": messageID, "seq": float64(seq)}
		author := mutationObject(t, input, "actor")
		if input["type"] != "comment" || input["text"] != value || !reflect.DeepEqual(input["payload"], payload) || author["kind"] != "user" || author["id"] != ownerID {
			t.Fatal("conversation input did not preserve the comment payload and owner attribution")
		}
	}
	checkComment(firstComment, firstMessageID, 1, "Local parity task")
	arrived := call(other, "deliver comment after requester change", commentPath+"status", nil, 200)
	state("deliver comment after requester change", arrived, "running")
	commentInputs := arrived["inputs"].([]any)
	if len(commentInputs) != 2 || !reflect.DeepEqual(commentInputs[0], firstComment) {
		t.Fatal("runner did not receive the first comment followed by the new one")
	}
	followupComment := commentInputs[1].(record)
	checkComment(followupComment, mutationString(t, commentMessage, "id"), 2, followupText)
	if !reflect.DeepEqual(followupComment["actor"], firstComment["actor"]) {
		t.Fatal("requester change replaced the author of a conversation comment")
	}
	ownerCancel := call(admin, "owner cancels after requester change", commentRecord+"/cancel", record{}, 200)
	if ownerCancel["status"] != "running" || ownerCancel["cancelledById"] != ownerID || ownerCancel["requestedByUserId"] != requesterID || ownerCancel["ownerUserId"] != ownerID {
		t.Fatal("cancellation did not preserve independent owner and requester attribution")
	}
	followupCommentID := mutationString(t, followupComment, "id")
	pickup := call(other, "acknowledge comment during cancellation", commentPath+"events", record{"events": []record{{
		"seq": 1, "at": time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), "type": "input", "content": followupText, "meta": record{"inputId": followupCommentID},
	}}}, 200)
	if pickup["accepted"] != float64(1) || pickup["cancelRequested"] != true {
		t.Fatal("runner did not accept the late pickup while reporting cancellation")
	}
	commentCancelled := call(other, "finish comment cancellation", commentPath+"cancelAck", record{
		"handledInputIds": []string{mutationString(t, firstComment, "id"), followupCommentID},
	}, 200)
	if commentCancelled["status"] != "cancelled" {
		t.Fatal("runner did not finish the cancelled conversation run")
	}
	claimFrom(other, "acknowledged comment is not dispatched again", 1, 0)
	commentRetry := call(admin, "retry as conversation owner", commentRecord+"/retry", record{}, 200)
	commentRetryID := mutationString(t, commentRetry, "id")
	if commentRetry["actorUserId"] != ownerID || commentRetry["ownerUserId"] != ownerID || commentRetry["requestedByUserId"] != ownerID || commentRetry["retryOfRunId"] != commentRunID {
		t.Fatal("explicit retry did not attribute the new request to the conversation owner")
	}
	commentRetryInputs := call(admin, "comment retry inputs", personalRun+commentRetryID, nil, 200)["inputs"].([]any)
	if len(commentRetryInputs) != 1 || commentRetryInputs[0].(record)["type"] != "retry" || !reflect.DeepEqual(commentRetryInputs[0].(record)["actor"], firstComment["actor"]) {
		t.Fatal("retry carried an acknowledged comment or used its previous requester")
	}
	call(admin, "cancel unused comment retry", personalRun+commentRetryID+"/cancel", record{}, 200)
	observed["conversation comment cancellation"] = record{"inputType": followupComment["type"], "trigger": mutationObject(t, followupComment, "payload")["trigger"], "pickupAccepted": pickup["accepted"], "finishStatus": commentCancelled["status"], "retryInputType": commentRetryInputs[0].(record)["type"]}

	call(other, "refresh backup for quota checks", runners+"/heartbeat", heartbeat, 200)
	quotaEvent := func(seq int, replace bool, windows ...record) record {
		q := record{"windows": windows}
		if replace {
			q["replacesUsage"] = true
		}
		return record{"seq": seq, "type": "status", "at": time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), "meta": record{"quota": q}}
	}
	window := func(name string, used int) record {
		return record{"scope": "tool", "window": name, "target": "", "usedPercent": used, "resetsAt": nil, "exhausted": used == 100}
	}
	checkQuota := func(step string, expected map[string]int, marks int) int {
		t.Helper()
		var raw string
		var revision, n int
		if err := db.QueryRowContext(t.Context(), `SELECT quota_revision,quota_usage::text, jsonb_array_length(unavailable_models::jsonb) FROM ag_runners WHERE id=$1`, backupID).Scan(&revision, &raw, &n); err != nil {
			t.Fatal(step, err)
		}
		var samples []record
		if err := json.Unmarshal([]byte(raw), &samples); err != nil || len(samples) != len(expected) || n != marks {
			t.Fatal(step, "wrong samples or marks", len(samples), n, err)
		}
		for _, s := range samples {
			percent, ok := expected[mutationString(t, s, "window")]
			if !ok || s["tool"] != "codex" || s["usedPercent"] != float64(percent) || s["exhausted"] != (percent == 100) || s["target"] != "" || s["scope"] != "tool" {
				t.Fatal(step, "wrong scope or usage")
			}
		}
		observed[step] = record{"marks": n, "windows": len(samples), "revision": revision}
		return revision
	}
	postQuota := func(path string, batch ...record) {
		t.Helper()
		call(other, "quota observation", path+"events", record{"events": batch}, 200)
	}
	_, _ = open("offline-quota-live", backupID)
	probe := claimFrom(other, "claim for telemetry", 1, 1)[0].(record)
	probePath := runners + "/runs/" + mutationString(t, mutationObject(t, probe, "run"), "id") + "/"
	state("start telemetry", call(other, "start telemetry", probePath+"start", record{"adapter": record{"kind": "codex"}, "workDir": "/offline", "acceptsInput": true}, 200), "running")
	postQuota(probePath, quotaEvent(1, false, window("retired", 45)), quotaEvent(2, false, window("short", 35)))
	checkQuota("partial samples", map[string]int{"retired": 45, "short": 35}, 0)
	postQuota(probePath, quotaEvent(3, false, window("interim", 61)), quotaEvent(4, true, window("short", 52)), quotaEvent(5, false, window("short", 64), record{"scope": "model", "window": "unrelated", "target": "different", "resetsAt": nil, "exhausted": true}))
	checkQuota("full snapshot and unrelated target", map[string]int{"short": 64}, 0)
	exhausted := window("short", 100)
	reported := quotaEvent(6, false, exhausted)
	postQuota(probePath, reported)
	checkQuota("quota exhausted live", map[string]int{"short": 100}, 1)
	clearShort := func() {
		call(admin, "clear live quota", personal+"/"+backupID+"/quota/clear", record{"tool": "codex", "scope": "tool", "target": "", "window": "short"}, 204)
	}
	clearShort()
	cleared := checkQuota("quota cleared live", map[string]int{}, 0)
	postQuota(probePath, reported)
	if checkQuota("repeated sequence", map[string]int{}, 0) != cleared {
		t.Fatal("duplicate rewrote quota revision")
	}
	postQuota(probePath, quotaEvent(7, false, exhausted))
	checkQuota("renewed quota", map[string]int{"short": 100}, 1)
	clearShort()
	cleared = checkQuota("owner cleared again", map[string]int{}, 0)
	call(other, "late quota failure", probePath+"fail", record{"reason": "toolQuota", "quota": record{"windows": []record{exhausted}}}, 200)
	if checkQuota("failure replay", map[string]int{}, 0) != cleared {
		t.Fatal("failure reinstated a cleared observation")
	}
	quotaConversation, _ := open("offline-quota-window", backupID)
	var quotaRunID string
	if err := db.QueryRowContext(t.Context(), `SELECT id FROM ag_runs WHERE subject_kind='conversation' AND subject_id=$1 AND status='queued'`, quotaConversation).Scan(&quotaRunID); err != nil {
		t.Fatal("could not locate the queued run for the quota check")
	}
	// Move the reset clock and ceiling independently of the live telemetry exercise.
	advance("exhaust a quota window", `UPDATE ag_runners SET unavailable_models=json_build_array(
		json_build_object('reason','toolQuota','tool','codex','scope','tool','model','','window','short','resetsAt',now()+interval '1 hour','at',now(),'reported','[]'::json),
		json_build_object('reason','toolQuota','tool','codex','scope','model','model','other-model','window','account','resetsAt',NULL,'at',now(),'reported','[]'::json)
	) WHERE id=$1`, backupID)
	claimFrom(other, "live quota window blocks the run", 1, 0)
	advance("expire the exhausted window and reach the quota ceiling", `UPDATE ag_runners SET
		unavailable_models=jsonb_set(unavailable_models::jsonb, '{0,resetsAt}', to_jsonb(now()-interval '1 hour'))::json,
		quota_limits='{"codex":80}',
		quota_usage=json_build_array(json_build_object('tool','codex','scope','tool','target','','window','long','usedPercent',80,'resetsAt',NULL,'exhausted',false,'observedAt',now()))
		WHERE id=$1`, backupID)
	claimFrom(other, "quota ceiling blocks an unexhausted window", 1, 0)
	quotaQueued := call(admin, "quota blocked run remains queued", personalRun+quotaRunID, nil, 200)
	if quotaQueued["status"] != "queued" || quotaQueued["runnerId"] != nil || quotaQueued["attempt"] != float64(1) {
		t.Fatal("quota checks must leave the work queued without consuming an attempt")
	}
	call(admin, "clear only the ceiling window", personal+"/"+backupID+"/quota/clear", record{"tool": "codex", "scope": "tool", "target": "", "window": "long"}, 204)
	quotaOffer := claimFrom(other, "claim after expiry and quota clearance", 1, 1)[0].(record)
	quotaRun := mutationObject(t, quotaOffer, "run")
	if quotaRun["id"] != quotaRunID || quotaRun["attempt"] != float64(1) || len(quotaOffer["inputs"].([]any)) != 1 {
		t.Fatal("unblocked claim must deliver the previously queued run and its original input")
	}
	quotaPath := runners + "/runs/" + quotaRunID + "/"
	state("start quota-released run", call(other, "start quota-released run", quotaPath+"start", record{"adapter": record{"kind": "codex"}, "workDir": "/offline", "acceptsInput": true}, 200), "running")
	quotaInput := mutationString(t, quotaOffer["inputs"].([]any)[0].(record), "id")
	quotaCompleted := call(other, "complete quota-released run", quotaPath+"complete", record{"summary": "local quota recovery", "handledInputIds": []string{quotaInput}}, 200)
	if quotaCompleted["status"] != "completed" {
		t.Fatal("runner could not complete the quota-released run")
	}
	observed["run waits for quota"] = record{"queuedStatus": quotaQueued["status"], "attempt": quotaRun["attempt"], "finishStatus": quotaCompleted["status"]}

	mutationRequest(t, admin, "revoke backup", "POST", personal+"/"+backupID+"/revoke", record{}, "", "", 200)
	return observed
}
