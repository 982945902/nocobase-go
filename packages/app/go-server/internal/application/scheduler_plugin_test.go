package application

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"nocobase.local/server/internal/scheduler"
)

func TestPostgresSchedulerPlugin(t *testing.T) {
	ctx := t.Context()
	cfg, password := stagePostgresPlugins(t, `{}`)
	app, err := Start(ctx, cfg)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(err)
	defer func() {
		if app != nil {
			check(app.Close())
		}
	}()
	var calls atomic.Int32
	job := scheduler.Job{Scope: "@example/summary", Name: "rollup", Title: "Rollup", Every: time.Hour, From: time.Now().Add(time.Hour), Manual: true, Pausable: true, Execute: func(context.Context, scheduler.Run) (map[string]any, error) {
		if calls.Add(1) == 1 {
			return nil, errors.New("first attempt")
		}
		return map[string]any{"processed": 3}, nil
	}}
	check(app.jobs.RegisterJob(ctx, job))
	internal := job
	internal.Name = "hidden"
	internal.Internal = true
	check(app.jobs.RegisterJob(ctx, internal))
	send := pluginRequests(t, &app)
	var login struct{ User struct{ ID string } }
	session := send(nil, "POST", "auth/sign-in/username", `{"username":"testroot","password":"`+password+`"}`, 200, &login)
	var id string
	check(app.db.QueryRowContext(ctx, `SELECT id FROM schedule_definitions WHERE scope=? AND job_name=?`, job.Scope, job.Name).Scan(&id))
	locked, err := app.db.BeginTx(ctx, nil)
	check(err)
	defer locked.Rollback()
	_, err = locked.ExecContext(ctx, `LOCK TABLE schedule_definitions IN ACCESS EXCLUSIVE MODE`)
	check(err)
	const listPath = "scheduler/schedules?pageSize=100&visibility=business"
	short, cancel := context.WithTimeout(ctx, 350*time.Millisecond)
	defer cancel()
	req := httptest.NewRequestWithContext(short, "GET", "http://localhost:13000/main/api/"+listPath, nil)
	req.RemoteAddr = "192.0.2.1:1234"
	for _, cookie := range session {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	if rec.Code != http.StatusGatewayTimeout || !errors.Is(short.Err(), context.DeadlineExceeded) {
		t.Fatalf("locked scheduler list cancellation returned %d", rec.Code)
	}
	check(locked.Rollback())
	historyLock, err := app.db.BeginTx(ctx, nil)
	check(err)
	defer historyLock.Rollback()
	_, err = historyLock.ExecContext(ctx, `LOCK TABLE schedule_occurrences IN ACCESS EXCLUSIVE MODE`)
	check(err)
	released := make(chan error, 1)
	timer := time.AfterFunc(1250*time.Millisecond, func() { released <- historyLock.Rollback() })
	defer timer.Stop()
	var list struct {
		Data []struct{ ID string }
		Meta struct {
			Total int
			Jobs  struct{ BackendStatus string }
		}
	}
	send(session, "GET", listPath, "", 200, &list)
	check(<-released)
	found := false
	for _, row := range list.Data {
		if row.ID == id {
			found = true
			break
		}
	}
	if !found || list.Meta.Total < len(list.Data) || list.Meta.Jobs.BackendStatus != "reachable" {
		t.Fatal("scheduler list lost registered job, counts or probe after lock release")
	}
	route := "scheduler/schedules/" + url.PathEscape(id)
	for _, op := range []string{"disable", "enable"} {
		send(session, "POST", route+"/"+op, "", 200, nil)
		var detail struct {
			Data struct {
				Enabled        bool
				ScheduleStatus string
				UpcomingRuns   []string
			}
		}
		send(session, "GET", route, "", 200, &detail)
		enabled := op == "enable"
		if detail.Data.Enabled != enabled || enabled != (len(detail.Data.UpcomingRuns) > 0) {
			t.Fatalf("unexpected %s state: %v", op, detail.Data)
		}
	}
	run := func(path, status string) string {
		t.Helper()
		var receipt struct {
			Data struct{ OccurrenceID, ScheduleID string }
		}
		send(session, "POST", path, "", 200, &receipt)
		key := receipt.Data.OccurrenceID
		if key == "" || receipt.Data.ScheduleID != id {
			t.Fatal("missing manual run receipt")
		}
		for until := time.Now().Add(5 * time.Second); ; {
			var state, actor string
			check(app.db.QueryRowContext(ctx, `SELECT status,triggered_by_user_id FROM schedule_occurrences WHERE id=?`, key).Scan(&state, &actor))
			if actor == "" || actor != login.User.ID {
				t.Fatal("manual run lost caller identity")
			}
			if state == status {
				return key
			}
			if time.Now().After(until) {
				t.Fatalf("run status %s, want %s", state, status)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	failed := run(route+"/run", "failed")
	retried := run("scheduler/occurrences/"+url.PathEscape(failed)+"/retry", "succeeded")
	if failed == retried || calls.Load() != 2 {
		t.Fatal("retry did not run exactly once with a new receipt")
	}
	var global struct {
		Data []struct {
			ID, ScheduleTitle, TriggeredByUserID string
			ResultSummary                       struct{ Processed int }
		}
	}
	send(session, "GET", "scheduler/occurrences?scheduleId="+url.QueryEscape(id)+"&status=succeeded", "", 200, &global)
	if len(global.Data) != 1 || global.Data[0].ID != retried || global.Data[0].ScheduleTitle != job.Title || global.Data[0].TriggeredByUserID != login.User.ID || global.Data[0].ResultSummary.Processed != 3 {
		t.Fatal("global run history lost job, actor, or summary")
	}
	token := ""
	for i, want := range []string{retried, failed} {
		var history struct {
			Data []struct{ ID, Status string }
			Meta struct{ NextPageToken string }
		}
		path := route + "/occurrences?pageSize=1"
		if token != "" {
			path += "&pageToken=" + url.QueryEscape(token)
		}
		send(session, "GET", path, "", 200, &history)
		token = history.Meta.NextPageToken
		if len(history.Data) != 1 || history.Data[0].ID != want || (token != "") != (i == 0) {
			t.Fatalf("invalid run history page %d", i)
		}
	}
	_, err = app.db.ExecContext(ctx, `UPDATE schedule_occurrences SET scheduled_at=now()-interval '100 days' WHERE id=?`, failed)
	check(err)
	_, err = app.db.ExecContext(ctx, `UPDATE schedule_definitions SET next_run_at=now() WHERE scope='@nocobase/app-plugin-scheduler' AND job_name='prune-occurrences'`)
	check(err)
	for until := time.Now().Add(6 * time.Second); ; {
		var deleted, kept, done bool
		check(app.db.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM schedule_occurrences WHERE id=?),EXISTS(SELECT 1 FROM schedule_occurrences WHERE id=?), EXISTS(SELECT 1 FROM schedule_occurrences o JOIN schedule_definitions d ON d.id=o.schedule_id WHERE d.job_name='prune-occurrences' AND o.status='succeeded' AND o.result_summary::json->>'deletedExpired'='1')`, failed, retried).Scan(&deleted, &kept, &done))
		if deleted && kept && done {
			break
		}
		if time.Now().After(until) {
			t.Fatalf("cleanup deleted=%t kept=%t completed=%t", deleted, kept, done)
		}
		time.Sleep(50 * time.Millisecond)
	}
	check(app.Close())
	app, err = Start(ctx, cfg)
	check(err)
	for _, j := range []scheduler.Job{job, internal} {
		var state, reason string
		check(app.db.QueryRowContext(ctx, `SELECT lifecycle_state,COALESCE(inactive_reason,'') FROM schedule_definitions WHERE scope=? AND job_name=?`, j.Scope, j.Name).Scan(&state, &reason))
		if j.Internal && (state != "active" || reason != "") || !j.Internal && (state != "inactive" || reason != "plugin_removed") {
			t.Fatalf("unexpected lifecycle %s (%s) for %s", state, reason, j.Name)
		}
	}
}
