package runs

import (
	"context"
	"database/sql"
	"slices"
	"time"

	"nocobase.local/server/internal/agentprotocol"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/database"
)

func quotaReset(quota object) time.Time {
	var latest time.Time
	windows, _ := quota["windows"].([]any)
	for _, raw := range windows {
		window := obj(raw)
		if window["exhausted"] != true {
			continue
		}
		reset := agentprotocol.QuotaTime(text(window["resetsAt"]))
		if reset.IsZero() {
			return time.Time{}
		}
		if reset.After(latest) {
			latest = reset
		}
	}
	return latest
}

func waitForQuota(ctx context.Context, tx *sql.Tx, binding host.SubjectBinding, run, body object, now time.Time) (object, error) {
	at := database.UTCDateTime(timestamp(now))
	quota := obj(body["quota"])
	status, increment := "failed", 0
	var available, finished any = nil, at
	out := object{}
	if reset := quotaReset(quota); reset.After(now) {
		status, increment = "queued", 1
		available, finished = database.UTCDateTime(timestamp(reset)), nil
		out["retryAt"] = timestamp(reset)
	}
	out["status"] = status
	requires := strs(run["requires"])
	if !slices.Contains(requires, "strictSession") {
		requires = append(requires, "strictSession")
	}
	reason, detail := text(body["reason"]), clean(text(body["detail"]))
	if len(detail) > 10000 {
		r := []rune(detail)
		detail = string(r[:min(len(r), 10000)])
	}
	_, err := tx.ExecContext(ctx, `UPDATE "ag_runs" SET "status"=?, "runner_pin_id"=COALESCE("runner_pin_id","runner_id"), "runner_id"=NULL, "requires"=?, "session_id"=COALESCE(?,"session_id"), "fresh_session"=FALSE, "available_at"=?, "queue_entered_at"=?, "attempt"="attempt"+?, "finished_at"=?, "lease_expires_at"=NULL, "dispatched_at"=NULL, "started_at"=NULL, "duration_ms"=NULL, "accepts_input"=FALSE, "failure_reason"=?, "failure_detail"=?, "updated_at"=?, "revision"="revision"+1 WHERE "id"=?`, status, jsonValue(requires), nullable(text(body["sessionId"])), available, at, increment, finished, reason, nullable(detail), at, run["id"])
	if err != nil {
		return nil, err
	}

	if err := endExecution(ctx, tx, run, "failed", reason, detail, timestamp(now), false); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE "ag_run_tokens" SET "revoked_at"=? WHERE "run_id"=? AND "revoked_at" IS NULL`, at, run["id"]); err != nil {
		return nil, err
	}
	if binding.OnQuotaWait != nil {
		current, err := lookup(ctx, tx, `"ag_runs"`, text(run["id"]), "Run")
		if err != nil {
			return nil, err
		}
		if err := binding.OnQuotaWait(ctx, tx, runView(current)); err != nil {
			return nil, err
		}
	}
	return out, nil
}
