package mail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/mailtransport"
)

func (s *service) retireSendEvents(ctx context.Context, tx sqlWriter, id string) error {
	_, err := tx.ExecContext(ctx, `UPDATE mail_outbox SET status='dead',published_at=?,lease_token=NULL,lease_expires_at=NULL WHERE type='sendScheduledMail' AND aggregate_id=? AND status IN ('pending','publishing','published')`, now(), id)
	return err
}

func (s *service) deliver(ctx context.Context, task sendTask) error {
	stamp, lease := now(), newID()
	// The event identifies the current delivery generation. A delayed duplicate of
	// a superseded event cannot claim a submission that has been made pending again.
	key, event := "o.id", task.EventID
	if event == "" {
		key, event = "o.deduplication_key", "scheduled-send:"+task.SubmissionID
	}
	result, err := s.sql.ExecContext(ctx, `UPDATE mail_submissions SET status='submitting',lease_token=?,lease_expires_at=?,updated_at=? WHERE id=? AND status='pending' AND compose_input IS NOT NULL AND requested_by IS NOT NULL AND (scheduled_at IS NULL OR scheduled_at<=?) AND EXISTS (SELECT 1 FROM mail_accounts a WHERE a.id=mail_submissions.account_id AND a.status='active') AND EXISTS (SELECT 1 FROM mail_outbox o WHERE `+key+`=? AND o.aggregate_id=? AND o.type='sendScheduledMail' AND o.status IN ('publishing','published') AND o.available_at<=?)`, lease, future(leaseDuration), stamp, task.SubmissionID, stamp, event, task.SubmissionID, stamp)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil || count != 1 {
		return err
	}
	row, err := readOne(ctx, s.sql, `SELECT * FROM mail_submissions WHERE id=? AND lease_token=?`, task.SubmissionID, lease)
	if err != nil || row == nil {
		return err
	}
	delivered, delivery, deliveryErr := s.deliverStored(ctx, row)
	status := delivered.Status
	var failure obj
	var retryDelay time.Duration
	switch {
	case status == "submission_unknown":
		status = "unknown"
		failure = unknownSubmissionError("The Provider could not confirm the send result.")
	case status != "":
		if reported := firstError(deliveryErr, delivered.SentCopyError, delivered.RecipientError); reported != nil {
			failure = publicFailure(reported)
		}
	default:
		status = "failed"
		var public *apierror.Error
		var providerFailure *mailtransport.ProviderError
		if errors.As(deliveryErr, &providerFailure) {
			failure = publicFailure(deliveryErr)
		} else if errors.As(deliveryErr, &public) && public.HTTPStatus() < 500 {
			payload := public.Payload("")
			code := "MAIL_SCHEDULED_SEND_FAILED"
			if payload.Status == apierror.InvalidArgument {
				code = payload.Reason
			}
			failure = obj{"code": code, "message": payload.Message, "category": "content", "retryable": false}
		} else {
			failure = obj{"code": "MAIL_SCHEDULED_SEND_FAILED", "message": "The scheduled message could not be sent.", "category": "unknown", "retryable": true}
		}
		delays := [...]time.Duration{time.Second, 10 * time.Second, time.Minute}
		if boolean(failure["retryable"]) && task.Retry < len(delays) {
			status = "pending"
			retryDelay = delays[task.Retry]
		}
	}
	stable, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	var changed bool
	err = s.atomic(stable, func(tx sqlWriter) error {
		writable, err := s.lockSubmissionMailbox(stable, tx, row["account_id"])
		if err != nil || !writable {
			return err
		}
		stamp := now()
		var storedError any
		if failure != nil && status != "pending" {
			storedError = encode(failure)
		}
		result, err := tx.ExecContext(stable, `UPDATE mail_submissions SET provider_message_id=?,status=?,error=?,lease_token=NULL,lease_expires_at=NULL,updated_at=? WHERE id=? AND lease_token=? AND status='submitting'`, nullable(delivered.ProviderMessageID), status, storedError, stamp, task.SubmissionID, lease)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil || count != 1 {
			return err
		}
		changed = true
		if status == "pending" {
			if err := s.retireSendEvents(stable, tx, task.SubmissionID); err != nil {
				return err
			}
			key := "retry-send:" + task.SubmissionID + ":" + firstNonblank(task.EventID, "legacy")
			return s.insertOutbox(stable, tx, "sendScheduledMail", task.SubmissionID, key, sendTask{Version: 1, SubmissionID: task.SubmissionID, Retry: task.Retry + 1}, future(retryDelay))
		}
		input, err := submissionDraftInput(row)
		if err != nil {
			// Invalid persisted compose data has no reliably identifiable draft.
			logBackground(stable, "identify submission draft", err)
		}
		if err := s.closeSubmissionDraft(stable, tx, row, input); err != nil {
			return err
		}
		if status != "accepted" {
			return nil
		}
		for _, delay := range []time.Duration{0, 5 * time.Second, 30 * time.Second} {
			key := fmt.Sprintf("sent-sync:%s:%d", task.SubmissionID, delay.Milliseconds())
			if err := s.insertOutbox(stable, tx, "requestMailboxSync", task.SubmissionID, key, obj{"version": 1, "accountId": row["account_id"]}, future(delay)); err != nil {
				return err
			}
		}
		if snapshot := delivery.DeliverySnapshot; snapshot != nil {
			return s.saveAcceptedMessage(stable, tx, text(row["account_id"]), *snapshot)
		}
		return nil
	})
	if err == nil && changed && status != "pending" {
		s.changed(stable, text(row["requested_by"]))
	}
	return err
}

