package mail

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"nocobase.local/server/internal/mailtransport"
)

func (m *Metadata) fetchContent(ctx context.Context, account, row obj, id string) (any, error) {
	if row["provider_message_id"] != id || strings.HasPrefix(id, "local-draft:") {
		return nil, errMetadataScope
	}
	s := m.job.service
	remote, err := s.remoteID(ctx, account, row, "")
	if err != nil {
		return nil, err
	}
	client, err := s.accountTransport(ctx, account)
	if err != nil {
		return nil, err
	}
	message, err := client.GetMessage(ctx, transportAccount(account), remote)
	if err != nil {
		return nil, err
	}
	if account["provider_type"] != "imap-smtp" && message.ProviderMessageID != remote {
		return nil, mailtransport.ErrNotFound
	}
	m.change.contentID = id
	return obj{"providerMessageId": id, "text": nullable(message.Text), "html": nullable(message.HTML), "size": message.Size, "attachments": nonNil(message.Attachments), "contentStatus": firstNonblank(message.ContentStatus, "complete"), "contentError": nullable(message.ContentError)}, nil
}

func (m *Metadata) contentLocations(ctx context.Context, q metadataQuery) (any, error) {
	c := &m.change
	if m.tx == nil || !q.Transaction || !c.locked || c.contentID == "" || q.Table != metaMessages || !slices.Equal(q.Conditions, []metadataCondition{
		{"mailMessages.accountId", "=", m.accountID}, {"mailMessages.id", "=", m.messageID}, {"mailMessages.providerMessageId", "=", c.contentID},
	}) {
		return nil, errMetadataScope
	}
	rows, err := readRows(ctx, m.tx, `SELECT m.imap_id_source AS "imapIdSource", l.provider_folder_id AS "providerFolderId", l.uid_validity AS "uidValidity", l.uid, l.status
 FROM mail_messages m LEFT JOIN mail_message_imap_locations l ON l.account_id=m.account_id AND l.message_id=m.id
 WHERE m.account_id=? AND m.id=? AND m.provider_message_id=?`, m.accountID, m.messageID, c.contentID)
	if err != nil {
		return nil, err
	}
	c.contentChecked = len(rows) > 0
	return obj{"rows": rows}, nil
}

func (m *Metadata) allowContentUpdate(q metadataQuery) bool {
	c := &m.change
	if !c.contentChecked || q.Operation != "update" || len(q.Data) != 6 {
		return false
	}
	conditions := []metadataCondition{{"accountId", "=", m.accountID}, {"id", "=", m.messageID}, {"providerMessageId", "=", c.contentID}}
	if q.Data["contentStatus"] != "complete" {
		conditions = append(conditions, metadataCondition{"contentStatus", "!=", "complete"})
	}
	if !slices.Equal(q.Conditions, conditions) {
		return false
	}
	c.contentChecked = false
	return true
}

func contentValue(column string, value any) (any, error) {
	switch column {
	case "attachments":
		if _, ok := value.([]any); !ok {
			return nil, errMetadataScope
		}
		b, err := json.Marshal(value)
		return string(b), err
	case "size":
		if value == nil {
			return nil, nil
		}
		n, ok := value.(float64)
		if !ok || n < 0 || n != float64(int32(n)) {
			return nil, errMetadataScope
		}
		return int64(n), nil
	case "contentStatus":
		if value != "complete" && value != "deferred" && value != "failed" {
			return nil, errMetadataScope
		}
	}
	return metadataWriteValue(column, value)
}
