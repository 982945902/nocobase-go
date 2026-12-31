package mail

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

const changeFolders = "changeFolders"

type folderInput struct {
	Status        string
	SyncFolderIDs json.RawMessage
}

func (m *Metadata) changeAccount(ctx context.Context, q metadataQuery) (any, error) {
	j := &m.job
	if m.tx == nil || j.finished || !q.matchesID(m.accountID) || q.Operation != "update" {
		return nil, errMetadataScope
	}
	if q.Data["id"] == m.accountID && !j.locked && j.input.Status != "" {
		return m.writeJob(ctx, q)
	}
	var stmt string
	var value any
	switch {
	case j.locked && q.Data["status"] == j.input.Status && (j.input.Status == "active" || j.input.Status == "suspended"):
		stmt = `UPDATE mail_accounts SET status=?,updated_at=? WHERE id=? AND user_id=? AND status!='removing' AND (?='suspended' OR status IN ('active','suspended'))`
		value = j.input.Status
	case !j.locked && len(j.input.SyncFolderIDs) > 0:
		var requested, provided []string
		if _, ok := q.Data["syncFolderIds"]; !ok || json.Unmarshal(j.input.SyncFolderIDs, &requested) != nil || json.Unmarshal([]byte(encode(q.Data["syncFolderIds"])), &provided) != nil {
			return nil, errMetadataScope
		}
		seen := make(map[string]bool, len(requested))
		unique := requested[:0]
		for _, id := range requested {
			if !seen[id] {
				unique = append(unique, id)
				seen[id] = true
			}
		}
		if !slices.Equal(unique, provided) || (requested == nil) != (provided == nil) {
			return nil, errMetadataScope
		}
		if provided != nil {
			value = encode(provided)
		}
		stmt = `UPDATE mail_accounts SET sync_folder_ids=?,updated_at=? WHERE id=? AND user_id=? AND status='active'`
	default:
		return nil, errMetadataScope
	}
	args := []any{value, q.Data["updatedAt"], m.accountID, m.actor}
	if j.locked {
		args = append(args, j.input.Status)
	}
	res, err := m.tx.ExecContext(ctx, stmt, args...)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	j.finished = j.locked || n == 0
	j.locked = n == 1
	return obj{"updatedCount": n}, nil
}

// FolderPrune borrows the sync step's transaction. Only the worker can issue deletions.
type FolderPrune struct {
	AccountID string   `json:"accountId"`
	Selection []string `json:"selection"`
	tx        sqlWriter
	actor     string
}

var folderTables = map[string]metadataTable{
	metaMessages:       newMetadataTable("mail_messages", "id accountId providerMessageId scheduledSubmissionId"),
	metaMessageFolders: messageTables[metaMessageFolders],
	metaIMAPLocations:  newMetadataTable("mail_message_imap_locations", "id accountId messageId status invalidationReason providerFolderId"),
	metaParticipants:   newMetadataTable("mail_message_participants", "accountId messageId"),
	metaMessageLabels:  newMetadataTable("mail_message_labels", "messageId"),
}

func (p *FolderPrune) Call(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	var in messageSelect
	if json.Unmarshal(raw, &in) != nil || p.actor == "" || p.AccountID == "" || p.Selection == nil {
		return nil, errMetadataScope
	}
	q := messageSQL{actor: p.actor, accountID: p.AccountID, folders: true}
	if method == "mailCore.meta.messages" {
		if in.Table != metaMessages || len(in.Columns) != 1 || (in.Columns[0].Column != "id" && in.Columns[0].Column != "mailMessages.providerMessageId") {
			return nil, errMetadataScope
		}
		stmt, err := q.compile(&in, nil, 0)
		if err != nil {
			return nil, err
		}
		return readRows(ctx, p.tx, stmt, q.args...)
	}
	table, ok := folderTables[in.Table]
	if method != "mailCore.meta.prune" || !ok || len(in.Filters) == 0 {
		return nil, errMetadataScope
	}
	s := &messageSource{name: in.Table, table: table}
	predicates := []string{q.ownership(s)}
	for i := range in.Filters {
		part, err := q.condition(&in.Filters[i], s, 0)
		if err != nil {
			return nil, err
		}
		predicates = append(predicates, part)
	}
	guard, err := p.guard(&q, &in)
	if err != nil {
		return nil, err
	}
	predicates = append(predicates, guard)
	result, err := p.tx.ExecContext(ctx, "DELETE FROM "+table.name+" AS "+s.name+" WHERE "+strings.Join(predicates, " AND "), q.args...)
	if err != nil {
		return nil, errors.New("mail folder cleanup failed")
	}
	n, err := result.RowsAffected()
	return obj{"deletedCount": n}, err
}

