package mail

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/mailtransport"
)

const mailJobScope = "@nocobase/app-plugin-mail"
const leaseDuration = 3 * time.Minute

func (s *service) newSyncRun(ctx context.Context, c sqlWriter, accountID, actor, mode string, policy obj) (obj, error) {
	stamp := now()
	id := newID()
	phase := "preparing"
	if mode == "incremental" {
		phase = "incremental"
	}
	result, err := c.ExecContext(ctx, upsertSQL(s.mysql, `INSERT INTO mail_sync_runs (id,account_id,requested_by,mode,phase,status,active_key,policy,created_at,updated_at) VALUES (?,?,?,?,?,'pending',?,?,?,?) ON CONFLICT (active_key) DO NOTHING`), id, accountID, actor, mode, phase, accountID, encode(policy), stamp, stamp)
	if err != nil {
		return nil, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	if count == 1 {
		if err := s.insertSyncTask(ctx, c, id, 0, 0, phase, "", stamp); err != nil {
			return nil, err
		}
	}
	return readOne(ctx, c, `SELECT * FROM mail_sync_runs WHERE active_key=?`, accountID)
}
func syncView(row obj, managed, canManage bool) obj {
	out := fields(row, "id", "account_id", "mode", "phase", "status", "pending_messages", "processed_messages", "processed_pages", "created_at", "updated_at", "completed_at")
	out["historyComplete"], out["recovering"] = boolean(row["history_complete"]), boolean(row["recovering"])
	out["policy"] = jsonValue(row["policy"], obj{})
	if v := publicStoredError(row["error"], managed); v != nil {
		out["error"] = v
	}
	if managed {
		out["canManage"] = canManage
	}
	return out
}

func (s *service) startSync(r request) error {
	account, err := s.account(r, r.PathValue("accountId"), true)
	if err != nil {
		return err
	}
	var input struct {
		Mode          string `json:"mode"`
		ReceivedAfter string `json:"receivedAfter"`
	}
	if err := r.body(&input); err != nil {
		return err
	}
	if input.Mode != "" && input.Mode != "initial" && input.Mode != "incremental" {
		return invalid("mode", "Invalid mail synchronization mode.")
	}
	var row obj
	err = s.atomic(r.Context(), func(tx sqlWriter) error {
		if err := s.lockActiveMailbox(r.Context(), tx, text(account["id"]), text(account["user_id"])); err != nil {
			return err
		}
		var err error
		row, err = s.queueSync(r.Context(), tx, account, r.actor, input.Mode, input.ReceivedAfter)
		return err
	})
	if err != nil {
		return err
	}
	return r.data(202, syncView(row, false, false))
}
func (s *service) queueSync(ctx context.Context, c sqlWriter, account obj, actor, mode, receivedAfter string) (obj, error) {
	id := text(account["id"])
	state, err := readOne(ctx, c, `SELECT account_id FROM mail_sync_states WHERE account_id=?`, id)
	if err != nil {
		return nil, err
	}
	if mode == "" {
		mode = "initial"
		if state != nil {
			mode = "incremental"
		}
	}
	if mode == "incremental" && state == nil {
		return nil, refusal(apierror.InvalidArgument, "MAIL_INITIAL_SYNC_REQUIRED", "Complete the initial mail synchronization first.")
	}
	policy := obj{}
	if mode == "initial" {
		if receivedAfter == "" {
			receivedAfter = text(account["initial_sync_received_after"])
		}
		if receivedAfter == "" {
			return nil, invalid("receivedAfter", "Initial synchronization requires a start date.")
		}
		date, err := parseInitial(receivedAfter)
		if err != nil {
			return nil, err
		}
		policy["receivedAfter"] = date
	}
	return s.newSyncRun(ctx, c, id, actor, mode, policy)
}
func (s *service) jobByID(r request, table, kind, id string) (obj, error) {
	if !isID(id) {
		return nil, missing(kind)
	}
	q := `SELECT j.* FROM ` + table + ` j JOIN mail_accounts a ON a.id=j.account_id WHERE j.id=?`
	args := []any{id}
	if !r.managed {
		q += ` AND a.user_id=?`
		args = append(args, r.actor)
	}
	row, err := readOne(r.Context(), s.sql, q, args...)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, missing(kind)
	}
	return row, nil
}
func (s *service) getSync(r request) error {
	row, err := s.jobByID(r, "mail_sync_runs", "sync run", r.PathValue("syncRunId"))
	if err != nil {
		return err
	}
	return r.data(200, syncView(row, r.managed, r.managed))
}
func (s *service) listSyncRuns(r request) error {
	rows, meta, err := s.listJobRows(r, "mail_sync_runs", nil)
	if err != nil {
		return err
	}
	manage := r.managed && r.acl.Can(r.Context(), action(admin, "manage"))
	for i, row := range rows {
		rows[i] = syncView(row, r.managed, manage)
	}
	return r.page(rows, meta)
}
func (s *service) retrySync(r request) error  { return s.controlSync(r, true) }
func (s *service) cancelSync(r request) error { return s.controlSync(r, false) }
func (s *service) controlSync(r request, retry bool) error {
	row, err := s.jobByID(r, "mail_sync_runs", "sync run", r.PathValue("syncRunId"))
	if err != nil {
		return err
	}
	id, account := row["id"], row["account_id"]
	stamp := now()
	ctx := r.Context()
	var owner string
	if retry {
		mailbox, err := s.account(r, text(account), true)
		if err != nil {
			return err
		}
		owner = text(mailbox["user_id"])
	}
	err = s.atomic(ctx, func(tx sqlWriter) error {
		var result sql.Result
		var err error
		if retry {
			if err := s.lockActiveMailbox(ctx, tx, text(account), owner); err != nil {
				return err
			}
			query := `UPDATE mail_sync_runs SET status='pending',active_key=?,error=NULL,completed_at=NULL,lease_token=NULL,lease_expires_at=NULL,retry_attempts=0,updated_at=?,revision=revision+1 WHERE id=? AND revision=? AND status IN ('failed','partial','cancelled')`
			if s.mysql {
				result, err = tx.ExecContext(ctx, query, account, stamp, id, row["revision"])
			} else {
				result, err = tx.ExecContext(ctx, query+` AND NOT EXISTS (SELECT 1 FROM mail_sync_runs j WHERE j.active_key=?)`, account, stamp, id, row["revision"], account)
			}
			if mysqlDuplicate(err) || s.oracle && oracleError(err, 1) {
				return refusal(apierror.InvalidArgument, "MAIL_SYNC_RUN_STATE_INVALID", "This mail sync run cannot change state.")
			}
		} else {
			result, err = tx.ExecContext(ctx, `UPDATE mail_sync_runs SET status='cancelled',active_key=NULL,lease_token=NULL,lease_expires_at=NULL,completed_at=?,updated_at=?,revision=revision+1 WHERE id=? AND status IN ('pending','running')`, stamp, stamp, id)
		}
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return refusal(apierror.InvalidArgument, "MAIL_SYNC_RUN_STATE_INVALID", "This mail sync run cannot change state.")
		}
		if retry {
			return s.insertSyncTask(ctx, tx, text(id), number(row["processed_pages"]), number(row["revision"])+1, text(row["phase"]), newID(), stamp)
		}
		_, err = tx.ExecContext(ctx, `UPDATE mail_outbox SET status='dead',published_at=?,lease_token=NULL,lease_expires_at=NULL WHERE type='syncMailbox' AND aggregate_id=? AND status IN ('pending','publishing')`, stamp, id)
		return err
	})
	if err != nil {
		return err
	}
	return s.getSync(r)
}

