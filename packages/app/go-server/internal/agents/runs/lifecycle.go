package runs

import (
	"context"
	"database/sql"
	"errors"
	"nocobase.local/server/internal/agentprotocol"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/runners"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/database"
	"slices"
	"strings"
	"time"
)

const startTimeout = 5 * time.Minute
const leaseDuration = 45 * time.Second

type workKind struct {
	redactions             *reportRedactions
	table, events, foreign string
	run                    bool
	retryBase              time.Duration
}

var runWork = workKind{table: `"ag_runs"`, events: `"ag_run_events"`, foreign: `"run_id"`, run: true, retryBase: 30 * time.Second}
var jobWork = workKind{table: `"ag_jobs"`, events: `"ag_job_events"`, foreign: `"job_id"`, retryBase: 15 * time.Second}

func terminal(status string) bool {
	return status == "completed" || status == "failed" || status == "cancelled"
}

func (k workKind) held(ctx context.Context, tx connection, id, runnerID string, statusOnly bool) (map[string]any, error) {
	row, err := one(ctx, tx, "SELECT * FROM "+k.table+` WHERE "id"=?`, id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	kind := "job"
	if k.run {
		kind = "run"
	}
	if row != nil && text(row["runner_id"]) == runnerID {
		if active(text(row["status"])) || (statusOnly && terminal(text(row["status"]))) {
			return row, nil
		}
		return nil, apierror.New(apierror.Options{Status: apierror.FailedPrecondition, Domain: "agents", Reason: "RUN_NOT_ACTIVE", Message: "The " + kind + " is " + text(row["status"]) + ".", Metadata: object{"status": row["status"]}})
	}
	everHeld := has(array(row["held_by"]), runnerID)
	if row != nil && k.run {
		_, err := one(ctx, tx, `SELECT "id" FROM "ag_run_tokens" WHERE "run_id"=? AND "runner_id"=?`, id, runnerID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		everHeld = err == nil
	}
	if everHeld {
		return nil, apierror.New(apierror.Options{Status: apierror.Aborted, Domain: "agents", Reason: "LEASE_LOST", Message: "This runner no longer holds the " + kind + "; stop it.", Metadata: object{"status": row["status"]}})
	}
	return nil, failure(apierror.PermissionDenied, "RUN_NOT_OWNED", "This runner does not hold the "+kind+".")
}

func deliver(ctx context.Context, tx *sql.Tx, h *host.Host, run object, at string, onlyOnArrival bool) ([]object, error) {
	batch, _, err := pendingFor(ctx, tx, h, run, nil, nil)
	if err != nil {
		return nil, err
	}
	if err := batch.settle(ctx, tx, run, at, true); err != nil {
		return nil, err
	}
	if onlyOnArrival && len(batch.fresh) == 0 {
		return nil, nil
	}
	return batch.kept, nil
}

func (k workKind) report(ctx context.Context, h *host.Host, runnerID, id, operation string, body map[string]any, generators ...func() (string, error)) (out map[string]any, err error) {
	db := h.DB
	generateID := runIDGenerator(generators...)
	var notifyRunner bool
	if k.run && operation == "events" {
		if live, err := k.preview(ctx, h, runnerID, id, body); err != nil || live != nil {
			return live, err
		}
	}
	var availability runners.AvailabilityEvents
	err = transact(ctx, db, func(tx *sql.Tx) error {
		if err := lockWork(ctx, tx, k.table, id); err != nil {
			return err
		}
		row, err := k.held(ctx, tx, id, runnerID, operation == "status")
		if err != nil {
			return err
		}
		if err := checkAttempt(body, row); err != nil {
			return err
		}
		status := text(row["status"])
		cancelRequested := row["cancel_requested_at"] != nil
		now := time.Now().UTC()
		at := timestamp(now)
		switch operation {
		case "start", "lease", "status":
			if operation == "start" && status == "dispatched" && !cancelRequested {
				if k.run {
					if _, err = tx.ExecContext(ctx, `UPDATE "ag_runs" SET "status"='running',"started_at"=?,"last_activity_at"=?,"work_dir"=?,"accepts_input"=?,"session_id"=COALESCE(?,"session_id"),"updated_at"=?,"revision"="revision"+1 WHERE "id"=?`, database.UTCDateTime(at), database.UTCDateTime(at), body["workDir"], truth(body["acceptsInput"]), nullable(text(body["sessionId"])), database.UTCDateTime(at), id); err != nil {
						return err
					}
				} else if _, err = tx.ExecContext(ctx, `UPDATE "ag_jobs" SET "status"='running',"started_at"=?,"last_activity_at"=?,"work_dir"=?,"updated_at"=? WHERE "id"=?`, database.UTCDateTime(at), database.UTCDateTime(at), body["workDir"], database.UTCDateTime(at), id); err != nil {
					return err
				}
				status = "running"
				row["status"], row["accepts_input"], row["started_at"] = status, truth(body["acceptsInput"]), at
			}
			lease := row["lease_expires_at"]
			if operation != "status" {
				lease = timestamp(now.Add(leaseDuration))
				if k.run && status == "dispatched" && operation == "lease" {
					started, err := time.Parse(time.RFC3339Nano, text(row["dispatched_at"]))
					if err != nil {
						return err
					}
					lease = timestamp(started.Add(startTimeout))
				}
				if k.run {
					_, err = tx.ExecContext(ctx, `UPDATE "ag_runs" SET "lease_expires_at"=?,"updated_at"=? WHERE "id"=?`, nullableTime(text(lease)), database.UTCDateTime(at), id)
				} else {
					_, err = tx.ExecContext(ctx, `UPDATE "ag_jobs" SET "lease_expires_at"=?,"last_activity_at"=?,"updated_at"=? WHERE "id"=?`, nullableTime(text(lease)), database.UTCDateTime(at), database.UTCDateTime(at), id)
				}
				if err != nil {
					return err
				}
			}
			out = map[string]any{"leaseExpiresAt": lease, "cancelRequested": cancelRequested}
			if operation != "lease" || !k.run {
				out["status"] = status
			}
			if k.run {
				pending := []map[string]any{}
				if active(status) {
					pending, err = deliver(ctx, tx, h, row, at, false)
					if err != nil {
						return err
					}
				}
				out["inputs"] = pending
			}
		case "events":
			events, ok := body["events"].([]any)
			if !ok {
				return invalid("events must be an array.")
			}
			var quota agentprotocol.QuotaReport
			accepted, duplicates, err := k.appendEvents(ctx, db, tx, row, events, at, generateID, &quota)
			if err != nil {
				return err
			}
			if len(quota.Windows) > 0 {
				notifyRunner, err = availability.RecordAvailability(ctx, tx, h, runnerID, row, quota, false, now)
				if err != nil {
					return err
				}
			}
			out = map[string]any{"accepted": accepted, "duplicates": duplicates, "cancelRequested": cancelRequested}
			if k.run {
				if err = handleInputs(ctx, tx, id, body["handledInputIds"], at); err != nil {
					return err
				}
				pending, err := deliver(ctx, tx, h, row, at, true)
				if err != nil {
					return err
				}
				if len(pending) > 0 {
					out["inputs"] = pending
				}
			}
			_, err = tx.ExecContext(ctx, "UPDATE "+k.table+` SET "last_activity_at"=?,"updated_at"=? WHERE "id"=?`, database.UTCDateTime(at), database.UTCDateTime(at), id)
			return err
		case "complete", "fail", "cancelAck":
			target, reason := "completed", ""
			if operation == "fail" {
				target, reason = "failed", text(body["reason"])
				if reason == "" {
					return invalid("reason is required.")
				}
			}
			if operation == "cancelAck" || operation == "fail" && cancelRequested {
				target, reason = "cancelled", "cancelled"
			}
			if k.run {
				if operation == "complete" {
					_, summaryOK := body["summary"].(string)
					_, inputsOK := body["handledInputIds"].([]any)
					if !summaryOK || !inputsOK {
						return invalid("summary and handledInputIds are required.")
					}
					if status != "running" {
						return failure(apierror.FailedPrecondition, "RUN_NOT_ACTIVE", "Only a running run can complete.")
					}
				}
				if operation != "fail" || body["reason"] != "runnerUpgrade" {
					if err = handleInputs(ctx, tx, id, body["handledInputIds"], at); err != nil {
						return err
					}
				}
				if operation == "complete" {
					batch, _, err := pendingFor(ctx, tx, h, row, nil, nil)
					if err != nil {
						return err
					}
					if err := batch.settle(ctx, tx, row, at, false); err != nil {
						return err
					}
					pending := batch.kept
					if len(pending) > 0 {
						ids := make([]string, len(pending))
						for i, input := range pending {
							ids[i] = text(input["id"])
						}
						return apierror.New(apierror.Options{Status: apierror.FailedPrecondition, Domain: "agents", Reason: "RUN_INPUT_PENDING", Message: "The run has input it has not handled; handle it before completing.", Metadata: object{"inputIds": ids, "inputs": pending}})
					}
				}
				if err = recordRepos(ctx, db, tx, id, body["repos"], at, generateID); err != nil {
					return err
				}
				if session := text(body["sessionId"]); session != "" {
					if err = rememberSession(ctx, db, tx, row, session, operation == "fail" && body["reason"] == "contextOverflow", at, generateID); err != nil {
						return err
					}
				}
				if usage, ok := body["usage"]; ok {
					reports := reportedUsage(usage)
					if reports == nil {
						return invalid("Invalid usage report.")
					}
					if err = recordUsage(ctx, tx, id, reports, at, generateID); err != nil {
						return err
					}
					history := array(row["execution_history"])
					if len(history) > 0 && addModels(obj(history[len(history)-1]), reports) {
						row["execution_history"] = jsonValue(history)
					}
				}
				if operation == "fail" && (reason == "toolQuota" || reason == "modelUnavailable") {
					var quota agentprotocol.QuotaReport
					if reason == "toolQuota" && body["quota"] != nil {
						parsed, ok := agentprotocol.ParseQuota(body["quota"])
						if !ok {
							return invalid("Invalid quota report.")
						}
						history := array(row["execution_history"])
						if len(history) > 0 {
							obj(history[len(history)-1])["quota"] = parsed
							row["execution_history"] = jsonValue(history)
						}
						quota, err = newFailureQuota(ctx, db, tx, id, parsed)
						if err != nil {
							return err
						}
					}
					notifyRunner, err = availability.RecordAvailability(ctx, tx, h, runnerID, row, quota, reason == "modelUnavailable", now)
					if err != nil {
						return err
					}
				}
				binding := subjectBinding(h, text(row["subject_kind"]))
				if binding.QuotaWait && (reason == "toolQuota" || reason == "sessionUnavailable" && row["runner_pin_id"] != nil) {
					out, err = waitForQuota(ctx, tx, binding, row, body, now)
					return err
				}
				summary := `COALESCE(?,"summary")`
				if database.IsOracle(db) {
					summary = `COALESCE(TO_CLOB(?),"summary")`
				}
				if _, err = tx.ExecContext(ctx, `UPDATE "ag_runs" SET "summary"=`+summary+`,"session_id"=COALESCE(?,"session_id") WHERE "id"=?`, body["summary"], nullable(text(body["sessionId"])), id); err != nil {
					return err
				}
			} else if operation == "complete" {
				result := obj(body["result"])
				if text(result["kind"]) != text(row["executor"]) {
					return invalid("The job result must match its executor.")
				}
				if _, err = tx.ExecContext(ctx, `UPDATE "ag_jobs" SET "result"=?,"exit_code"=?,"sha"=? WHERE "id"=?`, jsonValue(result), result["exitCode"], result["sha"], id); err != nil {
					return err
				}
			} else if _, err = tx.ExecContext(ctx, `UPDATE "ag_jobs" SET "exit_code"=?,"sha"=? WHERE "id"=?`, body["exitCode"], body["sha"], id); err != nil {
				return err
			}
			out, err = k.finish(ctx, tx, row, target, reason, clean(text(body["detail"])), now, false)
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil && notifyRunner {
		runners.NotifyChanged(ctx, h, runnerID)
		availability.Emit(h.Events)
	}
	if err == nil && out["status"] == "queued" {
		notifyQueue(h, text(out["retryAt"]))
	}
	return
}

// Serialize with other writers before reading mutable lease state, including on SQLite.
func lockWork(ctx context.Context, tx *sql.Tx, table, id string) error {
	_, err := tx.ExecContext(ctx, "UPDATE "+table+` SET "updated_at"="updated_at" WHERE "id"=?`, id)
	return err
}

func (k workKind) appendEvents(ctx context.Context, db *sql.DB, tx *sql.Tx, row object, events []any, at string, generateID func() (string, error), quota *agentprotocol.QuotaReport) (int, int, error) {
	id := text(row["id"])
	if len(events) > 1000 {
		return 0, 0, invalid("Too many events.")
	}
	conflict := ` ON CONFLICT(` + k.foreign + `,"seq") DO NOTHING`
	switch {
	case database.IsMySQL(db):
		conflict = ` ON DUPLICATE KEY UPDATE "id"="id"`
	case database.IsOracle(db):
		// The parent work row is locked before existing sequences are read.
		conflict = ""
	}
	if len(events) == 0 {
		return 0, 0, nil
	}
	args := make([]any, 1, len(events)+1)
	args[0] = id
	for _, value := range events {
		args = append(args, number(obj(value)["seq"]))
	}
	stored, err := query(ctx, tx, `SELECT "seq" FROM `+k.events+" WHERE "+k.foreign+`=? AND "seq" IN (`+placeholders(len(events))+")", args...)
	if err != nil {
		return 0, 0, err
	}
	seen := make(map[int]bool, len(stored))
	for _, event := range stored {
		seen[number(event["seq"])] = true
	}
	var history []any
	changedHistory := false
	accepted, duplicates := 0, 0
	for _, value := range events {
		event := obj(value)
		seq := number(event["seq"])
		typ := text(event["type"])
		if seq < 1 || typ == "" || text(event["at"]) == "" {
			return 0, 0, invalid("Each event requires a sequence, timestamp and type.")
		}
		meta := obj(event["meta"])
		output := obj(meta["output"])
		if k.run && (text(output["phase"]) == "delta" || (text(output["phase"]) == "end" && event["content"] == nil)) {
			continue
		}
		if seen[seq] {
			duplicates++
			continue
		}
		seen[seq] = true
		eventID, err := generateID()
		if err != nil {
			return 0, 0, err
		}
		var result sql.Result
		if k.run {
			result, err = tx.ExecContext(ctx, `INSERT INTO "ag_run_events" ("id","run_id","seq","at","type","tool","content","input","output","meta","truncated","created_at") VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`+conflict, eventID, id, seq, database.UTCDateTime(text(event["at"])), typ, event["tool"], cleanValue(event["content"]), optionalJSON(event["input"]), cleanValue(event["output"]), optionalJSON(event["meta"]), truth(event["truncated"]), database.UTCDateTime(at))
		} else {
			result, err = tx.ExecContext(ctx, `INSERT INTO "ag_job_events" ("id","job_id","seq","at","type","stream","phase","content","meta","truncated","created_at") VALUES (?,?,?,?,?,?,?,?,?,?,?)`+conflict, eventID, id, seq, database.UTCDateTime(text(event["at"])), typ, event["stream"], event["phase"], cleanValue(event["content"]), optionalJSON(event["meta"]), truth(event["truncated"]), database.UTCDateTime(at))
		}
		if err != nil {
			return 0, 0, err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return 0, 0, err
		}
		if changed == 0 {
			duplicates++
			continue
		}
		accepted++
		if k.run && meta["quota"] != nil {
			mergeQuota(quota, text(row["tool"]), meta["quota"])
		}
		if k.run && (typ == "usage" || typ == "status" && event["tool"] == row["tool"] && meta["execution"] != nil) {
			if history == nil {
				history = array(row["execution_history"])
			}
			if len(history) > 0 {
				latest := obj(history[len(history)-1])
				if typ == "usage" {
					changedHistory = addModels(latest, reportedUsage(meta["usage"])) || changedHistory
				} else {
					changedHistory = addEffort(latest, obj(meta["execution"]), text(event["at"])) || changedHistory
				}
			}
		}
	}
	if changedHistory {
		_, err = tx.ExecContext(ctx, `UPDATE "ag_runs" SET "execution_history"=? WHERE "id"=?`, jsonValue(history), id)
	}
	return accepted, duplicates, err
}

func handleInputs(ctx context.Context, tx *sql.Tx, id string, value any, at string) error {
	for _, inputID := range strs(value) {
		if _, err := tx.ExecContext(ctx, `UPDATE "ag_run_inputs" SET "handled_at"=? WHERE "run_id"=? AND "id"=? AND "handled_at" IS NULL`, database.UTCDateTime(at), id, inputID); err != nil {
			return err
		}
	}
	return nil
}

func rememberSession(ctx context.Context, db *sql.DB, tx *sql.Tx, row object, session string, poisoned bool, at string, generateID func() (string, error)) error {
	conflict := ` ON CONFLICT("agent_id","runner_id","subject_kind","subject_id","thread_scope") DO UPDATE SET "session_id"=excluded."session_id","work_dir"=excluded."work_dir","fingerprint"=excluded."fingerprint","poisoned"=excluded."poisoned","updated_at"=excluded."updated_at"`
	switch {
	case database.IsMySQL(db):
		conflict = ` ON DUPLICATE KEY UPDATE "session_id"=VALUES("session_id"),"work_dir"=VALUES("work_dir"),"fingerprint"=VALUES("fingerprint"),"poisoned"=VALUES("poisoned"),"updated_at"=VALUES("updated_at")`
	case database.IsOracle(db):
		conflict = ""
	}
	var sessionRowID string
	err := tx.QueryRowContext(ctx, `SELECT "id" FROM "ag_sessions" WHERE "agent_id"=? AND "runner_id"=? AND "subject_kind"=? AND "subject_id"=? AND "thread_scope"=?`, row["agent_id"], row["runner_id"], row["subject_kind"], row["subject_id"], row["thread_scope"]).Scan(&sessionRowID)
	if err == nil && database.IsOracle(db) {
		_, err = tx.ExecContext(ctx, `UPDATE "ag_sessions" SET "session_id"=?,"work_dir"=?,"fingerprint"=?,"poisoned"=?,"updated_at"=? WHERE "id"=?`, session, row["work_dir"], row["payload_fingerprint"], poisoned, database.UTCDateTime(at), sessionRowID)
		return err
	}
	if errors.Is(err, sql.ErrNoRows) {
		sessionRowID, err = generateID()
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO "ag_sessions"("id","agent_id","runner_id","subject_kind","subject_id","thread_scope","session_id","work_dir","fingerprint","poisoned","updated_at") VALUES(?,?,?,?,?,?,?,?,?,?,?)`+conflict, sessionRowID, row["agent_id"], row["runner_id"], row["subject_kind"], row["subject_id"], row["thread_scope"], session, row["work_dir"], row["payload_fingerprint"], poisoned, database.UTCDateTime(at))
	return err
}

func recordRepos(ctx context.Context, db *sql.DB, tx *sql.Tx, id string, value any, at string, generateID func() (string, error)) error {
	conflict := ` ON CONFLICT("run_id","url") DO UPDATE SET "branch"=excluded."branch","pushed"=excluded."pushed","head_sha"=excluded."head_sha","failure_reason"=excluded."failure_reason","failure_detail"=excluded."failure_detail","updated_at"=excluded."updated_at"`
	if database.IsMySQL(db) {
		conflict = ` ON DUPLICATE KEY UPDATE "branch"=VALUES("branch"),"pushed"=VALUES("pushed"),"head_sha"=VALUES("head_sha"),"failure_reason"=VALUES("failure_reason"),"failure_detail"=VALUES("failure_detail"),"updated_at"=VALUES("updated_at")`
	} else if database.IsOracle(db) {
		conflict = ""
	}
	reports, _ := value.([]any)
	for _, entry := range reports {
		repo := obj(entry)
		url := text(repo["url"])
		if url == "" {
			return invalid("Each repository requires a URL.")
		}
		failure := obj(repo["failure"])
		var repoID string
		err := tx.QueryRowContext(ctx, `SELECT "id" FROM "ag_run_repos" WHERE "run_id"=? AND "url"=?`, id, url).Scan(&repoID)
		if err == nil && database.IsOracle(db) {
			if _, err = tx.ExecContext(ctx, `UPDATE "ag_run_repos" SET "branch"=?,"pushed"=?,"head_sha"=?,"failure_reason"=?,"failure_detail"=?,"updated_at"=? WHERE "id"=?`, repo["branch"], truth(repo["pushed"]), repo["headSha"], failure["reason"], nullable(clean(text(failure["message"]))), database.UTCDateTime(at), repoID); err != nil {
				return err
			}
			continue
		}
		if errors.Is(err, sql.ErrNoRows) {
			repoID, err = generateID()
		}
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO "ag_run_repos"("id","run_id","url","branch","pushed","head_sha","failure_reason","failure_detail","updated_at") VALUES(?,?,?,?,?,?,?,?,?)`+conflict, repoID, id, url, repo["branch"], truth(repo["pushed"]), repo["headSha"], failure["reason"], nullable(clean(text(failure["message"]))), database.UTCDateTime(at)); err != nil {
			return err
		}
	}
	return nil
}

var retryableFailures = []string{"runnerOffline", "runnerOfflineBeforeStart", "policyRefused", "leaseExpired", "startTimeout", "cliUnavailable", "toolNetwork", "toolRateLimit", "prepareNetwork", "workspaceBusy", "runnerUpgrade", "repoAccessUnavailable"}

var retryableJobFailures = []string{"runnerOffline", "policyRefused", "leaseExpired", "startTimeout", "checkoutFailed"}

func (k workKind) finish(ctx context.Context, tx *sql.Tx, row map[string]any, target, reason, detail string, now time.Time, swept bool) (map[string]any, error) {
	at := timestamp(now)
	id := text(row["id"])
	preStart := k.run && swept && row["status"] == "dispatched" && row["started_at"] == nil && (reason == "startTimeout" || reason == "runnerOfflineBeforeStart")
	var delay time.Duration
	var retry bool
	failures := retryableFailures
	if !k.run {
		failures = retryableJobFailures
		if row["cancel_requested_at"] != nil && slices.Contains(failures, reason) {
			target, reason = "cancelled", "cancelled"
		}
	}
	if target == "failed" && row["status"] != "queued" && slices.Contains(failures, reason) {
		delay, retry = k.retryDelay(row, reason, preStart, now)
		if preStart && !retry {
			reason, detail = "startTimeout", "The runtime did not receive the run in 10 consecutive pre-start attempts."
		}
	}
	if k.run {
		if _, err := tx.ExecContext(ctx, `UPDATE "ag_run_tokens" SET "revoked_at"=? WHERE "run_id"=? AND "revoked_at" IS NULL`, database.UTCDateTime(at), id); err != nil {
			return nil, err
		}
		if err := endExecution(ctx, tx, row, target, reason, detail, at, preStart); err != nil {
			return nil, err
		}
	}
	if retry {
		retryAt := timestamp(now.Add(delay))
		extras := ""
		if k.run {
			extras = `, "accepts_input"=FALSE, "queue_entered_at"=?, "duration_ms"=NULL, "team_only_variables"=NULL, "git_credential_urls"=NULL, "failure_params"=NULL, "revision"="revision"+1`
			if _, err := tx.ExecContext(ctx, `UPDATE "ag_run_inputs" SET "delivered_at"=NULL WHERE "run_id"=? AND "handled_at" IS NULL`, id); err != nil {
				return nil, err
			}
		}
		args := []any{database.UTCDateTime(retryAt), nullable(reason), nullable(detail), database.UTCDateTime(at)}
		if delay == 0 {
			args[0] = nil
		}
		if k.run {
			args = append(args, database.UTCDateTime(at))
		}
		args = append(args, id)
		_, err := tx.ExecContext(ctx, "UPDATE "+k.table+` SET "status"='queued',"attempt"="attempt"+1,"runner_id"=NULL,"lease_expires_at"=NULL,"available_at"=?,"dispatched_at"=NULL,"started_at"=NULL,"claim_failures"=0,"failure_reason"=?,"failure_detail"=?,"updated_at"=?`+extras+` WHERE "id"=?`, args...)
		return map[string]any{"status": "queued", "retryAt": retryAt}, err
	}
	extras := ""
	args := []any{target, database.UTCDateTime(at), nullable(reason), nullable(detail), database.UTCDateTime(at)}
	if k.run {
		extras = `, "accepts_input"=FALSE, "duration_ms"=?, "revision"="revision"+1`
		if reason != "repoAccessDenied" && reason != "repoAccessUnavailable" {
			extras += `, "failure_params"=NULL`
		}
		var duration any
		if row["started_at"] != nil {
			start, err := time.Parse(time.RFC3339Nano, text(row["started_at"]))
			if err != nil {
				return nil, err
			}
			duration = max(0, now.UnixMilli()-start.UnixMilli())
		}
		args = append(args, duration)
	}
	_, err := tx.ExecContext(ctx, "UPDATE "+k.table+` SET "status"=?,"lease_expires_at"=NULL,"available_at"=NULL,"finished_at"=?,"failure_reason"=?,"failure_detail"=?,"updated_at"=?`+extras+` WHERE "id"=?`, append(args, id)...)
	return map[string]any{"status": target}, err
}

func (k workKind) retryDelay(row object, reason string, preStart bool, now time.Time) (time.Duration, bool) {
	attempt := number(row["attempt"])
	if k.run {
		if reason == "runnerUpgrade" {
			return 0, true
		}
		streak := 0
		since := text(row["dispatched_at"])
		history := array(row["execution_history"])
		for i := len(history) - 1; i >= 0; i-- {
			entry := obj(history[i])
			if entry["finishedAt"] == nil {
				continue
			}
			failure := text(entry["failureReason"])
			interrupted := entry["failureSource"] == "sweeper" && (failure == "startTimeout" || failure == "runnerOfflineBeforeStart")
			if preStart || reason == "workspaceBusy" {
				if preStart && !interrupted || !preStart && failure != "workspaceBusy" {
					break
				}
				streak++
				since = text(entry["dispatchedAt"])
			} else if interrupted || failure == "workspaceBusy" || failure == "runnerUpgrade" || failure == "toolQuota" {
				attempt--
			}
		}
		if preStart {
			return 0, streak+1 < 10
		}
		if reason == "workspaceBusy" {
			start, err := time.Parse(time.RFC3339Nano, since)
			return 30 * time.Second << min(streak, 2), err != nil || now.Sub(start) < 6*time.Hour
		}
	}
	if attempt >= number(row["max_attempts"]) {
		return 0, false
	}
	if reason == "runnerOffline" || reason == "leaseExpired" {
		return 0, true
	}
	limit := 10 * time.Minute
	if !k.run {
		limit = 5 * time.Minute
	}
	return min(k.retryBase<<min(max(0, attempt-1), 20), limit), true
}

func endExecution(ctx context.Context, tx *sql.Tx, row map[string]any, status, reason, detail, at string, preStart bool) error {
	execution, _ := decoded(row["execution_history"]).([]any)
	if len(execution) == 0 {
		return nil
	}
	latest := obj(execution[len(execution)-1])
	if latest == nil || latest["finishedAt"] != nil {
		return nil
	}
	if preStart {
		latest["failureSource"] = "sweeper"
	}
	latest["status"] = status
	latest["finishedAt"] = at
	latest["failureReason"] = nullable(reason)
	latest["failureDetail"] = nullable(detail)
	_, err := tx.ExecContext(ctx, `UPDATE "ag_runs" SET "execution_history"=? WHERE "id"=?`, jsonValue(execution), row["id"])
	return err
}

func clean(s string) string { return strings.ReplaceAll(s, "\x00", "") }
func cleanValue(value any) any {
	if s, ok := value.(string); ok {
		return clean(s)
	}
	return value
}
