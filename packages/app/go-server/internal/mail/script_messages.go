package mail

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const (
	messageDetail      = "/mail/accounts/:accountId/messages/:messageId"
	conversationDetail = "/mail/accounts/:accountId/conversations/:conversationId/messages"
)

var logTables = map[string]metadataTable{
	metaSyncStates: newMetadataTable("mail_sync_states", "accountId lastSyncedAt"),
	metaSyncRuns: newMetadataTable("mail_sync_runs", "id accountId mode phase status policy historyComplete recovering pendingMessages processedMessages processedPages error createdAt updatedAt completedAt"),
	"mailSubmissions": newMetadataTable("mail_submissions", "id accountId idempotencyKey composeInput status providerMessageId scheduledAt error createdAt updatedAt"),
}

var messageTables = map[string]metadataTable{
	"mailMessages":            newMetadataTable("mail_messages", "id accountId providerMessageId providerDraftId providerDraftMessageId internetMessageId providerConversationId sender senderSearch recipientsSearch recipients replyTo inReplyTo references subject preview text html note contentStatus contentError size receivedAt sentAt sortAt read starred draft todo attachments draftConflict draftSource scheduledSubmissionId remoteDraftFingerprint createdAt updatedAt"),
	"mailMessageFolders":      newMetadataTable("mail_message_folders", "accountId messageId providerFolderId"),
	"mailMessageParticipants": newMetadataTable("mail_message_participants", "accountId messageId address domain"),
	"mailMessageLabels":       newMetadataTable("mail_message_labels", "messageId labelId"),
	"mailDraftStates":         newMetadataTable("mail_draft_states", "accountId providerMessageId revision"),
	"mailSubmissions":         newMetadataTable("mail_submissions", "id accountId idempotencyKey requestFingerprint status providerMessageId scheduledAt error createdAt updatedAt"),
	metaFolders:               metadataTables[metaFolders],
	metaAccounts:              newMetadataTable("mail_accounts", "id userId status"),
}

type messageSelect struct {
	Table   string
	Columns []struct {
		Column, Alias string
		Distinct      bool
	}
	Filters       []messageFilter
	Group         []string
	Order         []struct{ Column, Direction string }
	Distinct      bool
	Limit, Offset *int
}
type messageFilter struct {
	Column, Op, Ref string
	Value           any
	Query           *messageSelect
	Terms           []messageFilter
}
type messageSource struct {
	name   string
	table  metadataTable
	parent *messageSource
	teamRead bool
	processing bool
}

func (s *messageSource) column(ref string) (string, string, error) {
	name, column, qualified := strings.Cut(ref, ".")
	if qualified {
		for s != nil && s.name != name {
			s = s.parent
		}
	} else {
		column = ref
	}
	if s == nil || !s.table.hasColumn(column) {
		return "", "", errMetadataScope
	}
	if s.teamRead && s.table.name == "mail_messages" {
		if s.processing {
			switch column {
			case "sender", "senderSearch", "recipientsSearch", "subject", "text", "html", "preview", "contentError":
				return "NULL", column, nil
			case "recipients":
				return "'{}'", column, nil
			case "replyTo", "references", "attachments":
				return "'[]'", column, nil
			}
		}
		switch column {
		case "note", "todo", "draftConflict", "draftSource", "remoteDraftFingerprint", "scheduledSubmissionId":
			return "NULL", column, nil
		}
	}
	return s.name + "." + metadataColumn(column), column, nil
}

type messageSQL struct {
	metadataSQL
	actor, accountID, messageID, conversationID string
	logTable, syncRunID string
	folders bool
	removal bool
	managed bool
	teamRead bool
	processing bool
}

