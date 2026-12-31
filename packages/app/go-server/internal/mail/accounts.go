package mail

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/mail"
	"slices"
	"strings"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/mailtransport"
)

type accountInput struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Address     string          `json:"address"`
	DisplayName string          `json:"displayName"`
	Username    string          `json:"username"`
	Password    string          `json:"password"`
	Initial     string          `json:"initialSyncReceivedAfter"`
	Folders     json.RawMessage `json:"syncFolderIds"`
}

func accountView(row obj) obj {
	view := fields(row, "id", "user_id", "address", "display_name", "status", "initial_sync_received_after", "automatic_sync_interval_minutes")
	view["provider"] = obj{"name": row["provider_name"], "type": row["provider_type"]}
	view["scopes"] = jsonValue(row["scopes"], []string{})
	if row["sync_folder_ids"] != nil {
		view["syncFolderIds"] = jsonValue(row["sync_folder_ids"], []string{})
	}
	if boolean(row["removal_failed"]) {
		view["removalFailed"] = true
	}
	return view
}

func (s *service) account(r request, id string, active bool) (obj, error) {
	if !isID(id) {
		return nil, missing("account")
	}
	return s.lookupAccount(r.Context(), id, r.actor, r.managed, active, false)
}

func (s *service) lookupAccount(ctx context.Context, id, actor string, managed, active, removing bool) (obj, error) {
	q := `SELECT a.*, r.failed AS removal_failed FROM mail_accounts a LEFT JOIN mail_account_removals r ON r.account_id=a.id WHERE a.id=?`
	args := []any{id}
	if !managed {
		q += ` AND a.user_id=?`
		args = append(args, actor)
	}
	row, err := readOne(ctx, s.sql, q, args...)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, missing("account")
	}
	if !removing && row["status"] == "removing" {
		return nil, refusal(apierror.InvalidArgument, "MAIL_ACCOUNT_REMOVING", "Mail account is being removed.")
	}
	if active && row["status"] != "active" {
		return nil, refusal(apierror.InvalidArgument, "MAIL_ACCOUNT_INACTIVE", "Mail account is not active.")
	}
	return row, nil
}

func (s *service) listAccounts(r request) error {
	q := `SELECT a.*,r.failed AS removal_failed,st.last_synced_at,u.name AS owner_name FROM mail_accounts a LEFT JOIN mail_account_removals r ON r.account_id=a.id LEFT JOIN mail_sync_states st ON st.account_id=a.id LEFT JOIN "user" u ON u.id=a.user_id WHERE 1=1`
	args := []any{}
	teamList := strings.HasPrefix(r.URL.Path, "/api/mail/management/")
	if !r.managed {
		q += ` AND a.user_id=?`
		args = append(args, r.actor)
	} else if teamList {
		q += ` AND a.status='active'`
	}
	var statuses []string
	statusCounts := map[string]int{}
	if r.managed && !teamList {
		query := r.URL.Query()
		for _, filter := range []struct{ param, column string }{{"provider", "provider_name"}, {"userId", "user_id"}} {
			if v := query.Get(filter.param); v != "" {
				q += " AND a." + filter.column + "=?"
				args = append(args, v)
			}
		}
		if search := query.Get("q"); search != "" {
			q += ` AND (LOWER(a.address) LIKE ? OR LOWER(a.display_name) LIKE ? OR LOWER(u.name) LIKE ?)`
			v := "%" + strings.ToLower(search) + "%"
			args = append(args, v, v, v)
		}
		if value := query.Get("status"); value != "" {
			if !statusesPattern.MatchString(value) || len(value) > 200 {
				return invalid("status", "Invalid mail account statuses.")
			}
			statuses = strings.Split(value, ",")
		}
	}
	rows, err := readRows(r.Context(), s.sql, q+` ORDER BY a.created_at,a.id`, args...)
	if err != nil {
		return err
	}
	result := make([]obj, 0, len(rows))
	for _, row := range rows {
		if !r.managed {
			result = append(result, accountView(row))
			continue
		}
		{
			view := fields(row, "id", "user_id", "address", "display_name", "owner_name")
			if teamList {
				view["canMoveMessages"] = true
			} else {
				status := text(row["status"])
				if boolean(row["removal_failed"]) {
					status = "removalFailed"
				}
				statusCounts[status]++
				if len(statuses) != 0 && !slices.Contains(statuses, status) {
					continue
				}
				view["provider"] = obj{"name": row["provider_name"], "type": row["provider_type"]}
				view["status"] = row["status"]
				if row["last_synced_at"] != nil {
					view["lastSyncedAt"] = text(row["last_synced_at"])
				}
				if boolean(row["removal_failed"]) {
					view["removalFailed"] = true
				}
			}
			result = append(result, view)
		}
	}
	if r.managed && !teamList {
		meta := obj{"total": len(result), "statusCounts": statusCounts}
		query := r.URL.Query()
		if query.Has("page") || query.Has("pageSize") {
			page, err := r.integer("page", 1, 1, 1_000_000)
			if err != nil {
				return err
			}
			size, err := r.integer("pageSize", 20, 1, 100)
			if err != nil {
				return err
			}
			start := min((page-1)*size, len(result))
			result = result[start:min(start+size, len(result))]
			meta["page"], meta["pageSize"] = page, size
		}
		return r.page(result, meta)
	}
	return r.list(result)
}

