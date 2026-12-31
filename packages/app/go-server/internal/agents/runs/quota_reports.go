package runs

import (
	"context"
	"database/sql"
	"slices"

	"nocobase.local/server/internal/agentprotocol"
	"nocobase.local/server/internal/database"
)

func mergeQuota(batch *agentprotocol.QuotaReport, tool string, value any) {
	report, ok := agentprotocol.ParseQuota(value)
	if !ok {
		return
	}
	if tool == "codex" && report.ReplacesUsage && !slices.ContainsFunc(report.Windows, func(w agentprotocol.QuotaWindow) bool { return w.Scope != "tool" || w.Target != "" || w.Exhausted }) {
		batch.ReplacesUsage = true
		batch.Windows = slices.DeleteFunc(batch.Windows, func(w agentprotocol.QuotaWindow) bool { return w.Scope == "tool" && !w.Exhausted })
	}
	for _, w := range report.Windows {
		i := slices.IndexFunc(batch.Windows, func(old agentprotocol.QuotaWindow) bool {
			return old.Scope == w.Scope && old.Target == w.Target && old.Window == w.Window
		})
		if i < 0 {
			batch.Windows = append(batch.Windows, w)
		} else {
			batch.Windows[i] = w
		}
	}
}

// A repeated terminal observation must not restore a mark cleared by the owner.
func newFailureQuota(ctx context.Context, db *sql.DB, tx *sql.Tx, id string, report agentprotocol.QuotaReport) (agentprotocol.QuotaReport, error) {
	report.ReplacesUsage = false
	query := `SELECT meta FROM ag_run_events WHERE run_id=? AND meta IS NOT NULL`
	if database.IsPostgres(db) {
		query += ` AND meta::jsonb->'quota'->'windows' IS NOT NULL`
	}
	rows, err := tx.QueryContext(ctx, query, id)
	if err != nil {
		return report, err
	}
	defer rows.Close()
	for rows.Next() {
		var meta string
		if err := rows.Scan(&meta); err != nil {
			return report, err
		}
		old, ok := agentprotocol.ParseQuota(obj(meta)["quota"])
		if !ok {
			continue
		}
		report.Windows = slices.DeleteFunc(report.Windows, func(w agentprotocol.QuotaWindow) bool {
			return slices.ContainsFunc(old.Windows, func(v agentprotocol.QuotaWindow) bool {
				return w.Scope == v.Scope && w.Target == v.Target && w.Window == v.Window && w.Exhausted == v.Exhausted && equalQuotaValue(w.ResetsAt, v.ResetsAt) && equalQuotaValue(w.UsedPercent, v.UsedPercent)
			})
		})
		if len(report.Windows) == 0 {
			break
		}
	}
	return report, rows.Err()
}
func equalQuotaValue[T comparable](a, b *T) bool { return a == b || a != nil && b != nil && *a == *b }