func (p *FolderPrune) guard(q *messageSQL, in *messageSelect) (string, error) {
	var keep []string
	for _, id := range p.Selection {
		keep = append(keep, q.bind(id))
	}
	keep = append(keep, q.bind("__nocobase_local_drafts__"))
	ids := "(" + strings.Join(keep, ",") + ")"
	alias := in.Table
	id := alias + ".message_id"
	if alias == metaMessages {
		id = alias + ".id"
	}
	protected := "EXISTS (SELECT 1 FROM mail_messages owner_msg WHERE owner_msg.id=" + id + " AND owner_msg.scheduled_submission_id IS NULL AND owner_msg.provider_message_id NOT LIKE 'local-draft:%')"
	pending := "NOT EXISTS (SELECT 1 FROM mail_message_imap_locations l WHERE l.message_id=" + id + " AND l.status='pending' AND l.invalidation_reason LIKE 'move-%')"
	if alias == metaIMAPLocations {
		return alias + ".provider_folder_id NOT IN " + ids + " AND " + protected + " AND (" + alias + ".status!='pending' OR " + alias + ".invalidation_reason IS NULL OR " + alias + ".invalidation_reason NOT LIKE 'move-%')", nil
	}
	if alias == metaMessageFolders && in.Filters[0].Column == "accountId" {
		return alias + ".provider_folder_id NOT IN " + ids + " AND " + protected + " AND " + pending, nil
	}
	for _, filter := range in.Filters {
		if filter.Op == "in" && (filter.Column == "messageId" || filter.Column == "providerMessageId") {
			if values, ok := filter.Value.([]any); ok && len(values) > 0 && len(values) <= 100 {
				imap := make([]string, len(p.Selection))
				for i, folder := range p.Selection {
					imap[i] = q.bind(folder)
				}
				copies := ""
				if len(imap) > 0 {
					copies = " AND NOT EXISTS (SELECT 1 FROM mail_message_imap_locations c WHERE c.message_id=" + id + " AND c.status IN ('pending','valid') AND c.provider_folder_id IN (" + strings.Join(imap, ",") + "))"
				}
				return "NOT EXISTS (SELECT 1 FROM mail_message_folders k WHERE k.message_id=" + id + " AND k.provider_folder_id IN " + ids + ") AND " + protected + " AND " + pending + copies, nil
			}
		}
	}
	return "", errMetadataScope
}
func (m *Metadata) cancelReplacedRun(ctx context.Context, q metadataQuery) (obj, error) {
	var id string
	revision := -1
	for _, condition := range q.Conditions {
		if condition.Operator != "=" {
			continue
		}
		switch condition.Column {
		case "id":
			id = text(condition.Value)
		case "revision":
			revision = number(condition.Value)
		}
	}
	if !isID(id) || revision < 0 || q.Data["status"] != "cancelled" || number(q.Data["revision"]) != revision+1 {
		return nil, errMetadataScope
	}
	res, err := m.tx.ExecContext(ctx, `UPDATE mail_sync_runs SET status='cancelled',active_key=NULL,revision=revision+1,lease_token=NULL,lease_expires_at=NULL,updated_at=?,completed_at=? WHERE id=? AND account_id=? AND revision=? AND status IN ('pending','running')`, q.Data["updatedAt"], q.Data["completedAt"], id, m.accountID, revision)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	return obj{"updatedCount": n}, err
}
