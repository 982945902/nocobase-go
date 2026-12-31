package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/jobs"
	"nocobase.local/server/internal/stockpg"
)

// postgresFixture installs the stock schema in a private test database.
func postgresFixture(t *testing.T) *sql.DB {
	t.Helper()
	host := os.Getenv("NOCOBASE_SCHEDULER_PG_SOCKET")
	if host == "" {
		t.Skip("NOCOBASE_SCHEDULER_PG_SOCKET is not set")
	}
	ctx := t.Context()
	cfg := config.Database{Dialect: "postgres", Database: "postgres", Host: host, Port: 5432, Username: "nbparity"}
	storage := t.TempDir()
	adminManager, err := database.NewManager(cfg, storage)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminManager.Close() })
	admin, err := adminManager.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	name := "scheduler_test_" + hexToken()
	if _, err := admin.ExecContext(ctx, `CREATE DATABASE `+name+` TEMPLATE template0`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(cleanup, `DROP DATABASE `+name); err != nil {
			t.Error(err)
		}
	})
	cfg.Database = name
	manager, err := database.NewManager(cfg, storage)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	db, err := manager.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stockpg.Install(ctx, db); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestPostgresScheduler(t *testing.T) {
	db := postgresFixture(t)
	ctx := t.Context()
	app := "scheduler-pg-test"
	service, err := New(db, config.Config{App: config.App{Name: app}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(service.Close)
	limit := 1
	job := Job{Scope: "tests", Name: "scheduled", Every: time.Hour, Limit: &limit, Manual: true,
		Execute: func(_ context.Context, run Run) (object, error) {
			return object{"trigger": run.Trigger}, nil
		}}
	if err := service.RegisterJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	pruner := service.maintenanceJobs()[0]
	if err := service.RegisterJob(ctx, pruner); err != nil {
		t.Fatal(err)
	}
	scheduleID := digest(app + "\x00tests\x00scheduled")
	pruneID := digest(app + "\x00" + schedulerScope + "\x00prune-occurrences")
	receiptsID := digest(app + "\x00app.mutation-receipts\x00prune")
	if _, err := db.ExecContext(ctx, `UPDATE schedule_definitions SET next_run_at=? WHERE id=?`, time.Now().Add(-time.Minute), pruneID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO mutation_receipts(id,digest,result,expires_at) VALUES ('scheduler-pg-receipt','expired',NULL,?)`, time.Now().AddDate(0, 0, -1)); err != nil {
		t.Fatal(err)
	}
	old := time.Now().AddDate(0, 0, -91)
	if _, err := db.ExecContext(ctx, `INSERT INTO schedule_occurrences (id,schedule_id,definition_hash,status,target_type,
 scheduled_at,started_at,last_started_at,finished_at,created_at,updated_at) VALUES
 ('scheduler-pg-old',?,'old','succeeded','job',?,?,?,?,?,?)`, scheduleID, old, old, old, old, old, old); err != nil {
		t.Fatal(err)
	}
	if err := service.Start(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{scheduleID, pruneID, receiptsID} {
		waitScheduleSuccess(t, db, id)
	}
	var retained int
	if err := db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM schedule_occurrences WHERE id='scheduler-pg-old')
 + (SELECT count(*) FROM mutation_receipts WHERE id='scheduler-pg-receipt')`).Scan(&retained); err != nil || retained != 0 {
		t.Fatalf("maintenance retained %d expired rows: %v", retained, err)
	}
	manual, err := service.enqueue(ctx, scheduleID, "", "operator")
	if err != nil {
		t.Fatal(err)
	}
	waitStatus(t, db, manual["occurrenceId"].(string), "succeeded")
	d, err := service.definition(ctx, db, scheduleID)
	if err != nil || d.runCount != 2 || d.scheduledCount != 1 || d.nextRun != "" {
		t.Fatalf("unexpected PostgreSQL schedule state: %+v, %v", d, err)
	}
	view, err := service.scheduleView(ctx, d, time.Now(), "en-US")
	if err != nil || view["lastRun"].(object)["id"] != manual["occurrenceId"] {
		t.Fatalf("unexpected PostgreSQL last run: %+v, %v", view, err)
	}
	r := httptest.NewRequest("GET", "/api/scheduler/occurrences?pageSize=1&status=succeeded&scheduleId="+scheduleID, nil)
	data, meta, err := service.listOccurrences(request{Request: r, locale: "en-US"})
	if err != nil || len(data["data"].([]object)) != 1 || meta["nextPageToken"] == nil {
		t.Fatalf("unexpected PostgreSQL history page: %+v, %+v, %v", data, meta, err)
	}
	jobs, err := service.jobsView(ctx, true)
	if err != nil || jobs["adapter"] != "memory" || jobs["backendStatus"] != "reachable" {
		t.Fatalf("unexpected PostgreSQL backend: %+v, %v", jobs, err)
	}
}

func TestPostgresManualRunClaimsAcrossWorkers(t *testing.T) {
	db := postgresFixture(t)
	s, err := New(db, config.Config{App: config.App{Name: "scheduler-pg-concurrency"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	testManualRunClaims(t, db, s)
}

func TestPostgresSchedulerExecutor(t *testing.T) {
	db := postgresFixture(t)
	ctx := t.Context()
	cfg := config.Config{App: config.App{Name: "scheduler-executor"}}
	s, err := New(db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	call := func(method, payload string) string {
		t.Helper()
		result, err := s.ExecutorCall(ctx, "scheduler."+method, json.RawMessage(payload))
		if err != nil {
			t.Fatal(err)
		}
		return string(result)
	}
	expect := func(method, payload, want string) {
		t.Helper()
		if got := call(method, payload); got != want {
			t.Fatalf("%s = %s, want %s", method, got, want)
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	run := func(_ context.Context, run Run) (object, error) {
		return object{"trigger": run.Trigger}, nil
	}
	job := Job{Scope: "tests", Name: "visible", Cron: "0 0 1 1 *", From: time.Now().AddDate(1, 0, 0), Pausable: true, Manual: true, Execute: run}
	if err := s.RegisterJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := s.PutRule(ctx, Job{Scope: "tests", Name: "internal", Every: time.Hour, Internal: true, PersistOnly: true}, false); err != nil {
		t.Fatal(err)
	}
	peer, err := New(db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	orphan := job
	orphan.Name = "orphan"
	if err := peer.RegisterJob(ctx, orphan); err != nil {
		t.Fatal(err)
	}
	s.SetQueueProvider(func() []jobs.QueueDescription {
		return []jobs.QueueDescription{{Scope: "ordinary", Backend: "memory", Counts: jobs.QueueCounts{Waiting: 2}}}
	})
	const visible = `{"scope":"tests","name":"visible"}`
	const scope = `{"scope":"tests"}`
	id := s.jobID(job.Scope, job.Name)
	orphanID := s.jobID(orphan.Scope, orphan.Name)
	exec(`UPDATE schedule_definitions SET enabled=false,next_run_at=NULL WHERE id=?`, id)
	exec(`UPDATE schedule_definitions SET lifecycle_state='inactive' WHERE id=?`, orphanID)
	expect("registered", "", `[{"job":{"meta":{"visibility":"business"},"name":"visible"},"scope":"tests"}]`)
	expect("count", scope, "1")
	expect("exists", visible, "false")
	expect("disable", `{"scope":"tests","name":"orphan"}`, "null")
	if d, err := s.definition(ctx, db, orphanID); err != nil || d.nextRun != "" {
		t.Fatalf("orphan still has a plan: %+v, %v", d, err)
	}
	expect("queues", "", `[{"scope":"ordinary","backend":"memory","counts":{"waiting":2,"active":0,"failed":0}}]`)
	expect("cron", `{"cron":"0 9 * * *","timezone":"Asia/Shanghai","after":"2026-01-01T01:00:00Z","count":2}`,
		`["2026-01-02T01:00:00.000Z","2026-01-03T01:00:00.000Z"]`)
	if _, err := s.ExecutorCall(ctx, "scheduler.cron", json.RawMessage(`{"count":101}`)); err == nil {
		t.Fatal("cron accepted more than 100 results")
	}
	exec(`UPDATE schedule_definitions SET enabled=true WHERE id=?`, id)
	expect("enable", visible, `{}`)
	expect("exists", visible, "true")
	expect("count", scope, "2")

	const prune = `{"name":"prune-occurrences","options":{"cron":"0 4 * * *","tz":"UTC"},"payload":{},"meta":{"title":{"key":"jobs.pruneOccurrences.title","ns":"@nocobase/app-plugin-scheduler"},"description":{"key":"jobs.pruneOccurrences.description","ns":"@nocobase/app-plugin-scheduler"},"visibility":"system","overlap":"skip","pausable":false,"manualTrigger":false}}`
	if err := s.RegisterPrune(ctx, json.RawMessage(`{"scope":"tests",`+prune[1:]), run); err == nil {
		t.Fatal("prune was registered in a foreign scope")
	}
	if err := s.RegisterPrune(ctx, json.RawMessage(prune), run); err != nil {
		t.Fatal(err)
	}
	pruneID := s.jobID(schedulerScope, pruneJobName)
	exec(`UPDATE schedule_definitions SET next_run_at=? WHERE id=?`, s.stamp(time.Now().Add(-time.Minute)), pruneID)
	if err := s.RegisterPrune(ctx, json.RawMessage(prune), run); err != nil {
		t.Fatal(err)
	}
	expect("registered", "", `[{"job":{"meta":{"visibility":"system"},"name":"prune-occurrences"},"scope":"@nocobase/app-plugin-scheduler"},{"job":{"meta":{"visibility":"business"},"name":"visible"},"scope":"tests"}]`)
	if err := s.StartWorkers(ctx); err != nil {
		t.Fatal(err)
	}
	waitScheduleSuccess(t, db, pruneID)
	waitScheduleSuccess(t, db, s.jobID("app.mutation-receipts", "prune"))

	at := time.Now().UTC().Truncate(time.Millisecond)
	const jobID = "e5be0379-edf2-4d17-b828-b73030584084"
	occurrenceID := digest(id + "\x00" + jobID)[:32]
	exec(`INSERT INTO schedule_occurrences(id,schedule_id,definition_hash,status,target_type,execution_count,
 scheduled_at,started_at,last_started_at,created_at,updated_at,trigger_type)
 SELECT ?,id,definition_hash,'pending','job',0,?,?,?,?,?,'manual' FROM schedule_definitions WHERE id=?`,
		occurrenceID, at, at, at, at, at, id)
	if _, err := s.ExecutorCall(ctx, "scheduler.trigger", json.RawMessage(`{"scope":"tests","name":"visible","jobId":"unknown"}`)); err == nil {
		t.Fatal("trigger accepted a missing manual occurrence")
	}
	trigger := `{"scope":"tests","name":"visible","jobId":"` + jobID + `"}`
	receipt := `{"enqueuedAt":"` + date(at) + `"}`
	expect("trigger", trigger, receipt)
	waitStatus(t, db, occurrenceID, "succeeded")
	expect("trigger", trigger, receipt)
	if d, err := s.definition(ctx, db, id); err != nil || d.runCount != 1 || d.lastOccurrence != occurrenceID {
		t.Fatalf("manual firing was lost or duplicated: %+v, %v", d, err)
	}
}

func waitScheduleSuccess(t *testing.T, db *sql.DB, id string) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for {
		var status, reason string
		err := db.QueryRowContext(t.Context(), `SELECT o.status,coalesce(o.reason,'') FROM schedule_definitions d
 JOIN schedule_occurrences o ON o.id=d.last_occurrence_id WHERE d.id=?`, id).Scan(&status, &reason)
		if err != nil && err != sql.ErrNoRows {
			t.Fatal(err)
		}
		switch status {
		case "succeeded":
			return
		case "failed", "interrupted":
			t.Fatalf("schedule %s ended %s: %s", id, status, reason)
		}
		if time.Now().After(deadline) {
			t.Fatalf("schedule %s did not complete: status %q, %v", id, status, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