var statusesPattern = regexp.MustCompile(`^[A-Za-z]+(,[A-Za-z]+)*$`)

func (s *service) listJobRows(r request, table string, custom func(string, []any) (string, []any, error)) ([]obj, obj, error) {
	query := r.URL.Query()
	where := ` FROM ` + table + ` j JOIN mail_accounts a ON a.id=j.account_id WHERE 1=1`
	args := []any{}
	if !r.managed {
		where += ` AND a.user_id=?`
		args = append(args, r.actor)
	} else if user := query.Get("userId"); user != "" {
		where += ` AND a.user_id=?`
		args = append(args, user)
	}
	if r.managed {
		if id := query.Get("accountId"); id != "" {
			if !isID(id) {
				where += ` AND 1=0`
			} else {
				where += ` AND a.id=?`
				args = append(args, id)
			}
		}
		if statuses := query.Get("status"); statuses != "" {
			if len(statuses) > 200 || !statusesPattern.MatchString(statuses) {
				return nil, nil, invalid("status", "Invalid mail job statuses.")
			}
			values := strings.Split(statuses, ",")
			where += ` AND j.status IN (` + placeholders(len(values)) + `)`
			for _, v := range values {
				args = append(args, v)
			}
		}
		for _, pair := range [][2]string{{"from", ">="}, {"to", "<"}} {
			if v := query.Get(pair[0]); v != "" {
				stamp, err := time.Parse(time.RFC3339Nano, v)
				if err != nil {
					return nil, nil, invalid(pair[0], "Invalid mail job date.")
				}
				where += ` AND j.created_at` + pair[1] + `?`
				args = append(args, database.UTCDateTime(stamp.UTC().Format(timestampLayout)))
			}
		}
	}
	if custom != nil {
		added, params, err := custom(where, args)
		if err != nil {
			return nil, nil, err
		}
		where, args = added, params
	}
	size, err := r.integer("pageSize", 20, 1, 100)
	if err != nil {
		return nil, nil, err
	}
	meta := obj{}
	token := query.Get("pageToken")
	var total int
	if err := s.sql.QueryRowContext(r.Context(), `SELECT COUNT(*)`+where, args...).Scan(&total); err != nil {
		return nil, nil, err
	}
	meta["total"], meta["pageSize"] = total, size
	if r.managed && total > 0 {
		latest, err := readOne(r.Context(), s.sql, `SELECT j.updated_at`+where+` ORDER BY j.updated_at DESC LIMIT 1`, args...)
		if err != nil {
			return nil, nil, err
		}
		if latest != nil {
			meta["latestUpdatedAt"] = text(latest["updated_at"])
		}
	}
	if r.managed && token != "" {
		c, err := decodeCursor(token)
		if err != nil {
			return nil, nil, err
		}
		where += ` AND (j.created_at<? OR (j.created_at=? AND j.id<?))`
		args = append(args, c.Stamp, c.Stamp, c.ID)
	}
	statement := `SELECT j.*` + where + ` ORDER BY j.created_at DESC,j.id DESC LIMIT ?`
	args = append(args, size+1)
	if !r.managed {
		page, err := r.integer("page", 1, 1, 1_000_000)
		if err != nil {
			return nil, nil, err
		}
		meta["page"], meta["pageSize"] = page, size
		statement += ` OFFSET ?`
		args = append(args, (page-1)*size)
	}
	rows, err := readRows(r.Context(), s.sql, statement, args...)
	if err != nil {
		return nil, nil, err
	}
	if len(rows) > size {
		rows = rows[:size]
		if r.managed {
			last := rows[len(rows)-1]
			meta["nextPageToken"] = cursorToken(text(last["created_at"]), text(last["id"]))
		}
	}
	return rows, meta, nil
}

