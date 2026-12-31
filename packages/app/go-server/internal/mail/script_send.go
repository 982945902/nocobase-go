package mail

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"nocobase.local/server/internal/mailtransport"
)

type directSend struct {
	id, lease, providerID, status, scheduledID          string
	failure                                             obj
	copied                                              bool
	acquiring, claimed, dispatched, finished, refreshed bool
}

func (m *Metadata) directCall(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	b := m.submission
	s := &b.direct
	switch method {
	case "provider":
		var command struct{ AccountID, TrackingID, IdentityID string }
		if m.tx != nil || !s.claimed || s.dispatched || json.Unmarshal(raw, &command) != nil || command.AccountID != m.accountID || command.TrackingID != s.id || command.IdentityID != b.input.IdentityID {
			return nil, errMetadataScope
		}
		s.dispatched = true
		return nil, nil
	case "sentCopy":
		return m.storeSentCopy(ctx, raw)
	case "begin":
		if m.tx != nil {
			return nil, errMetadataScope
		}
		b.pending, b.stateID = "", ""
		b.draftKeys = nil
		b.outbox = false
		s.acquiring = false
		m.messageID = ""
		m.scope.drafts = b.input.ScheduledAt != "" && s.id == ""
		return m.transaction(ctx, method)
	case "commit":
		if m.tx == nil || (!m.change.locked && !s.acquiring) || b.pending != "" && b.input.ScheduledAt != "" && !b.outbox || s.finished && s.status == "accepted" && !s.refreshed {
			return nil, errMetadataScope
		}
		result, err := m.transaction(ctx, method)
		if err == nil {
			m.messageID = ""
			m.scope.drafts = false
			if b.pending != "" {
				s.id = b.pending
				b.observed[b.key] = s.id
			}
			if s.acquiring && s.lease != "" {
				s.claimed = true
			}
			if s.finished {
				s.claimed = false
			}
		}
		return result, err
	case "rollback":
		return m.transaction(ctx, method)
	}
	return nil, errMetadataScope
}

func (m *Metadata) directQuery(ctx context.Context, q metadataQuery, raw json.RawMessage) (any, error) {
	b := m.submission
	s := &b.direct
	d := q.Data
	if q.Table == submissions && q.Operation == "select" && q.matchesID(s.id) && len(q.Columns) == 1 {
		switch q.Columns[0] {
		case "accountId":
			if s.id == "" || s.claimed || s.dispatched || b.input.ScheduledAt != "" {
				return nil, errMetadataScope
			}
			s.acquiring = true
			rows, err := readRows(ctx, m.tx, `SELECT account_id AS "accountId" FROM mail_submissions WHERE id=? AND account_id=? AND requested_by=?`, s.id, m.accountID, m.actor)
			return obj{"rows": rows}, err
		case "composeInput":
			if !s.finished {
				return nil, errMetadataScope
			}
			rows, err := readRows(ctx, m.tx, `SELECT compose_input AS "composeInput" FROM mail_submissions WHERE id=? AND account_id=? AND requested_by=?`, s.id, m.accountID, m.actor)
			return obj{"rows": rows}, err
		}
	}
	if !m.change.locked {
		if q.Table != metaAccounts || q.Operation != "update" || !q.matchesID(m.accountID) || d["id"] != m.accountID {
			return nil, errMetadataScope
		}
		predicate := "status='active'"
		if s.claimed || s.finished {
			predicate = "status!='removing'"
		}
		row, err := readOne(ctx, m.tx, "SELECT id FROM mail_accounts WHERE id=? AND user_id=? AND "+predicate+" FOR UPDATE", m.accountID, m.actor)
		if err != nil {
			return nil, err
		}
		if row == nil {
			return obj{"updatedCount": 0}, nil
		}
		m.change.locked = true
		if m.scope.drafts && b.input.DraftID != "" {
			if err := m.lockDraft(ctx, m.tx); err != nil {
				return nil, err
			}
		}
		return obj{"updatedCount": 1}, nil
	}
	if q.Table == submissions && q.Operation == "insert" && s.id == "" && b.pending == "" {
		return m.insertDirect(ctx, q, raw)
	}
	if q.Table == submissions && q.Operation == "update" && q.matchesID(s.id) {
		return m.transitionDirect(ctx, q)
	}
	if q.Table == "mailOutbox" && q.Operation == "insert" {
		if b.pending != "" && b.scheduled != "" && !b.outbox {
			return m.enqueueScheduled(ctx, d)
		}
		if s.finished && s.status == "accepted" && !s.refreshed {
			return m.sentRefresh(ctx, q.Batch)
		}
	}
	if m.scope.drafts {
		return m.scheduleDraftQuery(ctx, q)
	}
	if b.pending != "" || s.finished || s.id != "" && !s.acquiring && !s.claimed {
		return m.closeSubmissionSource(ctx, q)
	}
	return nil, errMetadataScope
}

