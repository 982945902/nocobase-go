package authldap

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/sijms/go-ora/v2/network"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
)

var accountUsername = regexp.MustCompile(`^[a-z0-9_.]{3,30}$`)
var placeholderEmailRun = regexp.MustCompile(`[^a-z0-9._-]+`)
var errRetryAccount = errors.New("LDAP account link changed concurrently")

type localUser struct {
	id, name, email, kind string
	usable                bool
}

type loginError struct {
	status        int
	code, message string
}

func (e *loginError) Error() string { return e.message }

var disabledAccount = &loginError{403, "ACCOUNT_DISABLED", "This account is disabled."}
var serviceAccount = &loginError{403, "SERVICE_ACCOUNT_NO_LOGIN", "A service account cannot sign in; it acts only through API keys."}
var accountConflict = &loginError{403, "LDAP_ACCOUNT_CONFLICT", "An account with the same email already exists. Ask an administrator to link it."}
var notProvisioned = &loginError{403, "LDAP_USER_NOT_PROVISIONED", "Your directory account has no account in this application. Ask an administrator for access."}
var signInRefused = &loginError{403, "LDAP_SIGN_IN_REFUSED", "The application refused this sign-in. Ask an administrator."}

func resolveAccount(ctx context.Context, db *sql.DB, s ldapSettings, u directoryUser, authz *authorization.Service) (string, error) {
	wanted, ambiguous := mappedSets(s.Groups, u.groups)
	if ambiguous != "" {
		return "", signInRefused
	}
	managed := managedSets(s.Groups)
	for range 3 {
		changed := false
		id, err := resolveAccountTransaction(ctx, db, s, u, authz, managed, wanted, &changed)
		if !retryAccount(err) {
			if err == nil && changed && authz != nil {
				authz.NotifyUserPermissionsChanged(id)
			}
			return id, err
		}
	}
	return "", accountConflict
}

func retryAccount(err error) bool {
	var mysqlErr *mysql.MySQLError
	var oracleErr *network.OracleError
	return errors.Is(err, errRetryAccount) || errors.As(err, &mysqlErr) && mysqlErr.Number == 1213 ||
		errors.As(err, &oracleErr) && oracleErr.ErrCode == 60
}

