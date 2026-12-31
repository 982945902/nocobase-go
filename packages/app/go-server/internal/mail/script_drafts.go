package mail

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"nocobase.local/server/internal/apierror"
)

var draftScope = metadataScope{drafts: true, messages: true, transaction: true, reads: []string{metaAccounts, metaIdentities, metaMessages, metaDraftStates, metaIMAPLocations, submissions}}

const draftMessageColumns = "id accountId contentStatus contentError size providerMessageId providerDraftId providerDraftMessageId internetMessageId providerConversationId senderSearch recipientsSearch sender recipients replyTo inReplyTo references subject preview text html receivedAt sentAt sortAt read starred draft attachments note todo draftConflict draftSource remoteDraftFingerprint createdAt updatedAt"

var draftMessageTable = newMetadataTable("mail_messages", "id accountId draft providerMessageId providerDraftMessageId scheduledSubmissionId imapIdSource providerDraftMessageIdSource createdAt updatedAt contentStatus note todo")
var draftSubmissionTable = newMetadataTable("mail_submissions", "accountId providerMessageId status")

type draftMutation struct {
	providerID    string
	targetID      string
	attachmentIDs []string
	written       bool
}

func (m *Metadata) bindDraft(body []byte) {
	if m.accountID != "" {
		m.draft.targetID = m.messageID
		return
	}
	var in struct {
		AccountID, DraftMessageID, IdempotencyKey string
		DraftKey                                  *string
		AttachmentIDs                             []string
	}
	if json.Unmarshal(body, &in) != nil {
		return
	}
	m.accountID = in.AccountID
	m.draft.targetID = in.DraftMessageID
	m.draft.attachmentIDs = in.AttachmentIDs
	key := in.IdempotencyKey
	if in.DraftKey != nil {
		key = *in.DraftKey
	}
	m.draft.providerID = "local-draft:" + key
}

func (m *Metadata) lockDraft(ctx context.Context, conn reader) error {
	d := &m.draft
	d.written = false
	predicate, value := "provider_message_id=?", d.providerID
	if d.targetID != "" {
		if !isID(d.targetID) {
			return errMetadataScope
		}
		predicate, value = "id=?", d.targetID
	}
	row, err := readOne(ctx, conn, `SELECT id,provider_message_id FROM mail_messages WHERE account_id=? AND draft AND `+predicate+" FOR UPDATE", m.accountID, value)
	if err != nil {
		return err
	}
	if row == nil {
		if d.targetID != "" {
			return errMetadataScope
		}
		m.messageID = ""
	} else {
		m.messageID = text(row["id"])
		d.providerID = text(row["provider_message_id"])
	}
	return nil
}

func (m *Metadata) draftOwnership(s *metadataSQL, table string) []string {
	where := []string{"t.account_id=" + s.bind(m.accountID)}
	switch table {
	case metaMessages:
		where = append(where, "t.draft")
	case submissions:
		where = append(where, "t.status='accepted'")
	}
	return append(where, "t.provider_message_id="+s.bind(m.draft.providerID))
}