func (m *Metadata) readMessages(ctx context.Context, raw json.RawMessage) (any, error) {
	var query messageSelect
	if (!m.scope.messages && m.scope.logTable == "") || m.tx != nil || json.Unmarshal(raw, &query) != nil {
		return nil, errMetadataScope
	}
	if m.scope.writeTable == metaMessages && m.scope.teamRead && (!isID(m.messageID) || !isID(m.accountID)) {
		return nil, errMetadataScope
	}
	if m.scope.folderPreview && (query.Table != metaMessages || len(query.Columns) != 1 || query.Columns[0].Column != "*" || query.Columns[0].Alias != "count") {
		return nil, errMetadataScope
	}
	compiler := messageSQL{folders: m.scope.folderPreview, actor: m.actor, accountID: m.accountID, messageID: m.messageID, conversationID: m.conversationID, logTable: m.scope.logTable, syncRunID: m.syncRunID, managed: m.scope.managed, teamRead: m.scope.teamRead, processing:m.scope.teamRead && m.scope.writeTable==metaMessages}
	statement, err := compiler.compile(&query, nil, 0)
	if err != nil {
		return nil, err
	}
	rows, err := readRows(ctx, m.db, statement, compiler.args...)
	if err != nil {
		return nil, errors.New("mailbox query failed")
	}
	for _, row := range rows {
		if err := m.projectMailLog(row); err != nil {
			return nil, err
		}
		for key, value := range row {
			if stamp, ok := value.(time.Time); ok {
				row[key] = stamp.UTC().Format("2006-01-02T15:04:05.000Z")
			}
		}
	}
	return rows, nil
}

func (m *Metadata) projectMailLog(row obj) error {
	if !m.scope.managed {
		if input := row["composeInput"]; input != nil {
			fields, err := submissionLogInput(text(input))
			if err != nil {
				return err
			}
			row["composeInput"] = fields
		}
		return nil
	}
	if input := row["composeInput"]; input != nil {
		var counts struct {
			To  []struct{} `json:"to"`
			CC  []struct{} `json:"cc"`
			BCC []struct{} `json:"bcc"`
		}
		if json.Unmarshal([]byte(text(input)), &counts) != nil {
			return errors.New("invalid stored mail recipients")
		}
		row["composeInput"] = counts
	}
	if problem := row["error"]; problem != nil {
		var failure struct {
			Code       string `json:"code"`
			Category   string `json:"category"`
			Retryable  bool   `json:"retryable"`
			RetryAfter *int64 `json:"retryAfterMs,omitempty"`
			ReasonCode string `json:"reasonCode,omitempty"`
		}
		if json.Unmarshal([]byte(text(problem)), &failure) != nil {
			return errors.New("invalid stored mail failure")
		}
		row["error"] = failure
	}
	delete(row, "providerMessageId")
	return nil
}

func submissionLogInput(value string) (obj, error) {
	var input struct {
		To, CC, BCC, Subject, Text, HTML, AttachmentIDs json.RawMessage
		AttachmentContentIDs                            map[string]string
		DeliverySnapshot                                *struct {
			Attachments []struct{ OutboundAttachmentID, ContentID string }
		}
	}
	if json.Unmarshal([]byte(value), &input) != nil {
		return nil, errors.New("invalid stored mail composition")
	}
	fields := obj{}
	for name, raw := range map[string]json.RawMessage{"to": input.To, "cc": input.CC, "bcc": input.BCC, "subject": input.Subject, "text": input.Text, "html": input.HTML, "attachmentIds": input.AttachmentIDs} {
		if raw != nil {
			fields[name] = raw
		}
	}
	attachments := make([]obj, 0, len(input.AttachmentContentIDs))
	for id, cid := range input.AttachmentContentIDs {
		attachments = append(attachments, obj{"outboundAttachmentId": id, "contentId": cid})
	}
	if input.DeliverySnapshot != nil {
		for _, a := range input.DeliverySnapshot.Attachments {
			attachments = append(attachments, obj{"outboundAttachmentId": a.OutboundAttachmentID, "contentId": a.ContentID})
		}
	}
	if len(attachments) > 0 {
		fields["deliverySnapshot"] = obj{"attachments": attachments}
	}
	return fields, nil
}

