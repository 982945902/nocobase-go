package runs

import (
	"context"
	"testing"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/database"
)

func TestPostgresRunnerSweep(t *testing.T) {
	ctx := t.Context()
	db := testDB(t, true)
	now := time.Now().UTC().Truncate(time.Millisecond)
	at := func(delta time.Duration) any { return database.UTCDateTime(timestamp(now.Add(delta))) }
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO ag_runners(id,name,hostname,os,arch,version,protocol_version,tools,features,trust,owner_user_id,status,last_seen_at,created_at,updated_at)
		VALUES ('live','Live','local','linux','x64','1',18,'[]','[]','team','actor','online',?,?,?),
		('silent','Silent','local','linux','x64','1',18,'[]','[]','team','actor','upgrade_required',NULL,?,?)`, at(0), at(0), at(0), at(0), at(0))
	exec(`INSERT INTO ag_agents(id,name,owner_user_id,tool,created_at,updated_at,tool_policy) VALUES ('agent','Probe','actor','codex',?,?,'{"idleTimeoutMs":5000}')`, at(0), at(0))
	exec(`INSERT INTO ag_runs(id,agent_id,subject_kind,subject_id,thread_scope,actor_user_id,status,runner_id,started_at,lease_expires_at,created_at,updated_at)
		SELECT 'expired-'||i,'agent','conversation','thread-'||i,'thread-'||i,'actor','running','missing',?,?,?,? FROM generate_series(1,201) AS i`, at(-time.Minute), at(-time.Second), at(-time.Minute), at(0))
	exec(`UPDATE ag_runs SET cancel_requested_at=? WHERE id='expired-1'`, at(-time.Second))
	exec(`UPDATE ag_runs SET runner_id='live', lease_expires_at=?, last_activity_at=? WHERE id='expired-2'`, at(time.Minute), at(-11*time.Second))
	exec(`INSERT INTO ag_agents(id,name,owner_user_id,tool,created_at,updated_at,archived_at) VALUES ('archived','Archived','actor','codex',?,?,?)`, at(0), at(0), at(0))
	exec(`INSERT INTO ag_runs(id,agent_id,subject_kind,subject_id,thread_scope,actor_user_id,created_at,updated_at) VALUES ('archived-run','archived','conversation','old','old','actor',?,?)`, at(0), at(0))
	for _, tc := range []struct {
		id, status, runner string
		age, lease         time.Duration
		cancel             any
	}{
		{"expired", "dispatched", "live", time.Minute, -time.Second, nil},
		{"not-started", "dispatched", "live", 6 * time.Minute, time.Minute, nil},
		{"cancel", "running", "live", time.Minute, time.Minute, at(-61 * time.Second)},
		{"recent", "running", "silent", time.Minute, time.Minute, at(-time.Second)},
		{"overrun", "running", "live", 116 * time.Second, time.Minute, nil},
		{"healthy", "running", "live", time.Minute, time.Minute, nil},
	} {
		exec(`INSERT INTO ag_jobs(id,kind,executor,actor_user_id,via,spec,status,runner_id,dispatched_at,started_at,lease_expires_at,cancel_requested_at,created_at,updated_at)
			VALUES (?,'build','build','actor','runner','{"timeoutSec":10}',?,?,?,?,?,?,?,?)`, tc.id, tc.status, tc.runner, at(-tc.age), at(-tc.age), at(tc.lease), tc.cancel, at(-tc.age), at(0))
	}
	changed := map[string]int{}
	h := &host.Host{DB: db, OnRunChanged: func(_ context.Context, _ *host.Host, id string) error { changed[id]++; return nil }}
	if err := RevokeRunner(ctx, h, "missing"); err != nil {
		t.Fatal(err)
	}
	if len(changed) != 202 {
		t.Fatalf("processed %d run changes", len(changed))
	}
	for id, n := range changed {
		if n != 1 {
			t.Fatalf("run %s changed %d times", id, n)
		}
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM ag_runs WHERE status='queued' AND attempt=2 AND failure_reason='runnerOffline' AND available_at IS NULL`).Scan(&count); err != nil || count != 200 {
		t.Fatal("missed offline retries", count, err)
	}
	for _, tc := range []struct{ table, id, status, reason string }{
		{"ag_runs", "expired-2", "failed", "idleTimeout"},
		{"ag_runs", "archived-run", "cancelled", "cancelled"},
		{"ag_jobs", "expired", "queued", "leaseExpired"},
		{"ag_jobs", "not-started", "queued", "startTimeout"},
		{"ag_jobs", "cancel", "cancelled", "cancelled"},
		{"ag_jobs", "recent", "cancelled", "cancelled"},
		{"ag_jobs", "overrun", "failed", "jobTimeout"},
		{"ag_jobs", "healthy", "running", ""},
	} {
		row, err := one(ctx, db, `SELECT status,failure_reason,available_at,updated_at FROM `+tc.table+` WHERE id=?`, tc.id)
		if err != nil || row["status"] != tc.status || text(row["failure_reason"]) != tc.reason {
			t.Fatal(tc.id, row, err)
		}
		if tc.id == "not-started" {
			updated, err := time.Parse(time.RFC3339Nano, text(row["updated_at"]))
			if err != nil || row["available_at"] != timestamp(updated.Add(15*time.Second)) {
				t.Fatal("wrong job retry delay", err)
			}
		}
	}
}