func (s *service) saveAcceptedMessage(ctx context.Context, tx sqlWriter, accountID string, message mailtransport.Message) error {
	// Isolate a local projection failure from the confirmed delivery and its refresh events.
	if _, err := tx.ExecContext(ctx, `SAVEPOINT mail_sent_copy`); err != nil {
		return err
	}
	folder, err := readOne(ctx, tx, `SELECT provider_folder_id FROM mail_folders WHERE account_id=? AND type='sent' ORDER BY id LIMIT 1`, accountID)
	if err == nil && folder != nil {
		message.ProviderFolderIDs = []string{text(folder["provider_folder_id"])}
		err = s.upsertMessage(ctx, tx, obj{"id": accountID}, message, "")
	}
	if err == nil {
		return nil
	}
	logBackground(ctx, "save accepted mail in Sent", err)
	_, rollbackErr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT mail_sent_copy`)
	return rollbackErr
}

func firstError(failures ...error) error {
	for _, err := range failures {
		if err != nil {
			return err
		}
	}
	return nil
}

func unknownSubmissionError(message string) obj {
	return obj{"code": "MAIL_SEND_RESULT_UNKNOWN", "message": message, "category": "unknown", "retryable": false}
}

func (s *service) lockSubmissionMailbox(ctx context.Context, tx sqlWriter, accountID any) (bool, error) {
	if s.mysql {
		row, err := readOne(ctx, tx, `SELECT id FROM mail_accounts WHERE id=? AND status<>'removing' FOR UPDATE`, accountID)
		return row != nil, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE mail_accounts SET updated_at=updated_at WHERE id=? AND status<>'removing'`, accountID)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

func submissionDraftInput(row obj) (composeInput, error) {
	if row["compose_input"] == nil {
		return composeInput{}, nil
	}
	var reference struct {
		DraftID       string `json:"draftMessageId"`
		DraftKey      string `json:"draftKey"`
		Bulk          bool   `json:"bulk"`
		SourceDraftID string `json:"sourceDraftMessageId"`
		SourceDraft   struct {
			MessageID string `json:"messageId"`
		} `json:"sourceDraft"`
	}
	if err := json.Unmarshal([]byte(text(row["compose_input"])), &reference); err != nil {
		return composeInput{}, err
	}
	return composeInput{
		DraftID:  firstNonblank(reference.DraftID, reference.SourceDraftID, reference.SourceDraft.MessageID),
		DraftKey: reference.DraftKey,
		Bulk:     reference.Bulk,
	}, nil
}

func (s *service) closeSubmissionDraft(ctx context.Context, tx sqlWriter, row obj, input composeInput) error {
	if input.Bulk || (input.DraftID == "" && input.DraftKey == "") {
		return nil
	}
	id, accountID := row["id"], row["account_id"]
	query := `SELECT id,provider_message_id,provider_draft_message_id,scheduled_submission_id FROM mail_messages WHERE account_id=? AND draft=TRUE`
	selector := input.DraftID
	var providerKey string
	if input.DraftKey != "" {
		providerKey = "local-draft:" + input.DraftKey
	}
	if selector != "" {
		if !isID(selector) {
			return nil
		}
		query += ` AND id=?`
	} else {
		selector = providerKey
		query += ` AND provider_message_id=?`
	}
	draft, err := readOne(ctx, tx, query, accountID, selector)
	if err != nil {
		return err
	}
	if scheduled := draft["scheduled_submission_id"]; scheduled != nil && scheduled != id {
		return nil
	}
	keys := []string{providerKey, text(draft["provider_message_id"]), text(draft["provider_draft_message_id"])}
	for index, key := range keys {
		if key == "" || slices.Contains(keys[:index], key) {
			continue
		}
		if _, err := tx.ExecContext(ctx, upsertSQL(s.mysql, `INSERT INTO mail_draft_states (id,account_id,provider_message_id,revision,closed) VALUES (?,?,?,0,TRUE) ON CONFLICT (account_id,provider_message_id) DO UPDATE SET closed=TRUE`), newID(), accountID, key); err != nil {
			return err
		}
	}
	if draft == nil {
		return nil
	}
	for _, table := range []string{"mail_message_participants", "mail_message_folders", "mail_message_labels"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE message_id=?`, draft["id"]); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM mail_messages WHERE id=?`, draft["id"])
	return err
}
