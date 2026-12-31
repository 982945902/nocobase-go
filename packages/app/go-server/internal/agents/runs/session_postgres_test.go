package runs

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/database"
)

func TestPostgresSessionContinuity(t *testing.T) {
	ctx, db := t.Context(), testDB(t, true)
	exec := func(stmt string, args ...any) { t.Helper(); workspaceExec(t, db, stmt, args...) }
	at := database.UTCDateTime(instant())
	exec(`INSERT INTO "user" (id,name,email,created_at,updated_at) VALUES ('alice','alice','alice@example.test',?,?)`, at, at)
	const instructions = "\ufeff例 <&> \u2028 \u2029 \\u2028 \" \n"
	exec(`INSERT INTO ag_agents(id,name,owner_user_id,tool,instructions,created_at,updated_at) VALUES ('agent','Coder','alice','codex',?,?,?)`, instructions, at, at)
	exec(`INSERT INTO ag_runners(id,name,hostname,os,arch,version,protocol_version,tools,features,trust,owner_user_id,created_at,updated_at) VALUES ('runner','Runner','local','linux','x64','1',18,?,?,'ownerOnly','alice',?,?)`, `[{"kind":"codex","authenticated":true}]`, `["input","skills","strictSession"]`, at, at)
	brief := host.SubjectBrief{Key: "SMP-1", Noun: "sample", Task: "Work on the sample.", Context: "Sample 1", Turn: "One", Fresh: "First turn.", Resumed: "Kept session.", RecoveryContext: "Earlier work."}
	policy := ""
	var seen []host.SubjectClaim
	var waits, resumes int
	binding := host.SubjectBinding{QuotaWait: true,
		Assemble: func(_ context.Context, _ host.SubjectConnection, c host.SubjectClaim) (host.SubjectBrief, error) {
			seen = append(seen, c)
			return brief, nil
		},
		SessionPolicy: func(host.SubjectClaim) string { return policy },
		OnQuotaWait: func(_ context.Context, _ host.SubjectConnection, row map[string]any) error {
			if row["runnerPinId"] != "runner" || row["sessionId"] != "strict-one" || row["runnerId"] != nil {
				t.Fatal("quota callback observed an unpinned session")
			}
			waits++
			return nil
		},
		OnQuotaResumed: func(_ context.Context, _ host.SubjectConnection, row map[string]any) error {
			if row["runnerId"] != "runner" || row["status"] != "dispatched" {
				t.Fatal("premature recovery callback")
			}
			resumes++
			return nil
		},
	}
	h := &host.Host{DB: db, RunnerCLI: "acme", Subjects: map[string]host.SubjectBinding{"sample": binding}}
	h.Config.App.Name = "Acme"
	in := EnqueueInput{AgentID: "agent", ActorUserID: "alice", SubjectKind: "sample", SubjectID: "1", Text: "One"}
	var id string
	enqueue := func() {
		t.Helper()
		var err error
		id, err = EnqueueForHost(ctx, h, in)
		if err != nil {
			t.Fatal(err)
		}
	}
	poll := func() []object {
		t.Helper()
		free := 1
		out, err := claim(ctx, h, "runner", claimRequest{Free: &free})
		if err != nil {
			t.Fatal(err)
		}
		return out["runs"].([]object)
	}
	readRun := func() object {
		t.Helper()
		row, err := lookup(ctx, db, `"ag_runs"`, id, "Run")
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	report := func(op string, body object) object {
		t.Helper()
		res, err := runWork.report(ctx, h, "runner", id, op, body)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	var handled []any
	start := func(previous string, strict bool) string {
		t.Helper()
		seen = nil
		rows := poll()
		row := readRun()
		if len(rows) != 1 || obj(rows[0]["run"])["id"] != id {
			t.Fatalf("expected one dispatch, got %d; state=%v failures=%v", len(rows), row["status"], row["claim_failures"])
		}
		prompt := obj(rows[0]["prompt"])
		if len(seen) < 1 || len(seen) > 2 || seen[0].FreshSession {
			t.Fatal("invalid first subject assembly")
		}
		if strict || binding.RecoveryIndependent || previous != "" && brief.RecoveryContext != "" {
			if len(seen) != 1 || seen[0].ResumeSessionID != previous {
				t.Fatal("unexpected recovery pass or wrong candidate")
			}
		}
		if len(seen) == 2 && (!seen[1].FreshSession || seen[1].ResumeSessionID != "") {
			t.Fatal("invalid fallback claim")
		}
		if brief.System != nil && !strings.HasPrefix(text(prompt["system"]), *brief.System+"\n\n") {
			t.Fatal("custom system was reordered")
		}
		mode := "fresh"
		if previous != "" || strict {
			mode = "resume"
		}
		if prompt["session"] != mode || text(prompt["resumeSessionId"]) != previous || truth(obj(rows[0]["session"])["strict"]) != strict {
			t.Fatalf("expected %s %q strict=%v; got %v %v", mode, previous, strict, prompt["session"], prompt["resumeSessionId"])
		}
		if strict {
			if !strings.Contains(text(prompt["turn"]), "Quota recovery:") || prompt["recoveryContext"] != nil {
				t.Fatal("invalid strict recovery prompt")
			}
		} else if previous != "" {
			if (brief.RecoveryContext == "" && prompt["recoveryContext"] != nil) || text(prompt["recoveryContext"]) != brief.RecoveryContext || !strings.Contains(text(prompt["turn"]), brief.Resumed) {
				t.Fatal("missing recovery context or resumed note")
			}
		} else if prompt["recoveryContext"] != nil || !strings.Contains(text(prompt["turn"]), brief.Fresh) {
			t.Fatal("fresh session notes")
		}
		if truth(obj(rows[0]["workspace"])["readOnly"]) != brief.ReadOnly {
			t.Fatal("incorrect workspace mode")
		}
		handled = []any{}
		for _, input := range rows[0]["inputs"].([]object) {
			handled = append(handled, input["id"])
		}
		report("start", nil)
		return text(row["payload_fingerprint"])
	}
	turn := func(previous, next string) string {
		t.Helper()
		enqueue()
		fingerprint := start(previous, false)
		report("complete", object{"handledInputIds": handled, "sessionId": next, "summary": "done"})
		return fingerprint
	}
	// Independent vectors from the original renderBrief and JSON.stringify, including JS-only whitespace and line separators.
	const writable = "4935fc25cd2dab5e7f6268ce8af2b5a33293e2d82ccffd2ce0f1d5e49ff5ee8a"
	const readonly = "e056726b2465d94603888c898bdc2b6dca1ba7518f54fb3224fe61b0e2abd820"
	if got := turn("", "first"); got != writable {
		t.Fatal("writable fingerprint mismatch", got)
	}
	brief.Task, brief.Context, brief.Turn, in.Text = "Other task", "Other context", "Two", "Two"
	if turn("first", "second") != writable {
		t.Fatal("per-turn changes invalidated session")
	}
	brief.ReadOnly = true
	if got := turn("", "read"); got != readonly {
		t.Fatal("read-only fingerprint mismatch", got)
	}
	turn("read", "read-again")
	brief.ReadOnly = false
	turn("", "write-again")
	policy = "fresh"
	originalAssembly := binding.Assemble
	binding.Assemble = func(ctx context.Context, c host.SubjectConnection, claim host.SubjectClaim) (host.SubjectBrief, error) {
		if claim.FreshSession {
			return host.SubjectBrief{}, errors.New("history unavailable")
		}
		return originalAssembly(ctx, c, claim)
	}
	h.Subjects["sample"] = binding
	enqueue()
	for attempt := 1; attempt <= 2; attempt++ {
		if len(poll()) != 0 || number(readRun()["claim_failures"]) != attempt {
			t.Fatal("unsafe recovery dispatched")
		}
		var rolledBack bool
		if err := db.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM ag_run_tokens WHERE run_id=?) AND NOT EXISTS(SELECT 1 FROM ag_run_briefs WHERE run_id=?) AND EXISTS(SELECT 1 FROM ag_run_inputs WHERE run_id=? AND delivered_at IS NULL)`, id, id, id).Scan(&rolledBack); err != nil || !rolledBack {
			t.Fatal("fallback error leaked credentials, brief or delivery", err)
		}
		binding.Assemble = func(ctx context.Context, c host.SubjectConnection, claim host.SubjectClaim) (host.SubjectBrief, error) {
			spec, err := originalAssembly(ctx, c, claim)
			if claim.FreshSession {
				spec.ReadOnly = !spec.ReadOnly
			}
			return spec, err
		}
		h.Subjects["sample"] = binding
	}
	binding.Assemble = originalAssembly
	h.Subjects["sample"] = binding
	start("", false)
	report("complete", object{"handledInputIds": handled, "sessionId": "forced", "summary": "done"})
	if len(seen) != 2 || seen[0].ResumeSessionID != "write-again" {
		t.Fatal("policy did not see retained session")
	}
	policy = ""
	in.FreshSession = true
	turn("", "explicit")
	if len(seen) != 2 || seen[0].ResumeSessionID != "" || !truth(seen[0].Run["freshSession"]) {
		t.Fatal("explicit fresh run exposed prior session")
	}
	in.FreshSession = false
	turn("explicit", "new")
	exec(`UPDATE ag_runs SET actor_user_id='other' WHERE session_id='new'`)
	turn("", "isolated")
	if len(seen) != 1 || seen[0].ResumeSessionID != "" {
		t.Fatal("candidate crossed actor boundary")
	}
	exec(`UPDATE ag_agents SET instructions='Other'`)
	turn("", "changed")
	exec(`UPDATE ag_agents SET model_entries='[{"tool":"codex","model":"new"}]'`)
	exec(`UPDATE ag_runners SET tools='[{"kind":"codex","authenticated":true,"models":[{"id":"new"}]}]'`)
	turn("", "model")
	exec(`INSERT INTO ag_skills (id,slug,name,description,current_version,created_by_id,created_at,updated_at) VALUES ('s','example','Example','local',1,'alice',?,?)`, at, at)
	exec(`INSERT INTO ag_skill_versions (id,skill_id,version,name,description,content,manifest,content_hash,created_by_id,created_at) VALUES ('v','s',1,'Example','local','sample','{}',?,'alice',?)`, strings.Repeat("a", 64), at)
	exec(`INSERT INTO ag_skill_attachments (id,skill_id,scope,scope_id,created_at) VALUES ('a','s','global','default',?)`, at)
	turn("", "skill")
	system := "Custom priority"
	brief.System = &system
	brief.BriefLayout = "stable-prefix"
	turn("", "custom")
	brief.RecoveryContext = ""
	binding.RecoveryIndependent = true
	h.Subjects["sample"] = binding
	turn("custom", "independent")
	binding.RecoveryIndependent = false
	h.Subjects["sample"] = binding
	turn("independent", "equal")
	if len(seen) != 2 {
		t.Fatal("equal context should be checked without duplicating it")
	}
	brief.System = nil
	brief.BriefLayout = ""
	brief.RecoveryContext = "Earlier work."
	turn("", "skill")
	turn("skill", "unchanged")
	exec(`UPDATE ag_skill_versions SET content_hash=?`, strings.Repeat("b", 64))
	turn("", "updated")
	exec(`DELETE FROM ag_skill_attachments WHERE id='a'`)
	turn("", "removed")
	enqueue()
	start("removed", false)
	report("fail", object{"reason": "contextOverflow", "sessionId": "poisoned", "handledInputIds": handled})
	turn("", "safe")
	enqueue()
	start("safe", false)
	reset := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	quota := object{"windows": []any{object{"scope": "tool", "window": "weekly", "exhausted": true, "resetsAt": timestamp(reset)}, object{"scope": "tool", "window": "daily", "exhausted": true, "resetsAt": timestamp(reset.Add(-time.Hour))}, object{"scope": "tool", "window": "account", "exhausted": false, "resetsAt": nil}}}
	if out := report("fail", object{"reason": "toolQuota", "sessionId": "strict-one", "quota": quota}); out["status"] != "queued" || out["retryAt"] != timestamp(reset) || waits != 1 {
		t.Fatal("did not wait for last exhausted window")
	}
	var suspended bool
	if err := db.QueryRowContext(ctx, `SELECT available_at=? AND runner_pin_id='runner' AND attempt=2 AND execution_history::jsonb->0->'quota' IS NOT NULL AND NOT EXISTS(SELECT 1 FROM ag_run_tokens WHERE run_id=? AND revoked_at IS NULL) FROM ag_runs WHERE id=?`, database.UTCDateTime(timestamp(reset)), id, id).Scan(&suspended); err != nil || !suspended || len(poll()) != 0 {
		t.Fatal("suspension lost quota, lease or revocation", err)
	}
	exec(`UPDATE ag_runs SET available_at=NULL WHERE id=?`, id)
	exec(`UPDATE ag_runners SET features='["input"]', unavailable_models='[]',quota_usage='[]'`)
	if len(poll()) != 0 {
		t.Fatal("resumed without strictSession feature")
	}
	exec(`UPDATE ag_runners SET features='["input","strictSession"]'`)
	policy = "fresh"
	start("strict-one", true)
	if out := report("fail", object{"reason": "sessionUnavailable"}); out["status"] != "failed" || waits != 2 || resumes != 1 {
		t.Fatal("unavailable strict session was silently replaced")
	}
	_, err := mutate(ctx, db, func(tx *sql.Tx) (object, error) {
		return retryRun(ctx, tx, h, object{"id": id, "agent_id": "agent"}, "alice", "cli")
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT id FROM ag_runs WHERE retry_of_run_id=?`, id).Scan(&id); err != nil {
		t.Fatal(err)
	}
	start("strict-one", true)
	if out := report("fail", object{"reason": "toolQuota", "quota": object{"windows": []any{object{"scope": "tool", "window": "account", "resetsAt": nil, "exhausted": true}}}}); out["status"] != "failed" || waits != 3 || resumes != 2 {
		t.Fatal("unknown reset must require explicit retry")
	}
}
