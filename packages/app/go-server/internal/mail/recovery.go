package mail

import (
	"context"
	"encoding/json"
	"time"
)

func (s *service) recoverSyncRuns(ctx context.Context) error {
	stamp, stale := now(), future(-2*time.Minute)
	condition := `status IN ('pending','running') AND (lease_expires_at<=? OR (lease_token IS NULL AND updated_at<=?)) AND NOT EXISTS (SELECT 1 FROM mail_outbox o WHERE o.aggregate_id=mail_sync_runs.id AND o.type='syncMailbox' AND o.status IN ('pending','publishing')) AND EXISTS (SELECT 1 FROM mail_accounts a WHERE a.id=mail_sync_runs.account_id AND a.status='active')`
	rows, err := readRows(ctx, s.sql, `SELECT id,phase,revision,processed_pages FROM mail_sync_runs WHERE `+condition+` ORDER BY updated_at,id LIMIT 100`, stamp, stale)
	if err != nil {
		return err
	}
	for _, row := range rows {
		err := s.atomic(ctx, func(tx sqlWriter) error {
			id := text(row["id"])
			result, err := tx.ExecContext(ctx, `UPDATE mail_sync_runs SET revision=revision+1,status='pending',lease_token=NULL,lease_expires_at=NULL,updated_at=? WHERE id=? AND revision=? AND `+condition, stamp, id, row["revision"], stamp, stale)
			if err != nil {
				return err
			}
			count, err := result.RowsAffected()
			if err != nil || count != 1 {
				return err
			}
			return s.insertSyncTask(ctx, tx, id, number(row["processed_pages"]), number(row["revision"])+1, text(row["phase"]), newID(), stamp)
		})
		logBackground(ctx, "recover synchronization run", err)
	}
	return nil
}

func (s *service) recoverSubmissions(ctx context.Context) error {
	stamp := now()
	expired, err := readRows(ctx, s.sql, `SELECT * FROM mail_submissions WHERE status='submitting' AND lease_expires_at<=? AND EXISTS (SELECT 1 FROM mail_accounts a WHERE a.id=mail_submissions.account_id AND a.status<>'removing') ORDER BY lease_expires_at,id LIMIT 100`, stamp)
	if err != nil {
		return err
	}
	failure := encode(unknownSubmissionError("The Provider result is unknown after sender interruption."))
	for _, row := range expired {
		changed := false
		err := s.atomic(ctx, func(tx sqlWriter) error {
			writable, err := s.lockSubmissionMailbox(ctx, tx, row["account_id"])
			if err != nil || !writable {
				return err
			}
			result, err := tx.ExecContext(ctx, `UPDATE mail_submissions SET status='unknown',lease_token=NULL,lease_expires_at=NULL,updated_at=?,error=? WHERE id=? AND status='submitting' AND lease_expires_at<=?`, stamp, failure, row["id"], stamp)
			if err != nil {
				return err
			}
			count, err := result.RowsAffected()
			if err != nil || count != 1 {
				return err
			}
			changed = true
			if err := s.retireSendEvents(ctx, tx, text(row["id"])); err != nil {
				return err
			}
			input, err := submissionDraftInput(row)
			if err != nil {
				logBackground(ctx, "identify interrupted submission draft", err)
				return nil
			}
			return s.closeSubmissionDraft(ctx, tx, row, input)
		})
		if err == nil && changed {
			s.changed(ctx, text(row["requested_by"]))
		}
		logBackground(ctx, "recover interrupted submission", err)
	}
	return s.recoverPendingSubmissions(ctx)
}

func (s *service) recoverPendingSubmissions(ctx context.Context) error {
	// Memory queues persist on clean shutdown. After a crash, a published event
	// can have disappeared before a worker ever claimed its submission.
	stamp, stale := now(), future(-2*time.Minute)
	condition := `status='pending' AND updated_at<=? AND (scheduled_at IS NULL OR scheduled_at<=?) AND compose_input IS NOT NULL AND requested_by IS NOT NULL AND EXISTS (SELECT 1 FROM mail_accounts a WHERE a.id=mail_submissions.account_id AND a.status='active') AND NOT EXISTS (SELECT 1 FROM mail_outbox o WHERE o.aggregate_id=mail_submissions.id AND o.type='sendScheduledMail' AND (o.status IN ('pending','publishing') OR (o.status='published' AND o.published_at>?)))`
	rows, err := readRows(ctx, s.sql, `SELECT id FROM mail_submissions WHERE `+condition+` ORDER BY updated_at,id LIMIT 100`, stale, stamp, stale)
	if err != nil {
		return err
	}
	for _, row := range rows {
		err := s.atomic(ctx, func(tx sqlWriter) error {
			id := text(row["id"])
			result, err := tx.ExecContext(ctx, `UPDATE mail_submissions SET updated_at=? WHERE id=? AND `+condition, stamp, id, stale, stamp, stale)
			if err != nil {
				return err
			}
			count, err := result.RowsAffected()
			if err != nil || count != 1 {
				return err
			}
			previous, err := readOne(ctx, tx, `SELECT payload FROM mail_outbox WHERE type='sendScheduledMail' AND aggregate_id=? ORDER BY created_at DESC,id DESC LIMIT 1`, id)
			if err != nil {
				return err
			}
			task := sendTask{Version: 1, SubmissionID: id}
			if previous != nil {
				var old sendTask
				if err := json.Unmarshal([]byte(text(previous["payload"])), &old); err == nil && old.Retry > 0 {
					task.Retry = old.Retry
				}
			}
			if err := s.retireSendEvents(ctx, tx, id); err != nil {
				return err
			}
			return s.insertOutbox(ctx, tx, "sendScheduledMail", id, "recover-send:"+id+":"+newID(), task, stamp)
		})
		logBackground(ctx, "recover pending submission", err)
	}
	return nil
}
