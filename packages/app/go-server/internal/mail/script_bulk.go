package mail

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"time"
)

type submissionWrite struct {
	direct                           directSend
	input                            composeInput
	keys                             map[string]int
	observed                         map[string]string
	pending, key, scheduled, stateID string
	closing, outbox                  bool
	draftKeys                        []string
}

func (m *Metadata) bindSubmission(body []byte) {
	b := &submissionWrite{}
	m.submission = b
	if json.Unmarshal(body, &b.input) != nil {
		return
	}
	in := &b.input
	m.accountID = in.AccountID
	m.draft.attachmentIDs = in.AttachmentIDs
	if m.scope.direct && in.Key != "" {
		b.keys = map[string]int{in.Key: 0}
		b.observed = make(map[string]string, 1)
		m.draft.targetID = in.DraftID
		return
	}
	if len(in.Recipients) == 0 || len(in.Recipients) > 100 || in.Key == "" {
		return
	}
	b.keys = make(map[string]int, len(in.Recipients))
	b.observed = make(map[string]string, len(in.Recipients))
	prefix := "bulk:" + hash(in.Key) + ":"
	for i := range in.Recipients {
		b.keys[prefix+strconv.Itoa(i)] = i
	}
}
func (m *Metadata) submissionCall(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	b := m.submission
	if len(b.keys) == 0 || m.actor == "" {
		return nil, errMetadataScope
	}
	if m.scope.direct && method != "query" && method != "messages" && method != "draftAttachment" && method != "kick" {
		return m.directCall(ctx, method, raw)
	}
	switch method {
	case "draftAttachment":
		return m.draftAttachment(ctx, raw)
	case "messages":
		var q messageSelect
		if m.tx != nil || json.Unmarshal(raw, &q) != nil {
			return nil, errMetadataScope
		}
		if q.Table == submissions && len(q.Columns) == 0 {
			return m.readSubmission(ctx, q)
		}
		return m.readMessages(ctx, raw)
	case "kick":
		if m.tx != nil || len(b.observed) == 0 {
			return nil, errMetadataScope
		}
		select {
		case m.job.service.wakeOutbox <- struct{}{}:
		default:
		}
		return nil, nil
	case "begin":
		if m.tx != nil {
			return nil, errMetadataScope
		}
		b.closing = len(b.observed) == len(b.keys)
		b.pending, b.key, b.scheduled, b.stateID = "", "", "", ""
		b.outbox = false
		b.draftKeys = nil
		return m.transaction(ctx, method)
	case "rollback":
		return m.transaction(ctx, method)
	case "commit":
		if !m.change.locked || !b.closing && !b.outbox {
			return nil, errMetadataScope
		}
		result, err := m.transaction(ctx, method)
		if err == nil && b.outbox {
			b.observed[b.key] = b.pending
		}
		return result, err
	case "query":
		var q metadataQuery
		if json.Unmarshal(raw, &q) != nil || q.Transaction != (m.tx != nil) {
			return nil, errMetadataScope
		}
		if m.tx == nil {
			if q.Table == metaAccounts && q.Operation == "update" && m.scope.direct && b.direct.status == "failed" && b.direct.failure["category"] == "authentication" && q.Data["status"] == "reauthorizationRequired" && q.matchesID(m.accountID) {
				res, err := m.db.ExecContext(ctx, "UPDATE mail_accounts SET status='reauthorizationRequired',updated_at=? WHERE id=? AND user_id=? AND status='active'", now(), m.accountID, m.actor)
				if err != nil {
					return nil, err
				}
				n, err := res.RowsAffected()
				return obj{"updatedCount": n}, err
			}
			if q.Table == "mailOutboundAttachments" && q.Operation == "update" {
				return m.extendSubmissionFiles(ctx, q)
			}
			if q.Operation != "select" || q.Table != metaAccounts && q.Table != metaIdentities && q.Table != metaSignatures && q.Table != metaFolders {
				return nil, errMetadataScope
			}
			return m.execute(ctx, m.db, metadataTables[q.Table], q)
		}
		if m.scope.direct {
			return m.directQuery(ctx, q, raw)
		}
		if !m.change.locked {
			if q.Table != metaAccounts || !m.allowDraftChange(q) {
				return nil, errMetadataScope
			}
			row, err := readOne(ctx, m.tx, "SELECT id FROM mail_accounts WHERE id=? AND user_id=? AND status='active' FOR UPDATE", m.accountID, m.actor)
			if err != nil {
				return nil, err
			}
			if row == nil {
				return obj{"updatedCount": 0}, nil
			}
			m.change.locked = true
			return obj{"updatedCount": 1}, nil
		}
		if b.closing {
			return m.closeSubmissionSource(ctx, q)
		}
		if q.Operation != "insert" {
			return nil, errMetadataScope
		}
		if q.Table == submissions && b.pending == "" {
			return m.scheduleBulk(ctx, q.Data, raw)
		}
		if q.Table == "mailOutbox" && b.pending != "" && !b.outbox {
			return m.enqueueScheduled(ctx, q.Data)
		}
	}
	return nil, errMetadataScope
}
func (m *Metadata) readSubmission(ctx context.Context, q messageSelect) (any, error) {
	b := m.submission
	if q.Limit == nil || *q.Limit != 1 {
		return nil, errMetadataScope
	}
	var key string
	if len(q.Filters) == 2 && q.Filters[0].Column == "accountId" && q.Filters[0].Op == "=" && q.Filters[0].Value == m.accountID && q.Filters[1].Column == "idempotencyKey" && q.Filters[1].Op == "=" {
		key = text(q.Filters[1].Value)
	} else if len(q.Filters) == 1 && q.Filters[0].Column == "id" && q.Filters[0].Op == "=" {
		for k, id := range b.observed {
			if q.Filters[0].Value == id {
				key = k
				break
			}
		}
	}
	if _, ok := b.keys[key]; !ok {
		return nil, errMetadataScope
	}
	rows, err := readRows(ctx, m.db, `SELECT s.id::text,s.account_id::text AS "accountId",s.idempotency_key AS "idempotencyKey",s.request_fingerprint AS "requestFingerprint",s.status,s.provider_message_id AS "providerMessageId",s.requested_by AS "requestedBy",s.scheduled_at AS "scheduledAt",s.error,s.created_at AS "createdAt",s.updated_at AS "updatedAt",CASE WHEN s.compose_input IS NOT NULL THEN CASE WHEN ? THEN (s.compose_input::jsonb - 'goAttachments')::json ELSE json_build_object('sourceDraft',s.compose_input::json->'sourceDraft') END END AS "composeInput" FROM mail_submissions s JOIN mail_accounts a ON a.id=s.account_id WHERE a.id=? AND a.user_id=? AND s.requested_by=? AND s.idempotency_key=?`, m.scope.direct, m.accountID, m.actor, m.actor, key)
	if err == nil && len(rows) == 1 {
		b.observed[key] = text(rows[0]["id"])
		if m.scope.direct {
			b.direct.id = b.observed[key]
		}
	}
	return rows, err
}