func (m *Metadata) insertDirect(ctx context.Context, q metadataQuery, raw json.RawMessage) (any, error) {
	b := m.submission
	in := &b.input
	d := q.Data
	id := text(d["id"])
	fingerprint := text(d["requestFingerprint"])
	if !isID(id) || d["accountId"] != m.accountID || d["requestedBy"] != m.actor || d["status"] != "pending" || d["idempotencyKey"] != in.Key || len(fingerprint) != 64 {
		return nil, errMetadataScope
	}
	var payload struct {
		Data struct{ ComposeInput json.RawMessage }
	}
	if json.Unmarshal(raw, &payload) != nil {
		return nil, errMetadataScope
	}
	data := payload.Data.ComposeInput
	var message struct {
		composeInput
		GoAttachments json.RawMessage
	}
	if json.Unmarshal(data, &message) != nil || message.AccountID != m.accountID || message.Key != in.Key || message.IdentityID != in.IdentityID || message.Subject != in.Subject || message.Reply != in.Reply || message.Forward != in.Forward || !slices.Equal(message.To, in.To) || !slices.Equal(message.CC, in.CC) || !slices.Equal(message.BCC, in.BCC) || len(message.To) == 0 || message.GoAttachments != nil || string(message.SignatureID) != "null" {
		return nil, errMetadataScope
	}
	for _, id := range message.AttachmentIDs {
		if !slices.Contains(m.draft.attachmentIDs, id) {
			return nil, errMetadataScope
		}
	}
	if in.ScheduledAt != "" {
		requested, e := time.Parse(time.RFC3339Nano, in.ScheduledAt)
		if e != nil || d["scheduledAt"] != requested.UTC().Format(timestampLayout) || b.direct.scheduledID != id || message.DraftID != m.messageID || !m.draft.written {
			return nil, errMetadataScope
		}
	} else if d["scheduledAt"] != nil || message.DraftID != in.DraftID {
		return nil, errMetadataScope
	}
	res, err := m.tx.ExecContext(ctx, `INSERT INTO mail_submissions(id,account_id,idempotency_key,request_fingerprint,status,scheduled_at,requested_by,compose_input,created_at,updated_at) SELECT ?,?,?,?,'pending',?,?,?,?,? WHERE EXISTS(SELECT 1 FROM mail_identities WHERE id=? AND account_id=? AND can_send)`, id, m.accountID, in.Key, fingerprint, d["scheduledAt"], m.actor, string(data), d["createdAt"], d["updatedAt"], in.IdentityID, m.accountID)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return nil, errMetadataScope
	}
	b.key, b.pending, b.scheduled = in.Key, id, text(d["scheduledAt"])
	return obj{"insertedCount": 1}, nil
}