func (s *service) queuePushSync(ctx context.Context) error {
	pending, err := readRows(ctx, s.sql, `SELECT p.request_token,a.* FROM mail_push_pending p JOIN mail_accounts a ON a.id=p.account_id WHERE a.status='active' AND NOT EXISTS (SELECT 1 FROM mail_sync_runs j WHERE j.active_key=`+s.textID("a.id")+`) ORDER BY p.requested_at LIMIT 32`)
	if err != nil {
		return err
	}
	for _, entry := range pending {
		err := s.atomic(ctx, func(tx sqlWriter) error {
			folders, err := storedStrings(entry["sync_folder_ids"])
			if err != nil {
				return err
			}
			if folders == nil || len(folders) > 0 {
				if err := s.lockActiveMailbox(ctx, tx, text(entry["id"]), text(entry["user_id"])); err != nil {
					return err
				}
				active, err := readOne(ctx, tx, `SELECT id FROM mail_sync_runs WHERE active_key=?`, entry["id"])
				if err != nil || active != nil {
					return err
				}
				if _, err := s.queueSync(ctx, tx, entry, text(entry["user_id"]), "", initialSyncDate(entry)); err != nil {
					return err
				}
			}
			_, err = tx.ExecContext(ctx, `DELETE FROM mail_push_pending WHERE account_id=? AND request_token=?`, entry["id"], entry["request_token"])
			return err
		})
		if err != nil {
			logBackground(ctx, "activate account push synchronization", err)
		}
	}
	return nil
}

func (s *service) queueDueSync(ctx context.Context) error {
	rows, err := readRows(ctx, s.sql, `SELECT a.*,st.last_synced_at FROM mail_accounts a LEFT JOIN mail_sync_states st ON a.id=st.account_id WHERE a.status='active' AND NOT EXISTS (SELECT 1 FROM mail_sync_runs j WHERE j.active_key=`+s.textID("a.id")+`) ORDER BY a.id`)
	if err != nil || len(rows) == 0 {
		return err
	}
	providers, err := s.mergedProviders(ctx)
	if err != nil {
		return err
	}
	settings, err := s.runtimeSettings(ctx)
	if err != nil {
		return err
	}
	interval := time.Duration(number(settings["automaticSyncIntervalMs"]["value"])) * time.Millisecond
	for _, row := range rows {
		provider := providers[text(row["provider_name"])]
		if provider["type"] != row["provider_type"] || provider["enabled"] == false {
			continue
		}
		folders, err := storedStrings(row["sync_folder_ids"])
		if err != nil || folders != nil && len(folders) == 0 {
			continue
		}
		stamp, _ := time.Parse(time.RFC3339Nano, text(row["last_synced_at"]))
		if !stamp.IsZero() && time.Since(stamp) < interval {
			continue
		}
		if err := s.atomic(ctx, func(tx sqlWriter) error {
			if err := s.lockActiveMailbox(ctx, tx, text(row["id"]), text(row["user_id"])); err != nil {
				return err
			}
			_, err := s.queueSync(ctx, tx, row, text(row["user_id"]), "", initialSyncDate(row))
			return err
		}); err != nil {
			logBackground(ctx, "schedule account synchronization", err)
		}
	}
	return nil
}

func initialSyncDate(account obj) string {
	if value := text(account["initial_sync_received_after"]); value != "" {
		return value
	}
	return time.Now().UTC().AddDate(0, -1, 0).Truncate(24 * time.Hour).Format(timestampLayout)
}

