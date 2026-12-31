package runs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/inapp"
)

func RevokeRunner(ctx context.Context, h *host.Host, runnerID string) error {
	if runnerID == "" {
		return fmt.Errorf("runner ID required")
	}
	return sweep(ctx, h)
}

const runnerOfflineAfter = 150 * time.Second

func sweep(ctx context.Context, h *host.Host) error {
	now := time.Now().UTC().Truncate(time.Millisecond)
	_, err := h.DB.ExecContext(ctx, `UPDATE "ag_runners" SET "status"='offline' WHERE "status" IN ('online','upgrade_required') AND ("last_seen_at" IS NULL OR "last_seen_at"<?)`, database.UTCDateTime(timestamp(now.Add(-runnerOfflineAfter))))
	if err != nil {
		return err
	}
	for _, kind := range []workKind{runWork, jobWork} {
		if err := kind.sweepHeld(ctx, h, now); err != nil {
			return err
		}
	}
	if err := reconcileCommentQueue(ctx, h, now); err != nil {
		return err
	}
	return expireRunRequests(ctx, h, now)
}

func expireRunRequests(ctx context.Context, h *host.Host, now time.Time) error {
	at := database.UTCDateTime(timestamp(now))
	due, err := query(ctx, h.DB, `SELECT "id" FROM "ag_run_requests" WHERE "status"='pending' AND "expires_at"<=? ORDER BY "expires_at","id"`+pageLimit(h.DB, "100"), at)
	if err != nil {
		return err
	}
	for _, item := range due {
		id := text(item["id"])
		recipient, err := mutate(ctx, h.DB, func(tx *sql.Tx) (string, error) {
			updated, err := tx.ExecContext(ctx, `UPDATE "ag_run_requests" SET "status"='expired',"updated_at"=? WHERE "id"=? AND "status"='pending' AND "expires_at"<=?`, at, id, at)
			if err != nil {
				return "", err
			}
			count, err := updated.RowsAffected()
			if err != nil || count == 0 || h.Inbox == nil {
				return "", err
			}
			row, err := one(ctx, tx, `SELECT q."requested_by_user_id",q."agent_id",q."subject_kind",q."subject_id",a."name" AS "agent_name" FROM "ag_run_requests" q LEFT JOIN "ag_agents" a ON a."id"=q."agent_id" WHERE q."id"=?`, id)
			if err != nil {
				return "", err
			}
			userID := text(row["requested_by_user_id"])
			agentName := first(text(row["agent_name"]), text(row["agent_id"]))
			title := agentName + " did not run your request"
			key := uuid.NewSHA1(uuid.NameSpaceOID, []byte("run_request_expired:"+id)).String()
			_, err = h.Inbox.SendTx(ctx, tx, inapp.Delivery{
				DeliveryID: key, NotificationID: key, UserID: userID, Title: &title,
				Body: fmt.Sprintf("Nobody confirmed your request to %s on %s %s in time. You can still run it as yourself, on your own runner or a shared runner.", agentName, row["subject_kind"], row["subject_id"]),
				Kind: "run_request_expired", Category: "agents", SourceType: "runRequest", SourceID: id, CreatedAt: now,
			})
			if errors.Is(err, inapp.ErrRecipientNotFound) {
				return "", nil
			}
			return userID, err
		})
		if err != nil {
			return err
		}
		if recipient != "" {
			h.Inbox.PublishCreated(ctx, recipient)
		}
	}
	return nil
}

