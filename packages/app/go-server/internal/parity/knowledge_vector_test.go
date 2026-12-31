package parity

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
)

func TestPostgresKnowledgeVectorParity(t *testing.T) {
	if os.Getenv("NB_KNOWLEDGE_VECTOR_PARITY") != "1" {
		t.Skip("requires private pgvector and exclusive use of the loopback Ollama port")
	}
	runKnowledgeParity(t, true)
}

type knowledgeEmbedding struct {
	reject atomic.Bool
	calls  atomic.Int64
}

func (e *knowledgeEmbedding) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Model string
		Input []string
	}
	if r.Method != "POST" || r.URL.Path != "/api/embed" || json.NewDecoder(r.Body).Decode(&request) != nil || request.Model != "parity-embedding" || len(request.Input) == 0 {
		http.Error(w, "unexpected request", 400)
		return
	}
	e.calls.Add(1)
	values := make([][]float64, len(request.Input))
	for i := range values {
		values[i] = []float64{1, 0}
		if strings.Contains(request.Input[i], "Coral reef") || request.Input[i] == "lagoon" {
			values[i] = []float64{0.6, 0.8}
		}
		if e.reject.Load() {
			values[i] = []float64{1}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(record{"model": request.Model, "embeddings": values, "total_duration": 1, "load_duration": 1, "prompt_eval_count": len(values)})
}

func exerciseKnowledgeVectors(t *testing.T, db *sql.DB, password string, people knowledgeFixturePeople, start func(*testing.T) testApp) map[string]record {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:11434")
	if err != nil {
		t.Fatal("cannot exclusively bind the local Ollama test endpoint")
	}
	var embedding knowledgeEmbedding
	server := httptest.NewUnstartedServer(&embedding)
	server.Listener.Close()
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	results := map[string]record{}

	var docID, active, configPath, agentPath string
	var oldReceipt, rebuildBody, replacement record
	request := func(t *testing.T, app testApp, method, path string, body record, status int) record {
		t.Helper()
		return mutationObject(t, mutationRequest(t, app, method+" "+path, method, path, body, "", "", status), "data")
	}
	input := func(revision string) record {
		return record{"requestId": uuid.NewString(), "expectedRevision": revision, "acknowledgeFullRebuild": true}
	}
	next := func(t *testing.T, prev string) string {
		n, err := strconv.ParseInt(prev, 10, 64)
		if err != nil {
			t.Fatal("invalid index revision")
		}
		return strconv.FormatInt(n+1, 10)
	}
	waitWork := func(t *testing.T, step, gid string) {
		t.Helper()
		waitForKnowledgeState(t, db, step, `SELECT EXISTS(SELECT 1 FROM kb_index_work w JOIN kb_index_sources s ON s.doc_id=w.doc_id WHERE w.generation_id=$1 AND w.doc_id=$2 AND w.state='done' AND w.applied_revision=s.revision AND w.wanted_revision=s.revision AND w.prepared_chunks=1 AND w.total_chunks=1 AND w.error_reason IS NULL)`, gid, docID)
	}
	search := func(t *testing.T, app testApp, step string, want int, version float64) {
		t.Helper()
		before := embedding.calls.Load()
		response := mutationRequest(t, app, step, "GET", "knowledge/search?q=tundra", nil, "", "", 200)
		rows, ok := response["data"].([]any)
		if !ok || len(rows) != want {
			t.Fatalf("%s: got %d hits, expected %d", step, len(rows), want)
		}
		if want > 0 {
			hit := rows[0].(record)
			if hit["docId"] != docID || hit["version"] != version || embedding.calls.Load() == before {
				t.Fatalf("%s: wrong document or no embedding call", step)
			}
			results[step] = record{"title": hit["title"], "version": hit["version"], "providers": hit["providers"]}
		}
	}

	if !t.Run("publish", func(t *testing.T) {
		admin := start(t)
		assert := func(step string, actual, want record) {
			t.Helper()
			for field, value := range want {
				if got, exists := actual[field]; !exists || !reflect.DeepEqual(got, value) {
					t.Fatalf("%s: unexpected %s", step, field)
				}
			}
		}
		capture := func(step string, actual record, fields ...string) {
			t.Helper()
			view := make(record, len(fields))
			for _, field := range fields {
				value, ok := actual[field]
				if !ok {
					t.Fatalf("%s: missing %s", step, field)
				}
				view[field] = value
			}
			results[step] = view
		}
		knowledgeLogin(t, admin, "parityroot", password)
		readerID := people.Reader.ID
		reader := newTestApp(t, admin.url)
		knowledgeLogin(t, reader, knowledgeFixtureReader, password)
		writeIndex := func(client testApp, step, action string, body record, status int) record {
			t.Helper()
			method, route := "PUT", "knowledge/indexingSettings"
			if action != "save" {
				method = "POST"
				route += "/" + action
			}
			return mutationRequest(t, client, step, method, route, body, "", "", status)
		}
		activate := func(step, operation string, body record, revision string) string {
			t.Helper()
			status := 202
			if operation == "save" {
				status = 200
			}
			receipt := mutationObject(t, writeIndex(admin, step, operation, body, status), "data")
			assert(step, receipt, record{"requestId": body["requestId"], "revision": revision, "enabled": true, "changed": true})
			capture(step, receipt, "revision", "enabled", "changed")
			if !reflect.DeepEqual(receipt, mutationObject(t, writeIndex(admin, step+" replay", operation, body, status), "data")) {
				t.Fatalf("%s: replay changed original receipt", step)
			}
			gid := mutationString(t, receipt, "generationId")
			waitForKnowledgeState(t, db, step+" published", `SELECT EXISTS(SELECT 1 FROM kb_index_generations g JOIN kb_indexing_settings s ON g.id=s.active_generation_id WHERE g.id=$1 AND s.id='global' AND s.building_generation_id IS NULL AND g.scan_complete AND g.state='active' AND g.published_at IS NOT NULL)`, gid)
			var ownsTarget bool
			if err := db.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM kb_index_generations g JOIN kb_indexing_settings s ON g.id=s.active_generation_id JOIN __kb_index_targets t ON t."generationId"=g.id AND t."namespace"=s.namespace WHERE g.id=$1 AND t.state='open' AND t."identityHash"=g.config_hash)`, gid).Scan(&ownsTarget); err != nil || !ownsTarget {
				t.Fatalf("%s: backend ownership does not match active generation", step)
			}
			waitWork(t, step+" applied", gid)
			if operation == "rebuild" {
				oldReceipt = receipt
			}
			return gid
		}
		service := request(t, admin, "POST", "agents/services", record{"title": "Parity Local Embeddings", "provider": "ollama", "baseUrl": "http://127.0.0.1:11434/api", "models": []record{{"value": "parity-embedding", "kind": "embedding", "dimensions": 2}, {"value": "parity-new", "kind": "chat"}, {"value": "parity-chat", "kind": "chat"}}}, 201)
		docID = mutationString(t, request(t, admin, "POST", "knowledge/docs", record{"scope": "default", "title": "Winter guide", "content": "Polar travel"}, 201), "id")
		settings := "knowledge/indexingSettings"
		rev := mutationString(t, request(t, admin, "GET", settings, nil, 200), "revision")
		modelService := mutationString(t, service, "name")
		const chats = "agents/conversations"
		selected := record{"modelService": modelService, "model": "parity-chat"}
		refuseChat := func(step string, body record, reason string) {
			t.Helper()
			problem := mutationObject(t, mutationRequest(t, admin, step, "POST", chats, body, "", "", 400), "error")
			assert(step, problem, record{"reason": "INVALID_REQUEST", "metadata": record{"reason": reason}})
			capture(step, problem, "reason", "status", "message", "metadata")
		}
		refuseChat("unregistered panel model", record{"agentId": "online", "selectedModel": selected}, "CHAT_AGENT_UNAVAILABLE")
		refuseChat("no panel agents", record{"agentId": "online"}, "NO_CHAT_AGENT")
		register := func(model string) string {
			t.Helper()
			body := record{"modelService": modelService, "agents": []record{{"model": model}}}
			rows, ok := mutationRequest(t, admin, "register "+model, "POST", "agents/chatAgents", body, "", "", 201)["data"].([]any)
			if !ok || len(rows) != 1 {
				t.Fatal("expected one Chat Agent")
			}
			return "agents/" + mutationString(t, rows[0].(record), "id")
		}
		agentPath = register("parity-chat")
		request(t, admin, "PATCH", agentPath, record{"expectedRevision": 1, "webSearch": false, "effort": "high"}, 200)
		replacement = record{"modelService": modelService, "model": "parity-new"}
		for _, check := range []struct {
			step  string
			value any
		}{{"policy override", record{"knowledgeRetrieval": "always"}}, {"undeclared empty variables", record{}}, {"malformed variables", []string{"always"}}} {
			body := record{"agentId": "online", "selectedModel": selected, "config": record{"context": record{"variable": check.value}}}
			problem := mutationObject(t, mutationRequest(t, admin, check.step, "POST", chats, body, "", "", 400), "error")
			capture(check.step, problem, "reason", "status", "message")
		}
		created := request(t, admin, "POST", chats, record{"agentId": "online"}, 201)
		chatID := mutationString(t, created, "id")
		configPath = chats + "/" + chatID + "/config"
		view := request(t, admin, "GET", configPath, nil, 200)
		assert("active Chat Agent defaults", view, record{"selectedModel": selected, "thinking": "high", "webSearch": false})
		notAvailable := mutationObject(t, mutationRequest(t, admin, "switch to absent agent", "PATCH", configPath, record{"config": record{}, "selectedModel": replacement}, "", "", 400), "error")
		assert("absent target", notAvailable, record{"metadata": record{"reason": "CHAT_AGENT_UNAVAILABLE"}})
		prompt := mutationString(t, view, "systemPrompt")
		if !strings.Contains(prompt, "Retrieval policy: on-demand.") || strings.Count(prompt, "Knowledge retrieval") != 1 || strings.Contains(prompt, "Retrieval policy: always.") {
			t.Fatal("incorrect default Knowledge policy")
		}
		capture("new conversation policy", view, "systemPrompt", "scope")
		problem := mutationObject(t, mutationRequest(t, admin, "override retrieval policy", "PATCH", configPath, record{"config": record{"context": record{"variable": record{"knowledgeRetrieval": "always"}}}}, "", "", 400), "error")
		capture("override retrieval policy", problem, "reason", "status", "message")
		register("parity-new")
		switched := request(t, admin, "PATCH", configPath, record{"config": record{}, "selectedModel": replacement}, 200)
		assert("switch to enabled model", switched, record{"selectedModel": replacement, "thinking": "provider-default", "systemPrompt": prompt})
		back := request(t, admin, "PATCH", configPath, record{"config": record{"webSearch": true}, "selectedModel": selected}, 200)
		assert("switch back to restricted search", back, record{"selectedModel": selected, "thinking": "high", "webSearch": false, "systemPrompt": prompt})
		var persisted string
		if err := db.QueryRowContext(t.Context(), `SELECT metadata::jsonb#>>'{onlineAgent,config,systemPrompt}' FROM ag_conversations WHERE id=$1 AND (SELECT count(*) FROM ag_conversations)=1`, chatID).Scan(&persisted); err != nil || persisted != prompt {
			t.Fatal("new prompt was not preserved in a single snapshot")
		}
		if _, err := db.ExecContext(t.Context(), `UPDATE ag_conversations SET metadata=jsonb_set(metadata::jsonb,'{onlineAgent,config,systemPrompt}',to_jsonb($2::text)) WHERE id=$1`, chatID, "Existing conversation prompt"); err != nil {
			t.Fatal("could not stage saved prompt")
		}
		embeddingRef := record{"modelService": modelService, "model": "parity-embedding"}
		for _, test := range []struct {
			step    string
			options record
			field   string
		}{
			{"illegal legacy table", record{"table": "invalid-table", "embedding": embeddingRef}, "options.table"},
			{"missing embedding option", record{}, "options.embedding"},
			{"blank embedding model", record{"embedding": record{"modelService": modelService, "model": " "}}, "options.embedding.model"},
			{"unknown storage option", record{"embedding": embeddingRef, "schema": "other"}, "options"},
		} {
			body := input(rev)
			body["config"] = record{"version": 1, "key": "local", "options": test.options}
			failure := mutationObject(t, writeIndex(admin, test.step, "save", body, 400), "error")
			assert(test.step, failure, record{"reason": "INDEXING_OPTIONS_INVALID", "status": "INVALID_ARGUMENT", "fieldViolations": []any{record{"field": test.field, "description": "Invalid indexing value."}}})
			capture(test.step, failure, "reason", "status", "fieldViolations")
		}
		unknown := input(rev)
		unknown["config"] = record{"version": 1, "key": "local", "options": record{"embedding": record{"modelService": "missing-embedding-service", "model": "parity-embedding"}}}
		failure := mutationObject(t, writeIndex(admin, "unregistered model service", "save", unknown, 400), "error")
		assert("unregistered model service", failure, record{"reason": "INDEXING_MODEL_UNKNOWN", "status": "INVALID_ARGUMENT"})
		if _, ok := failure["fieldViolations"]; ok {
			t.Fatal("unregistered model reported as a malformed field")
		}
		waitForKnowledgeState(t, db, "invalid plans left no receipts or generations", `SELECT NOT EXISTS(SELECT FROM kb_index_requests) AND NOT EXISTS(SELECT FROM kb_index_generations)`)
		save := input(rev)
		save["config"] = record{"version": 1, "key": "local", "options": record{"embedding": embeddingRef, "table": "legacy_vectors"}}
		first := activate("enable local vectors", "save", save, next(t, rev))
		normal := mutationObject(t, request(t, admin, "GET", settings, nil, 200), "config")
		if !reflect.DeepEqual(normal, record{"version": float64(1), "key": "local", "options": record{"embedding": embeddingRef}}) {
			t.Fatal("legacy table was retained in indexing settings")
		}
		search(t, admin, "initial semantic search", 1, 1)
		search(t, reader, "unreadable semantic document", 0, 0)
		rebuildBody = input(next(t, rev))
		active = activate("rebuild local vectors", "rebuild", rebuildBody, next(t, next(t, rev)))
		if active == first {
			t.Fatal("rebuild reused previous generation")
		}

		var retired bool
		if err := db.QueryRowContext(t.Context(), "SELECT state='retired' AND retired_at IS NOT NULL AND cleanup_after>retired_at FROM kb_index_generations WHERE id=$1", first).Scan(&retired); err != nil || !retired {
			t.Fatal("previous generation was not retired")
		}
		permissions := "knowledge/docs/" + docID + "/permissions"
		request(t, admin, "PUT", permissions, record{"mode": "custom", "entries": []record{{"subject": record{"type": "user", "id": readerID}, "level": "read"}}}, 200)
		waitWork(t, "granted ACL", active)
		search(t, reader, "granted semantic search", 1, 1)
		request(t, admin, "PUT", permissions, record{"mode": "custom", "entries": []record{}}, 200)
		search(t, reader, "revoked semantic search", 0, 0)
		waitWork(t, "revoked ACL", active)
		embedding.reject.Store(true)
		request(t, admin, "PATCH", "knowledge/docs/"+docID, record{"expectedVersion": 1, "content": "Winter travel checklist"}, 200)
		waitForKnowledgeState(t, db, "embedding dimension mismatch", `SELECT EXISTS(SELECT 1 FROM kb_index_work WHERE generation_id=$1 AND doc_id=$2 AND state='failed' AND error_reason IS NOT NULL AND wanted_revision>applied_revision)`, active, docID)
		embedding.reject.Store(false)
		search(t, admin, "stale vectors suppressed", 0, 0)
		var owner string
		if err := db.QueryRowContext(t.Context(), "SELECT resource_hash FROM kb_index_generations WHERE id=$1", active).Scan(&owner); err != nil {
			t.Fatal("missing resource identity")
		}
		if _, err := db.ExecContext(t.Context(), "UPDATE kb_index_generations SET resource_hash=repeat('0',64) WHERE id=$1", active); err != nil {
			t.Fatal("could not isolate ownership mismatch")
		}
		rejected := input(mutationString(t, oldReceipt, "revision"))
		rejected["generationId"] = active
		fault := mutationObject(t, writeIndex(admin, "mismatched storage identity", "retry", rejected, 400), "error")
		assert("storage identity", fault, record{"reason": "INDEXING_TARGET_OWNERSHIP_CONFLICT"})
		if _, err := db.ExecContext(t.Context(), "UPDATE kb_index_generations SET resource_hash=$1 WHERE id=$2", owner, active); err != nil {
			t.Fatal("could not restore storage identity")
		}
		waitForKnowledgeState(t, db, "refusal preserved failed work", `SELECT EXISTS(SELECT 1 FROM kb_index_work WHERE generation_id=$1 AND state='failed') AND NOT EXISTS(SELECT 1 FROM kb_index_requests WHERE request_id=$2)`, active, rejected["requestId"])
		retry := input(mutationString(t, oldReceipt, "revision"))
		retry["generationId"] = active
		if activate("retry failed vectors", "retry", retry, mutationString(t, oldReceipt, "revision")) != active {
			t.Fatal("retry created a generation")
		}
		search(t, admin, "semantic search after retry", 1, 2)
	}) {
		return results
	}
	t.Run("recovery", func(t *testing.T) {
		admin := start(t)
		knowledgeLogin(t, admin, "parityroot", password)
		for _, method := range []string{"GET", "PATCH"} {
			var body record
			if method == "PATCH" {
				body = record{"config": record{"thinking": "low"}}
			}
			if view := request(t, admin, method, configPath, body, 200); view["systemPrompt"] != "Existing conversation prompt" {
				t.Fatalf("%s replaced the prior system prompt", method)
			}
		}
		mutationRequest(t, admin, "delete panel agent", "DELETE", agentPath, nil, "", "", 204)
		chatPath := strings.TrimSuffix(configPath, "/config")
		request(t, admin, "GET", chatPath, nil, 200)
		for _, check := range []struct {
			step, method, path string
			body               record
		}{
			{"continue after removal", "PATCH", configPath, record{"config": record{"thinking": "high"}}},
			{"switch after removal", "PATCH", configPath, record{"config": record{}, "selectedModel": replacement}},
			{"send after removal", "POST", chatPath + "/messages", record{"message": record{"id": "blocked-panel-input", "role": "user", "parts": []record{{"type": "text", "text": "must not run"}}}}},
		} {
			problem := mutationObject(t, mutationRequest(t, admin, check.step, check.method, check.path, check.body, "", "", 400), "error")
			if problem["reason"] != "INVALID_REQUEST" || mutationObject(t, problem, "metadata")["reason"] != "CHAT_AGENT_UNAVAILABLE" {
				t.Fatalf("%s: wrong refusal", check.step)
			}
			results[check.step] = record{"message": problem["message"], "metadata": problem["metadata"]}
		}
		retained := request(t, admin, "GET", configPath, nil, 200)
		if retained["systemPrompt"] != "Existing conversation prompt" || retained["thinking"] != "low" || mutationObject(t, retained, "selectedModel")["model"] != "parity-chat" {
			t.Fatal("failed switch modified a saved conversation")
		}
		search(t, admin, "semantic search after restart", 1, 2)
		settings := "knowledge/indexingSettings"
		if !reflect.DeepEqual(oldReceipt, request(t, admin, "POST", settings+"/rebuild", rebuildBody, 202)) {
			t.Fatal("restart changed rebuild receipt")
		}
		var current string
		if err := db.QueryRowContext(t.Context(), "SELECT active_generation_id FROM kb_indexing_settings WHERE id='global' AND building_generation_id IS NULL AND (SELECT count(*) FROM kb_index_generations)=2").Scan(&current); err != nil || current != active {
			t.Fatal("replayed request created a new generation")
		}
	
		var namespace string
		if err := db.QueryRowContext(t.Context(), "SELECT namespace FROM kb_indexing_settings WHERE id='global'").Scan(&namespace); err != nil {
			t.Fatal("missing index namespace")
		}
		digest := sha256.Sum256([]byte(namespace + ":" + active))
		table := fmt.Sprintf("knowledge_g_%x", digest[:12])
		var currentVector bool
		if err := db.QueryRowContext(t.Context(), `SELECT count(*)=1 AND bool_and(version=2 AND vector_dims(embedding)=2) FROM `+table+` WHERE "docId"=$1`, docID).Scan(&currentVector); err != nil || !currentVector {
			t.Fatal("restarted index is missing the current two-dimensional vector")
		}
		second := mutationString(t, request(t, admin, "POST", "knowledge/docs", record{"scope": "default", "title": "Summer guide", "content": "Coral reef"}, 201), "id")
		waitForKnowledgeState(t, db, "second vector committed", `SELECT EXISTS(SELECT 1 FROM kb_index_work w JOIN kb_index_sources s ON s.doc_id=w.doc_id WHERE w.generation_id=$1 AND w.doc_id=$2 AND w.state='done' AND w.applied_revision=s.revision AND w.prepared_chunks=1)`, active, second)
		for _, check := range []struct{ query, first, other string }{{"tundra", docID, second}, {"lagoon", second, docID}} {
			response := mutationRequest(t, admin, "cosine ranking", "GET", "knowledge/search?q="+check.query, nil, "", "", 200)
			rows, ok := response["data"].([]any)
			if !ok || len(rows) != 2 || rows[0].(record)["docId"] != check.first || rows[1].(record)["docId"] != check.other {
				t.Fatalf("%s: cosine ranking did not follow the query vector (hits %d)", check.query, len(rows))
			}
		}
		request(t, admin, "POST", "knowledge/docs/"+second+"/archive", nil, 200)
		request(t, admin, "POST", "knowledge/docs/"+docID+"/archive", nil, 200)
		search(t, admin, "archived semantic document", 0, 0)
		waitForKnowledgeState(t, db, "removed archived vectors", `SELECT EXISTS(SELECT 1 FROM kb_index_work w JOIN kb_index_sources s ON s.doc_id=w.doc_id WHERE w.generation_id=$1 AND w.doc_id=$2 AND w.state='done' AND s.deleted AND w.applied_revision=s.revision AND w.total_chunks=0)`, active, docID)
		waitForKnowledgeState(t, db, "archived documents fenced", `SELECT count(*)=2 AND bool_and(d.deleted AND d.revision=s.revision) FROM `+table+`_docs d JOIN kb_index_sources s ON d."docId"=s.doc_id`)
		var empty bool
		if err := db.QueryRowContext(t.Context(), `SELECT NOT EXISTS(SELECT 1 FROM `+table+`)`).Scan(&empty); err != nil {
			t.Fatal("could not inspect vector entries after archiving")
		} else if !empty {
			t.Fatal("archived documents left physical vector entries")
		}
		rev := mutationString(t, oldReceipt, "revision")
		disable := input(rev)
		disable["config"] = nil
		receipt := request(t, admin, "PUT", settings, disable, 200)
		if receipt["revision"] != next(t, rev) || receipt["enabled"] != false || receipt["generationId"] != nil {
			t.Fatal("invalid disable receipt")
		}
		waitForKnowledgeState(t, db, "index closed", `SELECT active_generation_id IS NULL AND building_generation_id IS NULL AND (SELECT count(*) FROM kb_index_generations WHERE state='retired' AND cleanup_after>retired_at)=2 FROM kb_indexing_settings WHERE id='global'`)
	})
	return results
}
