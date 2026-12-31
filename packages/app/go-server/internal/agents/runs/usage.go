package runs

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"nocobase.local/server/internal/agentprotocol"
	"nocobase.local/server/internal/agents/runners"
	"nocobase.local/server/internal/database"
)

func reportedUsage(value any) []any {
	reports, _ := value.([]any)
	for _, item := range reports {
		u, ok := item.(object)
		if !ok || !runners.KnownTool(text(u["tool"])) || !agentprotocol.ValidUsage(u) {
			return nil
		}
	}
	return reports
}

func addModels(execution object, reports []any) bool {
	models, _ := execution["actualModels"].([]any)
	before := len(models)
	for _, item := range reports {
		u := item.(object)
		if u["tool"] == execution["tool"] {
			if model := strings.TrimSpace(text(u["model"])); model != "" && !slices.Contains(models, any(model)) {
				models = append(models, model)
			}
		}
	}
	if len(models) == before {
		return false
	}
	execution["actualModels"] = models
	return true
}

func addEffort(execution, report object, at string) bool {
	effort, source, ok := agentprotocol.Effort(report)
	if !ok {
		return false
	}
	instant, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return false
	}
	at = timestamp(instant)
	if at < text(execution["actualEffortObservedAt"]) {
		return false
	}
	execution["actualEffortObservedAt"] = at
	if execution["actualEffort"] != effort || execution["actualEffortSource"] != source {
		history, _ := execution["effortReports"].([]any)
		execution["effortReports"] = append(history, object{"effort": effort, "source": source, "at": at})
		execution["actualEffort"], execution["actualEffortSource"], execution["actualEffortAt"] = effort, source, at
	}
	return true
}

func recordUsage(ctx context.Context, tx *sql.Tx, runID string, reports []any, at string, generateID func() (string, error)) error {
	for _, report := range reports {
		u := report.(object)
		id, err := generateID()
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO "ag_run_usage" ("id","run_id","tool","model_service","model","input_tokens","output_tokens","cache_read_tokens","cache_write_tokens","reasoning_tokens","created_at","day") VALUES (?,?,?,NULL,?,?,?,?,?,?,?,?)`, id, runID, u["tool"], u["model"], number(u["inputTokens"]), number(u["outputTokens"]), number(u["cacheReadTokens"]), number(u["cacheWriteTokens"]), number(u["reasoningTokens"]), database.UTCDateTime(at), at[:10]); err != nil {
			return err
		}
	}
	return nil
}

func salvageUsage(ctx context.Context, db *sql.DB, tx *sql.Tx, row object, at string, generateID func() (string, error)) error {
	if row["dispatched_at"] == nil {
		return nil
	}
	id := text(row["id"])
	since := database.UTCDateTime(text(row["dispatched_at"]))
	latest, err := one(ctx, tx, `SELECT "meta" FROM "ag_run_events" WHERE "run_id"=? AND "type"='usage' AND "created_at">=? AND NOT EXISTS (SELECT 1 FROM "ag_run_usage" WHERE "run_id"=? AND "created_at">=?) ORDER BY "seq" DESC`+pageLimit(db, "1"), id, since, id, since)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return recordUsage(ctx, tx, id, reportedUsage(obj(latest["meta"])["usage"]), at, generateID)
}