func (m *Metadata) transitionDirect(ctx context.Context, q metadataQuery) (any, error) {
	s := &m.submission.direct
	d := q.Data
	if s.acquiring {
		token := text(d["leaseToken"])
		stamp := now()
		deadline, err := time.Parse(time.RFC3339Nano, text(d["leaseExpiresAt"]))
		if err != nil || time.Until(deadline.Add(-2*time.Minute)).Abs() > time.Second*5 || !isID(token) || d["status"] != "submitting" {
			return nil, errMetadataScope
		}
		res, err := m.tx.ExecContext(ctx, `UPDATE mail_submissions SET status='submitting',lease_token=?,lease_expires_at=?,updated_at=? WHERE id=? AND account_id=? AND requested_by=? AND status='pending' AND scheduled_at IS NULL AND compose_input IS NOT NULL`, token, d["leaseExpiresAt"], stamp, s.id, m.accountID, m.actor)
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		if n == 1 && err == nil {
			s.lease = token
		}
		return obj{"updatedCount": n}, err
	}
	if !s.claimed || s.finished || len(q.Conditions) != 3 || q.Conditions[2] != (metadataCondition{"leaseToken", "=", s.lease}) {
		return nil, errMetadataScope
	}
	status := text(d["status"])
	if status == "unknown" && s.status != "accepted" {
		s.status = "unknown"
		s.failure = unknownSubmissionError("The Provider could not confirm the send result.")
	}
	if status == "failed" && !s.dispatched {
		s.status = "failed"
		s.failure = publicFailure(mailtransport.ErrUnsupported)
	}
	if status == "" || status != s.status || text(d["providerMessageId"]) != s.providerID {
		return nil, errMetadataScope
	}
	var failure any
	if s.failure != nil {
		failure = encode(s.failure)
	}
	res, err := m.tx.ExecContext(ctx, `UPDATE mail_submissions SET status=?,provider_message_id=?,error=?,lease_token=NULL,lease_expires_at=NULL,updated_at=? WHERE id=? AND account_id=? AND requested_by=? AND lease_token=? AND status='submitting'`, status, nullable(s.providerID), failure, now(), s.id, m.accountID, m.actor, s.lease)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	s.finished = n == 1 && err == nil
	return obj{"updatedCount": n}, err
}

func (m *Metadata) sentRefresh(ctx context.Context, rows []map[string]any) (any, error) {
	s := &m.submission.direct
	if len(rows) != 3 {
		return nil, errMetadataScope
	}
	for i, delay := range []int{0, 5000, 30000} {
		r := rows[i]
		key := fmt.Sprintf("sent-sync:%s:%d", s.id, delay)
		p := object(r["payload"])
		if r["aggregateId"] != s.id || r["type"] != "requestMailboxSync" || r["deduplicationKey"] != key || p["version"] != float64(1) || p["accountId"] != m.accountID {
			return nil, errMetadataScope
		}
		if err := m.job.service.insertOutbox(ctx, m.tx, "requestMailboxSync", s.id, key, obj{"version": 1, "accountId": m.accountID}, future(time.Duration(delay)*time.Millisecond)); err != nil {
			return nil, err
		}
	}
	s.refreshed = true
	return obj{"insertedCount": 3}, nil
}

func (m *Metadata) storeSentCopy(ctx context.Context, raw json.RawMessage) (any, error) {
	s := &m.submission.direct
	var input struct {
		AccountID string
		Message   mailtransport.Message
	}
	if m.tx != nil || s.status != "accepted" || !s.finished || !s.refreshed || s.copied || json.Unmarshal(raw, &input) != nil || input.AccountID != m.accountID || input.Message.Draft || input.Message.ProviderMessageID != s.providerID || s.providerID == "" {
		return nil, errMetadataScope
	}
	s.copied = true
	err := m.job.service.atomic(ctx, func(tx sqlWriter) error {
		account, e := readOne(ctx, tx, "SELECT id FROM mail_accounts WHERE id=? AND user_id=? AND status!='removing' FOR UPDATE", m.accountID, m.actor)
		if e != nil {
			return e
		}
		if account == nil {
			return errMetadataScope
		}
		return m.job.service.saveAcceptedMessage(ctx, tx, m.accountID, input.Message)
	})
	return obj{}, err
}

