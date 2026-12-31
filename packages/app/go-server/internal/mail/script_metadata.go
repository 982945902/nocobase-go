package mail

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// Metadata is the PostgreSQL query capability for one authorized Mail invocation.
// The caller supplies the invocation context on every call and closes it when the invocation ends.
type Metadata struct {
	db        *sql.DB
	tx        *sql.Tx
	actor     string
	accountID string
	messageID string
	conversationID string
	syncRunID string
	scope     metadataScope
	job jobMutation
	change messageMutation
	draft draftMutation
	download mailDownload
	upload *mailUpload
	settings mailSettings
	connection *connectionAttempt
	authorization *authorizationAttempt
	callback *browserAuthorization
	submission *submissionWrite
}

func NewMetadata(db *sql.DB, actor, method, path, accountID string) *Metadata {
	return &Metadata{db: db, actor: actor, accountID: accountID, scope: metadataScopes[method+" "+path]}
}

func (m *Metadata) Close() {
	if m.upload != nil {
		m.upload.close()
	}
	if m.download.stream != nil {
		_ = m.download.stream.Close()
		m.download.stream = nil
	}
	if m.tx != nil {
		_ = m.tx.Rollback()
		m.tx = nil
	}
}

const (
	metaAccounts   = "mailAccounts"
	metaRemovals   = "mailAccountRemovals"
	metaIdentities = "mailIdentities"
	metaSignatures = "mailSignatures"
	metaFolders    = "mailFolders"
	metaMessages = "mailMessages"
	metaMessageLabels = "mailMessageLabels"
	metaMessageFolders = "mailMessageFolders"
	metaParticipants = "mailMessageParticipants"
	metaDraftStates = "mailDraftStates"
	metaIMAPLocations = "mailMessageImapLocations"
	metaLabels     = "mailLabels"
	metaTemplates  = "mailTemplates"
	metaSyncRuns   = "mailSyncRuns"
	metaSyncStates = "mailSyncStates"
)

type metadataScope struct {
	reads       []string
	writeTable  string
	write       string
	transaction bool
	allAccounts bool
	messages bool
	folderPreview bool
	logTable string
	managed bool
	teamRead bool
	owners bool
	job string
	drafts bool
	download string
	upload bool
	settings string
	connect bool
	authorize bool
	bulk bool
	direct bool
	content bool
}

const metadataAccountPath = "/me/mail/accounts/:accountId"

