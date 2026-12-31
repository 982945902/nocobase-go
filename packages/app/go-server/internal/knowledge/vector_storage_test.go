package knowledge

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nocobase.local/server/internal/agents/models"
	"nocobase.local/server/internal/config"
)

func TestStockIndexWithoutConfiguredInstance(t *testing.T) {
	exerciseStockIndexWithoutConfiguredInstance(t, knowledgeDB(t, false))
}

func exerciseStockIndexWithoutConfiguredInstance(t *testing.T, db *sql.DB) {
	h := knowledgeHost(t, db)
	mux := http.NewServeMux()
	if err := RegisterWithAccess(mux, h, fixtureSpaceAccess{}); err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string, code int) record {
		t.Helper()
		r := httptest.NewRequest(method, "/api/knowledge"+path, strings.NewReader(body))
		r.Header.Set("X-Actor", "kb-owner")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, w.Code, code, w.Body.String())
		}
		var result record
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	capabilities := call("GET", "/capabilities", "", 200)["data"].(map[string]any)
	if capabilities["semanticSearch"] != true {
		t.Fatalf("missing stock capability: %+v", capabilities)
	}
	status := call("GET", "/indexingSettings/status", "", 200)["data"].(map[string]any)
	if status["availability"] != "disabled" || status["enabled"] != false || status["target"] != nil {
		t.Fatalf("initial indexing state: %+v", status)
	}
	for _, route := range []string{"/indexingSettings", "/indexingInstances", "/embeddingModels", "/chunking?scope=default", "/indexing?scope=default"} {
		call("GET", route, "", 200)
	}
	unknown := call("PUT", "/indexingSettings", `{"requestId":"`+newID()+`","expectedRevision":"0","config":{"version":1,"key":"missing","options":{}},"acknowledgeFullRebuild":true}`, 400)["error"].(map[string]any)
	if unknown["reason"] != "INDEXING_INSTANCE_UNKNOWN" {
		t.Fatalf("wrong indexing error: %+v", unknown)
	}
	for _, path := range []string{"/rebuild", "/retry"} {
		extra := ""
		if path == "/retry" {
			extra = `,"generationId":"old"`
		}
		call("POST", "/indexingSettings"+path, `{"requestId":"`+newID()+`","expectedRevision":"0","acknowledgeFullRebuild":true`+extra+`}`, 400)
	}
	body := `{"scope":"default","override":{"headingDepth":1,"target":500,"max":1000}}`
	call("PUT", "/chunking", body, 200)
	doc := call("POST", "/docs", `{"scope":"default","title":"Local","content":"# One\n## Two\nText"}`, 201)["data"].(map[string]any)
	index := call("POST", "/docs/"+str(doc["id"])+"/reindex", "", 200)["data"].(map[string]any)
	if index["total"] != float64(1) || index["enabled"] != false {
		t.Fatalf("stock rechunk: %+v", index)
	}
}

func TestStockVectorWorkerPublishesIndex(t *testing.T) {
	for _, name := range []string{"SQLite", "PostgreSQL"} {
		t.Run(name, func(t *testing.T) { exerciseStockVectorWorker(t, knowledgeDB(t, name == "PostgreSQL")) })
	}
}

