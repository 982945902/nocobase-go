package runs

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/variables"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/database"
)

const rejectedComment = "The personal runner request was declined or switched to the commenter."

func withdrawCommentRequests(ctx context.Context, c connection, root, run string, now time.Time) error {
	stmt := `UPDATE "ag_run_requests" SET "status"='withdrawn',"updated_at"=? WHERE "comment_root_run_id"=? AND "purpose"='personalRunner' AND "status"='pending'`
	args := []any{database.UTCDateTime(timestamp(now)), root}
	if run != "" {
		stmt += ` AND "comment_run_id"=?`
		args = append(args, run)
	}
	_, err := c.ExecContext(ctx, stmt, args...)
	return err
}

func commentSource(inputs []object) object {
	var first object
	for _, input := range inputs {
		if input["type"] != "comment" {
			continue
		}
		if obj(input["payload"])["commentSourceSnapshot"] == true {
			return input
		}
		if first == nil {
			first = input
		}
	}
	return first
}

func saveCommentSource(ctx context.Context, tx *sql.Tx, id string, in EnqueueInput, generate func() (string, error)) error {
	payload := obj(in.Payload)
	if payload == nil {
		payload = object{}
	}
	payload["commentSourceSnapshot"], payload["commentRootRunId"] = true, id
	in.Payload = payload
	now := instant()
	input, err := insertInput(ctx, tx, id, in, now, generate)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE "ag_run_inputs" SET "handled_at"=? WHERE "id"=?`, database.UTCDateTime(now), input)
	return err
}

func ownerComment(ctx context.Context, c connection, root object) (bool, error) {
	owner := text(root["owner_user_id"])
	visited := map[string]bool{}
	for owner != "" && root["owner_user_id"] == owner && root["requested_by_user_id"] == owner {
		id := text(root["id"])
		if visited[id] {
			return false, nil
		}
		visited[id] = true
		inputs, err := query(ctx, c, `SELECT "type","actor_kind","actor_id","payload" FROM "ag_run_inputs" WHERE "run_id"=? AND "type" IN ('comment','retry') ORDER BY "created_at","id"`, id)
		if err != nil {
			return false, err
		}
		input := commentSource(inputs)
		if input == nil {
			return false, nil
		}
		payload := obj(input["payload"])
		if payload["commentSourceSnapshot"] == true {
			for _, item := range inputs {
				if item["type"] == "retry" && item["actor_kind"] == "user" && item["actor_id"] == owner && obj(item["payload"])["source"] == "api" {
					return true, nil
				}
			}
			return false, nil
		}
		if input["actor_kind"] == "user" && input["actor_id"] == owner && payload["byAgent"] != true {
			return true, nil
		}
		cause, _ := payload["causedByRunId"].(string)
		if cause == "" {
			return false, nil
		}
		parent, err := one(ctx, c, `SELECT * FROM "ag_runs" WHERE "id"=?`, cause)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if parent["subject_kind"] != root["subject_kind"] || parent["subject_id"] != root["subject_id"] || parent["owner_user_id"] != owner || first(text(parent["requested_by_user_id"]), text(parent["actor_user_id"])) != owner {
			return false, nil
		}
		if parent["comment_root_run_id"] != nil {
			if parent["comment_owner_key"] != root["comment_owner_key"] {
				return false, nil
			}
			parent, err = one(ctx, c, `SELECT * FROM "ag_runs" WHERE "id"=?`, parent["comment_root_run_id"])
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			if parent["subject_kind"] != root["subject_kind"] || parent["subject_id"] != root["subject_id"] {
				return false, nil
			}
		} else {
			var count int
			if err := c.QueryRowContext(ctx, `SELECT count(*) FROM "ag_run_inputs" WHERE "run_id"=? AND "type"='comment'`, cause).Scan(&count); err != nil {
				return false, err
			}
			if count == 0 {
				return true, nil
			}
		}
		root = parent
	}
	return false, nil
}

func commentDecision(ctx context.Context, c connection, root object) (string, error) {
	decisions, err := query(ctx, c, `SELECT "status","settled_by_id" FROM "ag_run_requests" WHERE "comment_root_run_id"=? AND "purpose"='personalRunner'`, root["id"])
	if err != nil {
		return "", err
	}
	var decision string
	for _, d := range decisions {
		switch d["status"] {
		case "confirmed":
			if d["settled_by_id"] == root["owner_user_id"] {
				decision = "confirmed"
			}
		case "rejected", "withdrawn":
			if d["status"] == "rejected" || d["settled_by_id"] == root["requested_by_user_id"] {
				return "rejected", nil
			}
		case "pending":
			if decision == "" {
				decision = "pending"
			}
		}
	}
	return decision, nil
}

func authorizedCommentSource(ctx context.Context, c connection, h *host.Host, run object) (bool, error) {
	root, current, err := commentAuthority(ctx, c, h, run)
	if err != nil || !current {
		return false, err
	}
	if root == nil {
		owner, err := responsibility(ctx, c, h, text(run["subject_kind"]), text(run["subject_id"]))
		return owner.UserID != "" && owner.UserID == run["owner_user_id"] && owner.AssignmentKey == text(run["comment_owner_key"]) && first(text(run["requested_by_user_id"]), text(run["actor_user_id"])) == owner.UserID, err
	}
	if root["comment_execution"] == "requester" {
		return false, nil
	}
	decision, err := commentDecision(ctx, c, root)
	if err != nil || decision != "" {
		return decision == "confirmed", err
	}
	return ownerComment(ctx, c, root)
}

func equivalentCommentAuthority(ctx context.Context, c connection, h *host.Host, target object, in EnqueueInput) (bool, error) {
	if text(target["owner_user_id"]) != in.OwnerUserID || text(target["comment_owner_key"]) != in.commentOwnerKey || first(text(target["comment_execution"]), "owner") != first(in.commentExecution, "owner") {
		return false, nil
	}
	// A new comment starts a distinct root, not an unscoped run.
	if !in.Comment && text(target["comment_root_run_id"]) == in.commentRootID {
		if in.commentRootID == "" {
			return true, nil
		}
		if in.commentExecution == "requester" {
			root, current, err := commentAuthority(ctx, c, h, target)
			return current && root["actor_user_id"] == in.ActorUserID && root["comment_execution"] == "requester", err
		}
	} else {
		if in.commentExecution == "requester" || in.CausedByRunID == "" {
			return false, nil
		}
		source, err := lookup(ctx, c, `"ag_runs"`, in.CausedByRunID, "Run")
		if err != nil || source["subject_kind"] != in.SubjectKind || source["subject_id"] != in.SubjectID || source["owner_user_id"] != target["owner_user_id"] || source["actor_user_id"] != in.ActorUserID {
			return false, err
		}
		if ok, err := authorizedCommentSource(ctx, c, h, source); err != nil || !ok {
			return false, err
		}
	}
	return authorizedCommentSource(ctx, c, h, target)
}

// The agent lock serializes comment replay. Lock the active run before
// checking its holder so completion cannot strand an appended input.
func steer(ctx context.Context, tx *sql.Tx, h *host.Host, agent object, in EnqueueInput, generate func() (string, error)) (string, error) {
	if h == nil || !database.IsPostgres(h.DB) {
		return "", invalid("Active steering requires a PostgreSQL subject host.")
	}
	if commentID, ok := obj(in.Payload)["commentId"].(string); ok {
		var id string
		err := tx.QueryRowContext(ctx, `SELECT i.run_id FROM ag_run_inputs i JOIN ag_runs r ON r.id=i.run_id WHERE r.agent_id=? AND r.subject_kind=? AND r.subject_id=? AND i.type='comment' AND json_typeof(i.payload->'commentId')='string' AND i.payload->>'commentId'=? ORDER BY i.created_at,i.id LIMIT 1`, in.AgentID, in.SubjectKind, in.SubjectID, commentID).Scan(&id)
		if !errors.Is(err, sql.ErrNoRows) {
			return id, err
		}
	}
	if in.FreshSession || in.RetryOfRunID != "" {
		return "", nil
	}
	active, err := query(ctx, tx, `SELECT r.*,w.features
		FROM ag_runs r JOIN ag_runners w ON w.id=r.runner_id
		WHERE r.agent_id=? AND r.subject_kind=? AND r.subject_id=? AND r.thread_scope=? AND r.actor_user_id=?
		AND r.cancel_requested_at IS NULL AND (r.status='dispatched' OR (r.status='running' AND r.accepts_input))
		AND r.tool IN ('claude','codex','pi','opencode') ORDER BY r.created_at,r.id FOR UPDATE OF r`, in.AgentID, in.SubjectKind, in.SubjectID, in.ThreadScope, in.ActorUserID)
	if err != nil {
		return "", err
	}
	for _, candidate := range active {
		if !covers(candidate, []string{"steer"}) {
			continue
		}
		allowed, err := equivalentCommentAuthority(ctx, tx, h, candidate, in)
		if err != nil {
			return "", err
		}
		if !allowed {
			continue
		}
		id, now := text(candidate["id"]), instant()
		in.commentRootID = text(candidate["comment_root_run_id"])
		allowed, err = mayAppend(ctx, tx, h, candidate, agent, in, now)
		if err != nil {
			return "", err
		}
		if !allowed {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE ag_runs SET updated_at=? WHERE id=?`, database.UTCDateTime(now), id); err != nil {
			return "", err
		}
		_, err = insertInput(ctx, tx, id, in, now, generate)
		return id, err
	}
	return "", nil
}

