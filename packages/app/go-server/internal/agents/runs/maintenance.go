package runs

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/scheduler"
)

func registerMaintenance(h *host.Host) error {
	if h.Scheduler == nil {
		return nil
	}
	ctx := context.Background()
	days, err := runSetting(h, "retentionDays", 14)
	if err != nil {
		return err
	}
	const scope = "@nocobase/app-plugin-agents"
	every := 30 * time.Second
	if value := h.Config.Setting("agents.runners.sweepIntervalMs").Value; value != nil {
		ms := parsePositive(value)
		if ms < 1 || int64(ms) > int64((1<<63-1)/time.Millisecond) {
			return fmt.Errorf("agents.runners.sweepIntervalMs must be a positive integer")
		}
		every = time.Duration(ms) * time.Millisecond
	}
	err = h.Scheduler.RegisterJob(ctx, scheduler.Job{Scope: scope, Name: "RunnersSweep", Internal: true, Every: every, Execute: func(ctx context.Context, _ scheduler.Run) (map[string]any, error) {
		return nil, sweep(ctx, h)
	}})
	if err != nil {
		return err
	}
	return h.Scheduler.RegisterJob(ctx, scheduler.Job{Scope: scope, Name: "RunDataPurge", Every: time.Hour, Visibility: "system", TitleLabel: &scheduler.Label{Namespace: scope, Key: "scheduler.runs.title"}, DescriptionLabel: &scheduler.Label{Namespace: scope, Key: "scheduler.runs.description"}, Execute: func(ctx context.Context, _ scheduler.Run) (map[string]any, error) {
		_, err := purge(ctx, h.DB, days, time.Now())
		return nil, err
	}})
}

func runSetting(h *host.Host, name string, fallback int) (int, error) {
	switch n := h.Config.Setting("agents.runs." + name).Value.(type) {
	case nil:
		return fallback, nil
	case int:
		if n >= 0 && n <= 1<<53-1 {
			return n, nil
		}
	case int64:
		if n >= 0 && n <= 1<<53-1 {
			return int(n), nil
		}
	case float64:
		if n >= 0 && n <= 1<<53-1 && float64(int(n)) == n {
			return int(n), nil
		}
	}
	return 0, fmt.Errorf("agents.runs.%s must be a non-negative integer", name)
}

func purge(ctx context.Context, db *sql.DB, days int, now time.Time) (int, error) {
	if days == 0 || days > now.Year()*366 {
		return 0, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cutoff := database.UTCDateTime(timestamp(now.AddDate(0, 0, -days)))
	purged := 0
	for purged < 2000 {
		rows, err := query(ctx, db, `SELECT r."id" FROM "ag_runs" r WHERE r."status" IN ('completed','failed','cancelled') AND r."finished_at"<?
   AND (r."runner_pin_id" IS NULL OR r."status"<>'failed') AND (EXISTS(SELECT 1 FROM "ag_run_events" e WHERE e."run_id"=r."id") OR EXISTS(SELECT 1 FROM "ag_run_briefs" b WHERE b."run_id"=r."id")) ORDER BY r."finished_at",r."id"`+pageLimit(db, "?"), cutoff, min(200, 2000-purged))
		if err != nil {
			return purged, err
		}
		if len(rows) == 0 {
			break
		}
		args := make([]any, len(rows))
		for i, row := range rows {
			args[i] = row["id"]
		}
		ids := ` WHERE "run_id" IN (` + placeholders(len(rows)) + ")"
		err = transact(ctx, db, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `DELETE FROM "ag_run_events"`+ids, args...); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `DELETE FROM "ag_run_briefs"`+ids, args...)
			return err
		})
		if err != nil {
			return purged, err
		}
		purged += len(rows)
		if len(rows) < 200 || purged >= 2000 {
			break
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return purged, ctx.Err()
		case <-timer.C:
		}
	}
	return purged, nil
}
