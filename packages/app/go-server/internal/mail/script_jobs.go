package mail

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
)

const (
	startSync   = "startSync"
	retrySync   = "retrySync"
	cancelSync  = "cancelSync"
	retrySend   = "retrySend"
	cancelSend  = "cancelSend"
	submissions = "mailSubmissions"
)

// Job writes and their outbox effects share one request and PostgreSQL transaction.
type jobMutation struct {
	service      *service
	input        folderInput
	submissionID string
	locked       bool
	pending      string
	finished     bool
}

func (m *Metadata) syncRequest() bool { return m.scope.job == startSync || m.scope.job == retrySync || m.scope.job == changeFolders }

func (m *Metadata) jobCall(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	if m.scope.job == changeFolders && method == "begin" && m.tx == nil {
		m.job.locked, m.job.finished = false, false
	}
	switch method {
	case "kick":
		if m.scope.job == removeMailbox && m.tx == nil && m.job.finished {
			select {
			case m.job.service.wakeRemoval <- struct{}{}:
			default:
			}
			return nil, nil
		}
		if m.tx != nil || (!m.syncRequest() && (m.scope.job != retrySend || !m.job.finished)) {
			return nil, errMetadataScope
		}
		select {
		case m.job.service.wakeOutbox <- struct{}{}:
		default:
		}
		return nil, nil
	case "batchSize":
		if !m.syncRequest() {
			return nil, errMetadataScope
		}
		values, err := m.job.service.runtimeSettings(ctx)
		if err != nil {
			return nil, err
		}
		return number(values["syncBatchSize"]["value"]), nil
	case "messages":
		var in messageSelect
		if m.tx != nil || json.Unmarshal(raw, &in) != nil || in.Limit == nil || *in.Limit != 1 {
			return nil, errMetadataScope
		}
		q := metadataQuery{Operation: "select", Table: in.Table, Limit: in.Limit, Order: in.Order}
		for _, field := range in.Columns {
			q.Columns = append(q.Columns, field.Column)
		}
		for _, filter := range in.Filters {
			q.Conditions = append(q.Conditions, metadataCondition{Column: filter.Column, Operator: filter.Op, Value: filter.Value})
		}
		return m.readJob(ctx, m.db, q)
	case "query":
		var q metadataQuery
		if json.Unmarshal(raw, &q) != nil || q.Transaction != (m.tx != nil) {
			return nil, errMetadataScope
		}
		if m.scope.job == removeMailbox && m.tx != nil {
			return m.markRemoval(ctx, q)
		}
		if m.scope.job == changeFolders {
			switch {
			case q.Table == metaFolders && q.Operation == "select" && m.tx == nil:
				return m.execute(ctx, m.db, metadataTables[metaFolders], q)
			case q.Table == metaAccounts && q.Operation == "update":
				return m.changeAccount(ctx, q)
			case q.Table == metaSyncRuns && m.tx != nil && m.job.locked && !m.job.finished && m.job.pending == "":
				if q.Operation == "select" {
					rows, err := readRows(ctx, m.tx, `SELECT id,revision FROM mail_sync_runs WHERE account_id=? AND status IN ('pending','running')`, m.accountID)
					return obj{"rows":rows}, err
				}
				if q.Operation == "update" {
					return m.cancelReplacedRun(ctx, q)
				}
				if q.Operation != "insert" || q.Data["mode"] != "initial" { return nil, errMetadataScope }
			}
		}
		if q.Table == metaAccounts && q.Operation == "select" && m.tx == nil {
			return m.execute(ctx, m.db, metadataTables[metaAccounts], q)
		}
		if q.Operation == "select" && m.tx != nil && q.Table == submissions {
			rows, err := m.readJob(ctx, m.tx, q)
			return obj{"rows": rows}, err
		}
		return m.writeJob(ctx, q)
	case "commit":
		if !m.job.finished || m.job.pending != "" {
			return nil, errMetadataScope
		}
	case "rollback":
		m.job.locked = false
		m.job.finished = false
		m.job.pending = ""
	}
	return m.transaction(ctx, method)
}