func resolveAccountTransaction(ctx context.Context, db *sql.DB, s ldapSettings, u directoryUser, authz *authorization.Service, managed, wanted []string, changed *bool) (string, error) {
	var rootSet string
	if authz != nil {
		rootSet = authz.RootPermissionSet()
	}
	postgres, mySQL, oracle := database.IsPostgres(db), database.IsMySQL(db), database.IsOracle(db)
	var options *sql.TxOptions
	if mySQL {
		options = &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	}
	transaction, err := db.BeginTx(ctx, options)
	if err != nil {
		return "", err
	}
	defer transaction.Rollback()
	tx := &ldapTx{Tx: transaction, oracle: oracle, mysql: mySQL}
	if !postgres && !mySQL && !oracle {
		// Acquire the SQLite write lock before reading. Concurrent sign-ins then
		// observe committed account links instead of upgrading a stale snapshot.
		if _, err := tx.ExecContext(ctx, `UPDATE "user" SET "id" = "id" WHERE 1 = 0`); err != nil {
			return "", err
		}
	} else if rootSet != "" && (slices.Contains(managed, rootSet) || slices.Contains(s.Users.DefaultPermissionSets, rootSet)) {
		// Serialize changes to protected assignments in the same order as
		// user administration: permission set before the user row.
		var locked string
		if err := tx.QueryRowContext(ctx, `SELECT "key" FROM "authorization_permission_sets" WHERE "key" = ? FOR UPDATE`, rootSet).Scan(&locked); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	}
	email := strings.ToLower(u.email)
	username := strings.ToLower(u.username)
	name := defaultText(u.name, defaultText(u.username, u.login))
	found, err := linkedAccount(ctx, tx, s.ProviderID, u.id)
	if err != nil {
		return "", err
	}
	linked := found != ""
	if !linked {
		found, err = matchAccount(ctx, tx, s.Users.LinkExistingBy, username, email)
		if err != nil {
			return "", err
		}
	}
	var stamp any = time.Now().Local().Format("2006-01-02T15:04:05.000")
	if postgres || mySQL || oracle {
		stamp = time.Now().UTC().Truncate(time.Millisecond)
	}
	if found == "" {
		if !s.Users.AutoCreate {
			return "", notProvisioned
		}
		if email == "" {
			email = placeholderEmail(s.ProviderID, u)
		}
		candidate := ""
		if accountUsername.MatchString(username) {
			candidate = username
		}
		id, err := createUser(ctx, tx, name, email, candidate, stamp)
		if err != nil {
			return "", err
		}
		if err := linkAccount(ctx, tx, id, s.ProviderID, u.id, stamp); err != nil {
			return "", err
		}
		defaults := s.Users.DefaultPermissionSets
		if rootSet != "" {
			member, err := authz.InitialMember(ctx, transaction, id)
			if err != nil {
				return "", err
			}
			defaults = unique(append(slices.Clone(defaults), member.PermissionSet))
		}
		if err := applyAssignments(ctx, tx, postgres, mySQL, rootSet, id, nil, defaults, stamp, changed); err != nil {
			return "", err
		}
		if err := applyAssignments(ctx, tx, postgres, mySQL, rootSet, id, managed, wanted, stamp, changed); err != nil {
			return "", err
		}
		return id, tx.Commit()
	}

	var current localUser
	query := `SELECT "id", "name", "email", "kind", CASE WHEN "disabled_at" IS NULL AND "deleted_at" IS NULL THEN 1 ELSE 0 END FROM "user" WHERE "id" = ?`
	if postgres || mySQL || oracle {
		query += ` FOR UPDATE`
	}
	err = tx.QueryRowContext(ctx, query, found).Scan(&current.id, &current.name, &current.email, &current.kind, &current.usable)
	if errors.Is(err, sql.ErrNoRows) {
		return "", disabledAccount
	}
	if err != nil {
		return "", err
	}
	if !current.usable {
		return "", disabledAccount
	}
	if current.kind != "person" {
		return "", serviceAccount
	}
	var owns, different bool
	err = tx.conditions(ctx, `CASE WHEN EXISTS(SELECT 1 FROM "account" WHERE "user_id" = ? AND "provider_id" = ? AND "account_id" = ?) THEN 1 ELSE 0 END,
		CASE WHEN EXISTS(SELECT 1 FROM "account" WHERE "user_id" = ? AND "provider_id" = ? AND "account_id" <> ?) THEN 1 ELSE 0 END`, found, s.ProviderID, u.id, found, s.ProviderID, u.id).Scan(&owns, &different)
	if err != nil {
		return "", err
	}
	if different {
		return "", accountConflict
	}
	if !owns {
		if linked {
			return "", disabledAccount
		}
		rematched, err := matchAccount(ctx, tx, s.Users.LinkExistingBy, username, email)
		if err != nil {
			return "", err
		}
		if rematched != found {
			return "", accountConflict
		}
		if err := linkAccount(ctx, tx, found, s.ProviderID, u.id, stamp); err != nil {
			return "", err
		}
	}
	if err := applyAssignments(ctx, tx, postgres, mySQL, rootSet, found, managed, wanted, stamp, changed); err != nil {
		return "", err
	}
	if s.Users.SyncName && current.name != name {
		if _, err := tx.ExecContext(ctx, `UPDATE "user" SET "name" = ?, "updated_at" = ? WHERE "id" = ?`, name, stamp, found); err != nil {
			return "", err
		}
	}
	if s.Users.SyncEmail && email != "" && !strings.EqualFold(current.email, email) {
		// A concurrent account creation can win the unique email after the check.
		// Keep the current email on conflict without rolling back the account link.
		if err := syncEmail(ctx, tx, found, email, stamp); err != nil {
			return "", err
		}
	}
	return found, tx.Commit()
}

func linkedAccount(ctx context.Context, tx *ldapTx, provider, id string) (string, error) {
	var user string
	err := tx.QueryRowContext(ctx, `SELECT "user_id" FROM "account" WHERE "provider_id" = ? AND "account_id" = ?`, provider, id).Scan(&user)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return user, err
}

func matchAccount(ctx context.Context, tx *ldapTx, by []string, username, email string) (string, error) {
	var found string
	for _, attribute := range by {
		var value, query string
		switch attribute {
		case "username":
			value, query = username, `SELECT "id" FROM "user" WHERE "username" = ? AND "deleted_at" IS NULL`
		case "email":
			value, query = email, `SELECT "id" FROM "user" WHERE "email" = ? AND "deleted_at" IS NULL`
		default:
			return "", signInRefused
		}
		if value == "" {
			continue
		}
		var candidate string
		err := tx.QueryRowContext(ctx, query, value).Scan(&candidate)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return "", err
		}
		if found != "" && found != candidate {
			return "", accountConflict
		}
		found = candidate
	}
	return found, nil
}

