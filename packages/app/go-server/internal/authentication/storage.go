package authentication

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/sijms/go-ora/v2/network"
)

const dateFormat = "2006-01-02T15:04:05.000Z"
const storageDateFormat = "2006-01-02T15:04:05.000"

func storedDate(value time.Time) string { return value.Local().Format(storageDateFormat) }

func (s *Service) dateValue(value time.Time) any {
	if s.postgres || s.mysql || s.oracle {
		return value.UTC().Truncate(time.Millisecond)
	}
	return storedDate(value)
}

type timestamp struct{ time.Time }

func (t *timestamp) Scan(value any) error {
	switch value := value.(type) {
	case time.Time:
		t.Time = value
		return nil
	case string:
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05.999999999 -0700 MST"} {
			if parsed, err := time.ParseInLocation(layout, value, time.Local); err == nil {
				t.Time = parsed
				return nil
			}
		}
	}
	return errors.New("invalid authentication timestamp")
}

func (t timestamp) MarshalJSON() ([]byte, error) {
	return []byte(`"` + t.UTC().Format(dateFormat) + `"`), nil
}

type user struct {
	ID               string     `json:"id"`
	Name             string     `json:"name"`
	Email            string     `json:"email"`
	EmailVerified    bool       `json:"emailVerified"`
	Image            *string    `json:"image"`
	Username         *string    `json:"username"`
	CreatedAt        timestamp  `json:"createdAt"`
	UpdatedAt        timestamp  `json:"updatedAt"`
	DisabledAt       *timestamp `json:"disabledAt"`
	DeletedAt        *timestamp `json:"deletedAt"`
	DeletedBy        *string    `json:"deletedBy"`
	Kind             string     `json:"kind"`
	Description      *string    `json:"description"`
	TwoFactorEnabled bool       `json:"twoFactorEnabled,omitempty"`
}

const userFields = `u."id", u."name", u."email", u."email_verified", u."image", u."username",
 u."created_at", u."updated_at", u."disabled_at", u."deleted_at", u."deleted_by", u."kind", u."description"`

const person = `u."kind" = 'person' AND u."disabled_at" IS NULL AND u."deleted_at" IS NULL`
const credential = `a."provider_id" = 'credential' AND a."account_id" = u."id" AND a."user_id" = u."id"`

func (u *user) scanFields() []any {
	return []any{&u.ID, &u.Name, &u.Email, &u.EmailVerified, &u.Image, &u.Username,
		&u.CreatedAt, &u.UpdatedAt, &u.DisabledAt, &u.DeletedAt, &u.DeletedBy, &u.Kind,
		&u.Description, &u.TwoFactorEnabled}
}

type session struct {
	ID        string    `json:"id"`
	Token     string    `json:"token"`
	UserID    string    `json:"userId"`
	ExpiresAt timestamp `json:"expiresAt"`
	CreatedAt timestamp `json:"createdAt"`
	UpdatedAt timestamp `json:"updatedAt"`
	IPAddress *string   `json:"ipAddress"`
	UserAgent *string   `json:"userAgent"`
}

type sessionResult struct {
	Session      session `json:"session"`
	User         user    `json:"user"`
	NeedsRefresh *bool   `json:"needsRefresh,omitempty"`
	expiresRaw   any
	cached       bool
}

