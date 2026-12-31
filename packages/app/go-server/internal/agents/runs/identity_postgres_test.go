package runs

import (
	"context"
	"database/sql"
	"net/http/httptest"
	"testing"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/database"
)

func TestPostgresSubjectAuthority(t *testing.T) {
	db := testDB(t, true)
	ctx := t.Context()
	at := database.UTCDateTime(instant())
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, user := range []string{"alice", "bob"} {
		exec(`INSERT INTO "user" (id,name,email,created_at,updated_at) VALUES (?,?,?,?,?)`, user, user, user+"@example.test", at, at)
		exec(`INSERT INTO ag_agents(id,name,owner_user_id,tool,created_at,updated_at) VALUES (?,?,?,'codex',?,?)`, user, user, user, at, at)
		exec(`INSERT INTO ag_runners(id,name,hostname,os,arch,version,protocol_version,tools,trust,owner_user_id,created_at,updated_at) VALUES (?,?,'local','linux','x64','1',18,?,'ownerOnly',?,?,?)`, user, user, `[{"kind":"codex","authenticated":true}]`, user, at, at)
	}
	owner, key := "alice", "first"
	h := &host.Host{DB: db, Subjects: map[string]host.SubjectBinding{"ticket": {
		Responsibility: func(context.Context, host.SubjectConnection, string) (host.Responsibility, error) {
			return host.Responsibility{UserID: owner, AssignmentKey: key}, nil
		},
		ActsAs: func(_ context.Context, _ host.SubjectConnection, in host.SubjectIdentityInput) (*host.SubjectIdentity, error) {
			if len(in.Inputs) == 0 || in.Inputs[0].Text == "" {
				t.Fatal("missing identity inputs")
			}
			return &host.SubjectIdentity{ActorUserID: owner}, nil
		},
	}}}
	enqueue := func(in EnqueueInput) string {
		t.Helper()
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
	take := func(runner, expected string) string {
		t.Helper()
		free := 1
		offer, err := claim(ctx, h, runner, claimRequest{Free: &free})
		if err != nil {
			t.Fatal(err)
		}
		runs := offer["runs"].([]object)
		if expected == "" {
			if len(runs) > 0 {
				t.Fatal("unauthorized claim", runner)
			}
			return ""
		}
		if len(runs) != 1 || obj(runs[0]["run"])["id"] != expected {
			t.Fatalf("expected run %s for %s, got %d", expected, runner, len(runs))
		}
		return text(obj(obj(obj(runs[0]["cli"])["credential"])["content"])["token"])
	}
	pending := func(id string) string {
		t.Helper()
		var request string
		err := db.QueryRowContext(ctx, `SELECT id FROM ag_run_requests WHERE comment_root_run_id=? AND status='pending'`, id).Scan(&request)
		if err != nil {
			t.Fatal(err)
		}
		return request
	}
	decide := func(id, actor, action string) (object, error) {
		return mutate(ctx, db, func(tx *sql.Tx) (object, error) {
			return settleRequest(ctx, tx, h, id, actor, action, nil, runIDGenerator(nil))
		})
	}
	finish := func(id string) {
		t.Helper()
		_, err := mutate(ctx, db, func(tx *sql.Tx) (object, error) {
			return runWork.finish(ctx, tx, read(id), "completed", "", "", time.Now().UTC(), false)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	retry := func(id, user, source string) string {
		t.Helper()
		target := read(id)
		result, err := mutate(ctx, db, func(tx *sql.Tx) (object, error) {
			return retryRun(ctx, tx, h, target, user, source)
		})
		if err != nil {
			t.Fatal(err)
		}
		return text(result["id"])
	}
	checkSource := func(id, origin string) {
		t.Helper()
		var sources, pending int
		err := db.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE type='comment' AND handled_at IS NOT NULL AND actor_id='bob' AND text=? AND payload->>'commentSourceSnapshot'='true' AND payload->>'commentRootRunId'=? AND id NOT LIKE '%-source'), count(*) FILTER (WHERE handled_at IS NULL) FROM ag_run_inputs WHERE run_id=?`, origin, id, id).Scan(&sources, &pending)
		if err != nil || sources != 1 || pending != 1 {
			t.Fatalf("expected one handled source and one pending input, got %d and %d: %v", sources, pending, err)
		}
	}
	in := EnqueueInput{SubjectKind: "ticket", SubjectID: "1", AgentID: "alice", ActorUserID: "bob", Text: "Please review"}
	queued := enqueue(in)
	if row := read(queued); row["owner_user_id"] != "alice" || row["requested_by_user_id"] != "bob" {
		t.Fatal("initial execution identity")
	}
	owner = "bob"
	take("alice", "")
	take("bob", queued)
	owner = "alice"
	if read(queued)["actor_user_id"] != "bob" {
		t.Fatal("dispatched identity changed")
	}
	finish(queued)
	stale := enqueue(in)
	owner = ""
	take("alice", "")
	if read(stale)["status"] != "cancelled" {
		t.Fatal("orphaned queued execution")
	}
	if _, err := EnqueueForHost(ctx, h, in); err == nil {
		t.Fatal("missing owner accepted")
	}
	owner = "alice"
	in.Comment = true
	id := enqueue(in)
	req := pending(id)
	take("alice", "")
	take("bob", "")
	if _, err := decide(req, "bob", "confirm"); err == nil {
		t.Fatal("requester confirmed owner device")
	}
	result, err := decide(req, "alice", "confirm")
	if err != nil || obj(result["run"])["runId"] != id {
		t.Fatalf("confirmation did not release same run: %v", err)
	}
	if _, err := decide(req, "alice", "confirm"); err == nil {
		t.Fatal("confirmed twice")
	}
	credential := take("alice", id)
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Nocobase-Run-Token", credential)
	if _, err := tokenRun(r, h); err != nil {
		t.Fatal("confirmed credential unavailable", err)
	}
	key = "reassigned"
	if _, err := tokenRun(r, h); err == nil {
		t.Fatal("credential survived reassignment")
	}
	finish(id)
	old := enqueue(in)
	oldReq := pending(old)
	key = "third"
	if _, err := decide(oldReq, "alice", "confirm"); err == nil {
		t.Fatal("stale confirmation")
	}
	take("alice", "")
	if read(old)["status"] != "cancelled" {
		t.Fatal("stale assignment stayed queued")
	}
	root := enqueue(in)
	req = pending(root)
	child := EnqueueInput{SubjectKind: "ticket", SubjectID: "1", AgentID: "bob", ActorUserID: "alice", Text: "Next", CausedByRunID: root, InputActorKind: "agent", InputActorID: "alice", Payload: object{"causedByRunId": root}}
	second := enqueue(child)
	child.Text = "more"
	if enqueue(child) != second {
		t.Fatal("descendant inputs split")
	}
	if _, err := decide(req, "alice", "reject"); err != nil {
		t.Fatal(err)
	}
	if read(root)["status"] != "cancelled" || read(second)["status"] != "cancelled" {
		t.Fatal("rejection did not cancel chain")
	}
	exec(`UPDATE ag_runners SET trust='team' WHERE id='bob'`)
	trailing := enqueue(child)
	if read(trailing)["status"] != "cancelled" {
		t.Fatal("rejected chain admitted later work")
	}
	exec(`UPDATE ag_runs SET status='queued' WHERE id=?`, trailing)
	take("bob", "")
	if read(trailing)["status"] != "cancelled" {
		t.Fatal("team claim bypassed rejection")
	}
	exec(`UPDATE ag_runners SET trust='ownerOnly' WHERE id='bob'`)
	answers := make(chan object, 2)
	for range 2 {
		go func() { value, _ := decide(req, "bob", "runAsMe"); answers <- value }()
	}
	a, b := <-answers, <-answers
	if (a == nil) == (b == nil) {
		t.Fatal("expected one successful switch")
	}
	if a == nil {
		a = b
	}
	replacement := text(obj(a["run"])["runId"])
	if obj(a["request"])["status"] != "rejected" || read(replacement)["actor_user_id"] != "bob" {
		t.Fatal("requester switch changed the rejection")
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ag_run_inputs i JOIN ag_runs r ON r.id=i.run_id WHERE r.comment_root_run_id=? AND r.agent_id='bob' AND r.actor_user_id='bob' AND i.payload->>'causedByRunId'=?`, replacement, replacement).Scan(&n); err != nil || n != 2 {
		t.Fatalf("remapped child inputs: %d %v", n, err)
	}
	exec(`UPDATE ag_runs SET status='cancelled' WHERE status='queued'`)
	next := enqueue(in)
	nextReq := pending(next)
	exec(`UPDATE ag_runners SET trust='team' WHERE id='bob'`)
	take("alice", "")
	take("bob", next)
	var status string
	if err := db.QueryRowContext(ctx, `SELECT status FROM ag_run_requests WHERE id=?`, nextReq).Scan(&status); err != nil || status != "withdrawn" {
		t.Fatal("team claim did not withdraw pending request", err)
	}
	finish(next)
	exec(`UPDATE ag_runners SET trust='ownerOnly' WHERE id='bob'`)
	child.CausedByRunID, child.Payload = next, object{"causedByRunId": next}
	descendant := enqueue(child)
	childRequest := pending(next)
	var inputType, actorID, message, requestedRun string
	if err := db.QueryRowContext(ctx, `SELECT input_type,input_actor_id,input_text,comment_run_id FROM ag_run_requests WHERE id=?`, childRequest).Scan(&inputType, &actorID, &message, &requestedRun); err != nil || inputType != "comment" || actorID != "bob" || message != in.Text || requestedRun != descendant {
		t.Fatal("descendant did not request permission for original comment", err)
	}
	switched, err := decide(childRequest, "bob", "runAsMe")
	if err != nil {
		t.Fatal(err)
	}
	newRoot := text(obj(switched["run"])["runId"])
	checkSource(newRoot, in.Text)
	if read(next)["status"] != "completed" || read(newRoot)["actor_user_id"] != "bob" || read(descendant)["status"] != "cancelled" {
		t.Fatal("switch revived a completed ancestor or lost requester")
	}
	take("bob", newRoot)
	finish(newRoot)

	original := enqueue(in)
	if _, err := decide(pending(original), "alice", "confirm"); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE ag_runs SET status='failed' WHERE id=?`, original)
	same := retry(original, "bob", "cli")
	if row := read(same); row["comment_root_run_id"] != original || row["actor_user_id"] != "alice" || row["requested_by_user_id"] != "bob" || row["confirmed_by_user_id"] != nil {
		t.Fatal("same assignment retry lost identity or forged confirmation")
	}
	take("alice", same)
	if read(same)["confirmed_by_user_id"] != "alice" {
		t.Fatal("claim did not retain chain confirmation")
	}
	finish(same)
	exec(`UPDATE ag_runs SET status='failed' WHERE id=?`, same)
	exec(`UPDATE ag_run_inputs SET handled_at=now() WHERE run_id=?`, same)
	key = "renewed"
	renew := retry(same, "bob", "cli")
	if row := read(renew); row["comment_root_run_id"] != renew || row["comment_owner_key"] != key || row["confirmed_by_user_id"] != nil || row["actor_user_id"] != "alice" {
		t.Fatal("changed assignment retained old consent")
	}
	checkSource(renew, in.Text)
	take("alice", "")
	if _, err := decide(pending(renew), "alice", "reject"); err != nil {
		t.Fatal(err)
	}
	if read(retry(renew, "bob", "runRecord"))["status"] != "cancelled" {
		t.Fatal("retry bypassed rejected consent")
	}

	in.ActorUserID = "alice"
	direct := in
	direct.Comment = false
	cause := enqueue(direct)
	finish(cause)
	in.InputActorKind = "agent"
	in.Payload = object{"byAgent": true, "causedByRunId": cause}
	derived := enqueue(in)
	take("alice", derived)
	finish(derived)
	in.Payload = object{"byAgent": true}
	mapped := enqueue(in)
	take("alice", "")
	pending(mapped)
	exec(`UPDATE ag_run_inputs SET payload=json_build_object('byAgent',true,'causedByRunId',?::text) WHERE run_id=?`, mapped, mapped)
	if ok, err := ownerComment(ctx, db, read(mapped)); err != nil || ok {
		t.Fatal("cyclic cause authorized owner execution", err)
	}
	if _, err := decide(pending(mapped), "alice", "reject"); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE ag_runners SET features='["steer","input"]'`)
	start := func(runner, id string) {
		t.Helper()
		take(runner, id)
		if _, err := runWork.report(ctx, h, runner, id, "start", object{"workDir": "/work", "acceptsInput": true}); err != nil {
			t.Fatal(err)
		}
	}
	for _, scenario := range []string{"owner", "confirmed-source", "pending-source", "rejected-source", "foreign-source", "owner-key", "mode", "no-steer", "wrong-tool", "fresh", "cancelled", "requester"} {
		t.Run(scenario, func(t *testing.T) {
			key = scenario
			actor := "alice"
			switch scenario {
			case "confirmed-source", "pending-source", "rejected-source", "foreign-source", "requester":
				actor = "bob"
			}
			source := enqueue(EnqueueInput{SubjectKind: "ticket", SubjectID: scenario, AgentID: "bob", ActorUserID: actor, Text: "Assign", Comment: true, Payload: object{"commentId": "origin"}})
			if actor == "bob" {
				request := pending(source)
				switch scenario {
				case "confirmed-source":
					if _, err := decide(request, "alice", "confirm"); err != nil {
						t.Fatal(err)
					}
				case "foreign-source":
					exec(`UPDATE ag_run_requests SET status='withdrawn' WHERE id=?`, request)
				case "rejected-source", "requester":
					if _, err := decide(request, "alice", "reject"); err != nil {
						t.Fatal(err)
					}
					if scenario == "requester" {
						switched, err := decide(request, "bob", "runAsMe")
						if err != nil {
							t.Fatal(err)
						}
						source = text(obj(switched["run"])["runId"])
					}
				}
			}
			exec(`UPDATE ag_runs SET status='completed' WHERE id=?`, source)
			work := EnqueueInput{SubjectKind: "ticket", SubjectID: scenario, AgentID: "alice", ActorUserID: "alice", Text: "Start", Comment: true, Payload: object{"commentId": "start"}}
			runner := "alice"
			if scenario == "requester" {
				runner = "bob"
				work.ActorUserID, work.Comment, work.CausedByRunID, work.InputType = "bob", false, source, "comment"
			}
			target := enqueue(work)
			start(runner, target)
			switch scenario {
			case "owner-key":
				key += "-new"
			case "mode":
				exec(`UPDATE ag_runs SET comment_execution='requester' WHERE id=?`, target)
			case "no-steer":
				exec(`UPDATE ag_runners SET features='["input"]' WHERE id=?`, runner)
				defer exec(`UPDATE ag_runners SET features='["input","steer"]' WHERE id=?`, runner)
			case "wrong-tool":
				exec(`UPDATE ag_runs SET tool='other' WHERE id=?`, target)
			case "fresh":
				work.FreshSession = true
			case "cancelled":
				exec(`UPDATE ag_runs SET cancel_requested_at=now() WHERE id=?`, target)
			}
			work.PreferActive, work.CausedByRunID = true, source
			work.InputActorKind, work.InputActorID, work.Text = "agent", "bob", "Continue"
			work.Payload = object{"commentId": "next", "causedByRunId": source, "commentRootRunId": "forged"}
			actual := enqueue(work)
			appendAllowed := scenario == "owner" || scenario == "confirmed-source" || scenario == "requester"
			if (actual == target) != appendAllowed || enqueue(work) != actual {
				t.Fatal("authorization or replay selected the wrong run")
			}
			var total, tagged int
			if err := db.QueryRowContext(ctx, `SELECT count(*),count(*) FILTER (WHERE i.run_id=? AND i.payload->>'commentRootRunId'=r.comment_root_run_id) FROM ag_run_inputs i JOIN ag_runs r ON r.id=i.run_id WHERE r.subject_id=? AND i.payload->>'commentId'='next'`, actual, scenario).Scan(&total, &tagged); err != nil || total != 1 || tagged != 1 {
				t.Fatalf("steering delivery total=%d tagged=%d: %v", total, tagged, err)
			}
			if scenario == "requester" && (read(target)["actor_user_id"] != "bob" || read(target)["comment_root_run_id"] != source) {
				t.Fatal("steering changed requester authority")
			}
			if scenario == "owner" {
				exec(`INSERT INTO ag_run_inputs(id,run_id,type,actor_kind,actor_id,actor_name,text,payload,created_at) VALUES('bad-root',?,'comment','user','bob','bob','Not authorized','{"commentRootRunId":"other"}',now())`, target)
				batch, _, err := pendingFor(ctx, db, h, read(target), nil, nil)
				if err != nil || len(batch.kept) != 2 {
					t.Fatal("foreign input visible before delivery", err)
				}
				reply, err := runWork.report(ctx, h, runner, target, "lease", nil)
				if err != nil || len(reply["inputs"].([]object)) != 2 {
					t.Fatal("foreign input delivered to runner", err)
				}
				var withheld bool
				if err := db.QueryRowContext(ctx, `SELECT handled_at IS NOT NULL AND delivered_at IS NULL FROM ag_run_inputs WHERE id='bad-root'`).Scan(&withheld); err != nil || !withheld {
					t.Fatal("withheld input not retained for audit", err)
				}
			}
			finish(target)
			if actual != target {
				exec(`UPDATE ag_runs SET status='cancelled' WHERE id=?`, actual)
			}
		})
	}
}
