package mail

import (
	"context"
	"encoding/json"
	"strings"

	"nocobase.local/server/internal/mailtransport"
)

type messageTarget struct{ AccountID, MessageID string }
type messageCommand struct {
	Action           string
	Items            []messageTarget
	ProviderFolderID string
	SourceProviderFolderID string
	Permanently      bool
	Read, Starred    *bool
	Note             json.RawMessage
	Todo             *bool
}

type messageOperation struct {
	AccountID, MessageID, ProviderID, Method, Destination string
	Value                                                 bool
}

type messageMutation struct {
	contentID string
	contentChecked bool
	locked bool
	messageCommand
	pending                                            *messageOperation
	attemptedRead, attemptedStarred, attemptedTransfer bool
	read, starred                                      bool
	moved, destination                                 string
	deleted                                            bool
}

func (m *Metadata) BindMessageBody(body []byte) {
	if m.scope.bulk || m.scope.direct {
		m.bindSubmission(body)
		return
	}
	if m.scope.job == changeFolders {
		var input folderInput
		if json.Unmarshal(body, &input) == nil { m.job.input = input }
		return
	}
	if m.scope.drafts {
		m.bindDraft(body)
		return
	}
	if m.scope.writeTable != metaMessages || m.change.Action == "delete" {
		return
	}
	var cmd messageCommand
	if json.Unmarshal(body, &cmd) != nil {
		return
	}
	if !m.scope.teamRead {
		cmd.Action = m.change.Action
		cmd.Items = nil
	}
	m.change.messageCommand = cmd
}

func (m *Metadata) bindTarget(raw json.RawMessage) (any, error) {
	c := &m.change
	var target messageTarget
	if m.scope.writeTable != metaMessages || !m.scope.teamRead || m.tx != nil || c.pending != nil || len(c.Items) == 0 || len(c.Items) > 100 || json.Unmarshal(raw, &target) != nil || c.Items[0] != target {
		return nil, errMetadataScope
	}
	cmd := c.messageCommand
	cmd.Items = cmd.Items[1:]
	*c = messageMutation{messageCommand: cmd}
	m.accountID, m.messageID = target.AccountID, target.MessageID
	if !isID(m.accountID) || !isID(m.messageID) {
		return nil, errMetadataScope
	}
	return obj{}, nil
}

func (m *Metadata) queueMessage(raw json.RawMessage) error {
	c := &m.change
	var op messageOperation
	if m.scope.writeTable != metaMessages || m.tx != nil || c.pending != nil || json.Unmarshal(raw, &op) != nil || op.AccountID != m.accountID || op.MessageID != "" && op.MessageID != m.messageID || !isID(m.accountID) || !isID(m.messageID) || op.ProviderID == "" {
		return errMetadataScope
	}
	if m.scope.content && op.Method != "content" {
		return errMetadataScope
	}
	switch op.Method {
	case "content":
		if !m.scope.content || c.contentID != "" {
			return errMetadataScope
		}
	case "read":
		if c.attemptedRead || !(c.Action == "patch" && c.Read != nil && *c.Read == op.Value || c.Action == "markRead" && op.Value || c.Action == "markUnread" && !op.Value) {
			return errMetadataScope
		}
		c.attemptedRead = true
	case "starred":
		if c.attemptedStarred || !(c.Action == "patch" && c.Starred != nil && *c.Starred == op.Value || c.Action == "star" && op.Value || c.Action == "unstar" && !op.Value) {
			return errMetadataScope
		}
		c.attemptedStarred = true
	case "move":
		if c.attemptedTransfer || op.Destination == "" || !(c.Action == "move" && c.ProviderFolderID == op.Destination || c.Action == "archive" || c.Action == "delete" && !c.Permanently) {
			return errMetadataScope
		}
		c.attemptedTransfer = true
	case "delete":
		if c.attemptedTransfer || c.Action != "delete" || c.Permanently != op.Value && (m.scope.teamRead || !op.Value) {
			return errMetadataScope
		}
		c.attemptedTransfer = true
	default:
		return errMetadataScope
	}
	c.pending = &op
	return nil
}

