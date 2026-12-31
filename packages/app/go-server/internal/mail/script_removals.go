package mail

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"time"
)

const removeMailbox = "removeMailbox"

func (m *Metadata) markRemoval(ctx context.Context, q metadataQuery) (any, error) {
	j := &m.job
	if m.tx == nil || !isID(m.accountID) {
		return nil, errMetadataScope
	}
	switch {
	case q.Table == metaAccounts && q.Operation == "update" && !j.locked && q.matchesID(m.accountID) && q.Data["status"] == "removing":
		result, err := m.tx.ExecContext(ctx, `UPDATE mail_accounts SET status='removing',updated_at=? WHERE id=? AND user_id=?`, q.Data["updatedAt"], m.accountID, m.actor)
		if err != nil {
			return nil, err
		}
		n, err := result.RowsAffected()
		j.locked = n == 1
		j.finished = n == 0
		return obj{"updatedCount": n}, err
	case q.Table == metaRemovals && q.Operation == "select" && j.locked:
		rows, err := readRows(ctx, m.tx, `SELECT account_id AS "accountId" FROM mail_account_removals WHERE account_id=?`, m.accountID)
		j.finished = len(rows) == 1
		return obj{"rows": rows}, err
	case q.Table == metaRemovals && q.Operation == "insert" && j.locked && !j.finished && q.Data["accountId"] == m.accountID && q.Data["failed"] == false:
		_, err := m.tx.ExecContext(ctx, `INSERT INTO mail_account_removals(account_id,failed,available_at) VALUES (?,false,?)`, m.accountID, q.Data["availableAt"])
		j.finished = err == nil
		return obj{"insertedCount": 1}, err
	}
	return nil, errMetadataScope
}

var removalTables = map[string]metadataTable{
	metaRemovals:         newMetadataTable("mail_account_removals", "accountId availableAt leaseToken leaseExpiresAt"),
	metaAccounts:         newMetadataTable("mail_accounts", "id status"),
	metaMessageLabels:    metadataTables[metaMessageLabels],
	metaMessageFolders:   messageTables[metaMessageFolders],
	metaParticipants:     newMetadataTable("mail_message_participants", "accountId messageId address role"),
	metaMessages:         newMetadataTable("mail_messages", "id accountId"),
	metaDraftStates:      newMetadataTable("mail_draft_states", "id accountId"),
	"mailSyncTombstones": newMetadataTable("mail_sync_tombstones", "runId providerMessageId"),
	"mailOutbox":         newMetadataTable("mail_outbox", "id aggregateId"),
	metaSyncRuns:         newMetadataTable("mail_sync_runs", "id accountId"),
	submissions:          newMetadataTable("mail_submissions", "id accountId"),
	metaSignatures:       newMetadataTable("mail_signatures", "id accountId"),
	metaIdentities:       newMetadataTable("mail_identities", "id accountId"),
	metaFolders:          newMetadataTable("mail_folders", "id accountId"),
}

func (q *messageSQL) removalGuard(s *messageSource) string {
	alias := s.name
	if q.accountID == "" {
		if s.table.name != "mail_account_removals" {
			return "FALSE"
		}
		return "NOT EXISTS (SELECT 1 FROM mail_accounts a WHERE a.id=" + alias + ".account_id AND a.status!='removing')"
	}
	id := q.bind(q.accountID)
	switch s.table.name {
	case "mail_accounts":
		return alias + ".id=" + id
	case "mail_message_labels":
		return alias + ".message_id IN (SELECT id FROM mail_messages WHERE account_id=" + id + ")"
	case "mail_sync_tombstones":
		return alias + ".run_id IN (SELECT id FROM mail_sync_runs WHERE account_id=" + id + ")"
	case "mail_outbox":
		return alias + ".aggregate_id IN (SELECT id FROM mail_sync_runs WHERE account_id=" + id + " UNION ALL SELECT id FROM mail_submissions WHERE account_id=" + id + ")"
	}
	return alias + ".account_id=" + id
}

// Removal is scoped to one claimed batch, including any provider cleanup outside the VM.
type Removal struct {
	service                                               *service
	tx                                                    *sql.Tx
	accountID, token, pushLease, credential, owner        string
	locked, ready, cleaned, finishing, finalized, removed bool
}