func (s *service) processSync(ctx context.Context, task syncTask) error {
	lease := newID()
	stamp := now()
	result, err := s.sql.ExecContext(ctx, `UPDATE mail_sync_runs SET status='running',lease_token=?,lease_expires_at=?,updated_at=? WHERE id=? AND revision=? AND phase=? AND status='pending' AND updated_at<=? AND EXISTS (SELECT 1 FROM mail_accounts a WHERE a.id=mail_sync_runs.account_id AND a.status='active')`, lease, future(leaseDuration), stamp, task.SyncRunID, task.ExpectedRevision, task.ExpectedPhase, stamp)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	run, err := readOne(ctx, s.sql, `SELECT * FROM mail_sync_runs WHERE id=? AND lease_token=?`, task.SyncRunID, lease)
	if err != nil || run == nil {
		return err
	}
	workErr := s.syncPage(ctx, run)
	if workErr == nil || errors.Is(workErr, errLeaseLost) {
		return nil
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	stable, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	return s.atomic(stable, func(tx sqlWriter) error {
		next := "failed"
		var active any
		var done any = now()
		delay := now()
		failure := publicFailure(workErr)
		retries := number(run["retry_attempts"]) + 1
		if boolean(failure["retryable"]) && retries <= 3 {
			next, active, done = "pending", run["account_id"], nil
			delay = future(time.Duration(retries) * 30 * time.Second)
		}
		result, err := tx.ExecContext(stable, `UPDATE mail_sync_runs SET status=?,active_key=?,error=?,updated_at=?,completed_at=?,retry_attempts=?,revision=revision+1,lease_token=NULL,lease_expires_at=NULL WHERE id=? AND lease_token=?`, next, active, encode(failure), delay, done, retries, task.SyncRunID, lease)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil || count != 1 || next != "pending" {
			return err
		}
		return s.insertSyncTask(stable, tx, task.SyncRunID, number(run["processed_pages"]), task.ExpectedRevision+1, task.ExpectedPhase, newID(), delay)
	})
}

var errLeaseLost = errors.New("mail job lease was lost")

func (s *service) syncPage(ctx context.Context, run obj) error {
	accountID, id, lease := text(run["account_id"]), text(run["id"]), text(run["lease_token"])
	account, err := s.lookupAccount(ctx, accountID, "", true, true, false)
	if err != nil {
		return err
	}
	client, err := s.accountTransport(ctx, account)
	if err != nil {
		return err
	}
	target := transportAccount(account)
	selection, err := storedStrings(account["sync_folder_ids"])
	if err != nil {
		return err
	}
	provider, custom := s.registeredProvider(text(account["provider_type"]))
	var folders []mailtransport.Folder
	first := number(run["processed_pages"]) == 0
	if first && (!custom || provider.Capabilities["folders"]) {
		folders, err = client.ListFolders(ctx, target)
		if err != nil {
			return err
		}
	}
	opts := mailtransport.ListOptions{FolderIDs: selection, Cursor: text(run["history_cursor"]), Limit: 100}
	settings, err := s.runtimeSettings(ctx)
	if err != nil {
		return err
	}
	opts.Limit = max(1, number(settings["syncBatchSize"]["value"]))
	if policy := object(jsonValue(run["policy"], nil)); policy != nil {
		opts.ReceivedAfter = text(policy["receivedAfter"])
	}
	incremental := run["mode"] == "incremental"
	if opts.Cursor == "" && incremental {
		state, err := readOne(ctx, s.sql, `SELECT "cursor" FROM mail_sync_states WHERE account_id=?`, accountID)
		if err != nil {
			return err
		}
		opts.Cursor = transportCursor(state["cursor"])
	}
	if account["provider_type"] == "imap-smtp" && incremental {
		known, err := readRows(ctx, s.sql, `SELECT provider_folder_id,uid_validity,uid FROM mail_message_imap_locations WHERE account_id=? AND status='valid'`, accountID)
		if err != nil {
			return err
		}
		opts.KnownProviderMessageIDs = make([]string, 0, len(known))
		for _, loc := range known {
			opts.KnownProviderMessageIDs = append(opts.KnownProviderMessageIDs, encodeLocation(loc))
		}
	}
	var baseline string
	changes := incremental && opts.Cursor != ""
	if custom {
		baseline = transportCursor(run["baseline_cursor"])
		changes = changes && provider.Capabilities["incrementalSync"] && run["phase"] != "history"
	}
	var page mailtransport.Page
	foldersOnly := selection != nil && len(selection) == 0
	if !foldersOnly {
		if changes {
			page, err = client.ListChanges(ctx, target, opts)
		}
		if !changes || errors.Is(err, mailtransport.ErrInvalidCursor) {
			if changes || (custom && incremental && first) {
				opts.Cursor = ""
			}
			if changes || (custom && incremental) {
				opts.ReceivedAfter = text(account["initial_sync_received_after"])
			}
			changes = false
			if custom && provider.Capabilities["incrementalSync"] && baseline == "" {
				baseline, err = client.GetCurrentSyncCursor(ctx, target)
				if err != nil && !errors.Is(err, mailtransport.ErrUnsupported) {
					return err
				}
			}
			opts.BaselineCursor = baseline
			page, err = client.ListMessages(ctx, target, opts)
		}
		if err != nil {
			return err
		}
	}
	done := foldersOnly || page.NextCursor == ""
	err = s.atomic(ctx, func(tx sqlWriter) error {
		locked, err := tx.ExecContext(ctx, `UPDATE mail_sync_runs SET revision=revision+1 WHERE id=? AND status='running' AND lease_token=?`, id, lease)
		if err != nil {
			return err
		}
		n, err := locked.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errLeaseLost
		}
		owner, err := readOne(ctx, tx, `SELECT status FROM mail_accounts WHERE id=?`, accountID)
		if err != nil {
			return err
		}
		if owner["status"] != "active" {
			return errLeaseLost
		}
		for _, folder := range folders {
			if _, err := tx.ExecContext(ctx, upsertSQL(s.mysql, `INSERT INTO mail_folders (id,account_id,provider_folder_id,type,name,unread_count,kind) VALUES (?,?,?,?,?,?,?) ON CONFLICT (account_id,provider_folder_id) DO UPDATE SET type=excluded.type,name=excluded.name,unread_count=excluded.unread_count,kind=excluded.kind`), newID(), accountID, folder.ProviderFolderID, folder.Type, folder.Name, folder.UnreadCount, folder.Kind); err != nil {
				return err
			}
		}
		if first && (!incremental || foldersOnly) && selection != nil && s.pruneFolders != nil {
			if err := s.pruneFolders(ctx, &FolderPrune{AccountID: accountID, Selection: selection, tx: tx, actor: text(account["user_id"])}); err != nil {
				return err
			}
		}
		for _, message := range page.Messages {
			if err := s.upsertMessage(ctx, tx, account, message, ""); err != nil {
				return err
			}
		}
		for _, flags := range page.FlagChanges {
			if err := applySyncFlags(ctx, tx, account, flags); err != nil {
				return err
			}
		}
		for _, key := range page.DeletedProviderMessageIDs {
			if err := removeSyncMessage(ctx, tx, account, key); err != nil {
				return err
			}
		}
		for _, removal := range page.RemovedFromFolders {
			if _, err := tx.ExecContext(ctx, `DELETE FROM mail_message_folders WHERE account_id=? AND provider_folder_id=? AND message_id IN (SELECT id FROM mail_messages WHERE account_id=? AND provider_message_id=?)`, accountID, removal.ProviderFolderID, accountID, removal.ProviderMessageID); err != nil {
				return err
			}
		}
		status, phase := "pending", "history"
		var active any = accountID
		var completed any
		if incremental && (!custom || changes) {
			phase = "incremental"
		}
		if done {
			status, phase, active, completed = "completed", "completed", nil, now()
			if !foldersOnly {
				cursor := firstNonblank(page.SyncCursor, opts.Cursor)
				if custom && !changes {
					cursor = firstNonblank(page.SyncCursor, baseline)
				}
				if _, err := tx.ExecContext(ctx, upsertSQL(s.mysql, `INSERT INTO mail_sync_states (account_id,"cursor",last_synced_at) VALUES (?,?,?) ON CONFLICT (account_id) DO UPDATE SET "cursor"=excluded."cursor",last_synced_at=excluded.last_synced_at`), accountID, encode(obj{"goCursor": cursor}), now()); err != nil {
					return err
				}
			}
		}
		var storedBaseline any
		if baseline != "" {
			storedBaseline = encode(obj{"goCursor": baseline})
		}
		_, err = tx.ExecContext(ctx, `UPDATE mail_sync_runs SET status=?,phase=?,active_key=?,history_complete=?,history_cursor=?,baseline_cursor=COALESCE(?,baseline_cursor),processed_messages=processed_messages+?,processed_pages=processed_pages+1,updated_at=?,completed_at=?,error=NULL,retry_attempts=0,lease_token=NULL,lease_expires_at=NULL WHERE id=? AND lease_token=?`, status, phase, active, done && !foldersOnly, nullable(page.NextCursor), storedBaseline, len(page.Messages), now(), completed, id, lease)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		return s.insertSyncTask(ctx, tx, id, number(run["processed_pages"])+1, number(run["revision"])+1, phase, "", now())
	})
	if err == nil {
		s.changed(ctx, text(account["user_id"]))
	}
	return err
}
func transportCursor(raw any) string {
	value := jsonValue(raw, nil)
	if out := text(value); out != "" {
		return out
	}
	// Cursor formats are transport-specific. A foreign historical cursor triggers a fresh baseline scan.
	return text(object(value)["goCursor"])
}
func encodeLocation(loc obj) string {
	return "imap:" + base64.RawURLEncoding.EncodeToString([]byte(encode(obj{"folder": loc["provider_folder_id"], "uidValidity": loc["uid_validity"], "uid": loc["uid"]})))
}

