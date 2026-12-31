package knowledge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/jobs"
	"nocobase.local/server/internal/scheduler"
)

func TestKnowledgeIndexScheduleAndQueue(t *testing.T) {
	for _, queues := range []bool{false, true} {
		name := "without jobs"
		if queues {
			name = "with jobs"
		}
		t.Run(name, func(t *testing.T) {
			db := knowledgeDB(t, false)
			h := knowledgeHost(t, db)
			h.Config.App.Name = "main"
			var err error
			h.Scheduler, err = scheduler.New(db, h.Config)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(h.Scheduler.Close)
			if queues {
				startKnowledgeQueue(t, h)
			}
			if err := Register(http.NewServeMux(), h); err != nil {
				t.Fatal(err)
			}
			rows, err := db.QueryContext(t.Context(), `SELECT job_name,backend_name,every_ms,overlap,pausable,manual_trigger,definition_hash FROM schedule_definitions WHERE scope=? AND visibility IN ('system','business')`, knowledgeJobScope)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			if rows.Next() != queues {
				t.Fatalf("unexpected visibility of knowledge cleanup: queues=%v", queues)
			}
			if !queues {
				return
			}
			var name, backend, overlap, hash string
			var every int64
			var pausable, manual bool
			if err := rows.Scan(&name, &backend, &every, &overlap, &pausable, &manual, &hash); err != nil {
				t.Fatal(err)
			}
			const stockHash = "1553156312ab806322b5eb6ffc41cc549f9e927a64ccf046f09ce3dba414af76"
			if name != "knowledge.indexing.cleanup" || backend != "memory" || every != 3600000 || overlap != "skip" || pausable || manual || hash != stockHash || rows.Next() {
				t.Fatalf("unexpected public knowledge schedule: %s %s %d %s %v %v %s", name, backend, every, overlap, pausable, manual, hash)
			}
			if desc := h.Jobs.DescribeQueues(); len(desc) != 1 || desc[0].Scope != knowledgeJobScope || desc[0].Backend != "memory" || desc[0].Counts != (jobs.QueueCounts{}) {
				t.Fatalf("unexpected ordinary queue: %+v", desc)
			}
		})
	}
}

type recoveringIndex struct {
	indexedProjection
	allowDocument atomic.Bool
	allowDrop     atomic.Bool
}

func (i *recoveringIndex) Replace(ctx context.Context, g IndexGeneration, doc IndexDocument) error {
	if !i.allowDocument.Load() {
		return context.DeadlineExceeded
	}
	return i.indexedProjection.Replace(ctx, g, doc)
}

func (i *recoveringIndex) Drop(ctx context.Context, g IndexGeneration) error {
	if !i.allowDrop.Load() {
		return context.DeadlineExceeded
	}
	return i.indexedProjection.Drop(ctx, g)
}

func TestKnowledgeIndexJobsRecoverAndDrop(t *testing.T) {
	exerciseKnowledgeIndexJobsRecoverAndDrop(t, knowledgeDB(t, false))
}

