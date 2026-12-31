package runs

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"nocobase.local/server/internal/database"
	"strconv"
	"strings"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
)

func cursor(v object) string {
	return base64.RawURLEncoding.EncodeToString([]byte(jsonValue(v).(string)))
}
func parseCursor(token string) (object, error) {
	bytes, err := base64.RawURLEncoding.DecodeString(token)
	var out object
	if err != nil || json.Unmarshal(bytes, &out) != nil || out == nil || text(out["id"]) == "" {
		return nil, invalid("Invalid page token.")
	}
	return out, nil
}
func pageSize(r *http.Request, key string, fallback, maximum int) (int, error) {
	value := r.URL.Query().Get(key)
	if value == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 1 || n > maximum {
		return 0, invalid("Invalid " + key + ".")
	}
	return n, nil
}
func paged(rows []object, size int) ([]object, object) {
	meta := object{}
	if len(rows) > size {
		rows = rows[:size]
		last := rows[len(rows)-1]
		meta["nextPageToken"] = cursor(object{"createdAt": last["created_at"], "id": last["id"]})
	}
	return rows, meta
}
func project(row object, fields string) object {
	result := object{}
	for _, key := range strings.Fields(fields) {
		value := row[key]
		switch key {
		case "attempt", "max_attempts", "priority", "seq", "input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens", "reasoning_tokens":
			if value != nil {
				value = number(value)
			}
		case "system", "task", "context", "agent", "turn", "prompt":
			value = text(value)
		}
		result[camel(key)] = value
	}
	return result
}
func runView(row object) object {
	result := project(row, `id agent_id agent_type runner_id tool model_service model effort status priority attempt max_attempts retry_of_run_id parent_run_id thread_scope comment_root_run_id comment_execution comment_owner_key actor_user_id requested_by_user_id confirmed_by_user_id owner_user_id available_at lease_expires_at dispatched_at started_at finished_at last_activity_at cancel_requested_at cancelled_by_id failure_reason failure_detail summary created_at updated_at session_id work_dir runner_pin_id queue_entered_at`)
	result["subject"] = object{"kind": row["subject_kind"], "id": row["subject_id"]}
	result["requires"] = array(row["requires"])
	result["acceptsInput"] = truth(row["accepts_input"])
	result["freshSession"] = truth(row["fresh_session"])
	history := array(row["execution_history"])
	for _, entry := range history {
		delete(obj(entry), "skills")
		delete(obj(entry), "mountBundles")
	}
	result["executions"] = history
	latest := object{}
	if len(history) > 0 {
		latest = obj(history[len(history)-1])
	}
	for _, key := range []string{"runnerName", "runnerOwnerUserId", "runnerOwnerName", "toolVersion", "actualEffort", "actualEffortSource", "actualEffortAt"} {
		result[key] = latest[key]
	}
	result["actualModels"] = strs(latest["actualModels"])
	result["requestedByUserId"] = first(text(row["requested_by_user_id"]), text(row["actor_user_id"]))
	result["queueEnteredAt"] = first(text(row["queue_entered_at"]), text(row["created_at"]))
	result["failureParams"] = decoded(row["failure_params"])
	return result
}
func involved(row object, actor string) bool {
	return actor != "" && (text(row["actor_user_id"]) == actor || text(row["owner_user_id"]) == actor)
}
func visible(ctx context.Context, h *host.Host, row object, actor string, personal bool) (bool, error) {
	if involved(row, actor) {
		return true, nil
	}
	kind := text(row["subject_kind"])
	if personal || kind == "conversation" {
		return false, nil
	}
	if h.ScopeAccess == nil {
		return true, nil
	}
	view, _, err := h.ScopeAccess(ctx, kind, text(row["subject_id"]), actor)
	return view, err
}
func listRuns(h *host.Host, r *http.Request, actor string, personal bool) (object, error) {
	q := r.URL.Query()
	size, err := pageSize(r, "pageSize", 50, 200)
	if err != nil {
		return nil, err
	}
	where := []string{"1=1"}
	args := []any{}
	if personal {
		where = append(where, `("actor_user_id"=? OR "owner_user_id"=?)`)
		args = append(args, actor, actor)
	} else {
		where = append(where, `("subject_kind"<>'conversation' OR "actor_user_id"=? OR "owner_user_id"=?)`)
		args = append(args, actor, actor)
	}
	for _, pair := range [][2]string{{"agentId", `"agent_id"`}, {"subjectKind", `"subject_kind"`}, {"subjectId", `"subject_id"`}, {"status", `"status"`}} {
		if value := q.Get(pair[0]); value != "" {
			where = append(where, pair[1]+"=?")
			args = append(args, value)
		}
	}
	var position object
	if token := q.Get("pageToken"); token != "" {
		position, err = parseCursor(token)
		if err != nil || text(position["createdAt"]) == "" {
			return nil, invalid("Invalid page token.")
		}
	}
	found := make([]object, 0, size+1)
	for len(found) <= size {
		stmt := `SELECT * FROM "ag_runs" WHERE ` + strings.Join(where, " AND ")
		params := args
		if position != nil {
			stmt += ` AND ("created_at"<? OR ("created_at"=? AND "id"<?))`
			at := database.UTCDateTime(text(position["createdAt"]))
			params = append(params, at, at, position["id"])
		}
		rows, err := query(r.Context(), h.DB, stmt+` ORDER BY "created_at" DESC,"id" DESC`+pageLimit(h.DB, "?"), append(params, size+1)...)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			ok, err := visible(r.Context(), h, row, actor, personal)
			if err != nil {
				return nil, err
			}
			if ok {
				found = append(found, row)
				if len(found) > size {
					break
				}
			}
		}
		if len(rows) <= size {
			break
		}
		last := rows[len(rows)-1]
		position = object{"createdAt": last["created_at"], "id": last["id"]}
	}
	rows, meta := paged(found, size)
	for i, row := range rows {
		rows[i] = runView(row)
	}
	return object{"data": rows, "meta": meta}, nil
}
func runDetail(ctx context.Context, db *sql.DB, row object) (object, error) {
	id := text(row["id"])
	out := runView(row)
	ins, err := inputHistory(ctx, db, id)
	if err != nil {
		return nil, err
	}
	out["inputs"] = ins
	next, err := firstRetry(ctx, db, id)
	if err != nil {
		return nil, err
	}
	out["retriedRunId"] = next["id"]
	repos, err := query(ctx, db, `SELECT * FROM "ag_run_repos" WHERE "run_id"=? ORDER BY "url"`, id)
	if err != nil {
		return nil, err
	}
	for i, repo := range repos {
		repos[i] = project(repo, "url branch head_sha updated_at failure_reason failure_detail")
		repos[i]["pushed"] = truth(repo["pushed"])
	}
	out["repos"] = repos
	usage, err := query(ctx, db, `SELECT "tool","model",SUM("input_tokens") AS "input_tokens",SUM("output_tokens") AS "output_tokens",SUM("cache_read_tokens") AS "cache_read_tokens",SUM("cache_write_tokens") AS "cache_write_tokens",SUM("reasoning_tokens") AS "reasoning_tokens" FROM "ag_run_usage" WHERE "run_id"=? GROUP BY "tool","model" ORDER BY "tool","model"`, id)
	if err != nil {
		return nil, err
	}
	for i, u := range usage {
		usage[i] = project(u, "tool model input_tokens output_tokens cache_read_tokens cache_write_tokens reasoning_tokens")
		for _, key := range []string{"inputTokens", "outputTokens", "cacheReadTokens", "cacheWriteTokens", "reasoningTokens"} {
			usage[i][key] = number(usage[i][key])
		}
	}
	out["usage"] = usage
	children, err := query(ctx, db, `SELECT * FROM "ag_runs" WHERE "parent_run_id"=? ORDER BY "created_at","id"`, id)
	if err != nil {
		return nil, err
	}
	for i, child := range children {
		children[i] = runView(child)
	}
	out["children"] = children
	return out, nil
}
func runEvents(ctx context.Context, db *sql.DB, r *http.Request, id string) (object, error) {
	q := r.URL.Query()
	after := 0
	if value := q.Get("after"); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 0 {
			return nil, invalid("Invalid afterSeq.")
		}
		after = n
	}
	if value := q.Get("pageToken"); value != "" {
		raw, err := base64.RawURLEncoding.DecodeString(value)
		if err != nil || json.Unmarshal(raw, &after) != nil || after < 0 {
			return nil, invalid("Invalid page token.")
		}
	}
	size, err := pageSize(r, "pageSize", 500, 1000)
	if err != nil {
		return nil, err
	}
	stmt := `SELECT * FROM "ag_run_events" WHERE "run_id"=? AND "seq">?`
	args := []any{id, after}
	types := q["type"]
	if len(types) == 0 {
		types = q["types"]
	}
	if len(types) == 1 {
		types = strings.Split(types[0], ",")
	}
	if len(types) > 0 {
		stmt += ` AND "type" IN (` + placeholders(len(types)) + ")"
		for _, t := range types {
			args = append(args, t)
		}
	}
	rows, err := query(ctx, db, stmt+` ORDER BY "seq"`+pageLimit(db, "?"), append(args, size)...)
	if err != nil {
		return nil, err
	}
	last := after
	for i, row := range rows {
		out := project(row, "seq at type tool content output")
		out["input"] = decoded(row["input"])
		out["meta"] = decoded(row["meta"])
		out["truncated"] = truth(row["truncated"])
		rows[i] = out
		last = number(row["seq"])
	}
	meta := object{"lastSeq": last}
	if len(rows) == size {
		meta["nextPageToken"] = base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(last)))
	}
	return object{"data": rows, "meta": meta}, nil
}
func runBrief(ctx context.Context, db *sql.DB, id string) (object, error) {
	row, err := one(ctx, db, `SELECT * FROM "ag_run_briefs" WHERE "run_id"=? ORDER BY "attempt" DESC,"created_at" DESC,"id" DESC`, id)
	if err == sql.ErrNoRows {
		return nil, missing("Brief")
	}
	if err != nil {
		return nil, err
	}
	out := project(row, "run_id attempt turn prompt created_at")
	out["layers"] = project(row, "system task context agent")
	return out, nil
}