func (q *messageSQL) ownership(s *messageSource) string {
	if q.removal { return q.removalGuard(s) }
	if q.teamRead {
		switch s.table.name {
		case "mail_messages":
			guard := "NOT " + s.name + ".draft"
			if q.messageID != "" {
				guard += " AND " + s.name + ".id=" + q.bind(q.messageID) + " AND " + s.name + ".account_id=" + q.bind(q.accountID)
			}
			return guard
		case "mail_message_folders", "mail_message_participants":
			guard := "EXISTS (SELECT 1 FROM mail_messages msg WHERE msg.id=" + s.name + ".message_id AND NOT msg.draft"
			if q.messageID != "" {
				guard += " AND msg.id=" + q.bind(q.messageID) + " AND msg.account_id=" + q.bind(q.accountID)
			}
			return guard + ")"
		case "mail_folders":
			if q.processing {return s.name+".account_id="+q.bind(q.accountID)}
			return "TRUE"
		default:
			return "FALSE"
		}
	}
	if q.managed && q.logTable != "" {
		return "TRUE"
	}
	actor := q.bind(q.actor)
	if s.table.name == "mail_accounts" {
		return s.name + ".user_id=" + actor
	}
	var guard string
	if s.table.name == "mail_message_labels" {
		guard = "EXISTS (SELECT 1 FROM mail_messages msg JOIN mail_accounts own ON own.id=msg.account_id JOIN mail_labels lbl ON lbl.id=" + s.name + ".label_id WHERE msg.id=" + s.name + ".message_id AND lbl.owner_id=own.user_id AND own.user_id=" + actor
	} else {
		guard = "EXISTS (SELECT 1 FROM mail_accounts own WHERE own.id=" + s.name + ".account_id AND own.user_id=" + actor
	}
	if q.accountID != "" {
		guard += " AND own.id=" + q.bind(q.accountID)
	}
	guard += ")"
	if q.syncRunID != "" && s.table.name == "mail_sync_runs" {
		guard += " AND " + s.name + ".id=" + q.bind(q.syncRunID)
	}
	if s.table.name == "mail_messages" {
		if q.messageID != "" {
			guard += " AND " + s.name + ".id=" + q.bind(q.messageID)
		}
		if q.conversationID != "" {
			guard += " AND " + s.name + ".provider_conversation_id=" + q.bind(q.conversationID) + " AND NOT " + s.name + ".draft"
		}
	}
	return guard
}

func (q *messageSQL) compile(in *messageSelect, parent *messageSource, depth int) (string, error) {
	if depth > 20 || in == nil {
		return "", errMetadataScope
	}
	name, alias := in.Table, in.Table
	if name == "mailMessages as localDraft" && parent != nil {
		name, alias = "mailMessages", "localDraft"
	}
	table, ok := messageTables[name]
	if q.removal {
		table, ok = removalTables[name]
	}
	if q.folders {
		table, ok = folderTables[name]
	}
	if q.logTable != "" {
		if parent == nil && name == q.logTable {
			table, ok = logTables[name]
		} else if parent == nil || name != metaAccounts {
			return "", errMetadataScope
		}
	}
	if !ok {
		return "", errMetadataScope
	}
	s := &messageSource{name: alias, table: table, parent: parent, teamRead: q.teamRead, processing:q.processing}
	columns := make([]string, 0, len(in.Columns))
	for _, item := range in.Columns {
		ref, field, err := s.column(item.Column)
		if item.Column == "*" && item.Alias == "count" && !item.Distinct {
			ref = "*"
		} else if err != nil {
			return "", err
		}
		if item.Alias != "" {
			if item.Alias != "count" {
				return "", errMetadataScope
			}
			if item.Distinct {
				ref = "DISTINCT " + ref
			}
			ref, field = "count("+ref+")", "count"
		}
		columns = append(columns, ref+` AS "`+field+`"`)
	}
	if len(columns) == 0 {
		for _, field := range table.columns {
			ref, _, err := s.column(field)
			if err != nil { return "", err }
			columns = append(columns, ref+` AS "`+field+`"`)
		}
	}
	predicate := []string{q.ownership(s)}
	for i := range in.Filters {
		part, err := q.condition(&in.Filters[i], s, depth+1)
		if err != nil {
			return "", err
		}
		predicate = append(predicate, part)
	}
	statement := "SELECT "
	if in.Distinct {
		statement += "DISTINCT "
	}
	statement += strings.Join(columns, ",") + " FROM " + table.name + " AS " + alias + " WHERE " + strings.Join(predicate, " AND ")
	if len(in.Group) > 0 {
		group := make([]string, len(in.Group))
		for i, c := range in.Group {
			ref, _, err := s.column(c)
			if err != nil {
				return "", err
			}
			group[i] = ref
		}
		statement += " GROUP BY " + strings.Join(group, ",")
	}
	if len(in.Order) > 0 {
		order := make([]string, len(in.Order))
		for i, item := range in.Order {
			ref, _, err := s.column(item.Column)
			if err != nil || item.Direction != "asc" && item.Direction != "desc" {
				return "", errMetadataScope
			}
			order[i] = ref + " " + item.Direction
		}
		statement += " ORDER BY " + strings.Join(order, ",")
	}
	if in.Limit != nil {
		if *in.Limit < 0 || *in.Limit > 2000 {
			return "", errMetadataScope
		}
		statement += " LIMIT " + q.bind(*in.Limit)
	}
	if in.Offset != nil {
		if *in.Offset < 0 {
			return "", errMetadataScope
		}
		statement += " OFFSET " + q.bind(*in.Offset)
	}
	return statement, nil
}