func exerciseStockVectorWorker(t *testing.T, db *sql.DB) {
	t.Helper()
	h := knowledgeHost(t, db)
	root := t.TempDir()
	deployment := `{"knowledge":{"indexing":{"local":{"name":"Local vector store","type":"sqlite-vec","file":"index.sqlite"},"postgres":{"name":"PostgreSQL vector store","type":"pgvector","host":"127.0.0.1","database":"knowledge","user":"knowledge"}}}}`
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(deployment), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	h.Config = cfg
	index, err := newStockIndexer(h)
	if err != nil {
		t.Fatal(err)
	}
	index.jobs = true
	var inputCalls, queryCalls int
	index.embedding = &embeddingGateway{
		identity: func(_ context.Context, model models.ModelRef) (models.EmbeddingIdentity, error) {
			if model.ModelService != "local" || model.Model != "tiny" {
				return models.EmbeddingIdentity{}, models.ErrEmbeddingModelUnknown
			}
			return models.EmbeddingIdentity{Provider: "openai-compatible"}, nil
		},
		embed: func(_ context.Context, _ models.ModelRef, texts []string, query bool) ([][]float32, error) {
			if query {
				queryCalls++
			} else {
				inputCalls += len(texts)
			}
			vectors := make([][]float32, len(texts))
			for i, text := range texts {
				vectors[i] = []float32{1, 0}
				if strings.Contains(text, "lunar") {
					vectors[i] = []float32{0, 1}
				}
			}
			return vectors, nil
		},
	}
	mux := http.NewServeMux()
	if err := RegisterWithOptions(mux, h, Options{Access: fixtureSpaceAccess{}, Index: index}); err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string, status int) any {
		t.Helper()
		r := httptest.NewRequest(method, "/api/knowledge"+path, strings.NewReader(body))
		r.Header.Set("X-Actor", "kb-owner")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, w.Code, status, w.Body.String())
		}
		var envelope record
		if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
			t.Fatal(err)
		}
		return envelope["data"]
	}
	choices := call("GET", "/indexingInstances", "", 200).([]any)
	if len(choices) != 2 || choices[0].(map[string]any)["type"] != "sqlite-vec" || choices[1].(map[string]any)["type"] != "pgvector" {
		t.Fatalf("unexpected indexing choices: %+v", choices)
	}
	call("PUT", "/indexingSettings", `{"requestId":"`+newID()+`","expectedRevision":"0","config":{"version":1,"key":"local","options":{"embedding":{"modelService":"local","model":"tiny"},"table":"custom"}},"acknowledgeFullRebuild":true}`, 400)
	first := call("POST", "/docs", `{"scope":"default","title":"Space","content":"An original lunar analysis."}`, 201).(map[string]any)
	second := call("POST", "/docs", `{"scope":"default","title":"Botany","content":"Growing tulips."}`, 201).(map[string]any)
	config := `{"version":1,"key":"local","options":{"embedding":{"modelService":"local","model":"tiny"}}}`
	call("PUT", "/indexingSettings", `{"requestId":"`+newID()+`","expectedRevision":"0","config":`+config+`,"acknowledgeFullRebuild":true}`, 200)
	if count, err := ProcessIndex(t.Context(), h, index, 20); err != nil || count < 5 {
		t.Fatalf("indexing %d steps: %v", count, err)
	}
	status := call("GET", "/indexingSettings/status", "", 200).(map[string]any)
	if status["availability"] != "ready" || integer(status["serving"].(map[string]any)["dimension"]) != 2 {
		t.Fatalf("index failed to publish: %+v", status)
	}
	query := func(expected any) {
		t.Helper()
		found := call("GET", "/search?scope=default&q=moon&pageSize=1", "", 200).([]any)
		if len(found) != 1 || found[0].(map[string]any)["docId"] != expected {
			t.Fatalf("unexpected semantic ranking: %+v", found)
		}
	}
	query(second["id"])
	id := str(first["id"])
	call("PATCH", "/docs/"+id, `{"expectedVersion":1,"title":"An updated title"}`, 200)
	if found := call("GET", "/search?q=moon", "", 200).([]any); len(found) != 0 {
		t.Fatalf("semantic search admitted work before it finished: %+v", found)
	}
	if _, err := ProcessIndex(t.Context(), h, index, 20); err != nil {
		t.Fatal(err)
	}
	query(second["id"])
	if inputCalls != 2 || queryCalls != 2 {
		t.Fatalf("expected two unique embeddings and two query vectors, got %d and %d", inputCalls, queryCalls)
	}
}