// CancelTx cancels queued work immediately and asks a holding runner to stop.
func CancelTx(ctx context.Context, tx *sql.Tx, id, actorID string) (map[string]any, error) {
	if err := lockWork(ctx, tx, `"ag_runs"`, id); err != nil {
		return nil, err
	}
	row, err := lookup(ctx, tx, `"ag_runs"`, id, "Run")
	if err != nil {
		return nil, err
	}
	status := text(row["status"])
	if terminal(status) {
		return nil, failure(apierror.FailedPrecondition, "RUN_NOT_ACTIVE", "The run is "+status+".")
	}
	if status == "queued" {
		if _, err = tx.ExecContext(ctx, `UPDATE "ag_runs" SET "cancelled_by_id"=? WHERE "id"=?`, actorID, id); err != nil {
			return nil, err
		}
		if _, err = runWork.finish(ctx, tx, row, "cancelled", "cancelled", "", time.Now().UTC(), false); err != nil {
			return nil, err
		}
	} else if row["cancel_requested_at"] == nil {
		now := instant()
		if _, err = tx.ExecContext(ctx, `UPDATE "ag_runs" SET "cancel_requested_at"=?,"cancelled_by_id"=?,"updated_at"=?,"revision"="revision"+1 WHERE "id"=?`, database.UTCDateTime(now), actorID, database.UTCDateTime(now), id); err != nil {
			return nil, err
		}
	}
	row, err = lookup(ctx, tx, `"ag_runs"`, id, "Run")
	if err != nil {
		return nil, err
	}
	return runView(row), nil
}