func (m *Metadata) allowDraftChange(q metadataQuery) bool {
	if !q.Transaction || !isID(m.accountID) {
		return false
	}
	data := q.Data
	if q.Table == metaAccounts {
		if q.Operation != "update" || len(data) != 1 || data["id"] != m.accountID || !q.matchesID(m.accountID) {
			return false
		}
		for _, condition := range q.Conditions {
			if condition.Column == "status" && condition.Operator == "!=" && condition.Value == "removing" {
				return true
			}
		}
		return false
	}
	if !m.change.locked {
		return false
	}
	d := &m.draft
	switch q.Table {
	case metaDraftStates:
		if q.Operation == "update" {
			return len(data) == 1 && (data["revision"] != nil || data["closed"] == true && !strings.HasPrefix(d.providerID, "local-draft:"))
		}
		return q.Operation == "insert" && data["accountId"] == m.accountID && data["providerMessageId"] == d.providerID && data["closed"] == false
	case metaMessages:
		if q.Operation == "update" && !strings.HasPrefix(d.providerID, "local-draft:") {
			return q.matchesID(m.messageID) && len(data) == 4 && data["providerMessageId"] == "local-draft:"+m.messageID && data["providerDraftMessageId"] != nil && data["imapIdSource"] == nil
		}
		id, ok := metadataUUID(data["id"])
		if !ok || d.written || data["accountId"] != m.accountID || data["draft"] != true || data["providerMessageId"] != d.providerID || !strings.HasPrefix(d.providerID, "local-draft:") {
			return false
		}
		return q.Operation == "insert" && m.messageID == "" || q.Operation == "update" && id == m.messageID && q.matchesID(id)
	case metaMessageFolders, metaParticipants:
		if !d.written {
			return false
		}
		if q.Operation == "delete" {
			return true
		}
		if q.Operation != "insert" || data["accountId"] != m.accountID || data["messageId"] != m.messageID {
			return false
		}
		if q.Table == metaMessageFolders {
			return data["providerFolderId"] == localDraftFolder
		}
		return data["role"] == "from" || data["role"] == "to" || data["role"] == "cc"
	}
	return false
}

func draftValue(column string, value any) (any, error) {
	switch column {
	case "sortAt":
		return metadataWriteValue("createdAt", value)
	case "revision":
		n, ok := value.(float64)
		if !ok || n < 0 || n != float64(int64(n)) {
			return nil, errMetadataScope
		}
		return int64(n), nil
	case "draft":
		if value != true {
			return nil, errMetadataScope
		}
		return true, nil
	case "sender", "recipients", "replyTo", "references", "attachments", "draftConflict", "contentError":
		if value == nil {
			return nil, nil
		}
		b, err := json.Marshal(value)
		return string(b), err
	}
	return metadataWriteValue(column, value)
}

func (m *Metadata) draftAttachment(ctx context.Context, raw json.RawMessage) (any, error) {
	var in struct{ ID string }
	if json.Unmarshal(raw, &in) != nil {
		return nil, errMetadataScope
	}
	for _, id := range m.draft.attachmentIDs {
		if id != in.ID {
			continue
		}
		row, err := m.job.service.readOutboundAttachment(ctx, m.db, m.actor, id)
		var api *apierror.Error
		if errors.As(err, &api) && api.HTTPStatus() == 404 {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return obj{"fileName": row["file_name"], "contentType": row["content_type"], "size": row["size"]}, nil
	}
	return nil, errMetadataScope
}
func (m *Metadata) draftBatch(ctx context.Context, q metadataQuery) (any, error) {
	if m.tx == nil || !q.Transaction || q.Operation != "insert" || q.Data != nil || len(q.Batch) == 0 || len(q.Batch) > 100 {
		return nil, errMetadataScope
	}
	if q.Table != metaParticipants {
		if len(q.Batch) != 1 || (q.Table != metaMessages && q.Table != metaMessageFolders) {
			return nil, errMetadataScope
		}
		q.Data = q.Batch[0]
		if !m.allowDraftChange(q) {
			return nil, errMetadataScope
		}
		return m.execute(ctx, m.tx, metadataTables[q.Table], q)
	}
	var sql metadataSQL
	rows := make([]string, 0, len(q.Batch))
	for _, item := range q.Batch {
		q.Data = item
		if !m.allowDraftChange(q) {
			return nil, errMetadataScope
		}
		address, ok := item["address"].(string)
		domain, valid := item["domain"].(string)
		if !ok || !valid {
			return nil, errMetadataScope
		}
		rows = append(rows, "("+sql.bind(m.accountID)+","+sql.bind(m.messageID)+","+sql.bind(item["role"])+","+sql.bind(address)+","+sql.bind(domain)+")")
	}
	_, err := m.tx.ExecContext(ctx, "INSERT INTO mail_message_participants (account_id,message_id,role,address,domain) VALUES "+strings.Join(rows, ","), sql.args...)
	if err != nil {
		return nil, errors.New("mail participant write failed")
	}
	return obj{"insertedCount": len(rows)}, nil
}
