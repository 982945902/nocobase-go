package runs

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/database"
)

func TestPostgresSubjectAdmission(t *testing.T) {
	ctx, db := t.Context(), testDB(t, true)
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	at := database.UTCDateTime(instant())
	exec(`INSERT INTO "user" (id,name,email,created_at,updated_at) VALUES ('alice','alice','alice@example.test',?,?)`, at, at)
	exec(`INSERT INTO ag_agents(id,name,owner_user_id,tool,created_at,updated_at) VALUES ('agent','Agent','alice','codex',?,?)`, at, at)
	exec(`INSERT INTO ag_runners(id,name,hostname,os,arch,version,protocol_version,tools,features,trust,owner_user_id,created_at,updated_at) VALUES ('runner','Runner','local','linux','x64','1',18,?,?,'ownerOnly','alice',?,?)`, `[{"kind":"codex","authenticated":true}]`, `["input","steer"]`, at, at)
	var refuse, filter, broken, failDelivery bool
	assembled := 0
	binding := host.SubjectBinding{
		Admit: func(ctx context.Context, c host.SubjectConnection, claim host.SubjectClaim) (*host.SubjectRejection, error) {
			if claim.Agent["id"] != "agent" || claim.Run["actorUserId"] != "alice" {
				t.Fatal("subject identity missing")
			}
			if claim.Runner != nil {
				if claim.Runner["id"] != "runner" || claim.Run["status"] != "dispatched" {
					t.Fatal("incomplete claim context")
				}
				if broken {
					var n int
					return nil, c.QueryRowContext(ctx, `SELECT 1/0`).Scan(&n)
				}
			} else if failDelivery {
				return nil, errors.New("input policy unavailable")
			}
			if refuse || obj(claim.Run["subject"])["id"] == "old" {
				return &host.SubjectRejection{Reason: "stageMismatch", Detail: "The stage changed."}, nil
			}
			return nil, nil
		},
		AssembleInputs: func(_ context.Context, _ host.SubjectConnection, claim host.SubjectClaim) ([]string, error) {
			assembled++
			var ids []string
			for _, input := range claim.Inputs {
				if input.Text != "Obsolete" {
					ids = append(ids, input.ID)
				}
			}
			return ids, nil
		},
		SelectInputs: func(_ context.Context, _ host.SubjectConnection, claim host.SubjectClaim) ([]string, error) {
			if claim.Runner != nil {
				t.Fatal("active-input selector used during assembly")
			}
			ids := []string{"not-an-input"}
			for _, input := range claim.Inputs {
				if input.Text == "Initial" {
					t.Fatal("delivered input was reconsidered")
				}
				if !filter || input.Text != "Obsolete" {
					ids = append(ids, input.ID)
				}
			}
			return ids, nil
		},
	}
	h := &host.Host{DB: db, Subjects: map[string]host.SubjectBinding{"ticket": binding}}
	enqueue := func(subject, message string, prefer bool) string {
		t.Helper()
		in := EnqueueInput{SubjectKind: "ticket", SubjectID: subject, AgentID: "agent", ActorUserID: "alice", Text: message, PreferActive: prefer}
		if subject == "old" {
			in.Priority = -1
		}
		id, err := EnqueueForHost(ctx, h, in)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	read := func(id string) object {
		t.Helper()
		row, err := lookup(ctx, db, `"ag_runs"`, id, "Run")
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	take := func(id string) object {
		t.Helper()
		free := 1
		offer, err := claim(ctx, h, "runner", claimRequest{Free: &free})
		if err != nil {
			t.Fatal(err)
		}
		runs := offer["runs"].([]object)
		if id == "" && len(runs) == 0 {
			return nil
		}
		if len(runs) != 1 || obj(runs[0]["run"])["id"] != id {
			t.Fatal("incorrect admission or slot consumption")
		}
		return runs[0]
	}
	report := func(id, action string, body object) object {
		t.Helper()
		result, err := runWork.report(ctx, h, "runner", id, action, body)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	noToken := func(id string) {
		t.Helper()
		var count int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM ag_run_tokens WHERE run_id=?`, id).Scan(&count); err != nil || count != 0 {
			t.Fatal("unadmitted work acquired a credential", err)
		}
	}
	old := enqueue("old", "Rejected", false)
	id := enqueue("current", "Initial", false)
	if enqueue("current", "Obsolete", false) != id {
		t.Fatal("queued input did not merge")
	}
	payload := take(id)
	if row := read(old); row["status"] != "cancelled" || row["failure_reason"] != nil || row["failure_detail"] != "stageMismatch: The stage changed." || number(row["attempt"]) != 1 || assembled != 1 {
		t.Fatal("obsolete subject did not cancel before assembly")
	}
	noToken(old)
	initial := payload["inputs"].([]object)
	if len(initial) != 1 || initial[0]["text"] != "Initial" || obj(payload["prompt"])["turn"] != "Initial" {
		t.Fatal("claim leaked an omitted input")
	}
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("X-Nocobase-Run-Token", text(obj(obj(obj(payload["cli"])["credential"])["content"])["token"]))
	self := func() []object {
		t.Helper()
		value, _, err := currentRun(h, "self")(req)
		if err != nil {
			t.Fatal(err)
		}
		return obj(value)["inputs"].([]object)
	}
	report(id, "start", object{"acceptsInput": true, "workDir": "/work"})
	for _, message := range []string{"Obsolete", "Current"} {
		if enqueue("current", message, false) != id {
			t.Fatal("eligible input was not appended")
		}
	}
	filter = true
	if got := self(); len(got) != 2 || got[1]["text"] != "Current" {
		t.Fatal("current run exposed an ineligible input")
	}
	failDelivery = true
	if _, err := runWork.report(ctx, h, "runner", id, "lease", nil); err == nil {
		t.Fatal("failed delivery policy accepted")
	}
	failDelivery = false
	var fresh int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM ag_run_inputs WHERE run_id=? AND handled_at IS NULL AND delivered_at IS NULL`, id).Scan(&fresh); err != nil || fresh != 2 {
		t.Fatal("read or failed lease changed delivery state", err)
	}
	delivered := report(id, "lease", nil)["inputs"].([]object)
	if len(delivered) != 2 || delivered[1]["text"] != "Current" {
		t.Fatal("lease selection mismatch")
	}
	if enqueue("current", "Rejected later", false) != id {
		t.Fatal("new input did not join active run")
	}
	refuse = true
	queued := enqueue("current", "Separate", false)
	if queued == id || read(queued)["status"] != "queued" || enqueue("current", "Prefer active", true) != queued {
		t.Fatal("rejected append bypassed admission")
	}
	if got := self(); len(got) != 2 {
		t.Fatal("revised admission did not preserve delivered history")
	}
	if reply := report(id, "events", object{"events": []any{}}); reply["inputs"] != nil {
		t.Fatal("events exposed withheld input")
	}
	refuse = false
	if enqueue("current", "Before completion", false) != id {
		t.Fatal("reopened subject refused new input")
	}
	refuse = true
	if reply := report(id, "complete", object{"summary": "done", "handledInputIds": []any{initial[0]["id"], delivered[1]["id"]}}); reply["status"] != "completed" {
		t.Fatal("withheld input blocked completion")
	}
	var dropped int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM ag_run_inputs WHERE run_id=? AND handled_at IS NOT NULL AND delivered_at IS NULL`, id).Scan(&dropped); err != nil || dropped != 4 {
		t.Fatalf("withheld audit count %d: %v", dropped, err)
	}
	refuse = false
	take(queued)
	report(queued, "fail", object{"reason": "workspaceBusy"})
	exec(`UPDATE ag_runs SET available_at=NULL WHERE id=?`, queued)
	refuse = true
	take("")
	if row := read(queued); row["status"] != "cancelled" || number(row["attempt"]) != 2 || row["failure_reason"] != nil || row["failure_detail"] != "stageMismatch: The stage changed." {
		t.Fatal("rejected retry retained its previous failure")
	}
	refuse, broken = false, true
	failed := enqueue("blocked", "Retry setup", false)
	for _, status := range []string{"queued", "queued", "failed"} {
		take("")
		if row := read(failed); row["status"] != status || row["failure_reason"] != "setupFailed" || row["runner_id"] != nil || number(row["attempt"]) != 1 {
			t.Fatal("incorrect setup failure budget")
		}
		noToken(failed)
	}
	broken = false
	late := enqueue("late", "Unavailable brief", false)
	exec(`UPDATE ag_runs SET priority=-1 WHERE id=?`, late)
	exec(`ALTER TABLE ag_run_briefs ADD CONSTRAINT reject_one_brief CHECK (turn <> 'Unavailable brief')`)
	next := enqueue("ready", "Ready", false)
	ready := take(next)
	if row := read(late); row["runner_id"] != nil || row["status"] != "queued" || row["failure_reason"] != "setupFailed" || number(row["claim_failures"]) != 1 || len(array(row["execution_history"])) != 0 || row["dispatched_at"] != nil {
		t.Fatal("incomplete dispatch escaped its savepoint")
	}
	noToken(late)
	var pending int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM ag_run_inputs WHERE run_id=? AND delivered_at IS NULL AND handled_at IS NULL`, late).Scan(&pending); err != nil || pending != 1 {
		t.Fatal("failed dispatch consumed its input", err)
	}
	report(next, "start", object{"workDir": "/work"})
	report(next, "complete", object{"summary": "done", "handledInputIds": []any{ready["inputs"].([]object)[0]["id"]}})
	exec(`ALTER TABLE ag_run_briefs DROP CONSTRAINT reject_one_brief`)
	if retry := take(late); obj(retry["prompt"])["turn"] != "Unavailable brief" || number(read(late)["claim_failures"]) != 0 || number(read(late)["attempt"]) != 1 {
		t.Fatal("setup retry changed the attempt or lost its input")
	}
}
