package application

import (
	"crypto/rand"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/realtime"
)

func TestPostgresJobsPlugin(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	cfg, password := stagePostgresPlugins(t, `{}`, "app-plugin-jobs-example")
	app, err := Start(ctx, cfg)
	check(err)
	defer func() {
		if app != nil {
			check(app.Close())
		}
	}()
	send := pluginRequests(t, &app)
	const rules, tasks = "jobsExample/rules", "jobsExample/tasks"
	send(nil, "GET", rules, "", 401, nil)
	send(nil, "POST", tasks, "", 401, nil)
	var adminReply, memberReply struct{ User struct{ ID string } }
	admin := send(nil, "POST", "auth/sign-in/username", `{"username":"testroot","password":"`+password+`"}`, 200, &adminReply)
	member := send(nil, "POST", "auth/sign-up/email", `{"name":"Member","username":"member","email":"member@example.org","password":"`+rand.Text()+`"}`, 200, &memberReply)
	if adminReply.User.ID == "" || memberReply.User.ID == "" || adminReply.User.ID == memberReply.User.ID {
		t.Fatal("missing distinct identities")
	}
	type rule struct {
		Name, State string
		BuiltIn     bool
		NextRunAt   time.Time
		Options     struct {
			Every, Limit int
			Cron         string
		}
		Firings int
		Runs    []struct {
			JobID, Outcome     string
			ScheduledAt, RunAt time.Time
		}
	}
	readRules := func() map[string]rule {
		t.Helper()
		var reply struct {
			Data []rule
			Meta struct{ Total int }
		}
		send(member, "GET", rules, "", 200, &reply)
		if len(reply.Data) != 4 || reply.Meta.Total != 4 {
			t.Fatal(reply)
		}
		result := map[string]rule{}
		for _, r := range reply.Data {
			result[r.Name] = r
		}
		return result
	}
	initial := readRules()
	if r := initial["heartbeat"]; !r.BuiltIn || r.State != "active" || r.Options.Every != 60000 || r.NextRunAt.IsZero() || initial["interval"].State != "stopped" || initial["limited"].Options.Limit != 5 || initial["cron"].Options.Cron != "* * * * *" {
		t.Fatal(initial)
	}
	problem := func(actor pluginSession, path, body string, status int, reason string) {
		t.Helper()
		var result struct{ Error struct{ Reason string } }
		send(actor, "POST", rules+path, body, status, &result)
		if result.Error.Reason != reason {
			t.Fatalf("%s got %q want %q", path, result.Error.Reason, reason)
		}
	}
	problem(member, "/unknown/start", `{`, 403, "AUTHORIZATION_DENIED")
	problem(member, "/interval/stop", "", 403, "AUTHORIZATION_DENIED")
	problem(admin, "/unknown/start", `{}`, 404, "UNKNOWN_RULE")
	problem(admin, "/heartbeat/stop", "", 400, "BUILT_IN_RULE")
	problem(admin, "/interval/start", `{"every":123}`, 400, "INVALID_INTERVAL")
	send(admin, "POST", rules+"/interval/start", `{"every":"5000"}`, 400, nil)
	const changes, progress = "jobs-example:schedules", "jobs-example:tasks"
	subscribe := func(user string) pluginMessages {
		t.Helper()
		messages := make(pluginMessages, 128)
		conn, err := app.sockets.Connect(messages, realtime.ConnectionContext{Principal: &realtime.Principal{UserID: user, SessionID: uuid.NewString()}})
		check(err)
		for _, topic := range []string{changes, progress} {
			_, err = app.sockets.Subscribe(conn, topic, topic)
			check(err)
		}
		return messages
	}
	memberEvents, adminEvents := subscribe(memberReply.User.ID), subscribe(adminReply.User.ID)
	send(admin, "POST", rules+"/interval/start", `{"every":5000}`, 204, nil)
	send(admin, "POST", rules+"/cron/start", "", 204, nil)
	if got := readRules(); got["cron"].State != "active" || got["interval"].State != "active" {
		t.Fatal(got)
	}
	type task struct {
		JobID, Status     string
		Progress, Attempt int
		CreatedAt         time.Time
	}
	var accepted struct{ Data task }
	send(member, "POST", tasks, `{}`, 202, &accepted)
	if accepted.Data.JobID == "" || accepted.Data.CreatedAt.IsZero() {
		t.Fatal(accepted)
	}
	deadline := time.After(20 * time.Second)
	seenProgress, seenChange := false, false
	for done := false; !done; {
		select {
		case <-deadline:
			t.Fatal("timed out waiting for progress task")
		case data := <-memberEvents:
			msg, err := realtime.ParseServerMessage(data)
			check(err)
			if msg.Type != realtime.TypeEvent {
				continue
			}
			switch msg.Topic {
			case changes:
				var event struct{ Name string }
				check(json.Unmarshal(msg.Payload, &event))
				seenChange = seenChange || event.Name == "interval"
			case progress:
				var event task
				check(json.Unmarshal(msg.Payload, &event))
				if event.JobID != accepted.Data.JobID || event.Status == "failed" {
					t.Fatal(event)
				}
				seenProgress = seenProgress || event.Progress > 0 && event.Progress < 100
				done = event.Status == "completed" && event.Progress == 100 && event.Attempt == 1
			}
		}
	}
	if !seenProgress || !seenChange {
		t.Fatal("missing intermediate progress or shared rule event")
	}
	var mine, theirs struct{ Data []task }
	send(member, "GET", tasks, "", 200, &mine)
	send(admin, "GET", tasks, "", 200, &theirs)
	if len(theirs.Data) != 0 || len(mine.Data) != 1 || mine.Data[0].Status != "completed" {
		t.Fatal(mine, theirs)
	}
	r := readRules()["interval"]
	if r.Firings < 1 || len(r.Runs) == 0 {
		t.Fatal(r)
	}
	succeeded := false
	for _, run := range r.Runs {
		if run.Outcome == "succeeded" && run.JobID != "" && !run.ScheduledAt.IsZero() && !run.RunAt.IsZero() {
			succeeded = true
		}
	}
	if !succeeded {
		t.Fatal(r)
	}
	send(admin, "POST", rules+"/interval/start", `{"every":30000}`, 204, nil)
	send(admin, "POST", rules+"/cron/stop", "", 204, nil)
	before := readRules()["interval"]
	if before.Options.Every != 30000 || before.NextRunAt.IsZero() {
		t.Fatal(before)
	}
	check(app.Close())
	app = nil
	for len(adminEvents) > 0 {
		msg, err := realtime.ParseServerMessage(<-adminEvents)
		check(err)
		if msg.Type == realtime.TypeEvent && msg.Topic == progress {
			t.Fatal("user task leaked to admin")
		}
	}
	app, err = Start(ctx, cfg)
	check(err)
	after := readRules()
	if r := after["interval"]; r.State != "active" || r.Options.Every != 30000 || !r.NextRunAt.Equal(before.NextRunAt) || after["cron"].State != "stopped" {
		t.Fatal(before, after)
	}
	send(admin, "POST", rules+"/interval/stop", "", 204, nil)
	if r := readRules()["interval"]; r.State != "stopped" || !r.NextRunAt.IsZero() {
		t.Fatal(r)
	}
}