func (m *Metadata) readJob(ctx context.Context, conn reader, q metadataQuery) ([]obj, error) {
	var table metadataTable
	switch q.Table {
	case metaSyncStates:
		if !m.syncRequest() || m.accountID == "" {
			return nil, errMetadataScope
		}
		return readRows(ctx, conn, `SELECT (s."cursor" IS NOT NULL) AS "cursor" FROM mail_sync_states s JOIN mail_accounts a ON a.id=s.account_id WHERE s.account_id=? AND (? OR a.user_id=?)`, m.accountID, m.scope.managed, m.actor)
	case metaSyncRuns:
		if m.scope.job != cancelSync && m.scope.job != removeMailbox && !m.syncRequest() {
			return nil, errMetadataScope
		}
		table = syncJobTable
	case submissions:
		if m.job.submissionID == "" {
			return nil, errMetadataScope
		}
		table = submissionJobTable
	default:
		return nil, errMetadataScope
	}
	result, err := m.selectRows(ctx, conn, table, q, &metadataSQL{})
	if err != nil {
		return nil, err
	}
	rows := result.(obj)["rows"].([]obj)
	for _, row := range rows {
		if m.accountID == "" {
			m.accountID = text(row["accountId"])
		}
		if m.scope.job == removeMailbox {
			if !m.job.finished || row["accountId"] != m.accountID { return nil, errMetadataScope }
			m.syncRunID = text(row["id"])
		}
		if err := m.projectMailLog(row); err != nil {
			return nil, err
		}
	}
	return rows, nil
}

var syncJobTable = newMetadataTable("mail_sync_runs", strings.Join(logTables[metaSyncRuns].columns, " ")+" revision")
var submissionJobTable = newMetadataTable("mail_submissions", strings.Join(logTables[submissions].columns, " ")+" requestedBy")