func exerciseKnowledgeIndexJobsRecoverAndDrop(t *testing.T, db *sql.DB) {
	h := knowledgeHost(t, db)
	h.Config.App.Name = "main"
	var sequence, failAt atomic.Int64
	sequence.Store(700000000000000000)
	idFailure := errors.New("knowledge ID unavailable")
	h.GenerateID = func() (string, error) {
		id := sequence.Add(1)
		if id == failAt.Load() {
			return "", idFailure
		}
		return strconv.FormatInt(id, 10), nil
	}
	projectionDB := db
	if database.IsOracle(db) {
		projectionDB = knowledgeDB(t, false)
	}
	provider := &recoveringIndex{indexedProjection: indexedProjection{projectionDB}}
	options := Options{Access: fixtureSpaceAccess{}, Index: provider}
	mux := http.NewServeMux()
	if err := RegisterWithOptions(mux, h, options); err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string, code int) record {
		t.Helper()
		req := httptest.NewRequest(method, "/api/knowledge"+path, strings.NewReader(body))
		req.Header.Set("X-Actor", "kb-owner")
		req.Header.Set("Content-Type", "application/json")
		out := httptest.NewRecorder()
		mux.ServeHTTP(out, req)
		if out.Code != code {
			t.Fatalf("%s %s: %d %s", method, path, out.Code, out.Body.String())
		}
		var response struct{ Data record }
		if err := json.Unmarshal(out.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return response.Data
	}
	doc := call("POST", "/docs", `{"scope":"default","title":"Index me","content":"Durable knowledge."}`, 201)
	requestID := newID()
	body := `{"requestId":"` + requestID + `","expectedRevision":"0","acknowledgeFullRebuild":true,"config":{"version":1,"key":"fixture","options":{}}}`
	failAt.Store(sequence.Load() + 2)
	call("PUT", "/indexingSettings", body, 500)
	if count := knowledgeJobString(t, db, `SELECT COUNT(*) FROM "kb_index_generations"`); count != "0" {
		t.Fatalf("failed receipt ID left %s generations", count)
	}
	expectedGeneration := strconv.FormatInt(sequence.Load()+1, 10)
	id := call("PUT", "/indexingSettings", body, 200)["generationId"]
	if id != expectedGeneration || knowledgeJobString(t, db, `SELECT "id" FROM "kb_index_requests" WHERE "request_id"=?`, requestID) != strconv.FormatInt(sequence.Load(), 10) {
		t.Fatalf("generated index identities: generation=%v request=%s", id, requestID)
	}
	var err error
	h.Scheduler, err = scheduler.New(db, h.Config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Scheduler.Close)
	start := func() *indexJobs {
		t.Helper()
		startKnowledgeQueue(t, h)
		s := newService(h, options)
		if err := s.registerWorker(); err != nil {
			t.Fatal(err)
		}
		if s.indexJobs == nil {
			t.Fatal("indexing executor did not start")
		}
		return s.indexJobs
	}
	generationState := func() string {
		return knowledgeJobString(t, db, `SELECT "state" FROM "kb_index_generations" WHERE "id"=?`, id)
	}
	failAt.Store(sequence.Load() + 1)
	worker := start()
	generationRow, err := one(t.Context(), db, "kb_index_generations", `WHERE "id"=?`, id)
	if err != nil || generationRow == nil {
		t.Fatalf("generation after failed dispatch: %v %v", generationRow, err)
	}
	if generationRow["state"] != "queued" || generationLifecycle(generationTarget(generationRow)) != nil || h.Jobs.DescribeQueues()[0].Counts != (jobs.QueueCounts{}) {
		t.Fatalf("failed dispatch left generation or queue effects: %v", generationRow)
	}
	expectedDispatch := strconv.FormatInt(sequence.Load()+1, 10)
	expectedWork := strconv.FormatInt(sequence.Load()+2, 10)
	if err := worker.reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	awaitKnowledgeJob(t, func() bool { return h.Jobs.DescribeQueues()[0].Counts.Failed == 1 })
	generationRow, err = one(t.Context(), db, "kb_index_generations", `WHERE "id"=?`, id)
	if err != nil || generationLifecycle(generationTarget(generationRow))["dispatchId"] != expectedDispatch {
		t.Fatalf("generation dispatch ID: %v %v", generationRow, err)
	}
	if workID := knowledgeJobString(t, db, `SELECT "id" FROM "kb_index_work" WHERE "generation_id"=? AND "doc_id"=?`, id, doc["id"]); workID != expectedWork {
		t.Fatalf("generation scan work ID = %q, want %q", workID, expectedWork)
	}
	previous := knowledgeJobString(t, db, `SELECT "last_job_id" FROM "kb_index_work" WHERE "generation_id"=? AND "doc_id"=? AND "state"='failed' AND "error_retryable"=?`, id, doc["id"], sqlBool(db, true))
	if previous == "" || generationState() != "building" {
		t.Fatal("retryable document failure did not leave durable work")
	}
	if err := h.Jobs.Shutdown(); err != nil {
		t.Fatal(err)
	}
	past := database.UTCDateTime(iso(time.Now().Add(-2 * indexLease)))
	if _, err := db.ExecContext(t.Context(), `UPDATE "kb_index_work" SET "last_dispatched_at"=?,"last_activity_at"=? WHERE "generation_id"=?`, past, past, id); err != nil {
		t.Fatal(err)
	}
	provider.allowDocument.Store(true)
	failAt.Store(sequence.Load() + 1)
	worker = start()
	if lastJob := knowledgeJobString(t, db, `SELECT "last_job_id" FROM "kb_index_work" WHERE "generation_id"=? AND "doc_id"=?`, id, doc["id"]); lastJob != previous || h.Jobs.DescribeQueues()[0].Counts != (jobs.QueueCounts{}) {
		t.Fatalf("failed document redispatch altered the existing job: %q, want %q", lastJob, previous)
	}
	if err := worker.reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	awaitKnowledgeJob(t, func() bool { return generationState() == "active" })
	updated := knowledgeJobString(t, db, `SELECT "last_job_id" FROM "kb_index_work" WHERE "generation_id"=? AND "doc_id"=? AND "state"='done'`, id, doc["id"])
	if updated == "" || updated == previous || knowledgeJobString(t, projectionDB, `SELECT chunk_id FROM test_projection WHERE generation_id=? AND doc_id=?`, id, doc["id"]) == "" {
		t.Fatal("startup reconciliation did not republish the document with a new job")
	}
	call("PUT", "/indexingSettings", `{"requestId":"`+newID()+`","expectedRevision":"1","acknowledgeFullRebuild":false,"config":null}`, 200)
	if _, err := db.ExecContext(t.Context(), `UPDATE "kb_index_generations" SET "cleanup_after"=? WHERE "id"=?`, past, id); err != nil {
		t.Fatal(err)
	}
	if err := worker.cleanup(t.Context()); err != nil {
		t.Fatal(err)
	}
	awaitKnowledgeJob(t, func() bool {
		return knowledgeJobString(t, db, `SELECT "error_reason" FROM "kb_index_generations" WHERE "id"=? AND "state"='dropping' AND "error_reason" IS NOT NULL`, id) == "INDEXING_TIMEOUT"
	})
	if desc := h.Jobs.DescribeQueues(); desc[0].Counts.Failed != 0 {
		t.Fatalf("cleanup failure should wait for the next sweep: %+v", desc)
	}
	provider.allowDrop.Store(true)
	if err := worker.cleanup(t.Context()); err != nil {
		t.Fatal(err)
	}
	awaitKnowledgeJob(t, func() bool { return generationState() == "dropped" })
	if chunk := knowledgeJobString(t, projectionDB, `SELECT chunk_id FROM test_projection WHERE generation_id=?`, id); chunk != "" {
		t.Fatalf("cleanup left a projection behind: %q", chunk)
	}
}

func startKnowledgeQueue(t *testing.T, h *host.Host) {
	t.Helper()
	queue, err := jobs.NewService(h.Config)
	if err != nil {
		t.Fatal(err)
	}
	h.Jobs = queue
	t.Cleanup(func() {
		if err := queue.Shutdown(); err != nil {
			t.Error(err)
		}
	})
}

func awaitKnowledgeJob(t *testing.T, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatal("knowledge job did not reach the expected state")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func knowledgeJobString(t *testing.T, db *sql.DB, query string, args ...any) string {
	t.Helper()
	var value string
	if err := db.QueryRowContext(t.Context(), query, args...).Scan(&value); err != nil && err != sql.ErrNoRows {
		t.Fatal(err)
	}
	return value
}
