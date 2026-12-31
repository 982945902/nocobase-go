// Package apikeys authenticates and manages personal and system API keys.
package apikeys

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"nocobase.local/server/internal/apierror"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
)

const (
	Header          = "X-API-Key"
	day             = 24 * time.Hour
	systemSetPrefix = "system-key-"
)

type Service struct {
	db     *sql.DB
	acl    *authorization.Service
	config config.Config
}

func New(db *sql.DB, acl *authorization.Service, cfg ...config.Config) *Service {
	s := &Service{db: db, acl: acl}
	if len(cfg) != 0 {
		s.config = cfg[0]
	}
	return s
}

type Credential struct {
	ID        string
	Principal authorization.Principal
	ACL       *authorization.Permissions
	System    bool
	scope     *keyPermissions
}

// PickerAllowed reports whether the key delegates its holder's directory picker access.
func (c *Credential) PickerAllowed() bool { return c != nil && !c.System && c.scope == nil }

// Resolve returns nil, nil when no API key header was supplied. A caller must
// honor errors and use Credential.ACL for checks, including record access.
func (s *Service) Resolve(r *http.Request) (*Credential, error) {
	key, err := s.verify(r)
	if err != nil || key == nil {
		return nil, err
	}
	principal := authorization.Principal{Type: authorization.UserPrincipal, ID: key.reference}
	scope := decodePermissions(key.permissions)
	if key.service && scope == nil {
		// Adopted keys with no stored scope still have a protected set. Use it as
		// an explicit ceiling so other assignments cannot expand those keys.
		scope, err = s.systemPermissions(r.Context(), key.reference, s.db)
		if err != nil {
			return nil, err
		}
	}
	credential := &Credential{ID: key.ID, Principal: principal, System: key.service, scope: scope}
	credential.ACL, err = s.acl.ResolveCredential(r.Context(), principal, s.credentialScope(scope, key.service, principal.ID, key.ID))
	if err != nil {
		return nil, err
	}
	result, err := s.db.ExecContext(r.Context(), `UPDATE "apikey" SET "last_request" = ?
  WHERE "id" = ? AND `+s.digestMatch(`"key"`)+` AND "enabled" = ? AND EXISTS (SELECT 1 FROM "user" u
    WHERE u."id" = "apikey"."reference_id" AND u."disabled_at" IS NULL AND u."deleted_at" IS NULL)`, s.dateValue(time.Now()), key.ID, key.hash, s.boolValue(true))
	if err != nil {
		return nil, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	if changed == 0 && database.IsMySQL(s.db) {
		// MySQL reports changed rows. An already recorded millisecond can match without changing.
		current, err := s.verify(r)
		if err != nil {
			return nil, err
		}
		if current != nil && current.ID == key.ID {
			return credential, nil
		}
	}
	if changed != 1 {
		return nil, invalidKey()
	}
	return credential, nil
}

// CanReadDocs verifies an API key without refreshing usage or resolving action grants.
func (s *Service) CanReadDocs(r *http.Request) (bool, error) {
	key, err := s.verify(r)
	var api *apierror.Error
	if errors.As(err, &api) && api.HTTPStatus() == http.StatusUnauthorized {
		return false, nil
	}
	return key != nil, err
}

func (s *Service) verify(r *http.Request) (*keyRow, error) {
	headers := r.Header.Values(Header)
	if len(headers) == 0 {
		return nil, nil
	}
	if len(headers) != 1 || len(headers[0]) == 0 || len(headers[0]) > 1024 || strings.ContainsAny(headers[0], ", \r\n\t") {
		return nil, invalidKey()
	}
	enabled, err := s.authenticatorEnabled(r.Context())
	if err != nil {
		return nil, err
	}
	if !enabled {
		return nil, invalidKey()
	}
	var row keyRow
	var kind string
	var rateLimited bool
	var remaining, refill sql.NullInt64
	row.hash = keyHash(headers[0])
	match, args := `k."key" = ?`, []any{row.hash}
	if database.IsMySQL(s.db) {
		// The leading equality uses the key index. The second enforces exact digest matching.
		match += ` AND ` + s.digestMatch(`k."key"`)
		args = append(args, row.hash)
	}
	args = append(args, s.boolValue(true))
	err = s.db.QueryRowContext(r.Context(), `SELECT `+keyColumns+`, u."kind", k."rate_limit_enabled", k."remaining", k."refill_amount"
  FROM "apikey" k JOIN "user" u ON u."id" = k."reference_id"
  WHERE `+match+` AND k."config_id" = 'default' AND k."enabled" = ? AND `+activeHolder, args...).
		Scan(append(row.fields(), &kind, &rateLimited, &remaining, &refill)...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, invalidKey()
	}
	if err != nil {
		return nil, err
	}
	now := time.Now()
	if row.ExpiresAt != nil {
		expires, err := parseTime(*row.ExpiresAt)
		if err != nil || !expires.After(now) {
			return nil, invalidKey()
		}
	}
	// Unsupported custom quotas are rejected, including on the docs endpoint.
	if rateLimited || remaining.Valid || refill.Valid {
		return nil, invalidKey()
	}
	if _, idle, err := idleState(row.CreatedAt, row.LastUsedAt, row.metadata, now); idle || err != nil {
		return nil, invalidKey()
	}
	row.service = kind == "service"
	return &row, nil
}

func (s *Service) authenticatorEnabled(ctx context.Context) (bool, error) {
	if s.config.Auth.Authenticators == nil {
		return true, nil
	}
	return config.APIKeyAuthenticatorEnabled(ctx, s.db, s.config)
}

func (s *Service) digestMatch(column string) string {
	if database.IsMySQL(s.db) {
		return `CAST(` + column + ` AS BINARY) = ?`
	}
	return column + ` = ?`
}

const activeHolder = `u."disabled_at" IS NULL AND u."deleted_at" IS NULL AND (u."kind" = 'person' OR (u."kind" = 'service' AND EXISTS
    (SELECT 1 FROM "api_key_system_keys" sk WHERE sk."key_id" = k."id" AND sk."identity_id" = u."id")))`

func (s *Service) boolValue(value bool) any {
	if !database.IsOracle(s.db) {
		return value
	}
	if value {
		return 1
	}
	return 0
}

func (s *Service) page(args []any, size, offset int) (string, []any) {
	if database.IsOracle(s.db) {
		return ` OFFSET ? ROWS FETCH NEXT ? ROWS ONLY`, append(args, offset, size)
	}
	return ` LIMIT ? OFFSET ?`, append(args, size, offset)
}

func (s *Service) dateValue(at time.Time) any {
	if database.IsMySQL(s.db) || database.IsOracle(s.db) {
		return at.UTC().Truncate(time.Millisecond)
	}
	return stamp(at)
}

type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (s *Service) exists(ctx context.Context, q queryer, subquery string, args ...any) (bool, error) {
	query := `SELECT CASE WHEN EXISTS (` + subquery + `) THEN 1 ELSE 0 END`
	if database.IsOracle(s.db) {
		query += ` FROM dual`
	}
	var exists bool
	err := q.QueryRowContext(ctx, query, args...).Scan(&exists)
	return exists, err
}

func (s *Service) systemPermissions(ctx context.Context, identity string, q queryer) (*keyPermissions, error) {
	var encoded string
	key := systemSetPrefix + identity
	if key == s.acl.RootPermissionSet() {
		return &keyPermissions{Grants: []authorization.Grant{}}, nil
	}
	err := q.QueryRowContext(ctx, `SELECT s."grants" FROM "authorization_permission_sets" s WHERE s."key" = ?
		AND NOT EXISTS (SELECT 1 FROM "api_key_prefix_exemptions" e WHERE e."permission_set_key" = s."key")`, key).Scan(&encoded)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	result := &keyPermissions{Grants: []authorization.Grant{}}
	if err == nil {
		if err = readJSON(encoded, &result.Grants); err != nil {
			return nil, err
		}
	}
	if result.Grants == nil {
		result.Grants = []authorization.Grant{}
	}
	return result, nil
}

func keyHash(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func stamp(at time.Time) string { return at.UTC().Format("2006-01-02T15:04:05.000Z") }

func parseTime(value string) (time.Time, error) {
	for _, format := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999-07:00", "2006-01-02 15:04:05.999999999"} {
		if parsed, err := time.Parse(format, value); err == nil {
			return parsed, nil
		}
	}
	return time.Time{}, errors.New("invalid API key timestamp")
}

func readJSON(value string, dest any) error {
	data := []byte(strings.TrimSpace(value))
	if len(data) > 0 && data[0] == '"' {
		if err := json.Unmarshal(data, &value); err != nil {
			return err
		}
		data = []byte(value)
	}
	return json.Unmarshal(data, dest)
}

func failure(status apierror.Status, reason, message string) error {
	return apierror.New(apierror.Options{Status: status, Domain: "apiKeys", Reason: reason, Message: message})
}

func invalidKey() error {
	return apierror.New(apierror.Options{
		Status: apierror.Unauthenticated, Domain: "authentication", Reason: "INVALID_API_KEY", Message: "Invalid API key.",
	})
}

func bad(reason, message string) error { return failure(apierror.InvalidArgument, reason, message) }
func forbidden(reason, message string) error {
	return failure(apierror.PermissionDenied, reason, message)
}