func (m *Metadata) writeJob(ctx context.Context, q metadataQuery) (obj, error) {
	if q.Table == metaSyncRuns && (m.scope.job == cancelSync || m.scope.job == removeMailbox && m.job.finished && q.matchesID(m.syncRunID)) && q.Operation == "update" && m.tx == nil {
		revision := -1
		for _, c := range q.Conditions {
			if c.Column == "revision" && c.Operator == "=" {
				revision = number(c.Value)
			}
		}
		if revision < 0 || number(q.Data["revision"]) != revision+1 || q.Data["status"] != "cancelled" {
			return nil, errMetadataScope
		}
		res, err := m.db.ExecContext(ctx, `UPDATE mail_sync_runs SET status='cancelled',active_key=NULL,revision=revision+1,lease_token=NULL,lease_expires_at=NULL,updated_at=?,completed_at=? WHERE id=? AND revision=? AND status IN ('pending','running') AND account_id=? AND EXISTS (SELECT 1 FROM mail_accounts WHERE id=? AND (? OR user_id=?))`, q.Data["updatedAt"], q.Data["completedAt"], m.syncRunID, revision, m.accountID, m.accountID, m.scope.managed, m.actor)
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		return obj{"updatedCount": n}, err
	}
	j := &m.job
	if m.tx == nil || j.finished || m.accountID == "" {
		return nil, errMetadataScope
	}
	if q.Table == metaAccounts && q.Operation == "update" && !j.locked {
		sql := `SELECT id FROM mail_accounts WHERE id=? AND (? OR user_id=?) AND status!='removing'`
		if m.syncRequest() && m.scope.job != changeFolders {
			sql = `SELECT id FROM mail_accounts WHERE id=? AND (? OR user_id=?) AND status='active'`
		}
		row, err := readOne(ctx, m.tx, sql+" FOR UPDATE", m.accountID, m.scope.managed, m.actor)
		if err != nil {
			return nil, err
		}
		if row == nil {
			return obj{"updatedCount": 0}, nil
		}
		j.locked = true
		return obj{"updatedCount": 1}, nil
	}
	if !j.locked {
		return nil, errMetadataScope
	}
	d := q.Data
	switch {
	case m.syncRequest() && q.Table == metaSyncRuns && q.Operation == "insert" && j.pending == "":
		id := text(d["id"])
		if !isID(id) || d["accountId"] != m.accountID || d["requestedBy"] != m.actor || d["activeKey"] != m.accountID || d["status"] != "pending" || d["phase"] != "preparing" || number(d["revision"]) != 0 || (d["mode"] != "initial" && d["mode"] != "incremental") {
			return nil, errMetadataScope
		}
		_, err := m.tx.ExecContext(ctx, `INSERT INTO mail_sync_runs(id,account_id,requested_by,mode,phase,status,active_key,policy,history_started_at,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?)`, id, m.accountID, m.actor, d["mode"], d["phase"], d["status"], m.accountID, encode(d["policy"]), d["historyStartedAt"], d["createdAt"], d["updatedAt"])
		if err != nil {
			return nil, errors.New("mail sync insert failed")
		}
		j.pending = id
		return obj{"insertedCount": 1}, nil
	case q.Table == submissions && q.Operation == "update" && j.submissionID != "" && j.pending == "":
		status, condition := "cancelled", "status IN ('pending','failed')"
		if m.scope.job == retrySend {
			status, condition = "pending", "status='failed'"
		}
		if d["status"] != status {
			return nil, errMetadataScope
		}
		res, err := m.tx.ExecContext(ctx, `UPDATE mail_submissions SET status=?,error=NULL,updated_at=? WHERE id=? AND account_id=? AND (? OR requested_by=?) AND compose_input IS NOT NULL AND `+condition, status, d["updatedAt"], j.submissionID, m.accountID, m.scope.managed, m.actor)
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		if err != nil || n != 1 {
			return obj{"updatedCount": n}, err
		}
		if err = j.service.retireSendEvents(ctx, m.tx, j.submissionID); err != nil {
			return nil, err
		}
		j.pending = j.submissionID
		return obj{"updatedCount": 1}, nil
	case m.scope.job == cancelSend && q.Table == "mailMessages" && q.Operation == "update" && j.pending != "":
		res, err := m.tx.ExecContext(ctx, `UPDATE mail_messages SET scheduled_submission_id=NULL WHERE scheduled_submission_id=? AND account_id=?`, j.pending, m.accountID)
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		j.pending = ""
		j.finished = true
		return obj{"updatedCount": n}, err
	case q.Table == "mailOutbox" && q.Operation == "insert" && j.pending != "" && m.scope.job != cancelSend:
		key, kind, payload := text(d["deduplicationKey"]), text(d["type"]), object(d["payload"])
		if !isID(text(d["id"])) || d["aggregateId"] != j.pending || d["status"] != "pending" || number(payload["version"]) != 1 {
			return nil, errMetadataScope
		}
		if m.syncRequest() {
			if kind != "syncMailbox" || key != "sync:"+j.pending+":0:preparing" || payload["syncRunId"] != j.pending || number(payload["expectedRevision"]) != 0 || payload["expectedPhase"] != "preparing" {
				return nil, errMetadataScope
			}
		} else if kind != "sendScheduledMail" || !strings.HasPrefix(key, "retry-send:"+j.pending+":") || payload["submissionId"] != j.pending {
			return nil, errMetadataScope
		}
		_, err := m.tx.ExecContext(ctx, `INSERT INTO mail_outbox (id,type,aggregate_id,deduplication_key,payload,status,available_at,created_at) VALUES (?,?,?,?,?,'pending',?,?)`, d["id"], kind, j.pending, key, encode(payload), d["availableAt"], d["createdAt"])
		if err != nil {
			return nil, err
		}
		j.pending = ""
		j.finished = true
		return obj{"insertedCount": 1}, nil
	}
	return nil, errMetadataScope
}