func mysqlDuplicate(err error) bool {
	var duplicate *mysql.MySQLError
	return errors.As(err, &duplicate) && duplicate.Number == 1062
}

type ldapTx struct {
	*sql.Tx
	oracle, mysql bool
}

func (tx *ldapTx) conditions(ctx context.Context, expressions string, args ...any) *sql.Row {
	query := `SELECT ` + expressions
	if tx.oracle {
		query += ` FROM dual`
	}
	return tx.QueryRowContext(ctx, query, args...)
}

func duplicateAccount(err error) bool {
	var oracleErr *network.OracleError
	return mysqlDuplicate(err) || errors.As(err, &oracleErr) && oracleErr.ErrCode == 1
}

func insertIfMissing(ctx context.Context, tx *ldapTx, query, conflictClause string, args ...any) (bool, error) {
	if !tx.mysql && !tx.oracle {
		query += conflictClause
	}
	result, err := tx.ExecContext(ctx, query, args...)
	if duplicateAccount(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

func linkAccount(ctx context.Context, tx *ldapTx, userID, provider, accountID string, stamp any) error {
	inserted, err := insertIfMissing(ctx, tx, `INSERT INTO "account" ("id", "account_id", "provider_id", "user_id", "created_at", "updated_at")
		VALUES (?, ?, ?, ?, ?, ?)`, ` ON CONFLICT ("provider_id", "account_id") DO NOTHING`, uuid.NewString(), accountID, provider, userID, stamp, stamp)
	if err == nil && !inserted {
		return errRetryAccount
	}
	return err
}

func createUser(ctx context.Context, tx *ldapTx, name, email, username string, stamp any) (string, error) {
	id := uuid.NewString()
	verified := "FALSE"
	if tx.oracle {
		verified = "0"
	}
	for {
		inserted, err := insertIfMissing(ctx, tx, `INSERT INTO "user" ("id", "name", "email", "email_verified", "username", "kind", "created_at", "updated_at")
			VALUES (?, ?, ?, `+verified+`, ?, 'person', ?, ?)`, ` ON CONFLICT DO NOTHING`, id, name, email, nullable(username), stamp, stamp)
		if err != nil || inserted {
			return id, err
		}
		var emailTaken bool
		if err := tx.conditions(ctx, `CASE WHEN EXISTS(SELECT 1 FROM "user" WHERE "email" = ?) THEN 1 ELSE 0 END`, email).Scan(&emailTaken); err != nil {
			return "", err
		}
		if emailTaken || username == "" {
			return "", errRetryAccount
		}
		username = ""
	}
}

func applyAssignments(ctx context.Context, tx *ldapTx, postgres, mySQL bool, rootSet, id string, managed, wanted []string, stamp any, changed *bool) error {
	if len(managed) == 0 && len(wanted) == 0 {
		return nil
	}
	if rootSet == "" {
		return signInRefused
	}
	query := `SELECT "key" FROM "authorization_permission_sets" WHERE "key" = ?`
	if postgres {
		query += ` FOR KEY SHARE`
	} else if mySQL {
		query += ` LOCK IN SHARE MODE`
	} else if tx.oracle {
		query += ` FOR UPDATE`
	}
	keys := slices.Clone(wanted)
	slices.Sort(keys)
	for _, key := range keys {
		var existing string
		err := tx.QueryRowContext(ctx, query, key).Scan(&existing)
		if errors.Is(err, sql.ErrNoRows) {
			return signInRefused
		}
		if err != nil {
			return err
		}
		inserted, err := insertIfMissing(ctx, tx, `INSERT INTO "authorization_permission_set_assignments"
			("id", "subject_type", "subject_id", "permission_set_key", "created_at", "updated_at")
			VALUES (?, 'user', ?, ?, ?, ?)`, ` ON CONFLICT ("subject_type", "subject_id", "permission_set_key") DO NOTHING`, "user:"+id+":"+key, id, key, stamp, stamp)
		if err != nil {
			return err
		}
		*changed = *changed || inserted
	}
	for _, key := range managed {
		if slices.Contains(wanted, key) {
			continue
		}
		if key == rootSet {
			var last bool
			if err := tx.conditions(ctx, `CASE WHEN
				EXISTS(SELECT 1 FROM "authorization_permission_set_assignments" WHERE "subject_type" = 'user' AND "subject_id" = ? AND "permission_set_key" = ?)
				AND NOT EXISTS(SELECT 1 FROM "authorization_permission_set_assignments" a JOIN "user" u ON u."id" = a."subject_id"
				WHERE a."subject_type" = 'user' AND a."subject_id" <> ? AND a."permission_set_key" = ?
				AND u."kind" = 'person' AND u."disabled_at" IS NULL AND u."deleted_at" IS NULL) THEN 1 ELSE 0 END`, id, key, id, key).Scan(&last); err != nil {
				return err
			}
			if last {
				return signInRefused
			}
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM "authorization_permission_set_assignments" WHERE "subject_type" = 'user' AND "subject_id" = ? AND "permission_set_key" = ?`, id, key)
		if err := recordAssignmentChange(result, err, changed); err != nil {
			return err
		}
	}
	return nil
}

func recordAssignmentChange(result sql.Result, err error, changed *bool) error {
	if err != nil || *changed {
		return err
	}
	count, err := result.RowsAffected()
	*changed = count > 0
	return err
}

func syncEmail(ctx context.Context, tx *ldapTx, id, email string, stamp any) error {
	verified := "FALSE"
	if tx.oracle {
		verified = "0"
	}
	update := `UPDATE "user" SET "email" = ?, "email_verified" = ` + verified + `, "updated_at" = ? WHERE "id" = ?`
	if tx.mysql || tx.oracle {
		// MySQL rejects reading the target table in this UPDATE's subquery.
		// A duplicate email fails only the statement, leaving the login transaction intact.
		_, err := tx.ExecContext(ctx, update, email, stamp, id)
		if duplicateAccount(err) {
			return nil
		}
		return err
	}
	if _, err := tx.ExecContext(ctx, `SAVEPOINT ldap_sync_email`); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, update+` AND NOT EXISTS(SELECT 1 FROM "user" WHERE "email" = ? AND "id" <> ?)`, email, stamp, id, email, id)
	if err != nil {
		if _, rollbackErr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT ldap_sync_email`); rollbackErr != nil {
			return errors.Join(err, rollbackErr)
		}
		var taken bool
		if lookupErr := tx.conditions(ctx, `CASE WHEN EXISTS(SELECT 1 FROM "user" WHERE "email" = ? AND "id" <> ?) THEN 1 ELSE 0 END`, email, id).Scan(&taken); lookupErr != nil || !taken {
			return errors.Join(err, lookupErr)
		}
	}
	_, err = tx.ExecContext(ctx, `RELEASE SAVEPOINT ldap_sync_email`)
	return err
}

func placeholderEmail(provider string, u directoryUser) string {
	prefix := strings.Trim(placeholderEmailRun.ReplaceAllString(strings.ToLower(defaultText(u.username, u.login)), "-"), "-.")
	if len(prefix) > 40 {
		prefix = prefix[:40]
	}
	prefix = defaultText(prefix, "user")
	hash := sha256.Sum256([]byte(provider + "\x00" + u.id))
	return fmt.Sprintf("%s.%x@%s.invalid", prefix, hash[:5], provider)
}

func managedSets(settings groupSettings) []string {
	var keys []string
	for _, mapping := range settings.Mappings {
		keys = append(keys, mapping.PermissionSets...)
	}
	return unique(keys)
}

func mappedSets(settings groupSettings, groups []string) ([]string, string) {
	if len(settings.Mappings) == 0 {
		return []string{}, ""
	}
	parsed := make(map[string]string, len(groups))
	for _, value := range groups {
		if key, leading, ok := groupDN(value); ok {
			parsed[key] = leading
		}
	}
	var keys []string
	for _, mapping := range settings.Mappings {
		if strings.Contains(mapping.Group, "=") {
			if key, _, valid := groupDN(mapping.Group); valid {
				if _, match := parsed[key]; match {
					keys = append(keys, mapping.PermissionSets...)
				}
			}
		} else if settings.MatchByName {
			name := strings.ToLower(strings.TrimSpace(mapping.Group))
			matched := false
			for _, leading := range parsed {
				if strings.ToLower(leading) == name {
					if matched {
						return nil, mapping.Group
					}
					matched = true
				}
			}
			if matched {
				keys = append(keys, mapping.PermissionSets...)
			}
		}
	}
	return unique(keys), ""
}