func (s *service) upsertMessage(ctx context.Context, tx sqlWriter, account obj, m mailtransport.Message, forcedID string) error {
	accountID := text(account["id"])
	if m.ProviderMessageID == "" || len(m.ProviderMessageID) > 500 {
		return fmt.Errorf("invalid provider message identifier")
	}
	var loc *locator
	if account["provider_type"] == "imap-smtp" && strings.HasPrefix(m.ProviderMessageID, "imap:") {
		l, err := decodeLocator(m.ProviderMessageID)
		if err != nil {
			return err
		}
		loc = &l
	}
	var old obj
	var err error
	if forcedID != "" {
		old, err = readOne(ctx, tx, `SELECT id,provider_message_id,account_id FROM mail_messages WHERE account_id=? AND id=?`, accountID, forcedID)
	} else if loc != nil {
		old, err = readOne(ctx, tx, `SELECT m.id,m.provider_message_id,m.account_id FROM mail_message_imap_locations l JOIN mail_messages m ON m.id=l.message_id WHERE l.account_id=? AND l.provider_folder_id=? AND l.uid_validity=? AND l.uid=?`, accountID, loc.Folder, loc.UIDValidity, loc.UID)
	}
	if err != nil {
		return err
	}
	if old == nil {
		old, err = readOne(ctx, tx, `SELECT id,provider_message_id,account_id FROM mail_messages WHERE account_id=? AND provider_message_id=?`, accountID, m.ProviderMessageID)
		if err != nil {
			return err
		}
	}
	id := firstNonblank(text(old["id"]), forcedID)
	if id == "" {
		id = newID()
	}
	providerID := firstNonblank(text(old["provider_message_id"]), m.ProviderMessageID)
	stamp := now()
	sortAt := database.UTCDateTime(firstNonblank(m.ReceivedAt, m.SentAt, string(stamp)))
	conversation := m.ProviderConversationID
	if conversation == "" {
		if root := firstNonblank(append(slices.Clone(m.References), m.InReplyTo, m.InternetMessageID)...); root != "" {
			conversation = conversationID(root)
		}
	}
	var sender any
	senderSearch := ""
	if m.From != nil {
		sender = encode(m.From)
		senderSearch = m.From.Address + " " + m.From.Name
	}
	recipients := encode(obj{"to": nonNil(m.To), "cc": nonNil(m.CC), "bcc": nonNil(m.BCC)})
	var recipientSearch strings.Builder
	for _, list := range [][]mailtransport.Address{m.To, m.CC, m.BCC} {
		for _, addr := range list {
			recipientSearch.WriteString(addr.Address)
			recipientSearch.WriteByte(' ')
			recipientSearch.WriteString(addr.Name)
			recipientSearch.WriteByte(' ')
		}
	}
	attachments := make([]obj, 0, len(m.Attachments))
	for _, a := range m.Attachments {
		item := obj{"providerAttachmentId": a.ProviderAttachmentID, "fileName": a.FileName, "contentType": a.ContentType, "size": a.Size, "inline": a.Inline}
		if a.ContentID != "" {
			item["contentId"] = a.ContentID
		}
		if strings.HasPrefix(a.ProviderAttachmentID, "outbound:") {
			item["outboundAttachmentId"] = strings.TrimPrefix(a.ProviderAttachmentID, "outbound:")
		}
		item["id"] = id + ":" + a.ProviderAttachmentID
		item["messageId"] = id
		attachments = append(attachments, item)
	}
	var imapSource any
	if loc != nil {
		imapSource = "locator"
	}
	cols := strings.Fields(`id account_id provider_message_id provider_draft_id provider_draft_message_id internet_message_id provider_conversation_id sender sender_search recipients_search recipients reply_to in_reply_to "references" subject preview text html content_status content_error size received_at sent_at sort_at "read" starred draft attachments created_at updated_at imap_id_source`)
	updates := make([]string, 0, len(cols))
	for _, col := range cols[3:] {
		if col != "created_at" {
			updates = append(updates, col+"=excluded."+col)
		}
	}
	args := []any{id, accountID, providerID, nullable(m.ProviderDraftID), nullable(m.ProviderDraftMessageID), nullable(m.InternetMessageID), nullable(conversation), sender, nullable(senderSearch), nullable(recipientSearch.String()), recipients, encode(nonNil(m.ReplyTo)), nullable(m.InReplyTo), encode(nonNil(m.References)), m.Subject, nullable(m.Preview), nullable(m.Text), nullable(m.HTML), firstNonblank(m.ContentStatus, "complete"), nullable(m.ContentError), m.Size, optionalTime(m.ReceivedAt), optionalTime(m.SentAt), sortAt, m.Read, m.Starred, m.Draft, encode(attachments), stamp, stamp, imapSource}
	if _, err := tx.ExecContext(ctx, upsertSQL(s.mysql, `INSERT INTO mail_messages (`+strings.Join(cols, ",")+`) VALUES (`+placeholders(len(args))+`) ON CONFLICT (account_id,provider_message_id) DO UPDATE SET `+strings.Join(updates, ",")), args...); err != nil {
		return err
	}
	stored, err := readOne(ctx, tx, `SELECT id FROM mail_messages WHERE account_id=? AND provider_message_id=?`, accountID, providerID)
	if err != nil {
		return err
	}
	id = text(stored["id"])
	if loc != nil {
		if err := insertLocation(ctx, tx, s.mysql, accountID, id, *loc, m.Read, m.Starred, optionalTime(m.ReceivedAt), stamp, stamp, true); err != nil {
			return err
		}
		// A UIDVALIDITY rollover invalidates the other generation before it can be used for any action.
		if _, err := tx.ExecContext(ctx, `UPDATE mail_message_imap_locations SET status='invalid',invalidation_reason='uidValidityChanged',updated_at=? WHERE account_id=? AND provider_folder_id=? AND uid_validity<>? AND status='valid'`, stamp, accountID, loc.Folder, loc.UIDValidity); err != nil {
			return err
		}
	} else {
		if _, err := tx.ExecContext(ctx, `DELETE FROM mail_message_folders WHERE message_id=?`, id); err != nil {
			return err
		}
	}
	for _, folder := range m.ProviderFolderIDs {
		if _, err := tx.ExecContext(ctx, upsertSQL(s.mysql, `INSERT INTO mail_message_folders (account_id,message_id,provider_folder_id) VALUES (?,?,?) ON CONFLICT DO NOTHING`), accountID, id, folder); err != nil {
			return err
		}
	}
	return writeParticipants(ctx, tx, id, accountID, sender, recipients)
}
func applySyncFlags(ctx context.Context, tx sqlWriter, account obj, change mailtransport.FlagChange) error {
	if account["provider_type"] != "imap-smtp" {
		_, err := tx.ExecContext(ctx, `UPDATE mail_messages SET "read"=?,starred=?,draft=?,updated_at=? WHERE account_id=? AND provider_message_id=?`, change.Read, change.Starred, change.Draft, now(), account["id"], change.ProviderMessageID)
		return err
	}
	loc, err := decodeLocator(change.ProviderMessageID)
	if err != nil {
		return err
	}
	row, err := readOne(ctx, tx, `SELECT message_id FROM mail_message_imap_locations WHERE account_id=? AND provider_folder_id=? AND uid_validity=? AND uid=? AND status='valid'`, account["id"], loc.Folder, loc.UIDValidity, loc.UID)
	if err != nil || row == nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE mail_message_imap_locations SET "read"=?,starred=?,updated_at=? WHERE account_id=? AND provider_folder_id=? AND uid_validity=? AND uid=? AND status='valid'`, change.Read, change.Starred, now(), account["id"], loc.Folder, loc.UIDValidity, loc.UID); err != nil {
		return err
	}
	return refreshIMAPFlags(ctx, tx, account["id"], row["message_id"])
}

func refreshIMAPFlags(ctx context.Context, tx sqlWriter, accountID, messageID any) error {
	_, err := tx.ExecContext(ctx, `UPDATE mail_messages SET "read"=CASE WHEN EXISTS (SELECT 1 FROM mail_message_imap_locations l WHERE l.message_id=mail_messages.id AND l.status='valid' AND l."read"=FALSE) THEN FALSE ELSE TRUE END,starred=CASE WHEN EXISTS (SELECT 1 FROM mail_message_imap_locations l WHERE l.message_id=mail_messages.id AND l.status='valid' AND l.starred=TRUE) THEN TRUE ELSE FALSE END,updated_at=? WHERE account_id=? AND id=?`, now(), accountID, messageID)
	return err
}
func removeSyncMessage(ctx context.Context, tx sqlWriter, account obj, key string) error {
	if account["provider_type"] != "imap-smtp" {
		_, err := tx.ExecContext(ctx, `DELETE FROM mail_messages WHERE account_id=? AND provider_message_id=?`, account["id"], key)
		return err
	}
	loc, err := decodeLocator(key)
	if err != nil {
		return err
	}
	row, err := readOne(ctx, tx, `SELECT message_id FROM mail_message_imap_locations WHERE account_id=? AND provider_folder_id=? AND uid_validity=? AND uid=?`, account["id"], loc.Folder, loc.UIDValidity, loc.UID)
	if err != nil || row == nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM mail_message_imap_locations WHERE account_id=? AND provider_folder_id=? AND uid_validity=? AND uid=?`, account["id"], loc.Folder, loc.UIDValidity, loc.UID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM mail_message_folders WHERE account_id=? AND message_id=? AND provider_folder_id=? AND NOT EXISTS (SELECT 1 FROM mail_message_imap_locations l WHERE l.account_id=? AND l.message_id=? AND l.provider_folder_id=? AND l.status='valid')`, account["id"], row["message_id"], loc.Folder, account["id"], row["message_id"], loc.Folder); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM mail_messages WHERE account_id=? AND id=? AND provider_message_id NOT LIKE 'local-draft:%' AND NOT EXISTS (SELECT 1 FROM mail_message_imap_locations l WHERE l.message_id=mail_messages.id AND l.status='valid')`, account["id"], row["message_id"])
	return err
}