func (s *service) connectAccount(r request) error {
	var in accountInput
	if err := r.body(&in); err != nil {
		return err
	}
	if provider, registered := s.registeredProvider(in.Type); registered {
		return s.connectProviderAccount(r, in, provider)
	}
	address, err := mail.ParseAddress(strings.TrimSpace(in.Address))
	if err != nil || len(in.Address) > 320 || address.Name != "" {
		return invalid("address", "Enter a valid mailbox address.")
	}
	if in.Password == "" {
		return invalid("password", "Enter the mailbox password.")
	}
	initial, err := parseInitial(in.Initial)
	if err != nil {
		return err
	}
	folders, err := parseFolders(in.Folders, true)
	if err != nil {
		return err
	}
	provider, err := s.provider(r.Context(), in.Type, in.Name)
	if err != nil {
		return err
	}
	if in.Type != "imap-smtp" {
		return invalid("type", "This provider connects through OAuth authorization.")
	}
	if err := s.checkAccountAvailable(r.Context(), in.Type, in.Name, address.Address); err != nil {
		return err
	}
	client, err := s.transport(provider)
	if err != nil {
		return err
	}
	credential := mailtransport.Credential{Username: firstNonblank(in.Username, address.Address), Password: in.Password}
	if err := client.Connect(r.Context(), credential); err != nil {
		if errors.Is(err, mailtransport.ErrCredentials) {
			return apierror.New(apierror.Options{Status: apierror.InvalidArgument, Reason: "MAIL_ACCOUNT_CREDENTIALS_INVALID", Domain: "mail", Message: "Mail account credentials are invalid.", FieldViolations: []apierror.FieldViolation{{Field: "password", Description: "The mail provider rejected the credentials."}}})
		}
		return providerError(err)
	}
	row, err := s.createAccount(r.Context(), r.actor, in.Type, in.Name, address.Address, in.DisplayName, "", credential, initial, folders)
	if err != nil {
		return err
	}
	return r.data(201, accountView(row))
}

func (s *service) connectProviderAccount(r request, in accountInput, provider mailtransport.Provider) error {
	address := strings.TrimSpace(in.Address)
	if address == "" || len(address) > 320 {
		return invalid("address", "Enter a valid mailbox address.")
	}
	if len(in.DisplayName) > 255 {
		return invalid("displayName", "The mailbox display name is too long.")
	}
	initial, err := parseInitial(in.Initial)
	if err != nil {
		return err
	}
	folders, err := parseFolders(in.Folders, true)
	if err != nil {
		return err
	}
	ctx := r.Context()
	if _, err := s.provider(ctx, in.Type, in.Name); err != nil {
		return err
	}
	// The provider owns the credential, so only send mailbox identity to the adapter.
	connected, err := provider.Connect(ctx, address, in.DisplayName, in.Name)
	if err != nil {
		var failure *mailtransport.ProviderError
		if errors.As(err, &failure) && failure.Category == "authentication" && !failure.Retryable {
			return apierror.New(apierror.Options{Status: apierror.InvalidArgument, Reason: "MAIL_ACCOUNT_CREDENTIALS_INVALID", Domain: "mail", Message: "The mail Provider rejected the account credentials.", FieldViolations: []apierror.FieldViolation{{Field: "password", Description: "The mail Provider rejected the account credentials."}}})
		}
		return providerError(err)
	}
	row, err := s.createAccount(ctx, r.actor, in.Type, in.Name, connected.Address, connected.DisplayName, connected.AuthorizationSubject, connected.Credential, initial, folders)
	if err != nil {
		return err
	}
	return r.data(201, accountView(row))
}