func (s *service) drainRemovals(ctx context.Context) (obj, error) {
	var ready bool
	stamp := now()
	if err := s.sql.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM mail_account_removals
		WHERE available_at<=? AND (lease_token IS NULL OR lease_expires_at<=?)
	)`, stamp, stamp).Scan(&ready); err != nil {
		return nil, err
	}
	if !ready {
		return obj{"accountRemovals": 0}, nil
	}
	deadline := time.Now().Add(100 * time.Millisecond)
	count := 0
	for i := 0; i < 8 && ctx.Err() == nil && (i == 0 || time.Now().Before(deadline)); i++ {
		r := &Removal{service: s}
		more, err := s.removeBatch(ctx, r)
		r.rollback()
		if r.pushLease != "" && !r.removed {
			s.releasePushLease(ctx, r.accountID, r.pushLease)
		}
		if r.removed {
			count++
			s.changed(ctx, r.owner)
		}
		if err != nil {
			return nil, err
		}
		if !more {
			break
		}
	}
	return obj{"accountRemovals": count}, ctx.Err()
}
func (r *Removal) rollback() {
	if r.tx != nil {
		r.tx.Rollback()
		r.tx = nil
	}
	r.locked = false
	r.finishing = false
}
func (r *Removal) Cleanup(ctx context.Context) bool {
	if !r.ready || r.tx != nil || r.cleaned || r.pushLease != "" {
		return false
	}
	s := r.service
	row, err := readOne(ctx, s.sql, `SELECT a.id,a.user_id,a.address,a.credential_reference FROM mail_account_removals r LEFT JOIN mail_accounts a ON a.id=r.account_id WHERE r.account_id=? AND r.lease_token=? AND r.lease_expires_at>? AND (a.id IS NULL OR a.status='removing')`, r.accountID, r.token, now())
	if err != nil || row == nil {
		return false
	}
	if row["id"] != nil {
		account := transportAccount(row)
		r.credential = account.CredentialReference
		r.owner = text(row["user_id"])
		subscription, lease, err := s.claimPushLease(ctx, account, "removing")
		if err != nil || lease == "" {
			return false
		}
		r.pushLease = lease
		if err := s.revokeRemovingSubscription(ctx, subscription, account); err != nil {
			slog.Warn("Mail push subscription revocation failed during account removal", "accountId", r.accountID)
		}
	}
	r.cleaned = ctx.Err() == nil
	return r.cleaned
}
func (r *Removal) Call(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	switch method {
	case "begin":
		if r.tx != nil || r.token == "" {
			return nil, errMetadataScope
		}
		tx, err := r.service.DB.BeginTx(ctx, nil)
		r.tx = tx
		return nil, err
	case "rollback":
		r.rollback()
		return nil, nil
	case "commit":
		if r.tx == nil {
			return nil, errMetadataScope
		}
		if r.finishing && !r.finalized {
			r.rollback()
			return nil, errMetadataScope
		}
		err := r.tx.Commit()
		r.tx = nil
		r.locked = false
		r.removed = r.finishing && err == nil
		return nil, err
	}
	var in struct {
		messageSelect
		Data obj
	}
	if json.Unmarshal(raw, &in) != nil {
		return nil, errMetadataScope
	}
	if method == "update" && in.Table == metaRemovals {
		return r.update(ctx, in.Data, in.Filters)
	}
	if method == "delete" && (in.Table == metaRemovals || in.Table == metaAccounts) {
		return r.finish(ctx, in.Table)
	}
	q := messageSQL{removal: true, accountID: r.accountID}
	if method == "select" {
		if in.Limit == nil || *in.Limit < 1 || *in.Limit > 500 {
			return nil, errMetadataScope
		}
		var conn reader = r.service.sql
		if in.Table == metaRemovals {
			if r.accountID != "" || *in.Limit != 1 || len(in.Columns) != 1 || in.Columns[0].Column != "accountId" {
				return nil, errMetadataScope
			}
		} else if r.tx == nil || !r.locked {
			return nil, errMetadataScope
		} else {
			conn = r.tx
		}
		stmt, err := q.compile(&in.messageSelect, nil, 0)
		if err != nil {
			return nil, err
		}
		rows, err := readRows(ctx, conn, stmt, q.args...)
		if err == nil && in.Table == metaRemovals && len(rows) > 0 {
			r.accountID = text(rows[0]["accountId"])
		}
		return rows, err
	}
	table, ok := removalTables[in.Table]
	if !ok || method != "delete" || !r.locked || r.tx == nil || len(in.Filters) != 1 || in.Filters[0].Op != "or" || len(in.Filters[0].Terms) > 100 {
		return nil, errMetadataScope
	}
	source := &messageSource{name: in.Table, table: table}
	guard := q.ownership(source)
	where, err := q.condition(&in.Filters[0], source, 0)
	if err != nil {
		return nil, err
	}
	res, err := r.tx.ExecContext(ctx, "DELETE FROM "+table.name+" AS "+source.name+" WHERE "+guard+" AND "+where, q.args...)
	if err != nil {
		return nil, errors.New("mail removal batch failed")
	}
	n, err := res.RowsAffected()
	if n > 100 {
		return nil, errMetadataScope
	}
	return obj{"deletedCount": n}, err
}
func (r *Removal) update(ctx context.Context, data obj, filters []messageFilter) (obj, error) {
	if r.accountID == "" {
		return nil, errMetadataScope
	}
	var id, token string
	for _, f := range filters {
		if f.Op == "=" {
			switch f.Column {
			case "accountId":
				id = text(f.Value)
			case "leaseToken":
				token = text(f.Value)
			}
		}
	}
	if id != r.accountID || token != r.token {
		return nil, errMetadataScope
	}
	var result sql.Result
	var err error
	stamp := now()
	switch {
	case r.token == "" && r.tx == nil:
		value := text(data["leaseToken"])
		if !isID(value) {
			return nil, errMetadataScope
		}
		result, err = r.service.sql.ExecContext(ctx, `UPDATE mail_account_removals SET lease_token=?,lease_expires_at=? WHERE account_id=? AND available_at<=? AND (lease_token IS NULL OR lease_expires_at<=?) AND NOT EXISTS (SELECT 1 FROM mail_accounts a WHERE a.id=? AND a.status!='removing')`, value, data["leaseExpiresAt"], id, stamp, stamp, id)
	case r.tx != nil && !r.locked && data["leaseToken"] == token:
		result, err = r.tx.ExecContext(ctx, `UPDATE mail_account_removals SET lease_token=? WHERE account_id=? AND lease_token=? AND lease_expires_at>? AND NOT EXISTS (SELECT 1 FROM mail_accounts a WHERE a.id=? AND a.status!='removing')`, token, id, token, stamp, id)
	case r.tx == nil && data["availableAt"] != nil:
		failed, ok := data["failed"].(bool)
		if !ok {
			return nil, errMetadataScope
		}
		result, err = r.service.sql.ExecContext(ctx, `UPDATE mail_account_removals SET failed=?,available_at=?,lease_token=NULL,lease_expires_at=NULL WHERE account_id=? AND lease_token=?`, failed, data["availableAt"], id, token)
	case r.tx == nil && data["leaseExpiresAt"] != nil:
		result, err = r.service.sql.ExecContext(ctx, `UPDATE mail_account_removals SET lease_expires_at=? WHERE account_id=? AND lease_token=? AND lease_expires_at>?`, data["leaseExpiresAt"], id, token, stamp)
	default:
		return nil, errMetadataScope
	}
	if err != nil {
		return nil, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 1 {
		switch {
		case r.token == "":
			r.token = text(data["leaseToken"])
		case r.tx != nil:
			r.locked = true
		case data["availableAt"] != nil:
			r.token = ""
		case data["leaseExpiresAt"] != nil:
			r.ready = true
		}
	}
	return obj{"updatedCount": n}, nil
}

func (r *Removal) finish(ctx context.Context, table string) (obj, error) {
	if r.tx == nil || !r.cleaned || r.token == "" {
		return nil, errMetadataScope
	}
	if table == metaRemovals && !r.finishing {
		res, err := r.tx.ExecContext(ctx, `DELETE FROM mail_account_removals WHERE account_id=? AND lease_token=? AND lease_expires_at>?`, r.accountID, r.token, now())
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		r.finishing = n == 1
		return obj{"deletedCount": n}, err
	}
	if table != metaAccounts || !r.finishing {
		return nil, errMetadataScope
	}
	if r.pushLease != "" {
		row, err := readOne(ctx, r.tx, `SELECT account_id FROM mail_push_subscriptions WHERE account_id=? AND lease_token=? AND lease_expires_at>? FOR UPDATE`, r.accountID, r.pushLease, now())
		if err != nil {
			return nil, err
		}
		if row == nil {
			return nil, errLeaseLost
		}
	}
	if _, err := r.tx.ExecContext(ctx, `DELETE FROM mail_outbox WHERE aggregate_id=?`, r.accountID); err != nil {
		return nil, err
	}
	res, err := r.tx.ExecContext(ctx, `DELETE FROM mail_accounts WHERE id=? AND status='removing' AND credential_reference=?`, r.accountID, r.credential)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if r.pushLease != "" && n != 1 {
		return nil, errLeaseLost
	}
	if n == 1 {
		if _, err := r.tx.ExecContext(ctx, `DELETE FROM mail_credentials WHERE reference=? AND purpose='account' AND NOT EXISTS (SELECT 1 FROM mail_accounts WHERE credential_reference=mail_credentials.reference)`, r.credential); err != nil {
			return nil, err
		}
	}
	r.finalized = true
	return obj{"deletedCount": n}, nil
}