func (s *service) removeAccounts(ctx context.Context) (obj, error) {
	if s.removeBatch != nil {
		return s.drainRemovals(ctx)
	}
	rows, err := readRows(ctx, s.sql, `SELECT a.id,a.address,a.credential_reference,a.user_id FROM mail_account_removals r JOIN mail_accounts a ON a.id=r.account_id WHERE r.available_at<=? AND a.status='removing' ORDER BY r.available_at LIMIT 16`, now())
	if err != nil {
		return nil, err
	}
	removed := 0
	for _, row := range rows {
		account := transportAccount(row)
		finished, err := s.removeAccount(ctx, account)
		if err != nil {
			if _, markErr := s.sql.ExecContext(ctx, `UPDATE mail_account_removals SET failed=TRUE,available_at=? WHERE account_id=?`, future(time.Hour), account.ID); markErr != nil {
				return nil, errors.Join(err, markErr)
			}
			continue
		}
		if finished {
			removed++
			s.changed(ctx, text(row["user_id"]))
		}
	}
	return obj{"accountRemovals": removed}, nil
}

func (s *service) removeAccount(ctx context.Context, account mailtransport.Account) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	subscription, lease, err := s.claimPushLease(ctx, account, "removing")
	if err != nil || lease == "" {
		return false, err
	}
	defer s.releasePushLease(ctx, account.ID, lease)
	if err := s.revokeRemovingSubscription(ctx, subscription, account); err != nil {
		// Match the original account-removal behavior: revocation is best effort.
		slog.Warn("Mail push subscription revocation failed during account removal", "accountId", account.ID)
	}
	err = s.atomic(ctx, func(tx sqlWriter) error {
		// Lock the subscription lease until the account and its subscription are deleted.
		result, err := tx.ExecContext(ctx, `UPDATE mail_push_subscriptions SET lease_token=? WHERE account_id=? AND lease_token=? AND lease_expires_at>?`, newID(), account.ID, lease, now())
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return errLeaseLost
		}
		// These account foreign keys intentionally use NO ACTION in the original schema.
		for _, table := range []string{"mail_message_folders", "mail_signatures"} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE account_id=?`, account.ID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM mail_outbox WHERE aggregate_id IN (SELECT id FROM mail_sync_runs WHERE account_id=? UNION ALL SELECT id FROM mail_submissions WHERE account_id=?) OR aggregate_id=?`, account.ID, account.ID, account.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM mail_accounts WHERE id=? AND status='removing'`, account.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM mail_credentials WHERE reference=? AND purpose='account' AND NOT EXISTS (SELECT 1 FROM mail_accounts WHERE credential_reference=mail_credentials.reference)`, account.CredentialReference); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM mail_account_removals WHERE account_id=?`, account.ID)
		return err
	})
	if errors.Is(err, errLeaseLost) {
		return false, nil
	}
	return err == nil, err
}

func (s *service) cleanupStorage(ctx context.Context) {
	stamp := now()
	_, err := s.pruneAttachments(ctx)
	logBackground(ctx, "prune attachments", err)
	_, err = s.sql.ExecContext(ctx, `DELETE FROM mail_authorization_states WHERE expires_at<=?`, stamp)
	logBackground(ctx, "prune authorization states", err)
	_, err = s.sql.ExecContext(ctx, `DELETE FROM mail_credentials WHERE purpose='authorization' AND expires_at<=?`, stamp)
	logBackground(ctx, "prune authorization credentials", err)
	_, err = s.sql.ExecContext(ctx, `DELETE FROM mail_outbox WHERE status IN ('published','dead') AND published_at<=?`, future(-7*24*time.Hour))
	logBackground(ctx, "prune published outbox", err)
}

func (s *service) cleanupLogs(ctx context.Context) error {
	settings, err := s.runtimeSettings(ctx)
	if err != nil {
		return err
	}
	days := number(settings["logRetentionDays"]["value"])
	if days <= 0 {
		return nil
	}
	cutoff := future(-time.Duration(days) * 24 * time.Hour)
	for _, spec := range []struct{ table, statuses string }{
		{"mail_sync_runs", "('completed','partial','failed','cancelled')"},
		{"mail_submissions", "('accepted','failed','unknown','cancelled')"},
	} {
		rows, err := readRows(ctx, s.sql, `SELECT id FROM `+spec.table+` WHERE created_at<? AND status IN `+spec.statuses+` ORDER BY created_at,id LIMIT 1000`, cutoff)
		if err != nil {
			return err
		}
		for batch := range slices.Chunk(rows, 200) {
			ids := make([]any, len(batch))
			for i, row := range batch {
				ids[i] = row["id"]
			}
			if _, err := s.sql.ExecContext(ctx, `DELETE FROM `+spec.table+` WHERE id IN (`+placeholders(len(ids))+`) AND status IN `+spec.statuses, ids...); err != nil {
				return err
			}
		}
	}
	return nil
}