func TestStockVectorStorageFencesAndCosine(t *testing.T) {
	t.Run("SQLite", func(t *testing.T) {
		exerciseVectorStorage(t, stockInstance{file: filepath.Join(t.TempDir(), "vector.db")})
	})
	t.Run("PostgreSQL", func(t *testing.T) {
		db := knowledgeDB(t, true)
		var name, user string
		if err := db.QueryRowContext(t.Context(), `SELECT current_database(),current_user`).Scan(&name, &user); err != nil {
			t.Fatal(err)
		}
		var available bool
		if err := db.QueryRowContext(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_available_extensions WHERE name='vector')`).Scan(&available); err != nil {
			t.Fatal(err)
		}
		item := stockInstance{}
		if err := item.configurePostgres(record{"host": os.Getenv("NOCOBASE_KNOWLEDGE_PG_SOCKET"), "user": user, "database": name}); err != nil {
			t.Fatal(err)
		}
		if available {
			if _, err := db.ExecContext(t.Context(), `CREATE EXTENSION IF NOT EXISTS vector`); err != nil {
				t.Fatal(err)
			}
			exerciseVectorStorage(t, item)
			return
		}
		t.Log("pgvector is unavailable; verifying target ownership and the missing-extension error")
		g := IndexGeneration{ID: "pg-target", Namespace: "pg-test", ConfigHash: checksum("pg-target")}
		target := item.target(g)
		if err := target.transaction(t.Context(), true, func(tx vectorTx) error { return target.createTables(t.Context(), tx, 0) }); err != nil {
			t.Fatal(err)
		}
		err := target.transaction(t.Context(), true, func(tx vectorTx) error { return target.createTables(t.Context(), tx, 2) })
		if err == nil {
			t.Fatal("pgvector target opened with no vector extension")
		}
		if reason, _ := indexFailure(err); reason != "INDEXING_UNAVAILABLE" {
			t.Fatalf("unexpected pgvector error: %v", err)
		}
	})
}

func exerciseVectorStorage(t *testing.T, item stockInstance) {
	t.Helper()
	ctx := t.Context()
	generation := IndexGeneration{ID: "test-generation", Namespace: "test-namespace", ConfigHash: checksum("test generation")}
	target := item.target(generation)
	if err := target.transaction(ctx, true, func(tx vectorTx) error { return target.createTables(ctx, tx, 0) }); err != nil {
		t.Fatal(err)
	}
	a := IndexDocument{ID: "doc-a", SpaceID: "space", Version: 1, Revision: 1, Chunks: []IndexChunk{{ID: "chunk-a", Hash: "hash-a", Gate: "space:space"}}}
	b := IndexDocument{ID: "doc-b", SpaceID: "space", Version: 1, Revision: 2, Chunks: []IndexChunk{{ID: "chunk-b", Hash: "hash-b", Gate: "node:private"}}}
	if err := target.replace(ctx, a, map[string][]float32{"hash-a": {1, 1}}, 2); err != nil {
		t.Fatal(err)
	}
	if err := target.replace(ctx, b, map[string][]float32{"hash-b": {1, 0}}, 2); err != nil {
		t.Fatal(err)
	}
	search := func(scopes []SearchSpace, expected string) {
		t.Helper()
		ranks, err := target.search(ctx, scopes, []float32{1, 0}, 1)
		if err != nil || len(ranks) != 1 || ranks[0].ChunkID != expected {
			t.Fatalf("ranked %+v rather than %s: %v", ranks, expected, err)
		}
	}
	public := []SearchSpace{{ID: "space", AllInheriting: true}}
	manager := []SearchSpace{{ID: "space", AllInheriting: true, ACLKeys: []string{"private"}}}
	search(public, "chunk-a")
	search(manager, "chunk-b")
	if err := target.replace(ctx, b, map[string][]float32{"hash-b": {0, 1}}, 2); err != nil {
		t.Fatal(err)
	}
	search(manager, "chunk-b")
	changed := b
	changed.Chunks = []IndexChunk{{ID: "chunk-new", Hash: "hash-b", Gate: "node:private"}}
	if err := target.replace(ctx, changed, map[string][]float32{"hash-b": {1, 0}}, 2); err == nil {
		t.Fatal("a different snapshot overwrote the same revision")
	}
	if err := target.replace(ctx, IndexDocument{ID: "doc-b", SpaceID: "space", Version: 1, Revision: 3, Deleted: true}, nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := target.replace(ctx, b, map[string][]float32{"hash-b": {1, 0}}, 2); err != nil {
		t.Fatal(err)
	}
	search(manager, "chunk-a")
}
