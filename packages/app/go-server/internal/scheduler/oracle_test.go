package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"
	"time"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/jobs"
)

func TestOracleScheduler(t *testing.T) {
	root := os.Getenv("NOCOBASE_SCHEDULER_ORACLE_ROOT")
	if root == "" {
		t.Skip("set NOCOBASE_SCHEDULER_ORACLE_ROOT to run against an Oracle scratch schema")
	}
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	manager, err := database.NewManager(cfg.Database, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	ctx := t.Context()
	db, err := manager.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	cfg.App.Name = "scheduler-oracle-" + hexToken()
	s, err := New(db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := New(db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	s.SetQueueProvider(func() []jobs.QueueDescription {
		return []jobs.QueueDescription{{Scope: "ordinary", Backend: "memory", Counts: jobs.QueueCounts{Waiting: 1}}}
	})
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	limit := 1
	job := Job{Scope: "tests", Name: "durable", Every: time.Hour, Limit: &limit, Manual: true, Pausable: true,
		TitleLabel: &Label{Key: "test.title", Namespace: "tests"}, Description: "Oracle integration schedule",
		Execute: func(_ context.Context, run Run) (object, error) {
			return object{"trigger": run.Trigger}, nil
		}}
	internalJob := job
	internalJob.Name, internalJob.Internal = "internal", true
	retired := job
	retired.Name = "retired"
	registered := make(chan error, 2)
	for _, service := range []*Service{s, peer} {
		go func() { registered <- service.RegisterJob(ctx, job) }()
	}
	for range 2 {
		if err := <-registered; err != nil {
			t.Fatal(err)
		}
	}
	for _, entry := range []Job{internalJob, retired} {
		if err := s.RegisterJob(ctx, entry); err != nil {
			t.Fatal(err)
		}
	}
	id := digest(cfg.App.Name + "\x00tests\x00durable")
	internalID := digest(cfg.App.Name + "\x00tests\x00internal")
	retiredID := digest(cfg.App.Name + "\x00tests\x00retired")
	if _, err := s.visibleDefinition(ctx, db, internalID); err == nil {
		t.Fatal("internal schedule is visible")
	}
	exec(`UPDATE "schedule_definitions" SET "enabled"=0 WHERE "id"=?`, id)
	if err := s.RegisterJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if d, err := s.definition(ctx, db, id); err != nil || d.enabled || d.cron != "" || d.description != job.Description || d.titleLabel == "" {
		t.Fatalf("unexpected re-registered definition: %+v, %v", d, err)
	}
	s.mu.Lock()
	delete(s.jobs, retiredID)
	s.mu.Unlock()
	if err := s.ReconcileScopes(ctx, "tests"); err != nil {
		t.Fatal(err)
	}
	if d, err := s.definition(ctx, db, retiredID); err != nil || d.lifecycle != "inactive" {
		t.Fatalf("retired definition: %+v, %v", d, err)
	}
	exec(`UPDATE "schedule_definitions" SET "next_run_at"=? WHERE "id"=?`, s.stamp(time.Now().Add(time.Hour)), internalID)
	manual, err := s.enqueue(ctx, id, "", "")
	if err != nil {
		t.Fatal(err)
	}
	manualID := manual["occurrenceId"].(string)
	item, _, err := s.findWork(ctx)
	if err != nil || item.ID != manualID {
		t.Fatalf("manual work: %+v, %v", item, err)
	}
	type claimResult struct {
		run firing
		err error
	}
	claims := make(chan claimResult, 2)
	for _, service := range []*Service{s, peer} {
		go func() {
			run, err := service.claim(ctx, item)
			claims <- claimResult{run, err}
		}()
	}
	var run firing
	for range 2 {
		result := <-claims
		if result.err != nil {
			t.Fatal(result.err)
		}
		if result.run.ID != "" {
			if run.ID != "" {
				t.Fatalf("duplicate claim: %+v", result.run)
			}
			run = result.run
		}
	}
	if run.ID != manualID || run.lease == "" {
		t.Fatalf("claimed work: %+v", run)
	}
	exec(`UPDATE "schedule_definitions" SET "lease_expires_at"=? WHERE "id"=?`, s.stamp(time.Now().Add(-time.Minute)), id)
	if err := s.finish(ctx, run, "succeeded", "", nil, time.Second); err != nil {
		t.Fatal(err)
	}
	d, err := s.definition(ctx, db, id)
	if err != nil {
		t.Fatal(err)
	}
	view, err := s.scheduleView(ctx, d, time.Now(), "en-US")
	if err != nil || view["lastRun"].(object)["status"] != "interrupted" {
		t.Fatalf("expired lease view: %+v, %v", view, err)
	}
	retry, err := s.enqueue(ctx, "", manualID, "operator")
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().UTC().AddDate(0, 0, -91)
	expiredID := "old-" + hexToken()
	exec(`INSERT INTO "schedule_occurrences" ("id","schedule_id","definition_hash","status","target_type","scheduled_at","started_at","last_started_at","created_at","updated_at")
 VALUES (?, ?, 'old', 'succeeded', 'job', ?, ?, ?, ?, ?)`, expiredID, id, old, old, old, old, old)
	pruner := s.maintenanceJobs()[0]
	if err := s.RegisterJob(ctx, pruner); err != nil {
		t.Fatal(err)
	}
	pruneID := digest(cfg.App.Name + "\x00" + schedulerScope + "\x00prune-occurrences")
	receiptsID := digest(cfg.App.Name + "\x00app.mutation-receipts\x00prune")
	exec(`UPDATE "schedule_definitions" SET "enabled"=1,"next_run_at"=? WHERE "id" IN (?,?,?)`, s.stamp(time.Now().Add(-time.Minute)), id, internalID, pruneID)
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	wait := func(query, key string, want int) {
		t.Helper()
		until := time.Now().Add(4 * time.Second)
		for {
			var count int
			if err := db.QueryRowContext(ctx, query, key).Scan(&count); err != nil && !errors.Is(err, sql.ErrNoRows) {
				t.Fatal(err)
			}
			if count == want {
				return
			}
			if time.Now().After(until) {
				var name, status string
				var reason sql.NullString
				_ = db.QueryRowContext(ctx, `SELECT d."job_name",o."status",o."reason" FROM "schedule_definitions" d
 JOIN "schedule_occurrences" o ON o."id"=d."last_occurrence_id" WHERE d."id"=?`, key).Scan(&name, &status, &reason)
				t.Fatalf("count for %s (%s) = %d, want %d; last status %q, reason %q", name, key, count, want, status, reason.String)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	const successes = `SELECT count(*) FROM "schedule_occurrences" WHERE "schedule_id"=? AND "status"='succeeded'`
	for _, scheduleID := range []string{internalID, pruneID, receiptsID} {
		wait(successes, scheduleID, 1)
	}
	wait(successes, id, 2)
	wait(`SELECT count(*) FROM "schedule_occurrences" WHERE "id"=? AND "status"='succeeded'`, retry["occurrenceId"].(string), 1)
	wait(`SELECT count(*) FROM "schedule_occurrences" WHERE "id"=?`, expiredID, 0)
	d, err = s.definition(ctx, db, id)
	if err != nil || d.runCount != 3 || d.scheduledCount != 1 || d.nextRun != "" {
		t.Fatalf("completed definition: %+v, %v", d, err)
	}
	permissions, err := authorization.New(db).ResolveInspection(ctx, authorization.Subject{Type: authorization.UserPrincipal, ID: "scheduler-test"})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/api/scheduler/schedules?pageSize=2", nil)
	data, _, err := s.listSchedules(request{Request: r, locale: "en-US", permissions: permissions})
	if err != nil || len(data["data"].([]object)) != 2 {
		t.Fatalf("schedule list: %+v, %v", data, err)
	}
	path := "/api/scheduler/occurrences?pageSize=1&status=succeeded&scheduleId=" + id
	r = httptest.NewRequest("GET", path, nil)
	data, meta, err := s.listOccurrences(request{Request: r, locale: "en-US"})
	if err != nil || len(data["data"].([]object)) != 1 || meta["nextPageToken"] == nil {
		t.Fatalf("first history page: %+v, %+v, %v", data, meta, err)
	}
	first := data["data"].([]object)[0]["id"]
	r = httptest.NewRequest("GET", path+"&pageToken="+url.QueryEscape(meta["nextPageToken"].(string)), nil)
	data, _, err = s.listOccurrences(request{Request: r, locale: "en-US"})
	if err != nil || len(data["data"].([]object)) != 1 || data["data"].([]object)[0]["id"] == first {
		t.Fatalf("second history page: %+v, %v", data, err)
	}
	view, err = s.jobsView(ctx, true)
	if err != nil || view["backendStatus"] != "reachable" || view["queueStatus"] != "reachable" {
		t.Fatalf("job status: %+v, %v", view, err)
	}
}