func (k workKind) sweepHeld(ctx context.Context, h *host.Host, now time.Time) error {
	const projection = `w."id",w."status",w."attempt",w."runner_id",w."cancel_requested_at",w."dispatched_at",w."lease_expires_at",w."started_at",w."last_activity_at"`
	fields := `,r."status" AS "runner_status"`
	from := ` FROM ` + k.table + ` w LEFT JOIN "ag_runners" r ON r."id"=w."runner_id"`
	where := `w."status" IN ('dispatched','running')`
	if k.run {
		fields += `,a."tool_policy"`
		from += ` LEFT JOIN "ag_agents" a ON a."id"=w."agent_id"`
		where += ` OR (w."status"='queued' AND (a."status"<>'enabled' OR a."archived_at" IS NOT NULL OR a."deleted_at" IS NOT NULL))`
	} else {
		fields += `,w."spec"`
	}
	from += ` WHERE (` + where + `)`
	cursor := ""
	for {
		stmt := `SELECT ` + projection + fields + from
		var args []any
		if cursor != "" {
			stmt += ` AND w."id">?`
			args = append(args, cursor)
		}
		items, err := query(ctx, h.DB, stmt+` ORDER BY w."id"`+pageLimit(h.DB, "200"), args...)
		if err != nil {
			return err
		}
		for _, item := range items {
			id := text(item["id"])
			if reason, _ := k.sweepReason(item, now); reason == "" {
				continue
			}
			var outcome object
			changed, err := mutate(ctx, h.DB, func(tx *sql.Tx) (bool, error) {
				if err := lockWork(ctx, tx, k.table, id); err != nil {
					return false, err
				}
				row, err := one(ctx, tx, `SELECT w.*`+fields+from+` AND w."id"=?`, id)
				if errors.Is(err, sql.ErrNoRows) {
					return false, nil
				}
				if err != nil {
					return false, err
				}
				if row["status"] != item["status"] || row["runner_id"] != item["runner_id"] || row["attempt"] != item["attempt"] {
					return false, nil
				}
				reason, detail := k.sweepReason(row, now)
				if reason == "" {
					return false, nil
				}
				if k.run && row["status"] != "queued" {
					if err := salvageUsage(ctx, h.DB, tx, row, timestamp(now), runIDGenerator(h.GenerateID)); err != nil {
						return false, err
					}
				}
				target := "failed"
				if reason == "cancelled" {
					target = "cancelled"
				}
				outcome, err = k.finish(ctx, tx, row, target, reason, detail, now, true)
				return err == nil, err
			})
			if err != nil {
				return err
			}
			if changed && outcome["status"] == "queued" {
				notifyQueue(h, text(outcome["retryAt"]))
			}
			if changed && k.run && h.OnRunChanged != nil {
				if err := h.OnRunChanged(ctx, h, id); err != nil {
					return err
				}
			}
		}
		if len(items) < 200 {
			return nil
		}
		cursor = text(items[len(items)-1]["id"])
	}
}

func (k workKind) sweepReason(row object, now time.Time) (string, string) {
	if row["status"] == "queued" {
		return "cancelled", "The agent was archived."
	}
	if sent := text(row["cancel_requested_at"]); sent != "" && sent < timestamp(now.Add(-time.Minute)) {
		return "cancelled", ""
	}
	dispatched := row["status"] == "dispatched"
	if text(row["runner_id"]) != "" && row["runner_status"] != "online" {
		if k.run && dispatched {
			return "runnerOfflineBeforeStart", ""
		}
		return "runnerOffline", ""
	}
	if dispatched {
		start, cutoff := text(row["dispatched_at"]), timestamp(now.Add(-startTimeout))
		if start < cutoff || k.run && start == cutoff {
			return "startTimeout", ""
		}
		if k.run {
			return "", ""
		}
	}
	if text(row["lease_expires_at"]) < timestamp(now) {
		return "leaseExpired", ""
	}
	if k.run {
		idle := number(obj(row["tool_policy"])["idleTimeoutMs"])
		if idle <= 0 {
			idle = number(baseToolPolicy["idleTimeoutMs"])
		}
		last := first(text(row["last_activity_at"]), text(row["started_at"]))
		if last < timestamp(now.Add(-2*time.Duration(idle)*time.Millisecond)) {
			return "idleTimeout", "The run reported nothing for too long."
		}
	} else if !dispatched {
		seconds, _ := obj(row["spec"])["timeoutSec"].(float64)
		if seconds > 0 && text(row["started_at"]) < timestamp(now.Add(-time.Duration((seconds+105)*float64(time.Second)))) {
			return "jobTimeout", fmt.Sprintf("The job ran past its %g s timeout and its runner did not stop it.", seconds)
		}
	}
	return "", ""
}