func (s *Service) inspectSchema() error {
	var hasFactorColumn, hasFactorTable bool
	query := `SELECT
		EXISTS(SELECT 1 FROM pragma_table_info('user') WHERE "name" = 'two_factor_enabled'),
		EXISTS(SELECT 1 FROM sqlite_schema WHERE type = 'table' AND "name" = 'two_factor'),
		EXISTS(SELECT 1 FROM sqlite_schema WHERE type = 'table' AND "name" = 'config_entries')`
	if s.postgres {
		query = `SELECT
			EXISTS(SELECT 1 FROM pg_catalog.pg_attribute WHERE attrelid = to_regclass('"user"')
				AND attname = 'two_factor_enabled' AND NOT attisdropped),
			to_regclass('two_factor') IS NOT NULL,
			to_regclass('config_entries') IS NOT NULL`
	} else if s.mysql {
		query = `SELECT
			EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema = DATABASE()
				AND table_name = 'user' AND column_name = 'two_factor_enabled'),
			EXISTS(SELECT 1 FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = 'two_factor'),
			EXISTS(SELECT 1 FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = 'config_entries')`
	} else if s.oracle {
		query = `SELECT
			(SELECT COUNT(*) FROM user_tab_columns WHERE table_name = 'user' AND column_name = 'two_factor_enabled'),
			(SELECT COUNT(*) FROM user_tables WHERE table_name = 'two_factor'),
			(SELECT COUNT(*) FROM user_tables WHERE table_name = 'config_entries') FROM dual`
	}
	err := s.db.QueryRow(query).Scan(&hasFactorColumn, &hasFactorTable, &s.configStore)
	if err != nil {
		return err
	}
	s.factorEnabled = "FALSE"
	if hasFactorColumn {
		s.factorEnabled = `COALESCE(u."two_factor_enabled", FALSE) <> FALSE`
		if s.oracle {
			s.factorEnabled = `COALESCE(u."two_factor_enabled", 0) <> 0`
		}
	}
	if hasFactorColumn && hasFactorTable {
		if err := s.inspectFactorSchema(); err != nil {
			return err
		}
	}
	if hasFactorTable {
		pending := ""
		if s.factorSchema {
			pending = ` AND COALESCE(f."verified", TRUE) <> FALSE`
			if s.oracle {
				pending = ` AND COALESCE(f."verified", 1) <> 0`
			}
		}
		// Incomplete schemas still block password sign-in for any enrollment.
		s.factorEnabled = "(" + s.factorEnabled + ` OR EXISTS(SELECT 1 FROM "two_factor" f WHERE f."user_id" = u."id"` + pending + "))"
	}
	return nil
}

func (s *Service) findCredentials(ctx context.Context, db authDB, username bool, login string) (user, string, error) {
	field := `u."email"`
	if username {
		field = `u."username"`
	}
	var u user
	var hash sql.NullString
	err := db.QueryRowContext(ctx, `SELECT `+userFields+`, `+s.factorEnabled+`, a."password"
		FROM "user" u LEFT JOIN "account" a ON `+credential+`
		WHERE `+field+` = ?`+s.firstRow(), login).Scan(append(u.scanFields(), &hash)...)
	if errors.Is(err, sql.ErrNoRows) {
		return user{}, "", nil
	}
	return u, hash.String, err
}

