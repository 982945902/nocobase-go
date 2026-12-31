package runners

import (
	"context"
	"database/sql"
	"slices"
	"time"

	"nocobase.local/server/internal/agentprotocol"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/database"
)

type observedQuota struct {
	usage, marks    []any
	changed, notify bool
	changes         *AvailabilityEvents
}

func (q *observedQuota) merge(tool, model string, report agentprotocol.QuotaReport, now time.Time) {
	if tool == "codex" && report.ReplacesUsage {
		size := len(q.usage)
		q.usage = slices.DeleteFunc(q.usage, func(v any) bool {
			u := mapping(v)
			return u["tool"] == tool && u["scope"] == "tool" && u["target"] == "" && !slices.ContainsFunc(report.Windows, func(w agentprotocol.QuotaWindow) bool { return u["window"] == w.Window })
		})
		if size != len(q.usage) {
			q.changed, q.notify = true, true
		}
	}
	model = normalizeModel(tool, model)
	for _, window := range report.Windows {
		scope, target := window.Scope, window.Target
		if tool == "claude" && model == "" && scope == "model" {
			scope = "tool"
		}
		if scope == "tool" {
			target = ""
		} else if scope == "model" {
			target = normalizeModel(tool, target)
		}
		if !matchesQuotaTarget(tool, model, scope, target) || (tool == "pi" || tool == "opencode") && scope != "provider" {
			continue
		}
		same := func(v object) bool { return v["tool"] == tool && v["scope"] == scope && v["window"] == window.Window }
		i := slices.IndexFunc(q.usage, func(v any) bool { u := mapping(v); return same(u) && u["target"] == target })
		var previous object
		if i >= 0 {
			previous = mapping(q.usage[i])
		}
		var reset, percent any
		if window.ResetsAt != nil {
			reset = *window.ResetsAt
		}
		if window.UsedPercent != nil {
			percent = *window.UsedPercent
		}
		if previous == nil || previous["resetsAt"] != reset || previous["exhausted"] != window.Exhausted || previous["usedPercent"] != percent {
			sample := object{"tool": tool, "scope": scope, "target": target, "window": window.Window, "resetsAt": reset, "exhausted": window.Exhausted, "observedAt": timestamp(now)}
			if percent != nil {
				sample["usedPercent"] = percent
			}
			if i < 0 {
				q.usage = append(q.usage, sample)
			} else {
				q.usage[i] = sample
			}
			q.changed = true
		}
		j := slices.IndexFunc(q.marks, func(v any) bool {
			m := mapping(v)
			return m["reason"] == "toolQuota" && same(m) && m["model"] == target
		})
		if !window.Exhausted {
			if j >= 0 {
				if q.changes != nil {
					q.changes.cleared = append(q.changes.cleared, mapping(q.marks[j]))
				}
				q.marks = slices.Delete(q.marks, j, j+1)
				q.changed, q.notify = true, true
			}
			continue
		}
		if j >= 0 && mapping(q.marks[j])["resetsAt"] == reset && (reset == nil || agentprotocol.QuotaTime(text(reset)).After(now)) {
			continue
		}
		mark := object{"reason": "toolQuota", "tool": tool, "scope": scope, "model": target, "window": window.Window, "resetsAt": reset, "at": timestamp(now), "reported": []string{}}
		if j < 0 {
			if q.changes != nil {
				q.changes.fresh = append(q.changes.fresh, mark)
			}
			q.marks = append(q.marks, mark)
		} else {
			if q.changes != nil {
				if prev := text(mapping(q.marks[j])["resetsAt"]); prev != "" && !agentprotocol.QuotaTime(prev).After(now) {
					q.changes.fresh = append(q.changes.fresh, mark)
				}
			}
			q.marks[j] = mark
		}
		q.changed, q.notify = true, true
	}
}

func (changes *AvailabilityEvents) RecordAvailability(ctx context.Context, tx *sql.Tx, h *host.Host, id string, run object, quota agentprotocol.QuotaReport, unavailable bool, now time.Time) (bool, error) {
	tool, model := text(run["tool"]), text(run["model"])
	if tool == "" || len(quota.Windows) == 0 && (!unavailable || model == "") {
		return false, nil
	}
	query := `SELECT unavailable_models,quota_usage,quota_limits,quota_revision`
	if unavailable {
		query += ",tools"
	}
	query += ` FROM ag_runners WHERE id=?`
	if database.IsPostgres(h.DB) {
		query += " FOR UPDATE"
	}
	var marks, usage, limits, tools sql.NullString
	var revision int64
	targets := []any{&marks, &usage, &limits, &revision}
	if unavailable {
		targets = append(targets, &tools)
	}
	if err := tx.QueryRowContext(ctx, query, id).Scan(targets...); err != nil {
		return false, err
	}
	q := observedQuota{marks: array(decoded(marks)), usage: array(decoded(usage))}
	if h.Events.Listening("notice") || h.Events.Listening("notice.cleared") {
		q.changes = changes
	}
	if unavailable {
		model = normalizeModel(tool, model)
		q.marks = slices.DeleteFunc(q.marks, func(v any) bool {
			m := mapping(v)
			return m["reason"] != "toolQuota" && m["tool"] == tool && m["model"] == model
		})
		q.marks = append(q.marks, object{"tool": tool, "model": model, "at": timestamp(now), "reported": modelIDs(array(decoded(tools)), tool)})
		q.changed, q.notify = true, true
	} else {
		q.merge(tool, model, quota, now)
	}
	if !q.changed {
		return false, nil
	}
	var res sql.Result
	var err error
	if unavailable {
		res, err = tx.ExecContext(ctx, `UPDATE ag_runners SET unavailable_models=?,updated_at=?,quota_revision=quota_revision+1 WHERE id=? AND quota_revision=?`, jsonValue(q.marks), database.UTCDateTime(timestamp(now)), id, revision)
	} else {
		res, err = tx.ExecContext(ctx, `UPDATE ag_runners SET unavailable_models=?,quota_usage=?,quota_revision=quota_revision+1 WHERE id=? AND quota_revision=?`, jsonValue(q.marks), jsonValue(q.usage), id, revision)
	}
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n != 1 {
		return false, fail(apierror.Aborted, "REVISION_CONFLICT", "Quota changed; report again.")
	}
	if len(changes.fresh)+len(changes.cleared) > 0 {
		if err := changes.prepare(ctx, tx, h.Events, id, run, now); err != nil {
			return false, err
		}
	}
	return q.notify || mapping(decoded(limits))[tool] != nil, nil
}