func parseInitial(v string) (string, error) {
	stamp, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return "", invalid("initialSyncReceivedAfter", "Enter an ISO date and time.")
	}
	if stamp.After(time.Now().Add(time.Minute)) {
		return "", invalid("initialSyncReceivedAfter", "The initial synchronization date must be in the past.")
	}
	return stamp.UTC().Format(timestampLayout), nil
}

func parseFolders(raw json.RawMessage, initial bool) ([]string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var ids []string
	if json.Unmarshal(raw, &ids) != nil || len(ids) > 100 || (initial && len(ids) != 0) || (!initial && len(ids) == 0) {
		return nil, invalid("syncFolderIds", "Invalid synchronized folder selection.")
	}
	unique := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" || len(id) > 500 {
			return nil, invalid("syncFolderIds", "Invalid synchronized folder selection.")
		}
		if !slices.Contains(unique, id) {
			unique = append(unique, id)
		}
	}
	return unique, nil
}

func (s *service) lockActiveMailbox(ctx context.Context, tx sqlWriter, accountID, actor string) error {
	if s.mysql {
		row, err := readOne(ctx, tx, `SELECT id FROM mail_accounts WHERE id=? AND user_id=? AND status='active' FOR UPDATE`, accountID, actor)
		if err != nil {
			return err
		}
		if row == nil {
			return refusal(apierror.InvalidArgument, "MAIL_ACCOUNT_INACTIVE", "Mail account is not active.")
		}
		return nil
	}
	result, err := tx.ExecContext(ctx, `UPDATE mail_accounts SET updated_at=updated_at WHERE id=? AND user_id=? AND status='active'`, accountID, actor)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return refusal(apierror.InvalidArgument, "MAIL_ACCOUNT_INACTIVE", "Mail account is not active.")
	}
	return nil
}

func (s *service) checkAccountAvailable(ctx context.Context, typ, name, address string) error {
	row, err := readOne(ctx, s.sql, `SELECT id FROM mail_accounts WHERE provider_type=? AND provider_name=? AND LOWER(address)=LOWER(?)`, typ, name, address)
	if err != nil {
		return err
	}
	if row != nil {
		return refusal(apierror.Aborted, "MAIL_ACCOUNT_ALREADY_CONNECTED", "This mail account is already connected.")
	}
	return nil
}

func (s *service) lockProviderConfig(ctx context.Context, tx sqlWriter, typ, name string) error {
	if s.postgres && s.Config.StoreEnabled() {
		var revision string
		if err := tx.QueryRowContext(ctx, "SELECT revision FROM config_meta WHERE id='store' FOR SHARE").Scan(&revision); err != nil {
			return err
		}
		providers, err := s.loadProvidersFrom(ctx, tx, nil)
		if err != nil {
			return err
		}
		if entry := providers[name]; entry["type"] != typ || entry["enabled"] == false {
			return refusal(apierror.InvalidArgument, "MAIL_PROVIDER_UNAVAILABLE", "The mail provider is not configured or enabled.")
		}
	}
	return nil
}