func (m *Metadata) RunMessageOperation(ctx context.Context) (any, error) {
	if m.callback != nil {
		return m.exchangeCode(ctx)
	}
	if m.scope.direct {
		return m.runDirect(ctx)
	}
	if m.connection != nil {
		return m.connectProvider(ctx)
	}
	if m.scope.upload {
		return m.upload.run(ctx)
	}
	if m.scope.download != "" {
		return m.openDownload(ctx)
	}
	c := &m.change
	op := c.pending
	c.pending = nil
	if op == nil || m.tx != nil {
		return nil, errMetadataScope
	}
	value, err := m.applyProviderOperation(ctx, op)
	if err != nil {
		return obj{"ok": false, "error": publicFailure(err)}, nil
	}
	return obj{"ok": true, "value": value}, nil
}

func (m *Metadata) applyProviderOperation(ctx context.Context, op *messageOperation) (any, error) {
	s := m.job.service
	account, err := s.lookupAccount(ctx, m.accountID, m.actor, m.scope.teamRead, true, false)
	if err != nil {
		return nil, err
	}
	row, err := readOne(ctx, s.sql, `SELECT id,account_id,provider_message_id,provider_draft_message_id,scheduled_submission_id,draft,"read",starred,received_at,imap_id_source,provider_draft_message_id_source FROM mail_messages WHERE account_id=? AND id=?`, m.accountID, m.messageID)
	if err != nil {
		return nil, err
	}
	if row == nil || m.scope.teamRead && boolean(row["draft"]) {
		return nil, mailtransport.ErrNotFound
	}
	if op.Method == "content" {
		return m.fetchContent(ctx, account, row, op.ProviderID)
	}
	provider := firstNonblank(text(row["provider_draft_message_id"]), text(row["provider_message_id"]))
	if op.Method == "delete" && op.Value != m.change.Permanently && !strings.HasPrefix(text(row["provider_message_id"]), "local-draft:") {
		return nil, errMetadataScope
	}
	if (op.Method == "delete" || op.Method == "move") && row["scheduled_submission_id"] != nil {
		return nil, errMetadataScope
	}
	if op.ProviderID != provider || strings.HasPrefix(provider, "local-draft:") {
		return nil, errMetadataScope
	}
	c := &m.change
	if op.Method == "move" {
		folder, e := readOne(ctx, s.sql, `SELECT type FROM mail_folders WHERE account_id=? AND provider_folder_id=?`, m.accountID, op.Destination)
		if e != nil {
			return nil, e
		}
		if folder == nil || c.Action == "archive" && folder["type"] != "archive" || c.Action == "delete" && folder["type"] != "trash" {
			return nil, errMetadataScope
		}
	}
	if account["provider_type"] == "imap-smtp" {
		return m.applyIMAP(ctx, op, account, row)
	}
	remote := provider
	client, err := s.accountTransport(ctx, account)
	if err != nil {
		return nil, err
	}
	a := transportAccount(account)
	switch op.Method {
	case "read":
		err = client.SetRead(ctx, a, remote, op.Value)
		c.read = err == nil
	case "starred":
		err = client.SetStarred(ctx, a, remote, op.Value)
		c.starred = err == nil
	case "move":
		moved, e := client.Move(ctx, a, remote, op.Destination)
		if e != nil {
			return nil, e
		}
		c.moved, c.destination = firstNonblank(moved, provider), op.Destination
		return obj{"providerMessageId": c.moved}, nil
	case "delete":
		err = client.Delete(ctx, a, remote, op.Value)
		c.deleted = err == nil
	default:
		return nil, errMetadataScope
	}
	return nil, err
}