var metadataScopes = map[string]metadataScope{
	"POST /mail/messages/send": {direct: true, messages: true, transaction: true, reads: draftScope.reads},
	"POST /mail/messages/sendBulk": {bulk: true, messages: true, transaction: true},
	"POST /me/mail/authorizations": {authorize: true},
	"POST /me/mail/accounts/connect": {connect: true, transaction: true, job: startSync},
	"POST " + messageDetail + "/retryContent": {content: true, messages: true, reads: []string{metaAccounts}, writeTable: metaMessages, transaction: true},
	"POST /mail/attachments": {upload: true},
	"GET /mail/attachments/:attachmentId": {download: uploadedFile},
	"GET " + messageDetail + "/attachments/:attachmentId": {download: messageFile, messages: true, reads: []string{metaAccounts}},
	"GET " + messageDetail + "/original": {download: originalFile, messages: true, reads: []string{metaAccounts}},
	"GET /mail/management/accounts/:accountId/messages/:messageId/attachments/:attachmentId": {download: messageFile, teamRead: true, messages: true, reads: []string{metaAccounts}},
	"DELETE " + metadataAccountPath: {job: removeMailbox, transaction: true},
	"PATCH " + metadataAccountPath: {job: changeFolders, transaction: true},
	"POST " + metadataAccountPath + "/previewSyncFolders": {reads: []string{metaAccounts,metaFolders}, messages: true, folderPreview: true},
	"POST /mail/messages/saveDraft": draftScope,
	"POST " + messageDetail + "/resolveDraftConflict": draftScope,
	"PATCH " + messageDetail: {messages:true, reads:[]string{metaAccounts}, writeTable:metaMessages, transaction:true},
	"POST " + messageDetail + "/move": {messages:true, reads:[]string{metaAccounts,metaMessages,metaFolders,metaIMAPLocations}, writeTable:metaMessages, transaction:true},
	"DELETE " + messageDetail: {messages:true, reads:[]string{metaAccounts,metaMessages,metaFolders,metaDraftStates,metaIMAPLocations}, writeTable:metaMessages, transaction:true},
	"POST /mail/management/messages/batchApply": {teamRead:true, messages:true, reads:[]string{metaAccounts,metaMessages,metaFolders,metaIMAPLocations}, writeTable:metaMessages, transaction:true},
	"GET /mail/management/accounts": {teamRead: true, owners: true, reads: []string{metaAccounts, metaRemovals}},
	"GET /mail/management/accounts/:accountId/folders": {teamRead: true, reads: []string{metaAccounts, metaFolders}},
	"GET /mail/management/messages": {teamRead: true, messages: true, reads: []string{metaAccounts, metaRemovals}},
	"GET /mail/management/accounts/:accountId/messages/:messageId": {teamRead: true, messages: true},
	"GET /mail/settings/overview":                  {settings: overviewSettings},
	"POST /mail/settings/providers":                {settings: createSettings},
	"PATCH /mail/settings/providers/:providerName": {settings: patchSettings},
	"DELETE /mail/settings/providers/:providerName": {settings: deleteSettings},
	"PATCH /mail/settings/runtime":                 {settings: runtimeSettings},
	"GET /mail/settings/accounts": {managed: true, owners: true, logTable: metaSyncStates, reads: []string{metaAccounts, metaRemovals}},
	"GET /mail/settings/syncRuns": {managed: true, logTable: metaSyncRuns, reads: []string{metaAccounts, metaRemovals}},
	"GET /mail/settings/submissions": {managed: true, logTable: submissions, reads: []string{metaAccounts, metaRemovals}},
	"POST /mail/settings/syncRuns/:syncRunId/retry": {managed: true, job: retrySync, transaction: true},
	"POST /mail/settings/syncRuns/:syncRunId/cancel": {managed: true, job: cancelSync},
	"POST /mail/settings/submissions/:submissionId/retry": {managed: true, job: retrySend, transaction: true},
	"POST /mail/settings/submissions/:submissionId/cancel": {managed: true, job: cancelSend, transaction: true},
	"POST " + messageDetail + "/modifyLabels": {reads: []string{metaAccounts, metaLabels, metaMessages, metaMessageLabels}, messages: true, transaction: true, writeTable: metaMessageLabels, write: "insert delete"},
	"POST " + metadataAccountPath + "/sync": {job:startSync,transaction:true},
	"POST /mail/syncRuns/:syncRunId/retry": {job:retrySync,transaction:true},
	"POST /mail/syncRuns/:syncRunId/cancel": {job:cancelSync},
	"POST /mail/submissions/:submissionId/retry": {job:retrySend,transaction:true},
	"POST /mail/submissions/:submissionId/cancel": {job:cancelSend,transaction:true},
	"GET /mail/submissions": {logTable: "mailSubmissions"},
	"GET /mail/syncRuns": {logTable: metaSyncRuns},
	"GET /me/mail/syncRuns/:syncRunId": {logTable: metaSyncRuns, reads: []string{metaAccounts}},
	"GET /mail/messages":{reads: []string{metaAccounts,metaRemovals}, allAccounts:true,messages:true},
	"GET /mail/messages/count":{reads: []string{metaAccounts,metaRemovals}, allAccounts:true,messages:true},
	"GET /mail/messages/countUnread":{messages:true},
	"GET /mail/conversations":{reads: []string{metaAccounts,metaRemovals}, allAccounts:true,messages:true},
	"GET " + messageDetail:{reads: []string{metaAccounts},messages:true},
	"GET " + conversationDetail:{reads: []string{metaAccounts},messages:true},
	"GET /me/mail/accounts":                                     {reads: []string{metaAccounts, metaRemovals}, allAccounts: true},
	"GET " + metadataAccountPath + "/identities":                {reads: []string{metaAccounts, metaIdentities}},
	"PATCH " + metadataAccountPath + "/identities/:identityId":  {reads: []string{metaAccounts, metaIdentities}, writeTable: metaIdentities, write: "update", transaction: true},
	"GET " + metadataAccountPath + "/signatures":                {reads: []string{metaAccounts, metaSignatures}},
	"POST " + metadataAccountPath + "/signatures":               {reads: []string{metaAccounts, metaSignatures, metaIdentities}, writeTable: metaSignatures, write: "insert update", transaction: true},
	"PATCH " + metadataAccountPath + "/signatures/:signatureId":  {reads: []string{metaAccounts, metaSignatures, metaIdentities}, writeTable: metaSignatures, write: "insert update", transaction: true},
	"DELETE " + metadataAccountPath + "/signatures/:signatureId": {reads: []string{metaAccounts, metaSignatures, metaIdentities}, writeTable: metaSignatures, write: "delete insert update", transaction: true},
	"GET " + metadataAccountPath + "/folders":                   {reads: []string{metaAccounts, metaFolders, metaSyncRuns, metaSyncStates}, transaction: true},
	"GET /me/mail/labels":                                       {reads: []string{metaLabels}},
	"POST /me/mail/labels":                                      {reads: []string{metaLabels}, writeTable: metaLabels, write: "insert"},
	"PATCH /me/mail/labels/:labelId":                            {reads: []string{metaLabels}, writeTable: metaLabels, write: "update"},
	"DELETE /me/mail/labels/:labelId":                           {writeTable: metaLabels, write: "delete"},
	"GET /me/mail/templates":                                    {reads: []string{metaTemplates}},
	"POST /me/mail/templates":                                   {reads: []string{metaTemplates}, writeTable: metaTemplates, write: "insert"},
	"PATCH /me/mail/templates/:templateId":                      {reads: []string{metaTemplates}, writeTable: metaTemplates, write: "insert update"},
	"DELETE /me/mail/templates/:templateId":                     {writeTable: metaTemplates, write: "delete"},
}

