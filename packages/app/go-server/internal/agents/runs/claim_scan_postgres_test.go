package runs

import (
	"context"
	"fmt"
	"testing"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/database"
)

func TestClaimPace(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 10, 0, time.UTC)
	runner := object{"slots": 8, "tool_slots": `{"codex":4}`, "load": `{"codex":{"slots":3,"free":1}}`, "trust": "team"}
	run := object{"created_at": timestamp(now.Add(-10 * time.Second)), "queue_entered_at": timestamp(now.Add(-100 * time.Millisecond))}
	check := func(held int, bound bool, want time.Duration) {
		t.Helper()
		if got := claimPace(runner, run, "codex", held, now, bound); got != want {
			t.Fatalf("pace %v, want %v", got, want)
		}
	}
	check(1, false, 400*time.Millisecond)
	check(3, false, 650*time.Millisecond)
	run["available_at"] = timestamp(now)
	run["runner_preference"] = "personal"
	check(0, false, 1500*time.Millisecond)
	check(0, true, 500*time.Millisecond)
	run["runner_pin_id"] = "same"
	check(0, false, 500*time.Millisecond)
	delete(run, "runner_pin_id")
	run["team_only_variables"] = `[{"name":"staff"}]`
	check(0, false, 500*time.Millisecond)
	runner["tool_slots"] = `{"codex":16}`
	check(2, false, 250*time.Millisecond)
	delete(run, "queue_entered_at")
	delete(run, "available_at")
	check(8, false, 0)
}

func TestPostgresClaimScan(t *testing.T) {
	ctx, db := t.Context(), testDB(t, true)
	h := &host.Host{DB: db}
	exec := func(stmt string, args ...any) { t.Helper(); workspaceExec(t, db, stmt, args...) }
	at := database.UTCDateTime(instant())
	exec(`INSERT INTO "user" (id,name,email,created_at,updated_at) VALUES ('actor','Actor','actor@example.test',?,?)`, at, at)
	for _, tool := range []string{"claude", "codex"} {
		exec(`INSERT INTO ag_agents(id,name,owner_user_id,tool,created_at,updated_at) VALUES(?,?,'actor',?,?,?)`, tool, tool, tool, at, at)
	}
	for _, id := range []string{"worker", "peer"} {
		exec(`INSERT INTO ag_runners(id,name,hostname,os,arch,version,protocol_version,tools,trust,slots,created_at,updated_at) VALUES(?,?,'local','linux','x64','1',18,?,'team',2,?,?)`, id, id, `[{"kind":"codex","authenticated":true}]`, at, at)
	}
	enqueue := func(subject string) string {
		t.Helper()
		id, err := EnqueueForHost(ctx, h, EnqueueInput{AgentID: "codex", ActorUserID: "actor", SubjectKind: "ticket", SubjectID: subject, Text: "work"})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	free := 2
	request := claimRequest{Free: &free}
	poll := func(s *claimScan, id string) {
		t.Helper()
		offer, err := s.poll(ctx, h, "worker", request)
		if err != nil {
			t.Fatal(err)
		}
		rows := offer["runs"].([]object)
		if id == "" && len(rows) == 0 {
			return
		}
		if len(rows) != 1 || obj(rows[0]["run"])["id"] != id {
			t.Fatal("wrong claim at page boundary")
		}
	}
	for _, count := range []int{0, 49, 50, 99, 100, 149, 150, 200} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			exec(`INSERT INTO ag_runs(id,agent_id,subject_kind,subject_id,thread_scope,actor_user_id,priority,created_at,updated_at) SELECT 'block-'||n,'claude','ticket','blocked-'||n,'work','actor',-1,?,? FROM generate_series(1,?::int) AS n`, at, at, count)
			target := enqueue(fmt.Sprint(count))
			var scan claimScan
			if count < 150 {
				poll(&scan, target)
			} else {
				poll(&scan, "")
				exec(`DELETE FROM ag_runs WHERE agent_id='claude' AND substring(id from 7)::int>100`)
				poll(&scan, "")
				poll(&claimScan{}, target)
			}
			if scan.pages != min(3, count/50+1) {
				t.Fatalf("read %d pages for %d blockers", scan.pages, count)
			}
			exec(`UPDATE ag_runs SET status='completed' WHERE id=?`, target)
			exec(`DELETE FROM ag_runs WHERE agent_id='claude'`)
		})
	}
	exec(`INSERT INTO ag_runs(id,agent_id,subject_kind,subject_id,thread_scope,actor_user_id,priority,created_at,updated_at) SELECT 'extra-'||n,'claude','ticket','waiting-'||n,'work','actor',-1,?,? FROM generate_series(1,160) AS n`, at, at)
	recovery := enqueue("recover")
	exec(`UPDATE ag_runs SET failure_reason='runnerUpgrade',execution_history=? WHERE id=?`, `[{"runnerId":"worker","failureReason":"runnerUpgrade","attempt":1}]`, recovery)
	poll(&claimScan{}, recovery)
	exec(`UPDATE ag_runs SET status='completed' WHERE id=?`, recovery)
	exec(`DELETE FROM ag_runs WHERE agent_id='claude'`)
	target := enqueue("paced")
	exec(`UPDATE ag_runs SET runner_preference='personal' WHERE id=?`, target)
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	offer, err := claim(short, h, "worker", request)
	if err != nil || short.Err() != context.DeadlineExceeded || len(offer["runs"].([]object)) != 0 {
		t.Fatal("cancelled claim did not leave work queued", err)
	}
	exec(`UPDATE ag_runs SET runner_preference=NULL WHERE id=?`, target)
	type response struct {
		offer object
		err   error
	}
	results := make(chan response, 2)
	for _, name := range []string{"worker", "peer"} {
		go func() { out, err := claim(ctx, h, name, request); results <- response{out, err} }()
	}
	claimed := 0
	for range 2 {
		result := <-results
		if result.err != nil {
			t.Fatal(result.err)
		}
		claimed += len(result.offer["runs"].([]object))
	}
	var credentials int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM ag_run_tokens WHERE run_id=?`, target).Scan(&credentials); err != nil || credentials != 1 || claimed != 1 {
		t.Fatal("concurrent claims must dispatch once", err)
	}
}
