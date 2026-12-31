package runs

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/variables"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
)

const runRequestTTL = 7 * 24 * time.Hour

// The agent lock serializes submissions while their pending snapshots are compared.
func requestConfirmation(ctx context.Context, c connection, in EnqueueInput, generateID func() (string, error)) (string, error) {
	now := time.Now().UTC()
	if in.AvailableAt != "" {
		fireAt, err := time.Parse(time.RFC3339Nano, in.AvailableAt)
		if err != nil {
			return "", invalid("Invalid run availability time.")
		}
		in.AvailableAt = ""
		if fireAt.After(now) {
			in.AvailableAt = timestamp(fireAt.Round(time.Millisecond))
		}
	}
	var attempts any
	if in.MaxAttempts > 0 {
		attempts = in.MaxAttempts
	}
	at := database.UTCDateTime(timestamp(now))
	pending, err := query(ctx, c, `SELECT * FROM "ag_run_requests" WHERE "agent_id"=? AND "subject_kind"=? AND "subject_id"=? AND "thread_scope"=? AND "responsible_user_id"=? AND "requested_by_user_id"=? AND "status"='pending' AND "expires_at">? AND "purpose" IS NULL AND "comment_root_run_id" IS NULL AND "comment_owner_key" IS NULL ORDER BY "created_at","id"`, in.AgentID, in.SubjectKind, in.SubjectID, in.ThreadScope, in.ResponsibleUserID, in.RequestedByUserID, at)
	if err != nil {
		return "", err
	}
	payload := jsonValue(in.Payload)
	inputPayload := decoded(payload)
	for _, row := range pending {
		if text(row["owner_user_id"]) == in.OwnerUserID && number(row["priority"]) == in.Priority &&
			truth(row["fresh_session"]) == in.FreshSession && slices.Equal(strs(row["requires"]), in.Requires) &&
			text(row["fire_at"]) == in.AvailableAt && number(row["max_attempts"]) == number(attempts) &&
			text(row["input_type"]) == in.InputType && text(row["input_actor_kind"]) == in.InputActorKind &&
			text(row["input_actor_id"]) == in.InputActorID && text(row["input_actor_name"]) == in.InputActorName &&
			text(row["input_text"]) == in.Text && reflect.DeepEqual(decoded(row["input_payload"]), inputPayload) {
			return text(row["id"]), nil
		}
	}
	id, err := generateID()
	if err != nil {
		return "", err
	}
	_, err = c.ExecContext(ctx, `INSERT INTO "ag_run_requests"("id","agent_id","subject_kind","subject_id","thread_scope","responsible_user_id","requested_by_user_id","owner_user_id","priority","requires","fire_at","max_attempts","input_type","input_actor_kind","input_actor_id","input_actor_name","input_text","input_payload","expires_at","created_at","updated_at","fresh_session") VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, in.AgentID, in.SubjectKind, in.SubjectID, in.ThreadScope, in.ResponsibleUserID, in.RequestedByUserID, nullable(in.OwnerUserID), in.Priority, jsonValue(in.Requires), nullableTime(in.AvailableAt), attempts, in.InputType, in.InputActorKind, in.InputActorID, in.InputActorName, in.Text, payload, database.UTCDateTime(timestamp(now.Add(runRequestTTL))), at, at, in.FreshSession)
	return id, err
}

func cleanRequirements(requires []string) []string {
	clean := make([]string, 0, len(requires))
	for _, requirement := range requires {
		requirement = strings.TrimSpace(requirement)
		if requirement != "" && !slices.Contains(clean, requirement) {
			clean = append(clean, requirement)
		}
	}
	return clean
}

func requireRequestInvoker(ctx context.Context, c connection, agent object, userID string) error {
	// An enabled Coding Agent can be invoked by any active person if it has a
	// usable definition. Older agents can still store their tool directly.
	if len(array(agent["model_entries"])) == 0 && text(agent["tool"]) == "" {
		return denied()
	}
	var id string
	err := c.QueryRowContext(ctx, `SELECT "id" FROM "user" WHERE "id"=? AND "kind"='person' AND "disabled_at" IS NULL AND "deleted_at" IS NULL`, userID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return denied()
	}
	return err
}

func requireRunnerFor(ctx context.Context, c connection, h *host.Host, agent object, in EnqueueInput) error {
	unavailable := func() error {
		return failure(apierror.FailedPrecondition, "NO_RUNNER_AVAILABLE", "No runner you may use can run this agent now: connect one of your own, or ask the person who answers for this to confirm it.")
	}
	run := object{"subject_kind": in.SubjectKind, "subject_id": in.SubjectID, "actor_user_id": in.ActorUserID, "tool": in.Tool, "model": in.Model, "effort": in.Effort}
	subject, assembly, err := subjectContext(ctx, c, run)
	if err != nil {
		return err
	}
	if assembly == nil {
		return unavailable()
	}
	configured, err := configuredRunWorkspace(h, run)
	if err != nil {
		return err
	}
	candidates, err := query(ctx, c, `SELECT * FROM "ag_runners" WHERE "status"='online' AND ("trust"='team' OR "owner_user_id"=?)`, in.ActorUserID)
	if err != nil {
		return err
	}
	now := time.Now()
	possible := candidates[:0]
	for _, runner := range candidates {
		if (in.RunnerID == "" || text(runner["id"]) == in.RunnerID) && covers(runner, in.Requires) && runnerFitsRun(agent, runner, run, now) && fitsWorkspace(runner, subject, configured) {
			possible = append(possible, runner)
		}
	}
	if len(possible) == 0 {
		return unavailable()
	}
	// PrepareRun can read eligibility metadata without opening any secrets.
	var variableService variables.Service
	prepared, err := variableService.PrepareRun(ctx, c, configured.variableTargets(in.AgentID, text(assembly["projectId"])))
	if err != nil {
		return err
	}
	for _, runner := range possible {
		if len(prepared.TeamOnly) > 0 && text(runner["trust"]) != "team" ||
			len(prepared.Names) > 0 && !covers(runner, []string{"secrets"}) {
			continue
		}
		return nil
	}
	return unavailable()
}

func requestView(row object) object {
	result := fields(row, "id agent_id thread_scope responsible_user_id requested_by_user_id owner_user_id fire_at max_attempts status settled_by_id settled_at note expires_at run_id superseded_by_id comment_run_id comment_root_run_id comment_owner_key created_at updated_at")
	result["subject"] = subjectRef(row)
	result["freshSession"] = truth(row["fresh_session"])
	result["input"] = object{"type": row["input_type"], "actor": object{"kind": row["input_actor_kind"], "id": row["input_actor_id"], "name": row["input_actor_name"]}, "text": row["input_text"], "payload": decoded(row["input_payload"])}
	if purpose := text(row["purpose"]); purpose != "" {
		result["purpose"] = purpose
	}
	if text(row["status"]) == "pending" && text(row["expires_at"]) <= instant() {
		result["status"] = "expired"
	}
	return result
}

func requestRoute(h *host.Host, action string) endpoint {
	return func(r *http.Request) (any, object, error) {
		permissions, err := h.Permissions(r)
		if err != nil {
			return nil, nil, err
		}
		if permissions.IsCredential() {
			return nil, nil, failure(apierror.PermissionDenied, "SCOPED_KEY_FORBIDDEN", "This endpoint does not accept scoped API keys or service-account keys.")
		}
		person := permissions.Principal()
		ctx, userID := r.Context(), person.ID
		if person.Type != authorization.UserPrincipal || userID == "" {
			return nil, nil, denied()
		}
		id := r.PathValue("requestId")
		if id == "" {
			p, err := pagination(r, "pageToken", 50, 200)
			if err != nil {
				return nil, nil, err
			}
			args := []any{userID, userID}
			where := `(q."responsible_user_id"=? OR q."requested_by_user_id"=?)`
			q := r.URL.Query()
			switch q.Get("role") {
			case "responsible":
				where += ` AND q."responsible_user_id"=?`
				args = append(args, userID)
			case "requester":
				where += ` AND q."requested_by_user_id"=?`
				args = append(args, userID)
			case "":
			default:
				return nil, nil, invalid("Unknown request role.")
			}
			where, args = filters(where, args, q, "q.", "status", "subjectKind", "subjectId", "agentId")
			pageWhere, pageArgs := p.before(`q."created_at"`, `q."id"`, where, args)
			rows, err := query(ctx, h.DB, `SELECT q.*,a."name" AS "agent_name",u."name" AS "responsible_name",v."name" AS "requested_by_name" FROM "ag_run_requests" q LEFT JOIN "ag_agents" a ON a."id"=q."agent_id" LEFT JOIN "user" u ON u."id"=q."responsible_user_id" LEFT JOIN "user" v ON v."id"=q."requested_by_user_id" WHERE `+pageWhere+` ORDER BY q."created_at" DESC,q."id" DESC`+pageLimit(h.DB, "?"), append(pageArgs, p.size+1)...)
			if err != nil {
				return nil, nil, err
			}
			rows, meta := p.finish(rows, "created_at", "pageToken")
			for i, row := range rows {
				item := requestView(row)
				for key, val := range fields(row, "agent_name responsible_name requested_by_name") {
					item[key] = val
				}
				rows[i] = item
			}
			return rows, meta, nil
		}
		if action == "" {
			row, err := lookup(ctx, h.DB, `"ag_run_requests"`, id, "Run request")
			if err != nil {
				return nil, nil, err
			}
			if !isRequestParty(row, userID) {
				return nil, nil, missing("Run request")
			}
			return requestView(row), nil, nil
		}
		var note any
		if action == "reject" {
			var body object
			if err = readBody(r, &body); err != nil {
				return nil, nil, err
			}
			note = nullable(text(body["note"]))
		}
		result, err := mutate(ctx, h.DB, func(tx *sql.Tx) (object, error) {
			return settleRequest(ctx, tx, h, id, userID, action, note, runIDGenerator(h.GenerateID))
		})
		if err == nil && obj(result["run"])["status"] == "queued" {
			h.Work.Notify()
		}
		return result, nil, err
	}
}

func isRequestParty(row object, userID string) bool {
	return text(row["responsible_user_id"]) == userID || text(row["requested_by_user_id"]) == userID
}

func settleRequest(ctx context.Context, tx *sql.Tx, h *host.Host, id, userID, action string, note any, generateID func() (string, error)) (object, error) {
	candidate, err := lookup(ctx, tx, `"ag_run_requests"`, id, "Run request")
	if err != nil {
		return nil, err
	}
	if !isRequestParty(candidate, userID) {
		return nil, missing("Run request")
	}
	if candidate["purpose"] == "personalRunner" {
		if action == "runAsMe" {
			agents, err := query(ctx, tx, `SELECT DISTINCT "agent_id" FROM "ag_runs" WHERE "comment_root_run_id"=? ORDER BY "agent_id"`, candidate["comment_root_run_id"])
			if err != nil {
				return nil, err
			}
			for _, agent := range agents {
				if err := lockWork(ctx, tx, `"ag_agents"`, text(agent["agent_id"])); err != nil {
					return nil, err
				}
			}
		}
		if err := lockWork(ctx, tx, `"ag_runs"`, text(candidate["comment_root_run_id"])); err != nil {
			return nil, err
		}
	}
	if err := lock(ctx, tx, `"ag_run_requests"`, id); err != nil {
		return nil, err
	}
	row, err := lookup(ctx, tx, `"ag_run_requests"`, id, "Run request")
	if err != nil {
		return nil, err
	}
	if !isRequestParty(row, userID) {
		return nil, missing("Run request")
	}
	requester := action == "withdraw" || action == "runAsMe"
	if requester && userID != text(row["requested_by_user_id"]) || !requester && userID != text(row["responsible_user_id"]) {
		return nil, denied()
	}
	if row["purpose"] == "personalRunner" {
		return settleComment(ctx, tx, h, row, userID, action, note, generateID)
	}
	now, status := instant(), text(row["status"])
	expired := status == "expired" || status == "pending" && text(row["expires_at"]) <= now
	if row["run_id"] != nil || (status != "pending" || expired) && !(action == "runAsMe" && expired) {
		message := "This run request has already been settled."
		if expired {
			status, message = "expired", "The request expired."
		}
		return nil, apierror.New(apierror.Options{Status: apierror.FailedPrecondition, Reason: "RUN_REQUEST_SETTLED", Domain: "agents", Message: message, Metadata: object{"status": status}})
	}
	if !requester && text(row["subject_kind"]) == "conversation" {
		subjectID := text(row["subject_id"])
		if err := lock(ctx, tx, `"ag_conversations"`, subjectID); err != nil {
			return nil, err
		}
		current, err := one(ctx, tx, `SELECT "user_id" FROM "ag_conversations" WHERE "id"=?`, subjectID)
		if errors.Is(err, sql.ErrNoRows) || err == nil && text(current["user_id"]) != userID {
			return nil, failure(apierror.PermissionDenied, "FORBIDDEN", "You no longer answer for this subject.")
		}
		if err != nil {
			return nil, err
		}
	}
	var run queuedRun
	switch action {
	case "confirm", "runAsMe":
		in := EnqueueInput{
			AgentID: text(row["agent_id"]), SubjectKind: text(row["subject_kind"]), SubjectID: text(row["subject_id"]), ThreadScope: text(row["thread_scope"]),
			ActorUserID: userID, OwnerUserID: text(row["owner_user_id"]), RequestedByUserID: text(row["requested_by_user_id"]),
			Priority: number(row["priority"]), Requires: strs(row["requires"]), AvailableAt: text(row["fire_at"]), MaxAttempts: number(row["max_attempts"]), FreshSession: truth(row["fresh_session"]),
			InputType: text(row["input_type"]), InputActorKind: text(row["input_actor_kind"]), InputActorID: text(row["input_actor_id"]), InputActorName: text(row["input_actor_name"]), Text: text(row["input_text"]), Payload: decoded(row["input_payload"]),
		}
		if in.AvailableAt <= now {
			in.AvailableAt = ""
		}
		agent, err := lockQueueAgent(ctx, tx, in.AgentID, true)
		if err != nil {
			return nil, err
		}
		if err := requireRequestInvoker(ctx, tx, agent, userID); err != nil {
			return nil, err
		}
		if action == "runAsMe" {
			if err := requireRunnerFor(ctx, tx, h, agent, in); err != nil {
				return nil, err
			}
		}
		status = "withdrawn"
		if expired {
			status = "expired"
		}
		if action == "confirm" {
			in.ConfirmedByUserID = userID
			status = "confirmed"
		}
		run, err = queue(ctx, tx, h, in, agent, generateID)
		if err != nil {
			return nil, err
		}
	case "reject":
		status = "rejected"
	case "withdraw":
		status = "withdrawn"
	}
	var by, at any = userID, database.UTCDateTime(now)
	if status == "expired" {
		by, at = nil, nil
	}
	if _, err = tx.ExecContext(ctx, `UPDATE "ag_run_requests" SET "status"=?,"settled_by_id"=?,"settled_at"=?,"note"=?,"run_id"=?,"updated_at"=? WHERE "id"=?`, status, by, at, note, nullable(run.id), database.UTCDateTime(now), id); err != nil {
		return nil, err
	}
	row, err = lookup(ctx, tx, `"ag_run_requests"`, id, "Run request")
	if err != nil {
		return nil, err
	}
	view := requestView(row)
	if run.id == "" {
		return view, nil
	}
	return object{"request": view, "run": object{"runId": run.id, "inputId": run.inputID, "outcome": run.outcome, "status": run.status}}, nil
}