func firstRetry(ctx context.Context, c connection, id string) (object, error) {
	row, err := one(ctx, c, `SELECT "id" FROM "ag_runs" WHERE "retry_of_run_id"=? ORDER BY "created_at","id"`, id)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return row, err
}

func retryRun(ctx context.Context, tx *sql.Tx, h *host.Host, target object, actor, source string) (object, error) {
	generateID := runIDGenerator(h.GenerateID)
	agentID, original := text(target["agent_id"]), text(target["id"])
	if err := lock(ctx, tx, `"ag_agents"`, agentID); err != nil {
		return nil, err
	}
	row, err := lookup(ctx, tx, `"ag_runs"`, original, "Run")
	if err != nil {
		return nil, err
	}
	if status := text(row["status"]); status != "failed" && status != "cancelled" {
		return nil, failure(apierror.FailedPrecondition, "RUN_NOT_RETRYABLE", "Only a failed or cancelled run can be retried.")
	}
	if row["parent_run_id"] != nil {
		return nil, failure(apierror.FailedPrecondition, "RUN_NOT_RETRYABLE", "A consultation is not retried: the agent that asked asks again.")
	}
	next, err := firstRetry(ctx, tx, original)
	if err != nil {
		return nil, err
	}
	if next != nil {
		return nil, apierror.New(apierror.Options{Status: apierror.FailedPrecondition, Domain: "agents", Reason: "RUN_ALREADY_RETRIED", Message: "This run has already been retried.", Metadata: object{"runId": next["id"]}})
	}
	rootID := text(row["comment_root_run_id"])
	if rootID != "" && rootID != original {
		if err := lockWork(ctx, tx, `"ag_runs"`, rootID); err != nil {
			return nil, err
		}
	}
	changed, err := tx.ExecContext(ctx, `UPDATE "ag_runs" SET "updated_at"=? WHERE "id"=? AND "status"=? AND "revision"=?`, database.UTCDateTime(instant()), original, row["status"], row["revision"])
	if err != nil {
		return nil, err
	}
	if n, err := changed.RowsAffected(); err != nil {
		return nil, err
	} else if n != 1 {
		return nil, failure(apierror.Aborted, "CONFLICT", "The run changed; try again.")
	}
	agent, err := lookup(ctx, tx, `"ag_agents"`, agentID, "Agent")
	if err != nil {
		return nil, err
	}
	if text(agent["status"]) != "enabled" {
		return nil, failure(apierror.FailedPrecondition, "AGENT_NOT_ENABLED", "The agent is not enabled.")
	}
	if agent["archived_at"] != nil || agent["deleted_at"] != nil || text(agent["type"]) == "online" {
		return nil, failure(apierror.PermissionDenied, "FORBIDDEN", "You may not wake this agent.")
	}
	in := normalize(EnqueueInput{AgentID: agentID, ActorUserID: actor, OwnerUserID: text(row["owner_user_id"]), SubjectKind: text(row["subject_kind"]), SubjectID: text(row["subject_id"]), ThreadScope: text(row["thread_scope"]), Tool: text(row["tool"]), Model: text(row["model"]), ModelService: text(row["model_service"]), Effort: text(row["effort"]), RunnerID: text(row["runner_pin_id"]), RetryOfRunID: original, Priority: number(row["priority"]), MaxAttempts: max(1, number(agent["max_attempts"])), Requires: strs(row["requires"]), FreshSession: row["runner_pin_id"] == nil && truth(row["fresh_session"])})
	inputs, err := query(ctx, tx, `SELECT "type","actor_kind","actor_id","actor_name","text","payload","handled_at" FROM "ag_run_inputs" WHERE "run_id"=? ORDER BY "created_at","id"`, original)
	if err != nil {
		return nil, err
	}
	origin, err := retryIdentity(ctx, tx, h, row, inputs, &in)
	if err != nil {
		return nil, err
	}
	if err := requireRequestInvoker(ctx, tx, agent, in.ActorUserID); err != nil {
		return nil, err
	}
	stmt := `SELECT "id" FROM "ag_runs" WHERE "agent_id"=? AND "subject_kind"=? AND "subject_id"=? AND "thread_scope"=? AND "actor_user_id"=? AND "status" IN ('queued','dispatched','running')`
	args := []any{agentID, in.SubjectKind, in.SubjectID, in.ThreadScope, in.ActorUserID}
	if rootID != "" {
		stmt += ` AND "comment_root_run_id"=?`
		args = append(args, rootID)
	}
	open, err := one(ctx, tx, stmt+` ORDER BY "created_at","id"`, args...)
	if err != nil && err != sql.ErrNoRows {
		return nil, err
	}
	if open != nil {
		return nil, apierror.New(apierror.Options{Status: apierror.FailedPrecondition, Domain: "agents", Reason: "AGENT_BUSY", Message: "The agent is already working on this.", Metadata: object{"runId": open["id"]}})
	}
	id, err := createRun(ctx, tx, in, instant(), generateID)
	if err != nil {
		return nil, err
	}
	if row["session_id"] != nil {
		if _, err = tx.ExecContext(ctx, `UPDATE "ag_runs" SET "session_id"=? WHERE "id"=?`, row["session_id"], id); err != nil {
			return nil, err
		}
	}
	if origin != nil {
		if err := saveCommentSource(ctx, tx, id, copiedInput(origin), generateID); err != nil {
			return nil, err
		}
	}
	for _, input := range inputs {
		if input["handled_at"] != nil {
			continue
		}
		copy := copiedInput(input)
		if rootID != "" && in.commentRootID == "" && input["payload"] != nil {
			payload := obj(copy.Payload)
			if payload == nil {
				payload = object{}
			}
			payload["commentRootRunId"] = id
			copy.Payload = payload
		}
		if _, err = insertInput(ctx, tx, id, copy, instant(), generateID); err != nil {
			return nil, err
		}
	}
	person, err := one(ctx, tx, `SELECT "name" FROM "user" WHERE "id"=?`, actor)
	if err != nil && err != sql.ErrNoRows {
		return nil, err
	}
	marker := EnqueueInput{InputType: "retry", InputActorKind: "user", RequestedByUserID: actor, InputActorName: first(text(person["name"]), actor), Text: "Retry the work of the previous run.", Payload: object{"retryOfRunId": original, "failureReason": row["failure_reason"], "source": source}}
	if _, err = insertInput(ctx, tx, id, marker, instant(), generateID); err != nil {
		return nil, err
	}
	result, err := lookup(ctx, tx, `"ag_runs"`, id, "Run")
	if err != nil {
		return nil, err
	}
	if rootID != "" {
		if _, err := commentEligibility(ctx, tx, h, result, agent, time.Now().UTC(), false); err != nil {
			return nil, err
		}
		result, err = lookup(ctx, tx, `"ag_runs"`, id, "Run")
		if err != nil {
			return nil, err
		}
	}
	return runView(result), nil
}