func (m *Metadata) runDirect(ctx context.Context) (any, error) {
	s := &m.submission.direct
	if !s.claimed || !s.dispatched || s.status != "" || m.tx != nil {
		return nil, errMetadataScope
	}
	row, err := readOne(ctx, m.db, "SELECT id,account_id,requested_by,compose_input FROM mail_submissions WHERE id=? AND account_id=? AND requested_by=? AND status='submitting' AND lease_token=? AND lease_expires_at>?", s.id, m.accountID, m.actor, s.lease, now())
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, errMetadataScope
	}
	op, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(40 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-op.Done():
				return
			case <-ticker.C:
				result, e := m.db.ExecContext(op, "UPDATE mail_submissions SET lease_expires_at=? WHERE id=? AND status='submitting' AND lease_token=? AND lease_expires_at>?", future(2*time.Minute), s.id, s.lease, now())
				if e != nil {
					cancel()
					return
				}
				if n, e := result.RowsAffected(); e != nil || n != 1 {
					cancel()
					return
				}
			}
		}
	}()
	defer func() { cancel(); <-stopped }()
	delivered, _, deliveryErr := m.job.service.deliverStored(op, row)
	result := obj{}
	switch delivered.Status {
	case "accepted":
		s.status = "accepted"
		s.providerID = delivered.ProviderMessageID
		if s.providerID != "" {
			result["providerMessageId"] = s.providerID
		}
		if delivered.InternetMessageID != "" {
			result["internetMessageId"] = delivered.InternetMessageID
		}
		if delivered.RecipientError != nil {
			s.failure = publicFailure(delivered.RecipientError)
			result["recipientError"] = s.failure
		}
		if delivered.SentCopyError != nil {
			failure := publicFailure(delivered.SentCopyError)
			if s.failure == nil {
				s.failure = failure
			}
			result["sentCopyError"] = failure
		}
	case "submission_unknown":
		s.status = "unknown"
		s.failure = unknownSubmissionError("The Provider could not confirm the send result.")
	default:
		s.status = "failed"
		s.failure = publicFailure(deliveryErr)
	}
	result["status"] = s.status
	if s.status == "unknown" {
		result["status"] = "submission_unknown"
	}
	if s.status != "accepted" {
		result["error"] = s.failure
	}
	return result, nil
}

func (m *Metadata) scheduleDraftQuery(ctx context.Context, q metadataQuery) (any, error) {
	b := m.submission
	if q.Table == metaMessages && q.Operation == "update" && q.matchesID(m.messageID) && len(q.Data) == 1 {
		if id := text(q.Data["scheduledSubmissionId"]); m.draft.written && isID(id) && b.direct.scheduledID == "" {
			res, err := m.tx.ExecContext(ctx, "UPDATE mail_messages SET scheduled_submission_id=? WHERE id=? AND account_id=? AND draft AND scheduled_submission_id IS NULL", id, m.messageID, m.accountID)
			if err != nil {
				return nil, err
			}
			if n, err := res.RowsAffected(); err != nil || n != 1 {
				return nil, errMetadataScope
			}
			b.direct.scheduledID = id
			return obj{"updatedCount": 1}, nil
		}
		id := text(q.Data["providerMessageId"])
		if !m.draft.written && b.input.DraftID == m.messageID && strings.HasPrefix(id, "local-draft:") && (id == m.draft.providerID || id == "local-draft:"+m.messageID || id == "local-draft:"+b.input.DraftKey) {
			_, err := m.tx.ExecContext(ctx, "UPDATE mail_messages SET provider_message_id=? WHERE id=? AND account_id=? AND draft AND scheduled_submission_id IS NULL", id, m.messageID, m.accountID)
			m.draft.providerID = id
			return obj{"updatedCount": 1}, err
		}
		return nil, errMetadataScope
	}
	if q.Table == metaMessages && q.Operation == "select" && m.draft.providerID == "" && len(q.Conditions) == 2 && q.Conditions[1].Column == "providerMessageId" {
		ids, ok := q.Conditions[1].Value.([]any)
		if !ok || len(ids) != 1 {
			return nil, errMetadataScope
		}
		id := text(ids[0])
		key, ok := strings.CutPrefix(id, "local-draft:")
		if !ok || b.input.DraftKey != "" && key != b.input.DraftKey || b.input.DraftKey == "" && !isID(key) {
			return nil, errMetadataScope
		}
		m.draft.providerID = id
		if err := m.lockDraft(ctx, m.tx); err != nil {
			return nil, err
		}
	}
	if q.Batch != nil {
		return m.draftBatch(ctx, q)
	}
	table, ok := metadataTables[q.Table]
	if q.Table == submissions {
		table, ok = draftSubmissionTable, true
	}
	if q.Table == metaMessages {
		table = draftMessageTable
		if len(q.Columns) == 0 && m.draft.written {
			table = messageTables[metaMessages]
		}
	}
	if !ok || !m.allows(q) {
		return nil, errMetadataScope
	}
	return m.execute(ctx, m.tx, table, q)
}
