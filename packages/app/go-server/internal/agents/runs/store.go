// Package runs persists and dispatches Coding Agent runs and runner jobs.
package runs

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/database"
)

type object = map[string]any

type connection interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func failure(status apierror.Status, reason, message string) error {
	return apierror.New(apierror.Options{Status: status, Domain: "agents", Reason: reason, Message: message})
}
func missing(kind string) error {
	if kind == "Run" {
		return failure(apierror.NotFoundStatus, "RUN_NOT_FOUND", "Run not found.")
	}
	return failure(apierror.NotFoundStatus, "NOT_FOUND", kind+" not found.")
}
func invalid(message string) error {
	return failure(apierror.InvalidArgument, "INVALID_INPUT", message)
}
func timestamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }
func instant() string              { return timestamp(time.Now()) }
func newID() string                { return fmt.Sprintf("%d%06d", time.Now().UnixMilli(), randomNumber()) }
func randomNumber() uint32 {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return (uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])) % 1000000
}
func runIDGenerator(generators ...func() (string, error)) func() (string, error) {
	if len(generators) > 0 && generators[0] != nil {
		return generators[0]
	}
	return func() (string, error) { return newID(), nil }
}
func newToken() (string, error) {
	var b [32]byte
	_, err := rand.Read(b[:])
	return "fgr_" + base64.RawURLEncoding.EncodeToString(b[:]), err
}
func text(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case []byte:
		return string(v)
	case int64:
		return strconv.FormatInt(v, 10)
	}
	return ""
}
func number(value any) int {
	switch v := value.(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	}
	n, _ := strconv.Atoi(text(value))
	return n
}
func truth(value any) bool {
	switch v := value.(type) {
	case bool:
		return v
	case int64:
		return v != 0
	}
	return text(value) == "true" || text(value) == "1"
}
func jsonValue(value any) any {
	if value == nil {
		return nil
	}
	b, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	return string(b)
}
func decoded(value any) any {
	if value == nil {
		return nil
	}
	var v any
	_ = json.Unmarshal([]byte(text(value)), &v)
	return v
}
func array(value any) []any {
	v, _ := decoded(value).([]any)
	if v == nil {
		return []any{}
	}
	return v
}
func obj(value any) object {
	if v, ok := value.(map[string]any); ok {
		return v
	}
	v, _ := decoded(value).(map[string]any)
	return v
}
func optionalJSON(value any) any { return jsonValue(value) }
func strs(value any) []string {
	if v, ok := value.([]string); ok {
		return v
	}
	values, ok := value.([]any)
	if !ok {
		values = array(value)
	}
	out := make([]string, 0, len(values))
	for _, v := range values {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
func transact(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	_, err := mutate(ctx, db, func(tx *sql.Tx) (struct{}, error) { return struct{}{}, fn(tx) })
	return err
}
func nullable(value string) any {
	if value == "" {
		return nil
	}
	return value
}
func nullableTime(value string) any {
	if value == "" {
		return nil
	}
	return database.UTCDateTime(value)
}

func first(values ...string) string {
	for _, s := range values {
		if s != "" {
			return s
		}
	}
	return ""
}
func active(status string) bool { return status == "running" || status == "dispatched" }
func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

// pageLimit takes a SQL literal or bind marker supplied by the caller.
func pageLimit(db *sql.DB, count string) string {
	if database.IsOracle(db) {
		return " FETCH FIRST " + count + " ROWS ONLY"
	}
	return " LIMIT " + count
}
func camel(name string) string {
	parts := strings.Split(name, "_")
	for i := 1; i < len(parts); i++ {
		parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
	}
	return strings.Join(parts, "")
}
func query(ctx context.Context, c connection, stmt string, args ...any) ([]object, error) {
	rows, err := c.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	fields, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	output := make([]object, 0)
	values := make([]any, len(fields))
	dest := make([]any, len(fields))
	for i := range values {
		dest[i] = &values[i]
	}
	for rows.Next() {
		if err = rows.Scan(dest...); err != nil {
			return nil, err
		}
		row := make(object, len(fields))
		for i, key := range fields {
			v := values[i]
			switch b := v.(type) {
			case []byte:
				v = string(b)
			case time.Time:
				v = timestamp(b)
			}
			row[key] = v
		}
		output = append(output, row)
	}
	return output, rows.Err()
}
func one(ctx context.Context, c connection, stmt string, args ...any) (object, error) {
	rows, err := query(ctx, c, stmt, args...)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, sql.ErrNoRows
	}
	return rows[0], nil
}
func lookup(ctx context.Context, c connection, table, id, label string) (object, error) {
	row, err := one(ctx, c, "SELECT * FROM "+table+` WHERE "id" = ?`, id)
	if errors.Is(err, sql.ErrNoRows) {
		err = missing(label)
	}
	return row, err
}
func mutate[T any](ctx context.Context, db *sql.DB, fn func(*sql.Tx) (T, error)) (T, error) {
	var zero T
	var options *sql.TxOptions
	if database.IsMySQL(db) {
		// Claim rechecks candidate status and capacity after taking write locks.
		options = &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	}
	tx, err := db.BeginTx(ctx, options)
	if err != nil {
		return zero, err
	}
	defer tx.Rollback()
	result, err := fn(tx)
	if err != nil {
		return zero, err
	}
	return result, tx.Commit()
}
func lock(ctx context.Context, c connection, table, id string) error {
	_, err := c.ExecContext(ctx, "UPDATE "+table+` SET "id"="id" WHERE "id"=?`, id)
	return err
}
func has(list []any, s string) bool {
	for _, v := range list {
		if text(v) == s {
			return true
		}
	}
	return false
}

// EnqueueInput describes work requested by chat or another subject integration.
type EnqueueInput struct {
	AgentID, ConversationID, SubjectKind, SubjectID, ActorUserID, OwnerUserID, ThreadScope                                     string
	Tool, ModelService, Model, Effort, RunnerID, Text, InputType, InputActorKind, InputActorID, InputActorName, InputMessageID string
	RequestedByUserID, ResponsibleUserID, ConfirmedByUserID, ParentRunID, RetryOfRunID                                         string
	Payload                                                                                                                    any
	Requires                                                                                                                   []string
	Priority, MaxAttempts                                                                                                      int
	FreshSession, RequireConfirmation                                                                                          bool
	AvailableAt                                                                                                                string

	// Execution defaults to auto. Mine asks to run foreign work as the requester.
	Execution string

	// Comment starts a new authorization chain. Non-comment work caused by a
	// run on the same subject inherits that run's chain.
	Comment, PreferActive                            bool
	CausedByRunID                                    string
	commentRootID, commentExecution, commentOwnerKey string
}

func Enqueue(ctx context.Context, db *sql.DB, in EnqueueInput, generateID ...func() (string, error)) (string, error) {
	return mutate(ctx, db, func(tx *sql.Tx) (string, error) { return EnqueueTx(ctx, tx, in, generateID...) })
}

// EnqueueTx enqueues along with the caller's database changes.
func EnqueueTx(ctx context.Context, tx *sql.Tx, in EnqueueInput, generateID ...func() (string, error)) (string, error) {
	run, err := enqueue(ctx, tx, nil, in, runIDGenerator(generateID...))
	return run.id, err
}

func EnqueueForHost(ctx context.Context, h *host.Host, in EnqueueInput) (string, error) {
	run, err := mutate(ctx, h.DB, func(tx *sql.Tx) (queuedRun, error) { return enqueue(ctx, tx, h, in, runIDGenerator(h.GenerateID)) })
	if err == nil && run.status == "queued" {
		notifyQueue(h, in.AvailableAt)
	}
	return run.id, err
}

func EnqueueTxForHost(ctx context.Context, tx *sql.Tx, h *host.Host, in EnqueueInput) (string, error) {
	run, err := enqueue(ctx, tx, h, in, runIDGenerator(h.GenerateID))
	return run.id, err
}

func normalize(in EnqueueInput) EnqueueInput {
	in.SubjectKind = first(in.SubjectKind, "conversation")
	in.SubjectID = first(in.SubjectID, in.ConversationID)
	in.ThreadScope = first(in.ThreadScope, in.SubjectID)
	in.InputType = first(in.InputType, "message")
	in.InputActorKind = first(in.InputActorKind, "user")
	in.RequestedByUserID = first(in.RequestedByUserID, in.ActorUserID, in.ResponsibleUserID)
	in.ActorUserID = first(in.ActorUserID, in.RequestedByUserID)
	in.InputActorID = first(in.InputActorID, in.RequestedByUserID)
	in.InputActorName = first(in.InputActorName, in.ActorUserID)
	if in.Requires == nil {
		in.Requires = []string{}
	}
	if in.InputMessageID != "" {
		payload := obj(in.Payload)
		clone := make(object, len(payload)+1)
		for k, v := range payload {
			clone[k] = v
		}
		clone["messageId"] = in.InputMessageID
		in.Payload = clone
	}
	return in
}

func enqueue(ctx context.Context, c *sql.Tx, h *host.Host, in EnqueueInput, generateID func() (string, error)) (queuedRun, error) {
	in = normalize(in)
	if in.SubjectID == "" || in.AgentID == "" {
		return queuedRun{}, invalid("An agent, subject, and actor are required.")
	}
	if in.Execution != "" && in.Execution != "auto" && in.Execution != "mine" || in.Execution == "mine" && in.RequireConfirmation {
		return queuedRun{}, invalid("Invalid run execution mode.")
	}
	if err := selectEnqueueIdentity(ctx, c, h, &in); err != nil {
		return queuedRun{}, err
	}
	if in.ActorUserID == "" || in.RequestedByUserID == "" {
		return queuedRun{}, invalid("An agent, subject, and actor are required.")
	}
	foreign := in.ResponsibleUserID != "" && in.ResponsibleUserID != in.RequestedByUserID
	agent, err := lockQueueAgent(ctx, c, in.AgentID, foreign)
	if err != nil {
		return queuedRun{}, err
	}
	if in.commentRootID != "" {
		if err := lock(ctx, c, `"ag_runs"`, in.commentRootID); err != nil {
			return queuedRun{}, err
		}
	}
	if in.ResponsibleUserID != "" {
		in.ActorUserID = in.ResponsibleUserID
		if foreign {
			in.ActorUserID = in.RequestedByUserID
			in.ConfirmedByUserID = ""
			in.Requires = cleanRequirements(in.Requires)
			if err := requireRequestInvoker(ctx, c, agent, in.RequestedByUserID); err != nil {
				return queuedRun{}, err
			}
			if in.Execution != "mine" {
				if in.ParentRunID != "" {
					return queuedRun{}, invalid("A consultation cannot wait for confirmation: name no responsible for it.")
				}
				if err := requireRequestInvoker(ctx, c, agent, in.ResponsibleUserID); err != nil {
					return queuedRun{}, err
				}
				id, err := requestConfirmation(ctx, c, in, generateID)
				return queuedRun{id: id}, err
			}
			if err := requireRunnerFor(ctx, c, h, agent, in); err != nil {
				return queuedRun{}, err
			}
		}
	}
	if in.PreferActive {
		if id, err := steer(ctx, c, h, agent, in, generateID); err != nil || id != "" {
			return queuedRun{id: id}, err
		}
	}
	run, err := queue(ctx, c, h, in, agent, generateID)
	if err == nil && in.commentExecution != "" && h != nil {
		var row object
		row, err = lookup(ctx, c, `"ag_runs"`, run.id, "Run")
		if err == nil {
			_, err = commentEligibility(ctx, c, h, row, agent, time.Now().UTC(), false)
		}
	}
	return run, err
}

func lockQueueAgent(ctx context.Context, c connection, id string, consent bool) (object, error) {
	if err := lock(ctx, c, `"ag_agents"`, id); err != nil {
		return nil, err
	}
	agent, err := lookup(ctx, c, `"ag_agents"`, id, "Agent")
	if err != nil {
		return nil, err
	}
	if agent["archived_at"] != nil || agent["deleted_at"] != nil || text(agent["type"]) == "online" {
		return nil, failure(apierror.FailedPrecondition, "AGENT_UNAVAILABLE", "This Coding Agent is unavailable.")
	}
	if text(agent["status"]) != "enabled" {
		if consent {
			return nil, failure(apierror.FailedPrecondition, "AGENT_NOT_ENABLED", "The agent is not enabled.")
		}
		return nil, failure(apierror.FailedPrecondition, "AGENT_UNAVAILABLE", "This Coding Agent is unavailable.")
	}
	return agent, nil
}

type queuedRun struct {
	id, inputID, outcome, status string
}

func queue(ctx context.Context, c connection, h *host.Host, in EnqueueInput, agent object, generateID func() (string, error)) (queuedRun, error) {
	if in.MaxAttempts <= 0 {
		in.MaxAttempts = max(1, number(agent["max_attempts"]))
	}
	now := instant()
	if in.RetryOfRunID == "" && !in.Comment {
		chain := `"comment_root_run_id" IS NULL`
		args := []any{in.AgentID, in.SubjectKind, in.SubjectID, in.ThreadScope, in.ActorUserID}
		if in.commentRootID != "" {
			chain = `"comment_root_run_id"=? AND "comment_execution"=?`
			args = append(args, in.commentRootID, in.commentExecution)
		}
		eligible := `("status" IN ('queued','dispatched') OR ("status"='running' AND "accepts_input"=TRUE))`
		if in.PreferActive || in.FreshSession {
			eligible = `"status"='queued'`
		}
		binding := subjectBinding(h, in.SubjectKind)
		columns, locking := `"id","status"`, ""
		if binding.Admit != nil || binding.SelectInputs != nil {
			columns = "*"
			if database.IsPostgres(h.DB) {
				locking = " FOR UPDATE"
			}
		}
		find := func(filter string) (object, error) {
			return one(ctx, c, `SELECT `+columns+` FROM "ag_runs" WHERE "agent_id"=? AND "subject_kind"=? AND "subject_id"=? AND "thread_scope"=? AND "actor_user_id"=? AND `+chain+` AND "cancel_requested_at" IS NULL AND `+filter+` ORDER BY CASE WHEN "status"='queued' THEN 1 ELSE 0 END,"created_at","id"`+locking, args...)
		}
		existing, err := find(eligible)
		if err == nil && existing["status"] != "queued" {
			allowed, gateErr := mayAppend(ctx, c, h, existing, agent, in, now)
			if gateErr != nil {
				return queuedRun{}, gateErr
			}
			if !allowed {
				existing, err = find(`"status"='queued'`)
			}
		}
		if err == nil {
			id := text(existing["id"])
			availability := `CASE WHEN "status"='queued' THEN NULL ELSE "available_at" END`
			args := []any{database.UTCDateTime(now), in.Priority, in.Priority}
			if in.AvailableAt != "" {
				availability = `CASE WHEN "status"='queued' AND "available_at">? THEN ? ELSE "available_at" END`
				at := nullableTime(in.AvailableAt)
				args = append(args, at, at)
			}
			if in.FreshSession {
				availability += `,"fresh_session"=TRUE`
			}
			if _, err = c.ExecContext(ctx, `UPDATE "ag_runs" SET "updated_at"=?,"priority"=CASE WHEN "status"='queued' AND "priority"<? THEN ? ELSE "priority" END,"available_at"=`+availability+`,"revision"="revision"+1 WHERE "id"=?`, append(args, id)...); err != nil {
				return queuedRun{}, err
			}
			inputID, err := insertInput(ctx, c, id, in, now, generateID)
			status, outcome := text(existing["status"]), "appended"
			if status == "queued" {
				outcome = "merged"
			}
			return queuedRun{id: id, inputID: inputID, outcome: outcome, status: status}, err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return queuedRun{}, err
		}
	}
	id, err := createRun(ctx, c, in, now, generateID)
	if err != nil {
		return queuedRun{}, err
	}
	inputID, err := insertInput(ctx, c, id, in, now, generateID)
	return queuedRun{id: id, inputID: inputID, outcome: "created", status: "queued"}, err
}

func createRun(ctx context.Context, c connection, in EnqueueInput, now string, generateID func() (string, error)) (string, error) {
	preference, err := one(ctx, c, `SELECT "runner_preference" FROM "ag_chat_preferences" WHERE "user_id"=?`, in.ActorUserID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	id, err := generateID()
	if err != nil {
		return "", err
	}
	runnerPreference := nullable(text(preference["runner_preference"]))
	_, err = c.ExecContext(ctx, `INSERT INTO "ag_runs"("id","agent_id","agent_type","runner_pin_id","tool","model_service","model","effort","status","priority","max_attempts","subject_kind","subject_id","thread_scope","actor_user_id","owner_user_id","requested_by_user_id","confirmed_by_user_id","requires","fresh_session","available_at","queue_entered_at","created_at","updated_at","parent_run_id","retry_of_run_id","runner_preference") VALUES(?,?,'runner',?,?,?,? ,?,'queued',?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, in.AgentID, nullable(in.RunnerID), nullable(in.Tool), nullable(in.ModelService), nullable(in.Model), nullable(in.Effort), in.Priority, in.MaxAttempts, in.SubjectKind, in.SubjectID, in.ThreadScope, in.ActorUserID, nullable(in.OwnerUserID), in.RequestedByUserID, nullable(in.ConfirmedByUserID), jsonValue(in.Requires), in.FreshSession, nullableTime(in.AvailableAt), database.UTCDateTime(now), database.UTCDateTime(now), database.UTCDateTime(now), nullable(in.ParentRunID), nullable(in.RetryOfRunID), runnerPreference)
	if err == nil && in.commentExecution != "" {
		_, err = c.ExecContext(ctx, `UPDATE "ag_runs" SET "comment_root_run_id"=?,"comment_execution"=?,"comment_owner_key"=? WHERE "id"=?`, first(in.commentRootID, id), in.commentExecution, in.commentOwnerKey, id)
	}
	return id, err
}
func inputPayload(in EnqueueInput, runID string) any {
	if in.commentExecution == "" {
		return in.Payload
	}
	original := obj(in.Payload)
	payload := make(object, len(original)+1)
	for key, value := range original {
		payload[key] = value
	}
	payload["commentRootRunId"] = first(in.commentRootID, runID)
	return payload
}
func insertInput(ctx context.Context, c connection, runID string, in EnqueueInput, now string, generateID func() (string, error)) (string, error) {
	id, err := generateID()
	if err != nil {
		return "", err
	}
	in.Payload = inputPayload(in, runID)
	_, err = c.ExecContext(ctx, `INSERT INTO "ag_run_inputs"("id","run_id","type","actor_kind","actor_id","actor_name","text","payload","created_at") VALUES(?,?,?,?,?,?,?,?,?)`, id, runID, in.InputType, in.InputActorKind, first(in.InputActorID, in.RequestedByUserID), in.InputActorName, in.Text, jsonValue(in.Payload), database.UTCDateTime(now))
	return id, err
}
func inputView(row object, wire bool) object {
	result := object{"id": row["id"], "type": row["type"], "actor": object{"kind": row["actor_kind"], "id": row["actor_id"], "name": row["actor_name"]}, "text": row["text"]}
	if wire {
		result["at"] = row["created_at"]
		if row["payload"] != nil {
			result["payload"] = decoded(row["payload"])
		}
	} else {
		result["payload"] = decoded(row["payload"])
		result["createdAt"] = row["created_at"]
		result["deliveredAt"] = row["delivered_at"]
		result["handledAt"] = row["handled_at"]
	}
	return result
}
func inputHistory(ctx context.Context, c connection, id string) ([]object, error) {
	rows, err := query(ctx, c, `SELECT * FROM "ag_run_inputs" WHERE "run_id"=? ORDER BY "created_at","id"`, id)
	if err != nil {
		return nil, err
	}
	for i, row := range rows {
		rows[i] = inputView(row, false)
	}
	return rows, nil
}