// The caller holds the root lock. Compatibility ignores slots: a busy team
// runner does not authorize borrowing someone's personal machine.
func commentEligibility(ctx context.Context, c *sql.Tx, h *host.Host, run, agent object, now time.Time, team bool) (bool, error) {
	root, current, err := commentAuthority(ctx, c, h, run)
	if err != nil {
		return false, err
	}
	if !current {
		return false, failure(apierror.FailedPrecondition, "RUN_REQUEST_SETTLED", staleComment)
	}
	if root == nil || root["comment_execution"] == "requester" || run["actor_user_id"] != root["owner_user_id"] {
		return true, nil
	}
	decision, err := commentDecision(ctx, c, root)
	if err != nil {
		return false, err
	}
	if decision == "rejected" {
		if run["status"] == "queued" {
			_, err = runWork.finish(ctx, c, run, "cancelled", "", "The comment personal runner authorization is no longer valid.", now, false)
		}
		return false, err
	}
	if decision == "confirmed" {
		run["confirmed_by_user_id"] = root["owner_user_id"]
		return true, nil
	}
	if team {
		return true, nil
	}
	if own, err := ownerComment(ctx, c, root); err != nil || own {
		return own, err
	}
	runners, err := query(ctx, c, `SELECT * FROM "ag_runners" WHERE "status"='online' AND ("trust"='team' OR "owner_user_id"=?)`, root["owner_user_id"])
	if err != nil {
		return false, err
	}
	subject, assembly, err := subjectContext(ctx, c, run)
	if err != nil || assembly == nil {
		return false, err
	}
	configured, err := configuredRunWorkspace(h, run)
	if err != nil {
		return false, err
	}
	var service variables.Service
	vars, err := service.PrepareRun(ctx, c, configured.variableTargets(text(run["agent_id"]), text(assembly["projectId"])))
	if err != nil {
		return false, err
	}
	personal := false
	for _, r := range runners {
		if run["runner_pin_id"] != nil && run["runner_pin_id"] != r["id"] || !runnerFitsRun(agent, r, run, now) || !fitsWorkspace(r, subject, configured) || !covers(r, strs(run["requires"])) || len(vars.Names) > 0 && !covers(r, []string{"secrets"}) {
			continue
		}
		if r["trust"] == "team" {
			if decision == "pending" {
				return false, withdrawCommentRequests(ctx, c, text(root["id"]), text(run["id"]), now)
			}
			return false, nil
		}
		personal = len(vars.TeamOnly) == 0
	}
	if !personal || decision == "pending" || run["status"] != "queued" {
		return false, nil
	}
	inputs, err := query(ctx, c, `SELECT * FROM "ag_run_inputs" WHERE "run_id"=? AND "type"='comment' ORDER BY "created_at","id"`, root["id"])
	if err != nil {
		return false, err
	}
	in := commentSource(inputs)
	if in == nil {
		return false, nil
	}
	id, err := runIDGenerator(h.GenerateID)()
	if err != nil {
		return false, err
	}
	at := database.UTCDateTime(timestamp(now))
	_, err = c.ExecContext(ctx, `INSERT INTO "ag_run_requests"("id","agent_id","subject_kind","subject_id","thread_scope","responsible_user_id","requested_by_user_id","owner_user_id","priority","requires","max_attempts","input_type","input_actor_kind","input_actor_id","input_actor_name","input_text","input_payload","expires_at","created_at","updated_at","fresh_session","purpose","comment_run_id","comment_root_run_id","comment_owner_key") VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,'personalRunner',?,?,?)`, id, run["agent_id"], run["subject_kind"], run["subject_id"], run["thread_scope"], root["owner_user_id"], root["requested_by_user_id"], root["owner_user_id"], run["priority"], jsonValue(strs(run["requires"])), run["max_attempts"], in["type"], in["actor_kind"], in["actor_id"], in["actor_name"], in["text"], jsonValue(decoded(in["payload"])), database.UTCDateTime(timestamp(now.Add(runRequestTTL))), at, at, truth(run["fresh_session"]), run["id"], root["id"], root["comment_owner_key"])
	return false, err
}