func (m *Metadata) scheduleBulk(ctx context.Context, d obj, raw json.RawMessage) (any, error) {
	b := m.submission
	in := &b.input
	key := text(d["idempotencyKey"])
	idx, ok := b.keys[key]
	id := text(d["id"])
	fingerprint := text(d["requestFingerprint"])
	when, err := time.Parse(time.RFC3339Nano, text(d["scheduledAt"]))
	if !ok || err != nil || !isID(id) || len(fingerprint) != 64 || d["accountId"] != m.accountID || d["requestedBy"] != m.actor || d["status"] != "pending" || b.observed[key] != "" {
		return nil, errMetadataScope
	}
	if in.ScheduledAt != "" {
		requested, e := time.Parse(time.RFC3339Nano, in.ScheduledAt)
		if e != nil || requested.UnixMilli() != when.UnixMilli() {
			return nil, errMetadataScope
		}
	} else if time.Since(when).Abs() > time.Minute {
		return nil, errMetadataScope
	}
	var row struct {
		Data struct{ ComposeInput json.RawMessage }
	}
	if json.Unmarshal(raw, &row) != nil {
		return nil, errMetadataScope
	}
	data := row.Data.ComposeInput
	var message struct {
		composeInput
		GoAttachments json.RawMessage
	}
	if json.Unmarshal(data, &message) != nil || message.AccountID != in.AccountID || message.IdentityID != in.IdentityID || message.Key != key || message.Subject != in.Subject || len(message.To) != 1 || message.To[0] != in.Recipients[idx] || len(message.CC) != 0 || len(message.BCC) != 0 || message.DraftID != "" || message.SourceDraftID != in.SourceDraftID || message.Reply != in.Reply || message.Forward != in.Forward || message.GoAttachments != nil || string(message.SignatureID) != "null" {
		return nil, errMetadataScope
	}
	for _, attachment := range message.AttachmentIDs {
		if !slices.Contains(in.AttachmentIDs, attachment) {
			return nil, errMetadataScope
		}
	}
	res, err := m.tx.ExecContext(ctx, `INSERT INTO mail_submissions(id,account_id,idempotency_key,request_fingerprint,status,scheduled_at,requested_by,compose_input,created_at,updated_at) SELECT ?,?,?,?,'pending',?,?,?,?,? WHERE EXISTS(SELECT 1 FROM mail_identities WHERE id=? AND account_id=? AND can_send)`, id, m.accountID, key, fingerprint, d["scheduledAt"], m.actor, string(data), d["createdAt"], d["updatedAt"], in.IdentityID, m.accountID)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return nil, errMetadataScope
	}
	b.key = key
	b.pending = id
	b.scheduled = text(d["scheduledAt"])
	return obj{"insertedCount": 1}, nil
}
func (m *Metadata) enqueueScheduled(ctx context.Context, d obj) (any, error) {
	b := m.submission
	payload := object(d["payload"])
	key := "scheduled-send:" + b.pending
	if !isID(text(d["id"])) || d["aggregateId"] != b.pending || d["type"] != "sendScheduledMail" || d["deduplicationKey"] != key || d["status"] != "pending" || d["availableAt"] != b.scheduled || payload["version"] != float64(1) || payload["submissionId"] != b.pending {
		return nil, errMetadataScope
	}
	_, err := m.tx.ExecContext(ctx, `INSERT INTO mail_outbox(id,type,aggregate_id,deduplication_key,payload,status,attempts,available_at,created_at) VALUES(?,'sendScheduledMail',?,?,?,'pending',0,?,?)`, d["id"], b.pending, key, encode(sendTask{Version: 1, SubmissionID: b.pending}), b.scheduled, d["createdAt"])
	if err != nil {
		return nil, err
	}
	b.outbox = true
	return obj{"insertedCount": 1}, nil
}
func (m *Metadata) extendSubmissionFiles(ctx context.Context, q metadataQuery) (any, error) {
	in := &m.submission.input
	expires, err := time.Parse(time.RFC3339Nano, text(q.Data["expiresAt"]))
	if err != nil || len(q.Conditions) != 3 || q.Conditions[0] != (metadataCondition{"userId", "=", m.actor}) || q.Conditions[1].Column != "id" || q.Conditions[1].Operator != "in" || q.Conditions[2] != (metadataCondition{"expiresAt", "<", q.Data["expiresAt"]}) {
		return nil, errMetadataScope
	}
	scheduled, _ := time.Parse(time.RFC3339Nano, in.ScheduledAt)
	if time.Since(expires.Add(-30*24*time.Hour)).Abs() > time.Minute && time.Since(expires.Add(-24*time.Hour)).Abs() > time.Minute && scheduled.Add(24*time.Hour).UnixMilli() != expires.UnixMilli() {
		return nil, errMetadataScope
	}
	ids, _ := q.Conditions[1].Value.([]any)
	if len(ids) == 0 || len(ids) > len(m.draft.attachmentIDs) {
		return nil, errMetadataScope
	}
	for _, id := range ids {
		if !slices.Contains(m.draft.attachmentIDs, text(id)) {
			return nil, errMetadataScope
		}
	}
	args := []any{expires, m.actor, expires}
	for _, id := range ids {
		if isID(text(id)) {
			args = append(args, id)
		}
	}
	if len(args) == 3 {
		return obj{"updatedCount": 0}, nil
	}
	res, err := m.db.ExecContext(ctx, "UPDATE mail_outbound_attachments SET expires_at=? WHERE user_id=? AND expires_at<? AND id IN ("+placeholders(len(args)-3)+")", args...)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	return obj{"updatedCount": n}, err
}
func (m *Metadata) closeSubmissionSource(ctx context.Context, q metadataQuery) (any, error) {
	b := m.submission
	if q.Table == metaMessages && q.Operation == "select" {
		in := &b.input
		target := firstNonblank(in.DraftID, in.SourceDraftID)
		if in.DraftKey == "" && target == "" {
			return nil, errMetadataScope
		}
		pred, arg := "id=?", target
		if in.DraftKey != "" {
			b.draftKeys = []string{"local-draft:" + in.DraftKey}
		}
		if arg == "" {
			pred, arg = "provider_message_id=?", b.draftKeys[0]
		} else if !isID(arg) {
			return nil, errMetadataScope
		}
		rows, err := readRows(ctx, m.tx, `SELECT id::text,provider_message_id AS "providerMessageId",provider_draft_message_id AS "providerDraftMessageId" FROM mail_messages WHERE account_id=? AND draft AND `+pred+" FOR UPDATE", m.accountID, arg)
		if err != nil {
			return nil, err
		}
		m.messageID = ""
		if len(rows) == 1 {
			m.messageID = text(rows[0]["id"])
			b.draftKeys = append(b.draftKeys, text(rows[0]["providerMessageId"]), text(rows[0]["providerDraftMessageId"]))
		}
		return obj{"rows": rows}, nil
	}
	if q.Table == metaDraftStates {
		switch q.Operation {
		case "select":
			if len(q.Conditions) != 2 || q.Conditions[1].Column != "providerMessageId" {
				return nil, errMetadataScope
			}
			key := text(q.Conditions[1].Value)
			if key == "" || !slices.Contains(b.draftKeys, key) {
				return nil, errMetadataScope
			}
			rows, err := readRows(ctx, m.tx, "SELECT id::text FROM mail_draft_states WHERE account_id=? AND provider_message_id=?", m.accountID, key)
			if err != nil {
				return nil, err
			}
			b.stateID = ""
			if len(rows) == 1 {
				b.stateID = text(rows[0]["id"])
			}
			return obj{"rows": rows}, nil
		case "update":
			if b.stateID == "" || !q.matchesID(b.stateID) || q.Data["closed"] != true {
				return nil, errMetadataScope
			}
			_, err := m.tx.ExecContext(ctx, "UPDATE mail_draft_states SET closed=TRUE WHERE id=? AND account_id=?", b.stateID, m.accountID)
			return obj{"updatedCount": 1}, err
		case "insert":
			key := text(q.Data["providerMessageId"])
			if key == "" || !slices.Contains(b.draftKeys, key) || q.Data["accountId"] != m.accountID || q.Data["closed"] != true || !isID(text(q.Data["id"])) {
				return nil, errMetadataScope
			}
			_, err := m.tx.ExecContext(ctx, "INSERT INTO mail_draft_states(id,account_id,provider_message_id,revision,closed) VALUES(?,?,?,0,TRUE)", q.Data["id"], m.accountID, key)
			return obj{"insertedCount": 1}, err
		}
	}
	if q.Operation == "delete" && isID(m.messageID) {
		switch q.Table {
		case metaMessages, metaMessageFolders, metaMessageLabels, metaParticipants:
			return m.execute(ctx, m.tx, metadataTables[q.Table], q)
		}
	}
	return nil, errMetadataScope
}