func (s *Service) storeSession(ctx context.Context, tx *sql.Tx, value session) error {
	if s.sharedSessions() {
		if err := lockAuthOwner(ctx, tx, value.UserID); err != nil {
			return err
		}
		policy, err := s.currentPolicy(ctx, tx)
		if err != nil {
			return err
		}
		if err := s.cacheSession(ctx, tx, value); err != nil {
			return err
		}
		if policy.secondaryOnlySessions {
			return nil
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO "session"
		("id", "token", "user_id", "expires_at", "created_at", "updated_at", "ip_address", "user_agent")
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, value.ID, value.Token, value.UserID,
		s.dateValue(value.ExpiresAt.Time), s.dateValue(value.CreatedAt.Time), s.dateValue(value.UpdatedAt.Time), value.IPAddress, value.UserAgent)
	return err
}

func (s *Service) insertSession(ctx context.Context, tx *sql.Tx, value session, u user, hash string, requireVerified bool) (bool, error) {
	return s.insertPasswordSession(ctx, tx, value, u, hash, requireVerified, false)
}

func (s *Service) insertPasswordSession(ctx context.Context, tx *sql.Tx, value session, u user, hash string, requireVerified, factorAuthorized bool) (bool, error) {
	nullSafeEqual := ` IS NOT DISTINCT FROM `
	if s.mysql {
		nullSafeEqual = ` <=> `
	}
	factorGate := ` AND NOT (` + s.factorEnabled + `)`
	if factorAuthorized {
		factorGate = ""
	}
	usernameGate := `u.username` + nullSafeEqual + `?`
	verifiedGate, passwordGate := `(NOT ? OR u.email_verified)`, `a."password" = ?`
	var verifyArg any = requireVerified
	if s.oracle {
		usernameGate = `DECODE(u."username", ?, 1, 0) = 1`
		verifiedGate, passwordGate = `(? = 0 OR u."email_verified" = 1)`, `DBMS_LOB.COMPARE(a."password", TO_CLOB(?)) = 0`
		verifyArg = 0
		if requireVerified {
			verifyArg = 1
		}
	}
	from := ` FROM "user" u
		WHERE u."id" = ? AND ` + person + factorGate + `
		AND u."email" = ? AND ` + usernameGate + ` AND ` + verifiedGate + `
		AND EXISTS (SELECT 1 FROM "account" a WHERE ` + credential + ` AND ` + passwordGate + `)`
	if s.sharedSessions() {
		if err := lockAuthOwner(ctx, tx, value.UserID); err != nil {
			return false, ignoreMissingFactor(err)
		}
		var valid bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1`+from+`)`, value.UserID, u.Email, u.Username, verifyArg, hash).Scan(&valid); err != nil || !valid {
			return false, err
		}
		return true, s.storeSession(ctx, tx, value)
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO "session"
		("id", "token", "user_id", "expires_at", "created_at", "updated_at", "ip_address", "user_agent")
		SELECT ?, ?, u."id", ?, ?, ?, ?, ?`+from,
		value.ID, value.Token, s.dateValue(value.ExpiresAt.Time), s.dateValue(value.CreatedAt.Time),
		s.dateValue(value.UpdatedAt.Time), value.IPAddress, value.UserAgent, value.UserID, u.Email, u.Username, verifyArg, hash)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

func (s *Service) findSession(ctx context.Context, token string) (*sessionResult, error) {
	if s.sharedSessions() {
		found, err := s.sharedSession(ctx, s.db, token)
		if err != nil || found != nil {
			return found, err
		}
		policy, err := s.currentPolicy(ctx, s.db)
		if err != nil || policy.secondaryOnlySessions || s.options.preserveSessionInDatabase {
			return nil, err
		}
	}
	var found sessionResult
	where, args := s.exactAuthValue(`ss."token"`, token)
	ss, u := &found.Session, &found.User
	fields := []any{&ss.ID, &ss.Token, &ss.UserID, &found.expiresRaw, &ss.CreatedAt, &ss.UpdatedAt, &ss.IPAddress, &ss.UserAgent}
	err := s.db.QueryRowContext(ctx, `SELECT ss."id", ss."token", ss."user_id", ss."expires_at",
		ss."created_at", ss."updated_at", ss."ip_address", ss."user_agent", `+userFields+`, `+s.factorEnabled+`
		FROM "session" ss JOIN "user" u ON u."id" = ss."user_id" WHERE `+where+` AND `+person,
		args...).Scan(append(fields, u.scanFields()...)...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := ss.ExpiresAt.Scan(found.expiresRaw); err != nil {
		return nil, fmt.Errorf("read session expiration: %w", err)
	}
	return &found, nil
}

func (s *Service) findIdentity(ctx context.Context, token string, now time.Time) (*Identity, error) {
	if s.sharedSessions() {
		found, err := s.findSession(ctx, token)
		if err != nil || found == nil || !found.Session.ExpiresAt.After(now) {
			return nil, err
		}
		return &Identity{UserID: found.User.ID, SessionID: found.Session.ID}, nil
	}
	var identity Identity
	var expires timestamp
	where, args := s.exactAuthValue(`ss."token"`, token)
	err := s.db.QueryRowContext(ctx, `SELECT ss."id", ss."user_id", ss."expires_at"
		FROM "session" ss JOIN "user" u ON u."id" = ss."user_id" WHERE `+where+` AND `+person, args...).
		Scan(&identity.SessionID, &identity.UserID, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil || !expires.After(now) {
		return nil, err
	}
	return &identity, nil
}

func (s *Service) refreshSession(ctx context.Context, found *sessionResult, now time.Time, expiresIn time.Duration) (bool, error) {
	if found.cached {
		return s.refreshCachedSession(ctx, found, now, expiresIn)
	}
	expires := now.Add(expiresIn)
	result, err := s.db.ExecContext(ctx, `UPDATE "session" SET "expires_at" = ?, "updated_at" = ?
		WHERE "id" = ? AND "token" = ? AND "expires_at" = ?
		AND EXISTS (SELECT 1 FROM "user" u WHERE u."id" = "session"."user_id" AND `+person+`)`,
		s.dateValue(expires), s.dateValue(now), found.Session.ID, found.Session.Token, found.expiresRaw)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	if err != nil || count != 1 {
		return false, err
	}
	found.Session.ExpiresAt = timestamp{expires}
	found.Session.UpdatedAt = timestamp{now}
	return true, nil
}

func (s *Service) deleteSession(ctx context.Context, token string) (*Identity, error) {
	if s.sharedSessions() {
		found, err := s.findSession(ctx, token)
		if err != nil || found == nil {
			return nil, err
		}
		revoked, err := s.revokeSharedRequest(ctx, found.User.ID, "single", token)
		if err != nil || len(revoked) == 0 {
			return nil, err
		}
		return &revoked[0], nil
	}
	if s.mysql || s.oracle {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		where, args := s.exactAuthValue(`"token"`, token)
		revoked, err := deleteLockedSessions(ctx, tx, where, args...)
		if err != nil || len(revoked) == 0 {
			return nil, err
		}
		return &revoked[0], tx.Commit()
	}
	var identity Identity
	err := s.db.QueryRowContext(ctx, `DELETE FROM "session" WHERE "token" = ? RETURNING "id", "user_id"`, token).
		Scan(&identity.SessionID, &identity.UserID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &identity, err
}

func (s *Service) firstRow() string {
	if s.oracle {
		return ` FETCH FIRST 1 ROW ONLY`
	}
	return ` LIMIT 1`
}

// MySQL stock credential columns use a case-insensitive collation. Keep the
// ordinary index lookup and require an exact byte match for the credential.
func (s *Service) exactAuthValue(column, value string) (string, []any) {
	where := column + ` = ?`
	if s.mysql {
		return where + ` AND CAST(` + column + ` AS BINARY) = CAST(? AS BINARY)`, []any{value, value}
	}
	return where, []any{value}
}

func lockAuthOwner(ctx context.Context, tx *sql.Tx, userID string) error {
	var locked string
	return tx.QueryRowContext(ctx, `SELECT u."id" FROM "user" u WHERE u."id" = ? AND `+person+` FOR UPDATE`, userID).Scan(&locked)
}

func (s *Service) boolValue(value bool) any {
	if !s.oracle {
		return value
	}
	if value {
		return 1
	}
	return 0
}

func (s *Service) textEquals(column string) string {
	if s.oracle {
		return `DBMS_LOB.COMPARE(` + column + `, TO_CLOB(?)) = 0`
	}
	return column + ` = ?`
}

func (s *Service) nonemptyPassword(column string) string {
	if s.oracle {
		return `DBMS_LOB.GETLENGTH(` + column + `) > 0`
	}
	return column + ` <> ''`
}

func (s *Service) duplicateWrite(err error) bool {
	if s.oracle {
		var duplicate *network.OracleError
		return errors.As(err, &duplicate) && duplicate.ErrCode == 1
	}
	return s.mysql && mysqlDuplicate(err)
}

func mysqlDuplicate(err error) bool {
	var duplicate *mysql.MySQLError
	return errors.As(err, &duplicate) && duplicate.Number == 1062
}

// Capture and delete the same locked rows so a concurrent session creation does
// not leave an unreported deletion under read-committed isolation.
func deleteLockedSessions(ctx context.Context, tx *sql.Tx, where string, args ...any) ([]Identity, error) {
	rows, err := tx.QueryContext(ctx, `SELECT "id", "user_id" FROM "session" WHERE `+where+` FOR UPDATE`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var revoked []Identity
	for rows.Next() {
		var identity Identity
		if err := rows.Scan(&identity.SessionID, &identity.UserID); err != nil {
			return nil, err
		}
		revoked = append(revoked, identity)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for group := range slices.Chunk(revoked, 1000) {
		ids := make([]any, len(group))
		for i, identity := range group {
			ids[i] = identity.SessionID
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM "session" WHERE "id" IN (?`+strings.Repeat(`,?`, len(ids)-1)+`)`, ids...); err != nil {
			return nil, err
		}
	}
	return revoked, nil
}