func (q *messageSQL) condition(c *messageFilter, s *messageSource, depth int) (string, error) {
	if depth > 20 {
		return "", errMetadataScope
	}
	switch c.Op {
	case "and", "or", "not":
		if c.Op == "not" && len(c.Terms) != 1 {
			return "", errMetadataScope
		}
		if len(c.Terms) == 0 {
			if c.Op == "and" {
				return "TRUE", nil
			}
			return "FALSE", nil
		}
		parts := make([]string, len(c.Terms))
		for i := range c.Terms {
			part, err := q.condition(&c.Terms[i], s, depth+1)
			if err != nil {
				return "", err
			}
			parts[i] = part
		}
		if c.Op == "not" {
			return "NOT (" + parts[0] + ")", nil
		}
		return "(" + strings.Join(parts, " "+c.Op+" ") + ")", nil
	case "exists":
		inner, err := q.compile(c.Query, s, depth+1)
		if err != nil {
			return "", err
		}
		return "EXISTS (" + inner + ")", nil
	}
	ref, _, err := s.column(c.Column)
	if err != nil {
		return "", err
	}
	switch c.Op {
	case "is", "is not":
		if c.Value == nil {
			return ref + " " + c.Op + " NULL", nil
		}
	case "in", "not in":
		if c.Query != nil {
			inner, err := q.compile(c.Query, s, depth+1)
			if err != nil {
				return "", err
			}
			return ref + " " + c.Op + " (" + inner + ")", nil
		}
		values, ok := c.Value.([]any)
		if !ok {
			return "", errMetadataScope
		}
		if len(values) == 0 {
			if c.Op == "in" {
				return "FALSE", nil
			}
			return "TRUE", nil
		}
		params := make([]string, len(values))
		for i, v := range values {
			value, ok := v.(string)
			if !ok {
				return "", errMetadataScope
			}
			params[i] = q.bind(value)
		}
		return ref + " " + c.Op + " (" + strings.Join(params, ",") + ")", nil
	case "=", "!=", "<=", ">=", "<", ">", "like", "not like":
		if c.Ref != "" {
			right, _, err := s.column(c.Ref)
			if err != nil {
				return "", err
			}
			return ref + " " + c.Op + " " + right, nil
		}
		switch c.Value.(type) {
		case string, bool:
			return ref + " " + c.Op + " " + q.bind(c.Value), nil
		}
	}
	return "", errMetadataScope
}