func reconcileCommentQueue(ctx context.Context, h *host.Host, now time.Time) error {
	rows, err := query(ctx, h.DB, `SELECT "id","agent_id","comment_root_run_id" FROM "ag_runs" WHERE "comment_root_run_id" IS NOT NULL AND ("status"='queued' OR EXISTS (SELECT 1 FROM "ag_run_requests" q WHERE q."comment_run_id"="ag_runs"."id" AND q."status"='pending')) ORDER BY "id"`)
	if err != nil {
		return err
	}
	for _, row := range rows {
		_, err := mutate(ctx, h.DB, func(tx *sql.Tx) (bool, error) {
			root, id := text(row["comment_root_run_id"]), text(row["id"])
			if err := lockWork(ctx, tx, `"ag_agents"`, text(row["agent_id"])); err != nil {
				return false, err
			}
			if err := lockWork(ctx, tx, `"ag_runs"`, root); err != nil {
				return false, err
			}
			if root != id {
				if err := lockWork(ctx, tx, `"ag_runs"`, id); err != nil {
					return false, err
				}
			}
			run, err := lookup(ctx, tx, `"ag_runs"`, id, "Run")
			if err != nil {
				return false, err
			}
			if run["status"] != "queued" {
				return false, withdrawCommentRequests(ctx, tx, root, id, now)
			}
			_, current, err := commentAuthority(ctx, tx, h, run)
			if err != nil {
				return false, err
			}
			if !current {
				return false, invalidateComment(ctx, tx, run, now)
			}
			agent, err := lookup(ctx, tx, `"ag_agents"`, text(run["agent_id"]), "Agent")
			if err != nil {
				return false, err
			}
			return commentEligibility(ctx, tx, h, run, agent, now, false)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func settledComment() error {
	return failure(apierror.FailedPrecondition, "RUN_REQUEST_SETTLED", "This run request has already been settled.")
}

func settleComment(ctx context.Context, tx *sql.Tx, h *host.Host, request object, user, action string, note any, generate func() (string, error)) (object, error) {
	now := time.Now().UTC()
	at := database.UTCDateTime(timestamp(now))
	status := text(request["status"])
	if request["run_id"] != nil || status != "pending" && !(action == "runAsMe" && (status == "rejected" || status == "expired")) || action != "runAsMe" && text(request["expires_at"]) <= timestamp(now) {
		return nil, settledComment()
	}
	rootID := text(request["comment_root_run_id"])
	id := text(request["comment_run_id"])
	root, err := lookup(ctx, tx, `"ag_runs"`, rootID, "Run")
	if err != nil {
		return nil, err
	}
	_, ok, err := commentAuthority(ctx, tx, h, root)
	if err != nil {
		return nil, err
	}
	if !ok || request["comment_owner_key"] != root["comment_owner_key"] || request["responsible_user_id"] != root["owner_user_id"] || request["requested_by_user_id"] != root["requested_by_user_id"] {
		return nil, settledComment()
	}
	targets, err := query(ctx, tx, `SELECT * FROM "ag_runs" WHERE "comment_root_run_id"=? AND "comment_execution"='owner' AND ("status" IN ('queued','dispatched','running') OR ("status"='cancelled' AND "failure_detail"=?)) ORDER BY CASE WHEN "id"=? THEN 0 ELSE 1 END,"created_at","id" FOR UPDATE`, rootID, rejectedComment, rootID)
	if err != nil {
		return nil, err
	}
	var target object
	for _, run := range targets {
		if run["id"] == id {
			target = run
		}
	}
	if target == nil {
		return nil, settledComment()
	}
	var result queuedRun
	switch action {
	case "confirm":
		if target["status"] != "queued" {
			return nil, settledComment()
		}
		agent, err := lookup(ctx, tx, `"ag_agents"`, text(target["agent_id"]), "Agent")
		if err != nil {
			return nil, err
		}
		if err := requireRequestInvoker(ctx, tx, agent, user); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE "ag_runs" SET "confirmed_by_user_id"=?,"updated_at"=?,"revision"="revision"+1 WHERE "comment_root_run_id"=? AND "status"='queued'`, user, at, rootID); err != nil {
			return nil, err
		}
		status = "confirmed"
		result = queuedRun{id: id, outcome: "released", status: "queued"}
	case "reject", "withdraw", "runAsMe":
		if action == "runAsMe" {
			result, err = switchComment(ctx, tx, h, request, targets, user, generate)
			if err != nil {
				return nil, err
			}
		}
		if status == "pending" {
			status = "withdrawn"
			if action == "reject" {
				status = "rejected"
			}
		}
		for _, run := range targets {
			if run["status"] == "cancelled" {
				continue
			}
			if _, err := tx.ExecContext(ctx, `UPDATE "ag_runs" SET "cancelled_by_id"=? WHERE "id"=?`, user, run["id"]); err != nil {
				return nil, err
			}
			if _, err := runWork.finish(ctx, tx, run, "cancelled", "", rejectedComment, now, false); err != nil {
				return nil, err
			}
		}
	default:
		return nil, invalid("Invalid run request action.")
	}
	if _, err := tx.ExecContext(ctx, `UPDATE "ag_run_requests" SET "status"=?,"settled_by_id"=CASE WHEN "status"='pending' THEN ? ELSE "settled_by_id" END,"settled_at"=CASE WHEN "status"='pending' THEN ? ELSE "settled_at" END,"note"=CASE WHEN "status"='pending' THEN ? ELSE "note" END,"run_id"=?,"updated_at"=? WHERE "id"=?`, status, user, at, note, nullable(result.id), at, request["id"]); err != nil {
		return nil, err
	}
	if err := withdrawCommentRequests(ctx, tx, rootID, "", now); err != nil {
		return nil, err
	}
	stored, err := lookup(ctx, tx, `"ag_run_requests"`, text(request["id"]), "Run request")
	if err != nil {
		return nil, err
	}
	view := requestView(stored)
	if result.id == "" {
		return view, nil
	}
	return object{"request": view, "run": object{"runId": result.id, "inputId": result.inputID, "outcome": result.outcome, "status": result.status}}, nil
}

func switchComment(ctx context.Context, tx *sql.Tx, h *host.Host, request object, targets []object, user string, generate func() (string, error)) (queuedRun, error) {
	type replacement struct {
		old    object
		inputs []object
		run    queuedRun
	}
	var work []replacement
	ids := make(map[string]string, len(targets))
	var rootID string
	for _, row := range targets {
		if row["status"] == "cancelled" && (request["status"] != "rejected" || row["cancelled_by_id"] != request["responsible_user_id"]) {
			continue
		}
		inputs, err := query(ctx, tx, `SELECT * FROM "ag_run_inputs" WHERE "run_id"=? AND "handled_at" IS NULL ORDER BY "created_at","id"`, row["id"])
		if err != nil {
			return queuedRun{}, err
		}
		if len(inputs) == 0 {
			continue
		}
		in := EnqueueInput{AgentID: text(row["agent_id"]), SubjectKind: text(row["subject_kind"]), SubjectID: text(row["subject_id"]), ThreadScope: text(row["thread_scope"]), ActorUserID: user, RequestedByUserID: user, OwnerUserID: text(row["owner_user_id"]), MaxAttempts: number(row["max_attempts"]), Priority: number(row["priority"]), Requires: strs(row["requires"]), FreshSession: truth(row["fresh_session"]), commentRootID: rootID, commentExecution: "requester", commentOwnerKey: text(request["comment_owner_key"])}
		if text(row["available_at"]) > instant() {
			in.AvailableAt = text(row["available_at"])
		}
		if resolve := subjectBinding(h, in.SubjectKind).ActsAs; resolve != nil {
			identity, err := resolve(ctx, tx, host.SubjectIdentityInput{SubjectID: in.SubjectID, AgentID: in.AgentID, ActorUserID: user, CommentExecution: "requester", Inputs: []host.SubjectInput{subjectInput(inputs[0])}})
			if err != nil {
				return queuedRun{}, err
			}
			if identity != nil && identity.ActorUserID == "" {
				return queuedRun{}, noIdentity(identity.Reason)
			}
		}
		agent, err := lookup(ctx, tx, `"ag_agents"`, in.AgentID, "Agent")
		if err != nil {
			return queuedRun{}, err
		}
		if agent["status"] != "enabled" || agent["deleted_at"] != nil || agent["archived_at"] != nil {
			return queuedRun{}, denied()
		}
		if err := requireRequestInvoker(ctx, tx, agent, user); err != nil {
			return queuedRun{}, err
		}
		if err := requireRunnerFor(ctx, tx, h, agent, in); err != nil {
			return queuedRun{}, err
		}
		id, err := createRun(ctx, tx, in, instant(), generate)
		if err != nil {
			return queuedRun{}, err
		}
		if rootID == "" {
			rootID = id
		}
		ids[text(row["id"])] = id
		work = append(work, replacement{row, inputs, queuedRun{id: id, status: "queued", outcome: "created"}})
	}
	if rootID == "" {
		return queuedRun{}, settledComment()
	}
	var result queuedRun
	source := obj(request["input_payload"])
	hasSource := false
	for _, item := range work {
		if parent := text(item.old["parent_run_id"]); parent != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE "ag_runs" SET "parent_run_id"=? WHERE "id"=?`, first(ids[parent], parent), item.run.id); err != nil {
				return queuedRun{}, err
			}
		}
		for _, row := range item.inputs {
			in := copiedInput(row)
			payload := obj(in.Payload)
			if payload == nil {
				payload = object{}
			}
			if item.run.id == rootID && in.InputType == request["input_type"] && in.Text == request["input_text"] && text(payload["commentId"]) == text(source["commentId"]) {
				hasSource = true
			}
			payload["commentRootRunId"] = rootID
			if mapped := ids[text(payload["causedByRunId"])]; mapped != "" {
				payload["causedByRunId"] = mapped
			}
			in.Payload = payload
			id, err := insertInput(ctx, tx, item.run.id, in, instant(), generate)
			if err != nil {
				return queuedRun{}, err
			}
			if item.run.inputID == "" {
				item.run.inputID = id
			}
		}
		if result.id == "" || item.old["id"] == request["comment_run_id"] {
			result = item.run
		}
	}
	if !hasSource {
		in := EnqueueInput{InputType: text(request["input_type"]), InputActorKind: text(request["input_actor_kind"]), InputActorID: text(request["input_actor_id"]), InputActorName: text(request["input_actor_name"]), Text: text(request["input_text"]), Payload: source}
		if err := saveCommentSource(ctx, tx, rootID, in, generate); err != nil {
			return queuedRun{}, err
		}
	}
	return result, nil
}
