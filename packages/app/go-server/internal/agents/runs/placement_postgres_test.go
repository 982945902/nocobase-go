package runs

import (
	"context"
	"errors"
	"testing"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/database"
)

func TestPostgresRunnerPlacement(t *testing.T) {
	ctx, db := t.Context(), testDB(t, true)
	exec := func(stmt string, args ...any) { t.Helper(); workspaceExec(t, db, stmt, args...) }
	at := database.UTCDateTime(instant())
	exec(`INSERT INTO "user"(id,name,email,created_at,updated_at) VALUES ('actor','Actor','actor@example.test',?,?)`, at, at)
	for _, id := range []string{"agent", "previous"} {
		exec(`INSERT INTO ag_agents(id,name,owner_user_id,tool,created_at,updated_at) VALUES(?,?,'actor','codex',?,?)`, id, id, at, at)
	}
	const codex = `[{"kind":"codex","authenticated":true}]`
	const claude = `[{"kind":"claude","authenticated":true}]`
	for _, id := range []string{"local", "other"} {
		exec(`INSERT INTO ag_runners(id,name,hostname,os,arch,version,protocol_version,tools,trust,slots,last_seen_at,created_at,updated_at) VALUES(?,?,'offline-fixture','linux','x64','1',18,?,'team',1,?,?,?)`, id, id, codex, at, at, at)
	}
	h := &host.Host{DB: db}
	enqueue := func(subject string) string {
		t.Helper()
		id, err := EnqueueForHost(ctx, h, EnqueueInput{AgentID: "agent", ActorUserID: "actor", SubjectKind: "ticket", SubjectID: subject, Text: "local only"})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	take := func(runner, id string) object {
		t.Helper()
		free := 1
		timeout, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		result, err := claim(timeout, h, runner, claimRequest{Free: &free})
		if err != nil {
			t.Fatal(err)
		}
		got := result["runs"].([]object)
		if len(got) == 0 && id == "" {
			return nil
		}
		if len(got) != 1 || obj(got[0]["run"])["id"] != id {
			t.Fatalf("unexpected placement for %s (wanted %q, got %d)", runner, id, len(got))
		}
		return got[0]
	}
	finish := func(id string) { exec(`UPDATE ag_runs SET status='completed' WHERE id=?`, id) }
	retained := func(id string) {
		t.Helper()
		var ok bool
		if err := db.QueryRowContext(ctx, `SELECT status='queued' AND COALESCE(claim_failures,0)=0 AND COALESCE(json_array_length(execution_history::json),0)=0 AND NOT EXISTS(SELECT 1 FROM ag_run_tokens WHERE run_id=ag_runs.id) AND NOT EXISTS(SELECT 1 FROM ag_run_inputs WHERE run_id=ag_runs.id AND delivered_at IS NOT NULL) FROM ag_runs WHERE id=?`, id).Scan(&ok); err != nil || !ok {
			t.Fatal("waiting changed the execution", err)
		}
	}
	exec(`INSERT INTO ag_sessions(id,agent_id,runner_id,subject_kind,subject_id,thread_scope,session_id,updated_at) VALUES('saved','previous','local','ticket','shared','different','prior',?)`, at)
	id := enqueue("shared")
	exec(`UPDATE ag_runners SET protocol_version=1 WHERE id='local'`)
	take("local", "")
	retained(id)
	exec(`UPDATE ag_runners SET protocol_version=18 WHERE id='local'`)
	// Deferring to another machine must not acquire even a transient write lock on the candidate.
	blocker, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback()
	if _, err := blocker.ExecContext(ctx, `SELECT id FROM ag_runs WHERE id=? FOR UPDATE`, id); err != nil {
		t.Fatal(err)
	}
	take("other", "")
	if err := blocker.Rollback(); err != nil {
		t.Fatal(err)
	}
	retained(id)
	take("local", id)
	finish(id)
	for _, test := range []struct{ name, change string }{
		{"full", `load='{"free":0}'`}, {"fullTool", `load='{"free":1,"codex":{"slots":1,"free":0}}'`}, {"disk", `load='{"draining":"diskLow"}'`}, {"stale", `last_seen_at=now()-interval '151 seconds'`}, {"revoked", `status='revoked'`}, {"protocol", `protocol_version=2`}, {"tool", `enabled_tools='[]'`}, {"policy", `policy='{"agents":["different"]}'`}, {"subject", `policy='{"subjects":["other:*"]}'`}, {"owner", `trust='ownerOnly',owner_user_id='another'`},
	} {
		t.Run(test.name, func(t *testing.T) {
			exec(`UPDATE ag_runners SET ` + test.change + ` WHERE id='local'`)
			id := enqueue("shared")
			take("other", id)
			finish(id)
			exec(`UPDATE ag_runners SET load=NULL,last_seen_at=?,status='online',protocol_version=18,enabled_tools=NULL,policy=NULL,trust='team',owner_user_id=NULL WHERE id='local'`, at)
		})
	}
	exec(`INSERT INTO ag_runs(id,agent_id,runner_id,subject_kind,subject_id,thread_scope,actor_user_id,tool,status,created_at,updated_at) VALUES('held','previous','local','ticket','busy','other','actor','codex','running',?,?)`, at, at)
	id = enqueue("shared")
	take("other", id)
	finish(id)
	exec(`UPDATE ag_runners SET slots=2 WHERE id='local'`)
	id = enqueue("busy")
	take("other", "")
	take("local", id)
	finish(id)
	finish("held")
	id = enqueue("shared")
	exec(`UPDATE ag_runs SET execution_history='[{"runnerId":"other","attempt":1,"failureReason":"toolProcess"}]' WHERE id=?`, id)
	take("local", "")
	take("other", id)
	finish(id)
	exec(`INSERT INTO ag_runner_variables(id,scope,scope_id,name,created_by_id,updated_by_id,created_at,updated_at) VALUES('v','agent','agent','LOCAL','actor','actor',?,?)`, at, at)
	exec(`UPDATE ag_runners SET variables='["LOCAL"]' WHERE id='other'`)
	id = enqueue("shared")
	if got := obj(take("other", id)["workspace"])["passthrough"].([]string); len(got) != 1 || got[0] != "LOCAL" {
		t.Fatal("did not deliver runner-local name")
	}
	finish(id)
	exec(`UPDATE ag_runners SET variables='["LOCAL"]' WHERE id='local'`)
	id = enqueue("shared")
	take("other", "")
	take("local", id)
	finish(id)
	exec(`UPDATE ag_agents SET model_entries='[{"tool":"claude","model":null},{"tool":"codex","model":null}]' WHERE id='agent'`)
	exec(`UPDATE ag_runners SET tools=? WHERE id='other'`, claude)
	h.SelectionPolicies = map[string]func(context.Context, host.SubjectConnection, map[string]any) (time.Duration, error){"agent": func(context.Context, host.SubjectConnection, map[string]any) (time.Duration, error) {
		return 120 * time.Second, nil
	}}
	id = enqueue("shared")
	take("local", "")
	retained(id)
	take("other", id)
	finish(id)
	exec(`UPDATE ag_runners SET load='{"free":0}' WHERE id='other'`)
	id = enqueue("model")
	exec(`UPDATE ag_runs SET queue_entered_at=now()-interval '3 minutes',available_at=now()-interval '1 second' WHERE id=?`, id)
	take("local", "")
	retained(id)
	exec(`UPDATE ag_runs SET available_at=NULL WHERE id=?`, id)
	checkSelection := func(id, want string) {
		t.Helper()
		row, err := one(ctx, db, `SELECT execution_history FROM ag_runs WHERE id=?`, id)
		if err != nil {
			t.Fatal(err)
		}
		history := array(row["execution_history"])
		if len(history) != 1 {
			t.Fatal("invalid execution count")
		}
		s := obj(obj(history[0])["selection"])
		if s["reason"] != want || s["preferredTool"] != "claude" || s["preferredModel"] != nil || want == "preferredQueued" && number(s["waitedSeconds"]) < 120 {
			t.Fatal("wrong model decision", s)
		}
	}
	take("local", id)
	checkSelection(id, "preferredQueued")
	finish(id)
	exec(`UPDATE ag_runners SET variables=NULL WHERE id='other'`)
	id = enqueue("variables")
	take("local", "")
	retained(id)
	exec(`UPDATE ag_runners SET variables='[]' WHERE id='other'`)
	take("local", id)
	checkSelection(id, "preferredUnavailable")
	finish(id)
	exec(`UPDATE ag_runners SET variables='["LOCAL"]',features='[]',protocol_version=9 WHERE id='other'`)
	exec(`UPDATE ag_runners SET features='["workspaceKey"]' WHERE id='local'`)
	failed := false
	h.Subjects = map[string]host.SubjectBinding{"ticket": {Assemble: func(_ context.Context, _ host.SubjectConnection, claim host.SubjectClaim) (host.SubjectBrief, error) {
		if failed && claim.Runner["id"] == "local" {
			return host.SubjectBrief{}, errors.New("unavailable context")
		}
		return host.SubjectBrief{WorkspaceKey: "manager", Turn: "work"}, nil
	}}}
	id = enqueue("workspace")
	if obj(take("local", id)["workspace"])["key"] != "manager" {
		t.Fatal("missing workspace key")
	}
	checkSelection(id, "preferredUnavailable")
	finish(id)
	exec(`UPDATE ag_runners SET features='["workspaceKey"]' WHERE id='other'`)
	id = enqueue("capable")
	take("local", "")
	retained(id)
	exec(`UPDATE ag_runners SET protocol_version=2 WHERE id='other'`)
	failed = true
	take("local", "")
	var rollback bool
	if err := db.QueryRowContext(ctx, `SELECT claim_failures=1 AND status='queued' AND COALESCE(json_array_length(execution_history::json),0)=0 AND NOT EXISTS(SELECT 1 FROM ag_run_tokens WHERE run_id=ag_runs.id) FROM ag_runs WHERE id=?`, id).Scan(&rollback); err != nil || !rollback {
		t.Fatal("failed fallback was committed", err)
	}
	failed = false
	take("local", id)
	checkSelection(id, "preferredUnavailable")
	finish(id)
}
