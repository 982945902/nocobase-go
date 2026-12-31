package scheduler

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/jobs"
	"nocobase.local/server/internal/stockdb"
)

func schedulerFixture(t *testing.T) (*sql.DB, *Service) {
	t.Helper()
	dsn := url.URL{Scheme: "file", Path: filepath.Join(t.TempDir(), "scheduler.sqlite"), RawQuery: "_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := stockdb.Install(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	s, err := New(db, config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return db, s
}

func TestRegistrationReusesStockDefinitionAndHistory(t *testing.T) {
	db, s := schedulerFixture(t)
	ctx := t.Context()
	for _, job := range s.maintenanceJobs() {
		if err := s.RegisterJob(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	job := Job{
		Scope: apiKeysScope, Name: "idle", Cron: "0 3 * * *", Timezone: "UTC", Visibility: "system",
		TitleLabel: &Label{"scheduler.idle.title", apiKeysScope}, DescriptionLabel: &Label{"scheduler.idle.description", apiKeysScope},
		Execute: func(context.Context, Run) (object, error) { return nil, nil },
	}
	// The stock governor's sorted JSON digest and logical ID for the API key job.
	const hash = "b7f2c442cb098e8371386fe5963123e4b4793584ff4a15b895ed57ad4909dc6e"
	const id = "69754d0fcf720daba27dc22b0b740faba2344da7bc1acdc29b42e923c6620575"
	const legacyID = "legacy-api-key-definition"
	const historyID = "stock-job-occurrence"
	now := date(time.Now())
	next := date(time.Now().Add(12 * time.Hour))
	if _, err := db.ExecContext(ctx, `INSERT INTO schedule_definitions
 (id,app_name,"key",source_type,title,definition_hash,cron,timezone,target_type,target_config,last_seen_manifest,
  created_at,updated_at,next_run_at,run_count,scheduled_count,last_occurrence_id)
 VALUES (?,'main',?,'code','idle',?,'0 3 * * *','UTC','job','{}',?,?,?, ?,1,1,?)`,
		legacyID, job.Scope+":"+job.Name, hash, hash, now, now, next, historyID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO schedule_occurrences (id,schedule_id,definition_hash,status,target_type,
 scheduled_at,started_at,last_started_at,finished_at,created_at,updated_at,trigger_type) VALUES (?,?,?,'succeeded','job',?,?,?,?,?,?,'scheduled')`,
		historyID, legacyID, hash, now, now, now, now, now, now); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.RegisterJob(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	d, err := s.definition(ctx, db, legacyID)
	if err != nil || d.hash != hash || d.backend != "memory" || d.nextRun != next || d.runCount != 1 || d.lastOccurrence != historyID {
		t.Fatalf("registered definition = %+v, %v", d, err)
	}
	var duplicates int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM schedule_definitions WHERE id=?`, id).Scan(&duplicates); err != nil || duplicates != 0 {
		t.Fatalf("re-registration created a duplicate definition: %d, %v", duplicates, err)
	}
	view, err := s.scheduleView(ctx, d, time.Now(), "en-US")
	if err != nil || view["title"] != "Maintain API keys" || view["succeededCount"] != int64(1) || view["lastRun"].(object)["id"] != historyID {
		t.Fatalf("definition view = %+v, %v", view, err)
	}
	job.Cron = "0 5 * * *"
	if err := s.RegisterJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	var manifest, revision string
	if err := db.QueryRowContext(ctx, `SELECT last_seen_manifest,definition_hash FROM schedule_definitions WHERE id=?`, legacyID).Scan(&manifest, &revision); err != nil || manifest != hash || revision == hash {
		t.Fatalf("manifest %q, definition revision %q, error %v", manifest, revision, err)
	}
}

func TestManualRunClaimsAcrossWorkers(t *testing.T) {
	db, first := schedulerFixture(t)
	testManualRunClaims(t, db, first)
}

func testManualRunClaims(t *testing.T, db *sql.DB, first *Service) {
	t.Helper()
	second, err := New(db, first.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(second.Close)
	var calls atomic.Int32
	release := make(chan struct{})
	started := make(chan Run, 1)
	job := Job{Scope: "tests", Name: "guarded", Cron: "0 0 1 1 *", Pausable: true, Manual: true, Execute: func(ctx context.Context, run Run) (object, error) {
		if calls.Add(1) == 1 {
			started <- run
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-release:
			}
			return nil, errors.New("token=very-secret")
		}
		return object{"password": "still-secret", "processed": 1}, nil
	}}
	ctx := t.Context()
	for _, s := range []*Service{first, second} {
		if err := s.RegisterJob(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	id := digest(first.app + "\x00tests\x00guarded")
	type outcome struct {
		data object
		err  error
	}
	results := make(chan outcome, 2)
	var ready sync.WaitGroup
	ready.Add(2)
	for _, s := range []*Service{first, second} {
		go func() {
			ready.Done()
			ready.Wait()
			data, err := s.enqueue(ctx, id, "", "operator")
			results <- outcome{data, err}
		}()
	}
	var occurrenceID string
	var conflicted int
	for range 2 {
		result := <-results
		if result.err == nil {
			occurrenceID = result.data["occurrenceId"].(string)
		} else if apierror.ToError(result.err).Payload("").Reason == "SCHEDULE_ALREADY_RUNNING" {
			conflicted++
		} else {
			t.Fatal(result.err)
		}
	}
	if occurrenceID == "" || conflicted != 1 {
		t.Fatalf("expected one persisted manual request and one overlap rejection, got %q / %d", occurrenceID, conflicted)
	}
	for _, s := range []*Service{first, second} {
		if err := s.Start(ctx); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case run := <-started:
		if run.ID != occurrenceID || run.ScheduleID != id || run.UserID != "operator" || run.Trigger != "manual" {
			t.Fatalf("unexpected callback firing: %+v", run)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("persisted manual request never started")
	}
	if _, err := second.enqueue(ctx, id, "", "operator"); apierror.ToError(err).Payload("").Reason != "SCHEDULE_ALREADY_RUNNING" {
		t.Fatalf("live lease did not block overlap: %v", err)
	}
	close(release)
	waitStatus(t, db, occurrenceID, "failed")
	var reason string
	if err := db.QueryRow(`SELECT reason FROM schedule_occurrences WHERE id=?`, occurrenceID).Scan(&reason); err != nil || reason != "token=[redacted]" {
		t.Fatalf("failure reason = %q, %v", reason, err)
	}
	retry, err := second.enqueue(ctx, "", occurrenceID, "operator")
	if err != nil {
		t.Fatal(err)
	}
	retryID := retry["occurrenceId"].(string)
	waitStatus(t, db, retryID, "succeeded")
	var summary string
	if err := db.QueryRow(`SELECT result_summary FROM schedule_occurrences WHERE id=?`, retryID).Scan(&summary); err != nil || summary != `{"password":"[redacted]","processed":1}` {
		t.Fatalf("summary = %s, %v", summary, err)
	}
	d, err := first.definition(ctx, db, id)
	if err != nil || d.runCount != 2 || d.scheduledCount != 0 || d.lastOccurrence != retryID || calls.Load() != 2 {
		t.Fatalf("unexpected history: %+v, calls=%d, err=%v", d, calls.Load(), err)
	}
}

func waitStatus(t *testing.T, db *sql.DB, id, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var status string
	for {
		if err := db.QueryRow(`SELECT status FROM schedule_occurrences WHERE id=?`, id).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("occurrence %s status = %s, want %s", id, status, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestScheduledLimitAndRetirementPreserveHistory(t *testing.T) {
	db, s := schedulerFixture(t)
	ctx := t.Context()
	limit := 1
	job := Job{Scope: "tests", Name: "retired", Every: time.Hour, Limit: &limit, Execute: func(_ context.Context, run Run) (object, error) {
		if run.Trigger != "scheduled" || run.ScheduledAt.IsZero() {
			return nil, errors.New("expected a scheduled firing")
		}
		return nil, nil
	}}
	if err := s.RegisterJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	item, callback, err := s.findWork(ctx)
	if err != nil || item.planned == "" {
		t.Fatalf("new interval has no first firing: %+v, %v", item, err)
	}
	run, err := s.claim(ctx, item)
	if err != nil || run.ID == "" {
		t.Fatalf("scheduled claim = %+v, %v", run, err)
	}
	s.execute(ctx, callback, run)
	if work, _, err := s.findWork(ctx); err != nil || work.definitionID != "" {
		t.Fatalf("schedule exceeded its limit: %+v, %v", work, err)
	}
	other, err := New(db, config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := other.ReconcileScopes(ctx, "tests"); err != nil {
		t.Fatal(err)
	}
	d, err := s.definition(ctx, db, run.ScheduleID)
	if err != nil || d.lifecycle != "inactive" || d.inactiveReason != "definition_removed" || d.scheduledCount != 1 || d.nextRun != "" {
		t.Fatalf("unexpected archived schedule: %+v, %v", d, err)
	}
	waitStatus(t, db, run.ID, "succeeded")
	if _, err := db.Exec(`UPDATE schedule_occurrences SET scheduled_at=? WHERE id=?`, date(time.Now().AddDate(0, 0, -91)), run.ID); err != nil {
		t.Fatal(err)
	}
	result, err := s.prune(ctx)
	if err != nil || result["deletedExpired"] != int64(1) {
		t.Fatalf("retention cleanup = %v, %v", result, err)
	}
}

func TestScheduleDurationIncludesTimeBeforeExecution(t *testing.T) {
	db, s := schedulerFixture(t)
	ctx := t.Context()
	job := Job{Scope: "tests", Name: "timed", Every: time.Hour, Execute: func(context.Context, Run) (object, error) {
		return nil, nil
	}}
	if err := s.RegisterJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	item, callback, err := s.findWork(ctx)
	if err != nil || item.definitionID == "" {
		t.Fatalf("find scheduled work: %+v, %v", item, err)
	}
	run, err := s.claim(ctx, item)
	if err != nil || run.ID == "" {
		t.Fatalf("claim scheduled work: %+v, %v", run, err)
	}
	const beforeExecution = 25 * time.Millisecond
	time.Sleep(time.Until(run.RunAt.Add(beforeExecution)))
	s.execute(ctx, callback, run)
	var duration int64
	if err := db.QueryRowContext(ctx, `SELECT duration_ms FROM schedule_occurrences WHERE id = ?`, run.ID).Scan(&duration); err != nil {
		t.Fatal(err)
	}
	if duration < beforeExecution.Milliseconds() {
		t.Fatalf("durationMs = %d, want at least %d", duration, beforeExecution.Milliseconds())
	}
}

func TestExpiredLeaseCannotOverwriteItsReplacement(t *testing.T) {
	db, s := schedulerFixture(t)
	ctx := t.Context()
	job := Job{Scope: "tests", Name: "fenced", Cron: "0 0 1 1 *", Manual: true, Execute: func(context.Context, Run) (object, error) {
		return nil, nil
	}}
	if err := s.RegisterJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	id := digest("main\x00tests\x00fenced")
	original, err := s.enqueue(ctx, id, "", "operator")
	if err != nil {
		t.Fatal(err)
	}
	item, _, err := s.findWork(ctx)
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.claim(ctx, item)
	if err != nil || first.ID != original["occurrenceId"] {
		t.Fatalf("first claim = %+v, %v", first, err)
	}
	if _, err := db.Exec(`UPDATE schedule_definitions SET lease_expires_at=? WHERE id=?`, date(time.Now().Add(-time.Second)), id); err != nil {
		t.Fatal(err)
	}
	retry, err := s.enqueue(ctx, "", first.ID, "operator")
	if err != nil {
		t.Fatal(err)
	}
	item, _, err = s.findWork(ctx)
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.claim(ctx, item)
	if err != nil || second.ID != retry["occurrenceId"] {
		t.Fatalf("replacement claim = %+v, %v", second, err)
	}
	if err := s.finish(ctx, first, "succeeded", "", nil, time.Second); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.heartbeat(ctx, second); err != nil || !ok {
		t.Fatalf("replacement lease did not survive old completion: %v, %v", ok, err)
	}
	if err := s.finish(ctx, second, "succeeded", "", nil, time.Second); err != nil {
		t.Fatal(err)
	}
	var firstStatus, secondStatus string
	if err := db.QueryRow(`SELECT status FROM schedule_occurrences WHERE id=?`, first.ID).Scan(&firstStatus); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT status FROM schedule_occurrences WHERE id=?`, second.ID).Scan(&secondStatus); err != nil {
		t.Fatal(err)
	}
	if firstStatus != "interrupted" || secondStatus != "succeeded" {
		t.Fatalf("old run = %s, replacement = %s", firstStatus, secondStatus)
	}
}

func TestAdministrationRoutesAndSettings(t *testing.T) {
	db, s := schedulerFixture(t)
	s.SetQueueProvider(func() []jobs.QueueDescription {
		return []jobs.QueueDescription{{Scope: "ordinary", Backend: "memory", Counts: jobs.QueueCounts{Waiting: 1, Active: 2, Failed: 3}}}
	})
	if _, err := db.Exec(`INSERT INTO user (id,name,email,created_at,updated_at) VALUES
 ('root-user','Root','root@example.test','2026-01-01','2026-01-01'), ('reader','Reader','reader@example.test','2026-01-01','2026-01-01');
 INSERT INTO authorization_permission_sets (id,key,grants,created_at,updated_at) VALUES
 ('root','root','[]','2026-01-01','2026-01-01'), ('scheduler-read','scheduler-read',
 '[{"resource":{"type":"settings","id":"scheduler.schedules"},"actions":[{"action":"read"}]}]','2026-01-01','2026-01-01');
 INSERT INTO authorization_permission_set_assignments (id,subject_type,subject_id,permission_set_key,created_at,updated_at) VALUES
 ('root-user','user','root-user','root','2026-01-01','2026-01-01'),
 ('reader','user','reader','scheduler-read','2026-01-01','2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	if err := s.Register(mux, func(r *http.Request) (authorization.Principal, error) {
		return authorization.Principal{Type: authorization.UserPrincipal, ID: r.Header.Get("X-Test-User")}, nil
	}, authorization.New(db)); err != nil {
		t.Fatal(err)
	}
	job := Job{Scope: "tests", Name: "http", Cron: "0 0 1 1 *", Manual: true, Pausable: true, Execute: func(context.Context, Run) (object, error) {
		return nil, nil
	}}
	if err := s.RegisterJob(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	internal := Job{Scope: job.Scope, Name: "internal", Internal: true, Every: time.Hour, Execute: job.Execute}
	if err := s.RegisterJob(t.Context(), internal); err != nil {
		t.Fatal(err)
	}
	handler := apierror.ServeMux(mux)
	call := func(user, method, path, body string, status int) object {
		t.Helper()
		req := httptest.NewRequest(method, "/api/scheduler"+path, bytes.NewBufferString(body))
		req.Header.Set("X-Test-User", user)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != status || w.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("%s %s = %d %s", method, path, w.Code, w.Body.String())
		}
		var response object
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return response
	}
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	call("reader", "POST", "/schedules/unknown/run", "", 403)
	list := call("reader", "GET", "/schedules?visibility=system", "", 200)
	meta := list["meta"].(object)
	if meta["canManage"] != false || meta["total"] != float64(2) {
		t.Fatalf("unexpected list metadata: %+v", meta)
	}
	jobsView := meta["jobs"].(object)
	queues := jobsView["queues"].([]any)
	if jobsView["queueStatus"] != "reachable" || jobsView["backendStatus"] != "reachable" || len(queues) != 1 ||
		jobsView["configuration"] != nil || jobsView["selectedBy"] != "built-in" || jobsView["adapter"] != "memory" ||
		jobsView["multiInstance"] != false || jobsView["concurrency"] != float64(1) || jobsView["attempts"] != float64(1) {
		t.Fatalf("unexpected jobs metadata: %+v", jobsView)
	}
	if counts := meta["counts"].(object); counts["all"] != float64(3) {
		t.Fatalf("counts include unlisted schedules: %+v", counts)
	}
	queue := queues[0].(object)
	counts := queue["counts"].(object)
	if queue["scope"] != "ordinary" || queue["backend"] != "memory" || counts["waiting"] != float64(1) || counts["active"] != float64(2) || counts["failed"] != float64(3) {
		t.Fatalf("unexpected ordinary queue description: %+v", queue)
	}
	settings := jobsView["settings"].(object)
	revision := settings["revision"].(string)
	updated := call("root-user", "PATCH", "/config", `{"revision":"`+revision+`","retentionDays":35}`, 200)
	values := updated["data"].(object)["settings"].(object)
	if setting := values[retentionField].(object); setting["value"] != float64(35) || setting["source"] != "store" {
		t.Fatalf("unexpected saved setting: %v", setting)
	}
	call("root-user", "PATCH", "/config", `{"revision":"`+revision+`","retentionDays":36}`, 409)
	call("root-user", "PATCH", "/config", `{"revision":"`+revision+`"}`, 409)
	call("root-user", "PATCH", "/config", `{"revision":"`+values["revision"].(string)+`","restore":true}`, 200)
	invalidHistory := call("reader", "GET", "/occurrences?status=bad&pageToken=invalid", "", 400)["error"].(object)
	violations := invalidHistory["fieldViolations"].([]any)
	if len(violations) != 2 || violations[0].(object)["field"] != "status.0" ||
		violations[0].(object)["reason"] != "invalid_value" || violations[1].(object)["reason"] != "custom" {
		t.Fatalf("unexpected history validation: %+v", violations)
	}
	call("reader", "GET", "/schedules/unknown", "", 404)
	internalID := digest("main\x00tests\x00internal")
	call("reader", "GET", "/schedules/"+internalID, "", 404)
	call("reader", "GET", "/occurrences?scheduleId="+internalID, "", 404)
	var internalRun string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		err := db.QueryRow(`SELECT id FROM schedule_occurrences WHERE schedule_id=? AND status='succeeded'`, internalID).Scan(&internalRun)
		if err == nil {
			break
		}
		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if internalRun == "" {
		t.Fatal("internal schedule did not run durably")
	}
	for _, view := range call("reader", "GET", "/occurrences", "", 200)["data"].([]any) {
		if view.(object)["id"] == internalRun {
			t.Fatalf("internal run appeared in application history: %+v", view)
		}
	}
	scheduleID := digest("main\x00tests\x00http")
	path := "/schedules/" + scheduleID
	paused := call("root-user", "POST", path+"/disable", "", 200)["data"].(object)
	if paused["scheduleStatus"] != "paused" || paused["nextRunAt"] != nil {
		t.Fatalf("disable response: %v", paused)
	}
	for range 2 {
		run := call("root-user", "POST", path+"/run", "", 200)["data"].(object)
		waitStatus(t, db, run["occurrenceId"].(string), "succeeded")
	}
	active := call("root-user", "POST", path+"/enable", "", 200)["data"].(object)
	if active["scheduleStatus"] != "active" || active["nextRunAt"] == nil {
		t.Fatalf("enable response: %v", active)
	}
	query := path + "/occurrences?status=succeeded&status=running&pageSize=1"
	page := call("reader", "GET", query, "", 200)
	latest := page["data"].([]any)[0].(object)
	token := page["meta"].(object)["nextPageToken"].(string)
	olderPage := call("reader", "GET", query+"&pageToken="+token, "", 200)
	older := olderPage["data"].([]any)[0].(object)
	if latest["id"] == older["id"] || older["triggeredByUserId"] != "root-user" || len(olderPage["meta"].(object)) != 0 {
		t.Fatalf("occurrence pages returned %v and %v", page, olderPage)
	}
}
