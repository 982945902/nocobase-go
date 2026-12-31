package approvals

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/drive"
	"nocobase.local/server/internal/inapp"
	"nocobase.local/server/internal/jobs"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/notification"
	"nocobase.local/server/internal/scheduler"
)

func TestApprovalJobsRecoverEffectsAndCleanOrphans(t *testing.T) {
	ctx := t.Context()
	db, cfg := approvalTestDB(t)
	cfg.App.Name = "approval-jobs-test"
	runner, err := migration.New(db, migration.Options{Migrations: Migrations()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Latest(ctx); err != nil {
		t.Fatal(err)
	}
	queues, err := jobs.NewService(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := queues.Shutdown(); err != nil {
			t.Error(err)
		}
	})
	executor, err := queues.GetJobExecutor(PackageName)
	if err != nil {
		t.Fatal(err)
	}
	completed := make(chan string, 8)
	unsubscribe, err := executor.Subscribe(func(event jobs.Event) error {
		if event.Name == jobs.JobEnd {
			select {
			case completed <- event.JobName:
			case <-ctx.Done():
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(unsubscribe)
	schedules, err := scheduler.New(db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	disks := drive.New(cfg, db)
	if err := disks.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	local, err := disks.Use("")
	if err != nil {
		t.Fatal(err)
	}
	noticeRegistry := notification.NewRegistry()
	for _, kind := range NoticeKinds() {
		if err := noticeRegistry.RegisterKind(kind); err != nil {
			t.Fatal(err)
		}
	}
	notices := notification.New(db, noticeRegistry, inapp.NewStore(db, nil), notification.Options{Channels: map[string]notification.Channel{
		"inApp": {Type: "in-app", Enabled: true},
	}})
	at := now()
	who := uuid.NewString()
	execute(t, db, `INSERT INTO "user" (id,name,email,username,created_at,updated_at) VALUES (?,?,?,?,?,?)`, who, who, who+"@example.test", who, at, at)
	store := approvalRuntimeConn(db, database.IsMySQL(db))
	payload := jsonText(approvalNotice{Event: "todo", Recipient: who, DocumentID: "17", RunID: "20", TaskID: "43", Variables: object{
		"approval.name": "Leave", "document.title": "Annual leave", "document.url": "/approvals/17", "node.name": "Manager",
	}})
	addEffect := func(status string, attempts, maxAttempts int, runAfter, claim any) int64 {
		t.Helper()
		effectID, err := insertApprovalID(ctx, store, `INSERT INTO approval_flow_effect_runs
			(transition_id,lifecycle,record_id,effect,stay_bound,status,attempts,max_attempts,payload,created_at,updated_at,run_after,claimed_at)
			VALUES (1,?,'17',?,false,?,?,?,?,?,?,?,?)`, lifecycleName, noticeEffect, status, attempts, maxAttempts, payload, at, at, runAfter, claim)
		if err != nil {
			t.Fatal(err)
		}
		return effectID
	}
	waiting := addEffect("pending", 0, 5, at.Add(-time.Second), nil)
	stale := addEffect("running", 1, 5, nil, at.Add(-6*time.Minute))
	exhausted := addEffect("running", 2, 2, nil, at.Add(-6*time.Minute))
	future := addEffect("pending", 0, 5, at.Add(time.Hour), nil)
	if err := RegisterWithCompiler(http.NewServeMux(), &host.Host{DB: db, Config: cfg, Jobs: queues, Scheduler: schedules, Drive: disks}, nil, notices); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		select {
		case name := <-completed:
			if name != "approvalFlows/effect" {
				t.Fatalf("effect ran under job %q", name)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("startup recovery did not run through the approval queue")
		}
	}
	if !effectHasStatus(t, store, waiting, "succeeded", 1) || !effectHasStatus(t, store, stale, "succeeded", 2) || !effectHasStatus(t, store, exhausted, "dead", 2) {
		t.Fatal("startup recovery did not settle due, abandoned and exhausted effects")
	}
	if !effectHasStatus(t, store, future, "pending", 0) {
		t.Fatal("startup recovery executed an effect before its stored due time")
	}
	var deliveries int
	if err := store.QueryRowContext(ctx, `SELECT count(*) FROM notification_deliveries WHERE notification_id IN
		(SELECT id FROM notification_dispatches WHERE kind='approvalFlows.todo' AND source_reference_id='17') AND recipient_key=? AND status='accepted'`, who).Scan(&deliveries); err != nil || deliveries != 1 {
		t.Fatalf("replayed approval effect created %d successful deliveries, want 1 (error %v)", deliveries, err)
	}

	for name, interval := range map[string]time.Duration{"approvalFlows-sweep": time.Minute, "approvalFlows-orphan-attachments": time.Hour} {
		var every int64
		var visibility, overlap string
		var manual, pausable bool
		err := store.QueryRowContext(ctx, `SELECT every_ms,visibility,overlap,manual_trigger,pausable FROM schedule_definitions WHERE app_name=? AND scope=? AND job_name=?`, cfg.App.Name, PackageName, name).Scan(&every, &visibility, &overlap, &manual, &pausable)
		if err != nil || every != interval.Milliseconds() || visibility != "internal" || overlap != "skip" || manual || pausable {
			t.Fatalf("schedule %q has interval=%d, visibility=%q, overlap=%q, manual=%t, pausable=%t (error %v)", name, every, visibility, overlap, manual, pausable, err)
		}
	}
	orphan := uuid.NewString()
	fresh := uuid.NewString()
	storeAttachment := func(file string, createdAt any) {
		t.Helper()
		if err := local.Put(ctx, "approvals/"+file, strings.NewReader(file)); err != nil {
			t.Fatal(err)
		}
		execute(t, db, `INSERT INTO approval_flow_attachments
			(id,uploaded_by_id,disk,"key",filename,ext,mime_type,size,created_at,updated_at) VALUES (?,?,?,?,?,'txt','text/plain',36,?,?)`,
			file, who, disks.DefaultDisk(), "approvals/"+file, "test.txt", createdAt, createdAt)
	}
	old := at.Add(-24*time.Hour - 5*time.Minute)
	activeAt := now().Add(-time.Second)
	var scheduleTime, orphanTime any = activeAt, old
	if !database.IsPostgres(db) && !database.IsMySQL(db) {
		scheduleTime = activeAt.Format("2006-01-02T15:04:05.000Z")
		orphanTime = old.Format("2006-01-02T15:04:05.000Z")
	}
	storeAttachment(orphan, orphanTime)
	storeAttachment(fresh, at)
	execute(t, db, `UPDATE approval_flow_effect_runs SET run_after=? WHERE id=?`, scheduleTime, future)
	execute(t, db, `UPDATE schedule_definitions SET next_run_at=? WHERE app_name=? AND scope=?`, scheduleTime, cfg.App.Name, PackageName)
	if err := schedules.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(schedules.Close)
	waitForApprovalJob(t, func() bool {
		var count int
		if err := store.QueryRowContext(ctx, `SELECT count(*) FROM approval_flow_attachments WHERE id=?`, orphan).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count == 0 && effectHasStatus(t, store, future, "succeeded", 1)
	})
	for file, want := range map[string]bool{orphan: false, fresh: true} {
		exists, err := local.Exists(ctx, "approvals/"+file)
		if err != nil || exists != want {
			t.Fatalf("attachment %q exists=%t, want %t (error %v)", file, exists, want, err)
		}
	}
}

func effectHasStatus(t *testing.T, store migration.Conn, id int64, status string, attempts int) bool {
	t.Helper()
	var gotStatus string
	var gotAttempts int
	if err := store.QueryRowContext(t.Context(), `SELECT status,attempts FROM approval_flow_effect_runs WHERE id=?`, id).Scan(&gotStatus, &gotAttempts); err != nil {
		t.Fatal(err)
	}
	return gotStatus == status && gotAttempts == attempts
}

func waitForApprovalJob(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatal("approval job did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