type metadataTable struct {
	name    string
	columns []string
}

func newMetadataTable(name, columns string) metadataTable {
	return metadataTable{name: name, columns: strings.Fields(columns)}
}

var metadataTables = map[string]metadataTable{
	metaMessages: newMetadataTable("mail_messages", "id accountId updatedAt draft providerMessageId providerDraftMessageId scheduledSubmissionId imapIdSource providerDraftMessageIdSource"),
	metaMessageFolders: newMetadataTable("mail_message_folders", "accountId messageId providerFolderId"),
	metaParticipants: newMetadataTable("mail_message_participants", "accountId messageId"),
	metaDraftStates: newMetadataTable("mail_draft_states", "id accountId providerMessageId revision closed"),
	metaIMAPLocations: newMetadataTable("mail_message_imap_locations", "id accountId messageId status invalidationReason"),
	metaMessageLabels: newMetadataTable("mail_message_labels", "messageId labelId"),
	metaAccounts:   newMetadataTable("mail_accounts", "id userId providerType providerName address displayName scopes status initialSyncReceivedAfter automaticSyncIntervalMinutes syncFolderIds createdAt updatedAt"),
	metaRemovals:   newMetadataTable("mail_account_removals", "accountId failed"),
	metaIdentities: newMetadataTable("mail_identities", "id accountId address displayName primaryForAccountId canSend"),
	metaSignatures: newMetadataTable("mail_signatures", "id accountId identityId name text html defaultForAccountId defaultForIdentityId createdAt updatedAt"),
	metaFolders:    newMetadataTable("mail_folders", "id accountId providerFolderId type name unreadCount kind"),
	metaLabels:     newMetadataTable("mail_labels", "id ownerId name color createdAt updatedAt"),
	metaTemplates:  newMetadataTable("mail_templates", "id ownerId name subject text html createdAt updatedAt"),
	metaSyncRuns:   newMetadataTable("mail_sync_runs", "id accountId phase status"),
	metaSyncStates: newMetadataTable("mail_sync_states", "accountId"),
}

type metadataQuery struct {
	Operation   string
	Table       string
	Transaction bool
	Columns     []string
	Conditions  []metadataCondition
	Order       []struct{ Column, Direction string }
	Limit       *int
	Data        map[string]any
	Batch       []map[string]any
}

type metadataCondition struct {
	Column   string
	Operator string
	Value    any
}

var errMetadataScope = errors.New("mail metadata operation is outside the request scope")