func (m *Metadata) allowMessageChange(q metadataQuery) bool {
	c := &m.change
	if !q.Transaction || !isID(m.accountID) || !isID(m.messageID) {
		return false
	}
	if m.scope.content {
		if q.Table == metaAccounts {
			return c.contentID != "" && q.Operation == "update" && q.Data["id"] == m.accountID && len(q.Conditions) == 2 && q.matchesID(m.accountID) && q.Conditions[1] == (metadataCondition{"status", "!=", "removing"})
		}
		return c.locked && q.Table == metaMessages && m.allowContentUpdate(q)
	}
	if q.Table != metaAccounts && !c.locked {
		return false
	}
	switch q.Table {
	case metaAccounts:
		return q.Operation == "update" && q.Data["id"] == m.accountID
	case metaMessages:
		if q.Operation == "delete" {
			return c.deleted
		}
		if q.Operation != "update" {
			return false
		}
		for key, v := range q.Data {
			switch key {
			case "read":
				if c.Action == "patch" {
					if c.Read == nil || v != *c.Read || c.attemptedRead && !c.read {
						return false
					}
				} else if !c.read || v != (c.Action == "markRead") {
					return false
				}
			case "starred":
				if c.Action == "patch" {
					if c.Starred == nil || v != *c.Starred || c.attemptedStarred && !c.starred {
						return false
					}
				} else if !c.starred || v != (c.Action == "star") {
					return false
				}
			case "note":
				var note any
				if v != nil {
					if _, ok := v.(string); !ok {
						return false
					}
				}
				if m.scope.teamRead || json.Unmarshal(c.Note, &note) != nil || note != v {
					return false
				}
			case "todo":
				if m.scope.teamRead || c.Todo == nil || v != *c.Todo {
					return false
				}
			case "providerMessageId", "providerDraftMessageId":
				if c.moved == "" || v != c.moved {
					return false
				}
			case "updatedAt":
			default:
				return false
			}
		}
		return true
	case metaMessageFolders:
		if q.Operation == "delete" {
			return c.deleted || c.moved != ""
		}
		return c.moved != "" && q.Operation == "insert" && q.Data["messageId"] == m.messageID && q.Data["accountId"] == m.accountID && q.Data["providerFolderId"] == c.destination
	case metaDraftStates:
		if m.scope.teamRead || c.Action != "delete" || !c.deleted || q.Data["closed"] != true {
			return false
		}
		if q.Operation == "update" {
			return len(q.Data) == 1
		}
		return q.Operation == "insert" && q.Data["accountId"] == m.accountID && q.Data["revision"] == float64(0)
	case metaMessageLabels, metaParticipants:
		return c.deleted && q.Operation == "delete"
	}
	return false
}

func (m *Metadata) applyIMAP(ctx context.Context, op *messageOperation, account, row obj) (any, error) {
	s := m.job.service
	query := `SELECT provider_folder_id,uid_validity,uid FROM mail_message_imap_locations WHERE account_id=? AND message_id=? AND status='valid'`
	args := []any{m.accountID, m.messageID}
	if op.Method == "move" && m.change.SourceProviderFolderID != "" {
		query += " AND provider_folder_id=?"
		args = append(args, m.change.SourceProviderFolderID)
	}
	locations, err := readRows(ctx, s.sql, query+" ORDER BY provider_folder_id,uid", args...)
	if err != nil {
		return nil, err
	}
	if len(locations) == 0 {
		return nil, mailtransport.ErrNotFound
	}
	if op.Method == "move" {
		if len(locations) != 1 {
			return nil, &mailtransport.ProviderError{Code: "MAIL_IMAP_MOVE_SOURCE_AMBIGUOUS", Category: "configuration"}
		}
		_, err = s.moveStored(ctx, account, row, op.Destination, text(locations[0]["provider_folder_id"]))
		return obj{"providerMessageId": op.ProviderID}, err
	}
	client, err := s.accountTransport(ctx, account)
	if err != nil {
		return nil, err
	}
	a := transportAccount(account)
	for _, location := range locations {
		key := encodeLocation(location)
		switch op.Method {
		case "read":
			err = client.SetRead(ctx, a, key, op.Value)
		case "starred":
			err = client.SetStarred(ctx, a, key, op.Value)
		case "delete":
			err = client.Delete(ctx, a, key, op.Value)
		default:
			return nil, errMetadataScope
		}
		if err != nil {
			return nil, err
		}
		err = s.atomic(ctx, func(tx sqlWriter) error {
			if op.Method == "delete" {
				return removeSyncMessage(ctx, tx, account, key)
			}
			column := `"read"`
			if op.Method == "starred" {
				column = "starred"
			}
			result, e := tx.ExecContext(ctx, `UPDATE mail_message_imap_locations SET `+column+`=?,updated_at=? WHERE account_id=? AND message_id=? AND provider_folder_id=? AND uid_validity=? AND uid=? AND status='valid'`, op.Value, now(), m.accountID, m.messageID, location["provider_folder_id"], location["uid_validity"], location["uid"])
			if e != nil {
				return e
			}
			if n, e := result.RowsAffected(); e != nil || n != 1 {
				return mailtransport.ErrNotFound
			}
			return refreshIMAPFlags(ctx, tx, account["id"], m.messageID)
		})
		if err != nil {
			return nil, err
		}
	}
	return nil, nil
}