func (s *service) createAccount(ctx context.Context, actor, typ, name, address, display, subject string, credential mailtransport.Credential, initial string, folders []string) (obj, error) {
	id, reference, stamp := newID(), "mail:"+newID(), now()
	interval, err := s.runtimeInterval(ctx)
	if err != nil {
		return nil, err
	}
	var selection any
	if folders != nil {
		selection = encode(folders)
	}
	scopes := credential.Scopes
	if scopes == nil {
		scopes = []string{}
	}
	err = s.atomic(ctx, func(tx sqlWriter) error {
		if err := s.lockProviderConfig(ctx, tx, typ, name); err != nil {
			return err
		}
		if err := s.insertCredential(ctx, tx, reference, "account", credential, nil); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, upsertSQL(s.mysql, `INSERT INTO mail_accounts (id,user_id,provider_type,provider_name,address,display_name,credential_reference,authorization_subject,scopes,status,initial_sync_received_after,automatic_sync_interval_minutes,sync_folder_ids,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,'active',?,?,?,?,?) ON CONFLICT DO NOTHING`), id, actor, typ, name, address, nullable(display), reference, nullable(subject), encode(scopes), optionalTime(initial), interval, selection, stamp, stamp)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return refusal(apierror.Aborted, "MAIL_ACCOUNT_ALREADY_CONNECTED", "This mail account is already connected.")
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO mail_identities (id,account_id,address,display_name,primary_for_account_id,can_send) VALUES (?,?,?,?,?,TRUE)`, newID(), id, address, nullable(display), id); err != nil {
			return err
		}
		_, err = s.newSyncRun(ctx, tx, id, actor, "initial", obj{"receivedAfter": initial})
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.lookupAccount(ctx, id, actor, false, true, false)
}

func (s *service) deleteAccount(r request) error {
	id := r.PathValue("accountId")
	if !isID(id) {
		return missing("account")
	}
	row, err := s.lookupAccount(r.Context(), id, r.actor, false, false, true)
	if err != nil {
		return err
	}
	err = s.atomic(r.Context(), func(tx sqlWriter) error {
		if _, err := tx.ExecContext(r.Context(), `UPDATE mail_accounts SET status='removing',updated_at=? WHERE id=? AND user_id=?`, now(), id, r.actor); err != nil {
			return err
		}
		_, err := tx.ExecContext(r.Context(), upsertSQL(s.mysql, `INSERT INTO mail_account_removals (account_id,available_at,failed) VALUES (?,?,FALSE) ON CONFLICT (account_id) DO UPDATE SET available_at=excluded.available_at,failed=FALSE`), id, now())
		return err
	})
	if err != nil {
		return err
	}
	row["status"] = "removing"
	delete(row, "removal_failed")
	return r.data(202, accountView(row))
}

func (s *service) updateAccount(r request) error {
	row, err := s.account(r, r.PathValue("accountId"), false)
	if err != nil {
		return err
	}
	var in struct {
		Status  *string         `json:"status"`
		Folders json.RawMessage `json:"syncFolderIds"`
	}
	if err := r.body(&in); err != nil {
		return err
	}
	if in.Status != nil && *in.Status != "active" && *in.Status != "suspended" {
		return invalid("status", "Invalid mail account status.")
	}
	if in.Status != nil && row["status"] != "active" && row["status"] != "suspended" {
		return refusal(apierror.InvalidArgument, "MAIL_ACCOUNT_INACTIVE", "Mail account is not active.")
	}
	id := text(row["id"])
	var syncRun obj
	err = s.atomic(r.Context(), func(tx sqlWriter) error {
		if in.Status != nil {
			if _, err := tx.ExecContext(r.Context(), `UPDATE mail_accounts SET status=?,updated_at=? WHERE id=? AND status IN ('active','suspended')`, *in.Status, now(), id); err != nil {
				return err
			}
		}
		if len(in.Folders) == 0 {
			return nil
		}
		if row["status"] != "active" {
			return refusal(apierror.InvalidArgument, "MAIL_ACCOUNT_INACTIVE", "Mail account is not active.")
		}
		selection, err := parseFolders(in.Folders, false)
		if err != nil {
			return err
		}
		if err := validateFolders(r.Context(), tx, id, selection); err != nil {
			return err
		}
		if selection != nil {
			where, args := removedMessages("mail_messages", id, selection)
			if _, err := tx.ExecContext(r.Context(), `DELETE FROM mail_messages WHERE `+where, args...); err != nil {
				return err
			}
		}
		var encoded any
		if selection != nil {
			encoded = encode(selection)
		}
		if _, err := tx.ExecContext(r.Context(), `UPDATE mail_accounts SET sync_folder_ids=?,updated_at=? WHERE id=?`, encoded, now(), id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(r.Context(), `DELETE FROM mail_sync_states WHERE account_id=?`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(r.Context(), `UPDATE mail_sync_runs SET status='cancelled',active_key=NULL,updated_at=?,completed_at=? WHERE account_id=? AND status IN ('pending','running')`, now(), now(), id); err != nil {
			return err
		}
		syncRun, err = s.newSyncRun(r.Context(), tx, id, r.actor, "initial", obj{"receivedAfter": text(row["initial_sync_received_after"])})
		return err
	})
	if err != nil {
		return err
	}
	row, err = s.account(r, id, false)
	if err != nil {
		return err
	}
	view := accountView(row)
	if syncRun != nil {
		view["syncRun"] = syncView(syncRun, false, false)
	}
	s.changed(r.Context(), r.actor)
	return r.data(200, view)
}

func validateFolders(ctx context.Context, c reader, id string, selection []string) error {
	if selection == nil {
		return nil
	}
	args := []any{id}
	for _, v := range selection {
		args = append(args, v)
	}
	row, err := readOne(ctx, c, `SELECT COUNT(*) AS total FROM mail_folders WHERE account_id=? AND provider_folder_id IN (`+placeholders(len(selection))+`)`, args...)
	if err != nil {
		return err
	}
	if number(row["total"]) != len(selection) {
		return invalid("syncFolderIds", "The selection contains a folder outside this mail account.")
	}
	return nil
}
func removedMessages(table, id string, selection []string) (string, []any) {
	where := table + `.account_id=? AND ` + table + `.draft=FALSE AND NOT EXISTS (SELECT 1 FROM mail_message_folders f WHERE f.message_id=` + table + `.id AND f.provider_folder_id IN (` + placeholders(len(selection)) + `))`
	args := []any{id}
	for _, v := range selection {
		args = append(args, v)
	}
	return where, args
}
func (s *service) previewFolders(r request) error {
	row, err := s.account(r, r.PathValue("accountId"), true)
	if err != nil {
		return err
	}
	var in struct {
		Folders json.RawMessage `json:"syncFolderIds"`
	}
	if err := r.body(&in); err != nil {
		return err
	}
	if len(in.Folders) == 0 {
		return invalid("syncFolderIds", "Choose synchronized folders.")
	}
	selection, err := parseFolders(in.Folders, false)
	if err != nil {
		return err
	}
	if selection == nil {
		return r.data(200, obj{"removedMessageCount": 0})
	}
	id := text(row["id"])
	if err := validateFolders(r.Context(), s.sql, id, selection); err != nil {
		return err
	}
	where, args := removedMessages("m", id, selection)
	count, err := readOne(r.Context(), s.sql, `SELECT COUNT(*) AS count FROM mail_messages m WHERE `+where, args...)
	if err != nil {
		return err
	}
	return r.data(200, obj{"removedMessageCount": count["count"]})
}

func (s *service) listFolders(r request) error {
	row, err := s.account(r, r.PathValue("accountId"), false)
	if err != nil {
		return err
	}
	include, err := r.flag("includeUnsynced")
	if err != nil {
		return err
	}
	all := include != nil && *include
	rows, err := readRows(r.Context(), s.sql, `SELECT * FROM mail_folders WHERE account_id=? ORDER BY name,id`, row["id"])
	if err != nil {
		return err
	}
	var selection []string
	_ = json.Unmarshal([]byte(text(row["sync_folder_ids"])), &selection)
	folds := make([]obj, 0, len(rows))
	for _, folder := range rows {
		synced := selection == nil || slices.Contains(selection, text(folder["provider_folder_id"]))
		if !synced && !all {
			continue
		}
		view := fields(folder, "id", "account_id", "provider_folder_id", "type", "name", "kind", "unread_count")
		if all {
			view["synced"] = synced
		}
		folds = append(folds, view)
	}
	if !all {
		return r.list(folds)
	}
	run, err := readOne(r.Context(), s.sql, `SELECT status,phase FROM mail_sync_runs WHERE account_id=? ORDER BY created_at DESC,id DESC LIMIT 1`, row["id"])
	if err != nil {
		return err
	}
	state, err := readOne(r.Context(), s.sql, `SELECT account_id FROM mail_sync_states WHERE account_id=?`, row["id"])
	if err != nil {
		return err
	}
	return r.page(folds, obj{"total": len(folds), "complete": state != nil || len(rows) > 0, "failed": run["status"] == "failed", "initialSyncCompleted": state != nil})
}

func (s *service) insertCredential(ctx context.Context, c sqlWriter, reference, purpose string, v any, expires any) error {
	value := encode(v)
	if s.keys.Ready() {
		sealed, err := s.keys.Seal(value, reference, purpose)
		if err != nil {
			return err
		}
		value = sealed
	}
	_, err := c.ExecContext(ctx, `INSERT INTO mail_credentials (reference,value,purpose,expires_at,created_at,updated_at) VALUES (?,?,?,?,?,?)`, reference, value, purpose, expires, now(), now())
	return err
}
func (s *service) decodeCredential(value, ref, purpose string, dest any) error {
	if !json.Valid([]byte(value)) {
		plain, err := s.keys.Open(value, ref, purpose)
		if err != nil {
			return err
		}
		value = plain
	}
	return json.Unmarshal([]byte(value), dest)
}
func (s *service) credentials(ctx context.Context, account mailtransport.Account) (mailtransport.Credential, error) {
	return s.accountCredential(ctx, account, "active")
}

func (s *service) accountCredential(ctx context.Context, account mailtransport.Account, status string) (mailtransport.Credential, error) {
	var credential mailtransport.Credential
	row, err := readOne(ctx, s.sql, `SELECT c.value FROM mail_credentials c JOIN mail_accounts a ON a.credential_reference=c.reference WHERE a.id=? AND c.reference=? AND purpose='account' AND a.status=?`, account.ID, account.CredentialReference, status)
	if err != nil {
		return credential, err
	}
	if row == nil {
		return credential, mailtransport.ErrCredentials
	}
	if err := s.decodeCredential(text(row["value"]), account.CredentialReference, "account", &credential); err != nil {
		return credential, err
	}
	return credential, nil
}
func transportAccount(row obj) mailtransport.Account {
	return mailtransport.Account{
		ID: text(row["id"]), Address: text(row["address"]),
		CredentialReference: text(row["credential_reference"]), ProviderName: text(row["provider_name"]),
	}
}

type sqlWriter interface {
	reader
	QueryRowContext(context.Context, string, ...any) *sql.Row
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func providerError(err error) error {
	var failure *mailtransport.ProviderError
	if errors.As(err, &failure) {
		options := apierror.Options{
			Status: apierror.FailedPrecondition, Reason: "MAIL_PROVIDER_REQUEST_FAILED", Domain: "mail",
			Message: "The mail Provider rejected the request.", Metadata: providerFailure(failure),
		}
		switch {
		case errors.Is(failure, mailtransport.ErrUnsupported):
			options.Reason, options.Message = "MAIL_PROVIDER_OPERATION_UNSUPPORTED", "The mail Provider does not support this operation."
		case failure.Category == "rate_limit":
			options.Status, options.Message = apierror.ResourceExhausted, "The mail Provider is rate limiting requests."
		case failure.Category == "network", failure.Category == "timeout", failure.Retryable && (failure.Category == "provider" || failure.Category == "authentication"):
			options.Status, options.Message = apierror.Unavailable, "The mail Provider could not be reached."
		case failure.Category == "authentication":
			options.Reason, options.Message = "MAIL_ACCOUNT_REAUTHORIZATION_REQUIRED", "The mail Provider no longer accepts the account authorization; reconnect the account."
		}
		return apierror.New(options)
	}
	if errors.Is(err, mailtransport.ErrNotFound) {
		return missing("message")
	}
	if errors.Is(err, mailtransport.ErrTooLarge) {
		return apierror.NewHTTP(413, "Mail content is too large.")
	}
	if errors.Is(err, mailtransport.ErrCredentials) {
		return refusal(apierror.FailedPrecondition, "MAIL_ACCOUNT_INACTIVE", "Mail account credentials are unavailable.")
	}
	return refusal(apierror.Unavailable, "MAIL_PROVIDER_REQUEST_FAILED", "The mail provider could not complete the request.")
}