type metadataConnection interface {
	reader
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (m *Metadata) Call(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	if m.callback != nil {
		return m.callbackCall(ctx, method, raw)
	}
	if m.submission != nil {
		return m.submissionCall(ctx, method, raw)
	}
	if m.authorization != nil {
		return m.authorizationCall(ctx, method, raw)
	}
	if m.connection != nil {
		return m.connectCall(ctx, method, raw)
	}
	if m.scope.settings != "" {
		return m.settingsCall(ctx, method, raw)
	}
	if m.scope.upload {
		return m.uploadCall(ctx, method, raw)
	}
	if m.scope.job != "" && m.job.service != nil && m.actor != "" {
		return m.jobCall(ctx, method, raw)
	}
	if m.scope.download != "" && method == "provider" {
		return nil, m.queueDownload(raw)
	}
	if m.scope.download == messageFile && method == "draftAttachment" && !m.scope.teamRead {
		var in struct{ ID string }
		if json.Unmarshal(raw, &in) != nil || !isID(in.ID) || (in.ID != m.download.attachmentID && m.messageID+":"+in.ID != m.download.attachmentID) {
			return nil, nil
		}
		return readOne(ctx, m.db, `SELECT id FROM mail_outbound_attachments WHERE user_id=? AND id=?`, m.actor, in.ID)
	}
	if m.db == nil || m.actor == "" || (!m.scope.messages && m.scope.logTable == "" && m.scope.reads == nil && m.scope.writeTable == "") {
		return nil, errMetadataScope
	}
	if method == "owners" && m.scope.owners {
		var in struct{ UserIDs []string }
		if json.Unmarshal(raw, &in) != nil || len(in.UserIDs) == 0 || len(in.UserIDs) > 100 {
			return nil, errMetadataScope
		}
		args := make([]any, len(in.UserIDs))
		for i, id := range in.UserIDs { args[i] = id }
		rows, err := readRows(ctx, m.db, `SELECT u.id,u.name,u.username FROM "user" u WHERE u.deleted_at IS NULL AND EXISTS (SELECT 1 FROM mail_accounts a WHERE a.user_id=u.id) AND u.id IN (`+placeholders(len(args))+")", args...)
		return obj{"items": rows}, err
	}
	if m.scope.drafts && method == "draftAttachment" {
		return m.draftAttachment(ctx,raw)
	}
	if method == "target" { return m.bindTarget(raw) }
	if method == "provider" { return nil,m.queueMessage(raw) }
	if method == "messages" {
		return m.readMessages(ctx, raw)
	}
	if method != "query" {
		return m.transaction(ctx, method)
	}
	var query metadataQuery
	if err := json.Unmarshal(raw, &query); err != nil {
		return nil, errMetadataScope
	}
	if m.scope.content && query.Operation == "contentLocations" {
		return m.contentLocations(ctx, query)
	}
	if m.scope.drafts && query.Batch != nil {
		return m.draftBatch(ctx, query)
	}
	table, ok := metadataTables[query.Table]
	if m.scope.drafts {
		switch query.Table {
		case metaMessages:
			table = draftMessageTable
		case submissions:
			table, ok = draftSubmissionTable, true
		}
	}
	if m.scope.content && query.Table == metaMessages {
		table = messageTables[metaMessages]
	}
	if !ok || !m.allows(query) {
		return nil, errMetadataScope
	}
	var conn metadataConnection = m.db
	if query.Transaction {
		conn = m.tx
	}
	return m.execute(ctx, conn, table, query)
}

func (m *Metadata) transaction(ctx context.Context, method string) (any, error) {
	if !m.scope.transaction {
		return nil, errMetadataScope
	}
	switch method {
	case "begin":
		if m.tx != nil {
			return nil, errMetadataScope
		}
		tx, err := m.db.BeginTx(ctx, nil)
		if err != nil {
			return nil, errors.New("could not begin mail metadata transaction")
		}
		m.tx = tx
		m.change.locked = false
		m.change.contentChecked = false
	case "commit":
		if m.tx == nil {
			return nil, errMetadataScope
		}
		err := m.tx.Commit()
		m.tx = nil
		if err != nil {
			return nil, errors.New("could not commit mail metadata transaction")
		}
	case "rollback":
		m.Close()
	default:
		return nil, errMetadataScope
	}
	return obj{}, nil
}

func (m *Metadata) allows(q metadataQuery) bool {
	if q.Transaction != (m.tx != nil) {
		return false
	}
	if q.Operation == "select" {
		return slices.Contains(m.scope.reads, q.Table) && (q.Transaction || (q.Table != metaSyncRuns && q.Table != metaSyncStates))
	}
	if m.scope.drafts {
		return m.allowDraftChange(q)
	}
	if m.scope.writeTable == metaMessages { return m.allowMessageChange(q) }
	if m.scope.writeTable == metaMessageLabels {
		return q.Transaction && ((q.Table == metaAccounts || q.Table == metaMessages) && q.Operation == "update" || q.Table == metaMessageLabels && (q.Operation == "insert" || q.Operation == "delete"))
	}
	if q.Table == metaAccounts && q.Operation == "update" {
		return q.Transaction && (m.scope.writeTable == metaIdentities || m.scope.writeTable == metaSignatures)
	}
	if q.Table != m.scope.writeTable || (q.Table == metaSignatures && q.Operation != "delete" && !q.Transaction) ||
		(q.Table == metaIdentities && !q.Transaction) {
		return false
	}
	return slices.Contains(strings.Fields(m.scope.write), q.Operation)
}

// SQL identifiers come only from metadataTables. All supplied values are parameters.
type metadataSQL struct {
	args []any
}

func (s *metadataSQL) bind(value any) string {
	s.args = append(s.args, value)
	return fmt.Sprintf("$%d", len(s.args))
}

func metadataColumn(column string) string {
	var name strings.Builder
	for _, letter := range column {
		if letter >= 'A' && letter <= 'Z' {
			name.WriteByte('_')
			letter += 'a' - 'A'
		}
		name.WriteRune(letter)
	}
	return `"` + name.String() + `"`
}

func (t metadataTable) hasColumn(column string) bool {
	return slices.Contains(t.columns, column)
}

func metadataUUIDColumn(column string) bool {
	switch column {
	case "id", "accountId", "messageId", "labelId", "identityId", "primaryForAccountId", "defaultForAccountId", "defaultForIdentityId":
		return true
	}
	return false
}

func metadataUUID(value any) (string, bool) {
	text, ok := value.(string)
	if !ok || len(text) != 36 {
		return "", false
	}
	id, err := uuid.Parse(text)
	if err != nil {
		return "", false
	}
	return id.String(), true
}

func (m *Metadata) ownership(s *metadataSQL, table string) []string {
	if m.scope.drafts && (table == metaMessages || table == metaDraftStates || table == submissions) {
		if m.tx == nil || !m.change.locked { return []string{"FALSE"} }
		return m.draftOwnership(s, table)
	}
	if table == metaIMAPLocations {
		return []string{"t.account_id="+s.bind(m.accountID), "t.message_id="+s.bind(m.messageID), "t.status='pending'", "t.invalidation_reason LIKE 'move-%'"}
	}
	if m.scope.teamRead {
		if m.scope.writeTable == metaMessages {
			if !isID(m.accountID) || !isID(m.messageID) { return []string{"FALSE"} }
			switch table {
			case metaMessages:
				return []string{"t.account_id="+s.bind(m.accountID), "t.id="+s.bind(m.messageID), "NOT t.draft"}
			case metaMessageFolders, metaMessageLabels, metaParticipants:
				return []string{"t.message_id="+s.bind(m.messageID), "EXISTS (SELECT 1 FROM mail_messages msg WHERE msg.id=t.message_id AND msg.account_id="+s.bind(m.accountID)+" AND NOT msg.draft)"}
			}
		}
		switch table {
		case metaAccounts:
			if m.accountID != "" { return []string{"t.id = " + s.bind(m.accountID)} }
			return []string{"TRUE"}
		case metaFolders:
			return []string{"t.account_id = " + s.bind(m.accountID)}
		case metaRemovals:
			return []string{"TRUE"}
		}
		return []string{"FALSE"}
	}
	if m.scope.managed {
		switch table {
		case submissions:
			return []string{"t.id = " + s.bind(m.job.submissionID)}
		case metaSyncRuns:
			if m.accountID == "" { return []string{"t.id = " + s.bind(m.syncRunID)} }
			return []string{"t.account_id = " + s.bind(m.accountID)}
		case metaAccounts:
			if m.scope.job != "" { return []string{"t.id = " + s.bind(m.accountID)} }
			return []string{"TRUE"}
		case metaRemovals:
			return []string{"TRUE"}
		}
		return []string{"FALSE"}
	}
	switch table {
	case metaMessageLabels:
		return []string{"t.message_id="+s.bind(m.messageID), "EXISTS (SELECT 1 FROM mail_messages msg JOIN mail_accounts a ON a.id=msg.account_id JOIN mail_labels l ON l.owner_id=a.user_id WHERE msg.id=t.message_id AND msg.account_id="+s.bind(m.accountID)+" AND a.user_id="+s.bind(m.actor)+" AND l.id=t.label_id)"}
	case submissions:
		return []string{"t.id = " + s.bind(m.job.submissionID), "t.requested_by = " + s.bind(m.actor), "EXISTS (SELECT 1 FROM mail_accounts a WHERE a.id=t.account_id AND a.user_id=" + s.bind(m.actor) + ")"}
	case metaSyncRuns:
		if m.accountID == "" && m.syncRunID != "" {
			return []string{"t.id = " + s.bind(m.syncRunID), "EXISTS (SELECT 1 FROM mail_accounts a WHERE a.id=t.account_id AND a.user_id=" + s.bind(m.actor) + ")"}
		}
	case metaLabels, metaTemplates:
		return []string{"t.owner_id = " + s.bind(m.actor)}
	case metaAccounts:
		if m.syncRunID != "" {
			return []string{"t.user_id = " + s.bind(m.actor), "EXISTS (SELECT 1 FROM mail_sync_runs sr WHERE sr.id = " + s.bind(m.syncRunID) + " AND sr.account_id = t.id)"}
		}
		if m.scope.allAccounts {
			return []string{"t.user_id = " + s.bind(m.actor)}
		}
	case metaRemovals:
		return []string{"EXISTS (SELECT 1 FROM mail_accounts a WHERE a.id = t.account_id AND a.user_id = " + s.bind(m.actor) + ")"}
	}
	id, ok := metadataUUID(m.accountID)
	if !ok {
		return []string{"FALSE"}
	}
	actor, account := s.bind(m.actor), s.bind(id)
	if table == metaAccounts {
		return []string{"t.user_id = " + actor, "t.id = " + account}
	}
	if table == metaDraftStates {
		return []string{"t.account_id="+account, "EXISTS (SELECT 1 FROM mail_messages msg JOIN mail_accounts a ON a.id=msg.account_id WHERE msg.id="+s.bind(m.messageID)+" AND msg.account_id=t.account_id AND a.user_id="+actor+" AND msg.draft AND t.provider_message_id IN (msg.provider_message_id,msg.provider_draft_message_id))"}
	}
	if table == metaParticipants || table == metaMessageFolders {
		return []string{"t.account_id="+account, "t.message_id="+s.bind(m.messageID), "EXISTS (SELECT 1 FROM mail_accounts a WHERE a.id=t.account_id AND a.user_id="+actor+")"}
	}
	if table == metaMessages {
		return []string{"t.id="+s.bind(m.messageID), "t.account_id="+account, "EXISTS (SELECT 1 FROM mail_accounts a WHERE a.id=t.account_id AND a.user_id="+actor+")"}
	}
	return []string{"t.account_id = " + account, "EXISTS (SELECT 1 FROM mail_accounts a WHERE a.id = t.account_id AND a.user_id = " + actor + ")"}
}

func (s *metadataSQL) filters(table metadataTable, conditions []metadataCondition, where []string) ([]string, error) {
	for _, filter := range conditions {
		if !table.hasColumn(filter.Column) {
			return nil, errMetadataScope
		}
		column := "t." + metadataColumn(filter.Column)
		switch filter.Operator {
		case "=", "!=":
			if flag, ok := filter.Value.(bool); ok && (filter.Column == "failed" || filter.Column == "draft") {
				where = append(where, column+" "+filter.Operator+" "+s.bind(flag))
				continue
			}
			value, ok := metadataFilterValue(filter.Column, filter.Value)
			if !ok {
				where = append(where, "FALSE")
				continue
			}
			where = append(where, column+" "+filter.Operator+" "+s.bind(value))
		case "like":
			if filter.Column != "invalidationReason" || filter.Value != "move-%" {return nil, errMetadataScope}
			where = append(where, column+" LIKE "+s.bind(filter.Value))
		case "in":
			values, ok := filter.Value.([]any)
			if !ok {
				return nil, errMetadataScope
			}
			parameters := make([]string, 0, len(values))
			for _, value := range values {
				if converted, ok := metadataFilterValue(filter.Column, value); ok {
					parameters = append(parameters, s.bind(converted))
				}
			}
			if len(parameters) == 0 {
				where = append(where, "FALSE")
			} else {
				where = append(where, column+" IN ("+strings.Join(parameters, ", ")+")")
			}
		default:
			return nil, errMetadataScope
		}
	}
	return where, nil
}

func metadataFilterValue(column string, value any) (string, bool) {
	if metadataUUIDColumn(column) {
		return metadataUUID(value)
	}
	text, ok := value.(string)
	return text, ok
}

func (m *Metadata) execute(ctx context.Context, conn metadataConnection, table metadataTable, q metadataQuery) (any, error) {
	var s metadataSQL
	if q.Operation == "select" {
		return m.selectRows(ctx, conn, table, q, &s)
	}
	statement, err := m.mutation(table, q, &s)
	if err != nil {
		return nil, err
	}
	result, err := conn.ExecContext(ctx, statement, s.args...)
	if err != nil {
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == "23505" {
			return obj{"failure": obj{"code": pg.Code, "constraint": pg.ConstraintName}}, nil
		}
		return nil, errors.New("mail metadata write failed")
	}
	count, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	if m.scope.drafts && count == 1 && q.Table == metaAccounts {
		if err := m.lockDraft(ctx, conn); err != nil { return nil, err }
		m.change.locked = true
	}
	if m.scope.drafts && q.Table == metaMessages {
		if count != 1 { return nil, errMetadataScope }
		if id, ok := q.Data["id"].(string); ok {
			m.messageID = id
			m.draft.written = true
		}
	}
	if m.scope.writeTable == metaMessages && q.Table == metaAccounts && count == 1 {
		m.change.locked = true
		if m.change.Action == "delete" && !m.scope.teamRead && !m.change.deleted {
			row, err := readOne(ctx, conn, `SELECT id FROM mail_messages WHERE account_id=? AND id=? AND draft AND scheduled_submission_id IS NULL AND provider_message_id LIKE 'local-draft:%' FOR UPDATE`, m.accountID, m.messageID)
			if err != nil {return nil, err}
			m.change.deleted = row != nil
		}
	}
	switch q.Operation {
	case "update":
		return obj{"updatedCount": count}, nil
	case "delete":
		return obj{"deletedCount": count}, nil
	default:
		if count != 1 {
			return nil, errMetadataScope
		}
		return obj{"insertedCount": count}, nil
	}
}

func (m *Metadata) selectRows(ctx context.Context, conn reader, table metadataTable, q metadataQuery, s *metadataSQL) (any, error) {
	columns := q.Columns
	if len(columns) == 0 {
		columns = table.columns
	}
	project := make([]string, 0, len(columns))
	for _, column := range columns {
		if !table.hasColumn(column) {
			return nil, errMetadataScope
		}
		physical := "t." + metadataColumn(column)
		if metadataUUIDColumn(column) || column == "scopes" || column == "syncFolderIds" {
			physical += "::text"
		}
		project = append(project, physical+` AS "`+column+`"`)
	}
	where, err := s.filters(table, q.Conditions, m.ownership(s, q.Table))
	if err != nil {
		return nil, err
	}
	statement := "SELECT " + strings.Join(project, ", ") + " FROM " + table.name + " AS t WHERE " + strings.Join(where, " AND ")
	if len(q.Order) > 0 {
		order := make([]string, 0, len(q.Order))
		for _, by := range q.Order {
			if !table.hasColumn(by.Column) || (by.Direction != "asc" && by.Direction != "desc") {
				return nil, errMetadataScope
			}
			order = append(order, "t."+metadataColumn(by.Column)+" "+by.Direction)
		}
		statement += " ORDER BY " + strings.Join(order, ", ")
	}
	if q.Limit != nil {
		if *q.Limit < 0 {
			return nil, errMetadataScope
		}
		statement += " LIMIT " + s.bind(*q.Limit)
	}
	rows, err := readRows(ctx, conn, statement, s.args...)
	if err != nil {
		return nil, errors.New("mail metadata read failed")
	}
	for _, row := range rows {
		for key, value := range row {
			switch v := value.(type) {
			case time.Time:
				row[key] = v.UTC().Format("2006-01-02T15:04:05.000Z")
			case string:
				if key == "scopes" || key == "syncFolderIds" {
					row[key] = json.RawMessage(v)
				}
			}
		}
	}
	return obj{"rows": rows}, nil
}

func (m *Metadata) mutation(table metadataTable, q metadataQuery, s *metadataSQL) (string, error) {
	if q.Operation == "insert" {
		return m.insert(table, q, s)
	}
	if len(q.Conditions) == 0 {
		return "", errMetadataScope
	}
	where, err := s.filters(table, q.Conditions, m.ownership(s, q.Table))
	if err != nil {
		return "", err
	}
	if q.Operation == "delete" {
		return "DELETE FROM " + table.name + " AS t WHERE " + strings.Join(where, " AND "), nil
	}
	columns, parameters, guards, err := m.mutationValues(q, s)
	if err != nil {
		return "", err
	}
	where = append(where, guards...)
	assignments := make([]string, len(columns))
	for i, column := range columns {
		assignments[i] = column + " = " + parameters[i]
	}
	return "UPDATE " + table.name + " AS t SET " + strings.Join(assignments, ", ") + " WHERE " + strings.Join(where, " AND "), nil
}

func (m *Metadata) insert(table metadataTable, q metadataQuery, s *metadataSQL) (string, error) {
	columns, parameters, guards, err := m.mutationValues(q, s)
	if err != nil {
		return "", err
	}
	statement := "INSERT INTO " + table.name + " (" + strings.Join(columns, ", ") + ")"
	if m.scope.drafts {
		return statement + " VALUES (" + strings.Join(parameters, ", ") + ")", nil
	}
	if q.Table == metaDraftStates {
		return statement + " SELECT " + strings.Join(parameters, ", ") + " FROM mail_messages msg JOIN mail_accounts a ON a.id=msg.account_id WHERE msg.id="+s.bind(m.messageID)+" AND msg.account_id="+s.bind(m.accountID)+" AND a.user_id="+s.bind(m.actor)+" AND msg.draft AND "+s.bind(q.Data["providerMessageId"])+" IN (msg.provider_message_id,msg.provider_draft_message_id)", nil
	}
	if q.Table == metaMessageFolders {
		return statement + " SELECT " + strings.Join(parameters, ", ") + " FROM mail_messages msg WHERE msg.id="+s.bind(m.messageID)+" AND msg.account_id="+s.bind(m.accountID)+" AND NOT msg.draft", nil
	}
	if q.Table == metaMessageLabels {
		if q.Data["messageId"] != m.messageID || len(columns) != 2 {
			return "", errMetadataScope
		}
		return statement + " SELECT " + strings.Join(parameters, ", ") + " FROM mail_messages msg JOIN mail_accounts a ON a.id=msg.account_id JOIN mail_labels l ON l.owner_id=a.user_id WHERE msg.id="+s.bind(m.messageID)+" AND a.id="+s.bind(m.accountID)+" AND a.user_id="+s.bind(m.actor)+" AND l.id="+s.bind(q.Data["labelId"]), nil
	}
	if q.Table != metaSignatures && !(m.connection != nil && q.Table == metaIdentities) {
		if q.Data["ownerId"] != m.actor {
			return "", errMetadataScope
		}
		return statement + " VALUES (" + strings.Join(parameters, ", ") + ")", nil
	}
	account, ok := metadataUUID(m.accountID)
	insertedAccount, _ := metadataUUID(q.Data["accountId"])
	if !ok || insertedAccount != account {
		return "", errMetadataScope
	}
	guards = append(guards, "EXISTS (SELECT 1 FROM mail_accounts a WHERE a.id = "+s.bind(account)+" AND a.user_id = "+s.bind(m.actor)+")")
	return statement + " SELECT " + strings.Join(parameters, ", ") + " WHERE " + strings.Join(guards, " AND "), nil
}

func metadataWriteColumns(q metadataQuery) string {
	switch q.Table {
	case metaMessages:
		return "updatedAt"
	case metaMessageLabels:
		return "messageId labelId"
	case metaAccounts:
		return "id"
	case metaIdentities:
		return "displayName"
	case metaSignatures:
		return "id accountId identityId name text html defaultForAccountId defaultForIdentityId createdAt updatedAt"
	case metaLabels:
		if q.Operation == "insert" {
			return "id ownerId name color createdAt updatedAt"
		}
		return "name color updatedAt"
	case metaTemplates:
		if q.Operation == "insert" {
			return "id ownerId name subject text html createdAt updatedAt"
		}
		return "name subject text html updatedAt"
	}
	return ""
}

func (m *Metadata) mutationValues(q metadataQuery, s *metadataSQL) (columns, parameters, guards []string, err error) {
	allowed := " " + metadataWriteColumns(q) + " "
	convert := metadataWriteValue
	if m.connection != nil && q.Table == metaIdentities {
		allowed = " id accountId address displayName primaryForAccountId canSend "
	}
	if m.scope.drafts {
		convert = draftValue
		switch q.Table {
		case metaMessages:
			allowed = " " + draftMessageColumns + " providerDraftMessageIdSource imapIdSource "
		case metaMessageFolders:
			allowed = " accountId messageId providerFolderId "
		case metaDraftStates:
			allowed = " id accountId providerMessageId revision closed "
		}
	} else if m.scope.writeTable == metaMessages {
		switch q.Table {
		case metaMessages:
			if m.scope.content {
				allowed = " text html attachments contentStatus contentError size "
				convert = contentValue
			} else {
				allowed = " updatedAt read starred todo note providerMessageId providerDraftMessageId "
			}
		case metaMessageFolders: allowed=" accountId messageId providerFolderId "
		case metaDraftStates: allowed=" id accountId providerMessageId revision closed "
		}
	}
	for column := range q.Data {
		if column == "" || strings.Contains(column, " ") || !strings.Contains(allowed, " "+column+" ") {
			return nil, nil, nil, errMetadataScope
		}
		columns = append(columns, column)
	}
	if len(columns) == 0 {
		return nil, nil, nil, errMetadataScope
	}
	sort.Strings(columns)
	account, _ := metadataUUID(m.accountID)
	for i, column := range columns {
		value, err := convert(column, q.Data[column])
		if err != nil {
			return nil, nil, nil, err
		}
		if q.Table == metaAccounts && (account == "" || value != account) {
			return nil, nil, nil, errMetadataScope
		}
		if q.Table == metaSignatures {
			switch column {
			case "id":
				if q.Operation == "update" && !q.matchesID(value) {
					return nil, nil, nil, errMetadataScope
				}
			case "accountId", "defaultForAccountId":
				if value != nil && (account == "" || value != account) {
					return nil, nil, nil, errMetadataScope
				}
			case "identityId", "defaultForIdentityId":
				if value != nil {
					guards = append(guards, "EXISTS (SELECT 1 FROM mail_identities i WHERE i.id = "+s.bind(value)+" AND i.account_id = "+s.bind(account)+")")
				}
			}
		}
		columns[i] = metadataColumn(column)
		parameter := s.bind(value)
		if metadataUUIDColumn(column) {
			parameter += "::uuid"
		} else if column == "createdAt" || column == "updatedAt" {
			parameter += "::timestamptz"
		}
		parameters = append(parameters, parameter)
	}
	return columns, parameters, guards, nil
}

func (q metadataQuery) matchesID(value any) bool {
	for _, condition := range q.Conditions {
		if condition.Column == "id" && condition.Operator == "=" {
			id, ok := metadataUUID(condition.Value)
			return ok && id == value
		}
	}
	return false
}

func metadataWriteValue(column string, value any) (any, error) {
	if column == "revision" && value == float64(0) { return 0,nil }
	if column=="read" || column=="starred" || column=="todo" || column=="closed" || column=="canSend" {
		flag,ok:=value.(bool); if !ok {return nil,errMetadataScope};return flag,nil
	}
	if value == nil {
		return nil, nil
	}
	if metadataUUIDColumn(column) {
		if id, ok := metadataUUID(value); ok {
			return id, nil
		}
		return nil, errMetadataScope
	}
	text, ok := value.(string)
	if !ok {
		return nil, errMetadataScope
	}
	if column == "createdAt" || column == "updatedAt" {
		stamp, err := time.Parse(time.RFC3339Nano, text)
		if err != nil {
			return nil, errMetadataScope
		}
		return stamp, nil
	}
	return text, nil
}
