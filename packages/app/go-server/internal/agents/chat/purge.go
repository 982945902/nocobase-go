package chat

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"nocobase.local/server/internal/agents/runs"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/drive"
	"nocobase.local/server/internal/scheduler"
)

func (s *service) registerPurge() error {
	const scope = "@nocobase/app-plugin-agents"
	days := 30
	if val := s.h.Config.Setting("agents.conversations.archivedRetentionDays").Value; val != nil {
		switch n := val.(type) {
		case int:
			days = n
		case int64:
			days = int(n)
		case float64:
			days = int(n)
			if float64(days) != n {
				return fmt.Errorf("agents.conversations.archivedRetentionDays must be a non-negative integer")
			}
		default:
			return fmt.Errorf("agents.conversations.archivedRetentionDays must be a non-negative integer")
		}
		if days < 0 {
			return fmt.Errorf("agents.conversations.archivedRetentionDays must be a non-negative integer")
		}
	}
	if err := s.h.Scheduler.RegisterJob(context.Background(), scheduler.Job{
		Scope: scope, Name: "ArchivedConversationPurge", Visibility: "system", Every: 24 * time.Hour,
		TitleLabel: &scheduler.Label{Key: "scheduler.archived.title", Namespace: scope}, DescriptionLabel: &scheduler.Label{Key: "scheduler.archived.description", Namespace: scope},
		Execute: func(ctx context.Context, _ scheduler.Run) (object, error) {
			_, err := s.purgeArchived(ctx, days, time.Now())
			return nil, err
		},
	}); err != nil {
		return err
	}
	return s.h.Scheduler.RegisterJob(context.Background(), scheduler.Job{
		Scope: scope, Name: "ChatAttachmentPurge", Visibility: "system", Internal: true, Every: time.Hour,
		Execute: func(ctx context.Context, _ scheduler.Run) (object, error) { return nil, s.purgeUnsent(ctx, time.Now()) },
	})
}
func (s *service) deleteFiles(ctx context.Context, tx *sql.Tx, filter, limit string, args ...any) ([]drive.FileRecord, error) {
	const columns = `"id","disk","key"`
	const table = `"ag_chat_attachments"`
	oracle := database.IsOracle(s.h.DB)
	lockRows := oracle || database.IsMySQL(s.h.DB)
	query := "DELETE FROM " + table + " WHERE " + filter + " RETURNING " + columns
	if oracle && limit != "" {
		query = "SELECT " + columns + " FROM " + table + ` WHERE "id" IN (SELECT "id" FROM ` + table + " WHERE " + filter + limit + ") FOR UPDATE"
	} else if lockRows {
		query = "SELECT " + columns + " FROM " + table + " WHERE " + filter + limit + " FOR UPDATE"
	} else if limit != "" {
		query = "DELETE FROM " + table + " WHERE " + filter + ` AND "id" IN (SELECT "id" FROM ` + table + " WHERE " + filter + limit + ") RETURNING " + columns
		args = append(args, args...)
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var files []drive.FileRecord
	for rows.Next() {
		var f drive.FileRecord
		if err := rows.Scan(&f.ID, &f.Disk, &f.Key); err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if lockRows {
		for batch := range slices.Chunk(files, 500) {
			ids := make([]any, len(batch))
			for i, f := range batch {
				ids[i] = f.ID
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+` WHERE "id" IN (?`+strings.Repeat(",?", len(ids)-1)+")", ids...); err != nil {
				return nil, err
			}
		}
	}
	return files, nil
}
func isMissing(err error) bool {
	var status interface{ HTTPStatus() int }
	return errors.As(err, &status) && status.HTTPStatus() == 404
}

func (s *service) remove(w http.ResponseWriter, r *http.Request, a actor) error {
	removed, err := s.deleteConversation(r.Context(), queryID(r), a.id, "")
	if err != nil {
		return err
	}
	if !removed {
		return missing("Conversation")
	}
	return noContent(w)
}
func (s *service) deleteConversation(ctx context.Context, id, owner string, cutoff database.UTCDateTime) (bool, error) {
	if cutoff == "" {
		if _, err := owned(ctx, s.h.DB, id, owner); err != nil {
			return false, err
		}
	}
	var files []drive.FileRecord
	removed, err := transact(ctx, s.h.DB, func(tx *sql.Tx) (bool, error) {
		c, err := lockOwned(ctx, tx, id, owner)
		if err != nil {
			if cutoff != "" && isMissing(err) {
				return false, nil
			}
			return false, err
		}
		if cutoff != "" && (c.archived == "" || c.archived >= cutoff) {
			return false, nil
		}
		rows, err := tx.QueryContext(ctx, `SELECT "id" FROM "ag_runs" WHERE "subject_kind"='conversation' AND "subject_id"=? AND "status" IN ('queued','dispatched','running')`, id)
		if err != nil {
			return false, err
		}
		var ids []string
		for rows.Next() {
			var rid string
			if err := rows.Scan(&rid); err != nil {
				rows.Close()
				return false, err
			}
			ids = append(ids, rid)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return false, err
		}
		if c.mode == "online" {
			at := now()
			if _, err := tx.ExecContext(ctx, `UPDATE "ag_runs" SET "status"='cancelled',"cancelled_by_id"=?,"cancel_requested_at"=?,"finished_at"=?,"updated_at"=? WHERE "subject_kind"='conversation' AND "subject_id"=? AND "agent_type"='online' AND "status" IN ('queued','dispatched','running')`, owner, at, at, at, id); err != nil {
				return false, err
			}
		} else {
			for _, rid := range ids {
				if _, err := runs.CancelTx(ctx, tx, rid, owner); err != nil {
					var status string
					if lookup := tx.QueryRowContext(ctx, `SELECT "status" FROM "ag_runs" WHERE "id"=?`, rid).Scan(&status); lookup != nil || status != "completed" && status != "failed" && status != "cancelled" {
						return false, err
					}
				}
			}
		}
		files, err = s.deleteFiles(ctx, tx, `"conversation_id"=?`, "", id)
		if err != nil {
			return false, err
		}
		for _, table := range []string{`"ag_conversation_shares"`, `"ag_conversation_links"`, `"ag_conversation_messages"`} {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+` WHERE "conversation_id"=?`, id); err != nil {
				return false, err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM "ag_sessions" WHERE "subject_kind"='conversation' AND "subject_id"=?`, id); err != nil {
			return false, err
		}
		if err := retireRuns(ctx, tx, `"subject_kind"='conversation' AND "subject_id"=? AND "status" IN ('completed','failed','cancelled')`, id); err != nil {
			return false, err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM "ag_conversations" WHERE "id"=?`, id)
		return true, err
	})
	if err != nil || !removed {
		return removed, err
	}
	if t := s.current(id); t != nil {
		t.cancel()
	}
	s.discard(files)
	s.changed(ctx, owner, id, nil)
	return true, nil
}
func retireRuns(ctx context.Context, tx *sql.Tx, filter string, args ...any) error {
	selection := `SELECT "id" FROM "ag_runs" WHERE ` + filter
	for _, table := range []string{`"ag_run_events"`, `"ag_run_inputs"`, `"ag_run_tokens"`, `"ag_run_repos"`, `"ag_run_briefs"`} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+` WHERE "run_id" IN (`+selection+")", args...); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE "ag_runs" SET "summary"=NULL,"failure_detail"=NULL,"session_id"=NULL,"work_dir"=NULL WHERE `+filter, args...)
	return err
}
func (s *service) purgeArchived(ctx context.Context, days int, at time.Time) (int, error) {
	if days <= 0 {
		return 0, nil
	}
	cutoff := stamp(at.UTC().AddDate(0, 0, -days))
	started := time.Now()
	removed := 0
	for removed < 1000 && time.Since(started) < 5*time.Minute {
		rows, err := s.h.DB.QueryContext(ctx, `SELECT "id","user_id" FROM "ag_conversations" WHERE "archived_at"<? ORDER BY "archived_at","id"`+pageLimit(s.h.DB, "50"), cutoff)
		if err != nil {
			return removed, err
		}
		var batch [][2]string
		for rows.Next() {
			var row [2]string
			if err := rows.Scan(&row[0], &row[1]); err != nil {
				rows.Close()
				return removed, err
			}
			batch = append(batch, row)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return removed, err
		}
		for _, row := range batch {
			ok, err := s.deleteConversation(ctx, row[0], row[1], cutoff)
			if err != nil {
				return removed, err
			}
			if ok {
				removed++
			}
			if removed == 1000 {
				break
			}
		}
		if len(batch) < 50 {
			break
		}
	}
	_, err := transact(ctx, s.h.DB, func(tx *sql.Tx) (bool, error) {
		rows, err := tx.QueryContext(ctx, `SELECT r."id" FROM "ag_runs" r WHERE r."subject_kind"='conversation' AND r."status" IN ('completed','failed','cancelled') AND NOT EXISTS (SELECT 1 FROM "ag_conversations" c WHERE c."id"=r."subject_id") AND EXISTS (SELECT 1 FROM "ag_run_inputs" i WHERE i."run_id"=r."id") ORDER BY r."id"`+pageLimit(s.h.DB, "500"))
		if err != nil {
			return false, err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return false, err
			}
			ids = append(ids, id)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return false, err
		}
		for _, id := range ids {
			if err := retireRuns(ctx, tx, `"id"=?`, id); err != nil {
				return false, err
			}
		}
		return true, nil
	})
	return removed, err
}
