package authentication

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"
)

const legacyKeyColumns = `"id", "config_id", "name", "prefix", "start", "reference_id", "refill_interval", "refill_amount",
"last_refill_at", "enabled", "rate_limit_enabled", "rate_limit_time_window", "rate_limit_max", "request_count",
"remaining", "last_request", "expires_at", "created_at", "updated_at", "permissions", "metadata"`

const legacyDefaultConfig = `COALESCE(NULLIF("config_id", ''), 'default') = 'default'`
const legacyKeyOwner = `"id" = ? AND "reference_id" = ? AND ` + legacyDefaultConfig

var legacyKeySortFields = map[string]string{
	"id": `"id"`, "configId": `"config_id"`, "name": `"name"`, "prefix": `"prefix"`, "start": `"start"`, "key": `"key"`,
	"referenceId": `"reference_id"`, "refillInterval": `"refill_interval"`, "refillAmount": `"refill_amount"`,
	"lastRefillAt": `"last_refill_at"`, "enabled": `"enabled"`, "rateLimitEnabled": `"rate_limit_enabled"`,
	"rateLimitTimeWindow": `"rate_limit_time_window"`, "rateLimitMax": `"rate_limit_max"`, "requestCount": `"request_count"`,
	"remaining": `"remaining"`, "lastRequest": `"last_request"`, "expiresAt": `"expires_at"`, "createdAt": `"created_at"`,
	"updatedAt": `"updated_at"`, "permissions": `"permissions"`, "metadata": `"metadata"`,
}

type legacyKey struct {
	ID                  string          `json:"id"`
	ConfigID            *string         `json:"configId"`
	Name                *string         `json:"name"`
	Prefix              *string         `json:"prefix"`
	Start               *string         `json:"start"`
	ReferenceID         string          `json:"referenceId"`
	RefillInterval      *int64          `json:"refillInterval"`
	RefillAmount        *int64          `json:"refillAmount"`
	LastRefillAt        *timestamp      `json:"lastRefillAt"`
	Enabled             bool            `json:"enabled"`
	RateLimitEnabled    bool            `json:"rateLimitEnabled"`
	RateLimitTimeWindow *int64          `json:"rateLimitTimeWindow"`
	RateLimitMax        *int64          `json:"rateLimitMax"`
	RequestCount        int64           `json:"requestCount"`
	Remaining           *int64          `json:"remaining"`
	LastRequest         *timestamp      `json:"lastRequest"`
	ExpiresAt           *timestamp      `json:"expiresAt"`
	CreatedAt           timestamp       `json:"createdAt"`
	UpdatedAt           timestamp       `json:"updatedAt"`
	Permissions         json.RawMessage `json:"permissions"`
	Metadata            json.RawMessage `json:"metadata"`
	legacyMetadata      []byte
}

type legacyKeyList struct {
	APIKeys []legacyKey `json:"apiKeys"`
	Total   int64       `json:"total"`
	Limit   *int64      `json:"limit,omitempty"`
	Offset  *int64      `json:"offset,omitempty"`
}

func scanLegacyKey(row interface{ Scan(...any) error }) (legacyKey, error) {
	key, _, err := scanSortableLegacyKey(row, "")
	return key, err
}

func scanSortableLegacyKey(row interface{ Scan(...any) error }, sortBy string) (legacyKey, []byte, error) {
	var key legacyKey
	var metadata, permissions []byte
	err := row.Scan(&key.ID, &key.ConfigID, &key.Name, &key.Prefix, &key.Start, &key.ReferenceID,
		&key.RefillInterval, &key.RefillAmount, &key.LastRefillAt, &key.Enabled, &key.RateLimitEnabled,
		&key.RateLimitTimeWindow, &key.RateLimitMax, &key.RequestCount, &key.Remaining, &key.LastRequest,
		&key.ExpiresAt, &key.CreatedAt, &key.UpdatedAt, &permissions, &metadata)
	if errors.Is(err, sql.ErrNoRows) {
		return key, nil, legacyKeyNotFound
	}
	if err != nil {
		return key, nil, err
	}
	if json.Valid(permissions) {
		key.Permissions = permissions
	}
	if json.Valid(metadata) {
		key.Metadata = metadata
		if bytes.HasPrefix(bytes.TrimSpace(metadata), []byte(`"`)) {
			key.legacyMetadata = metadata
			var decoded string
			if json.Unmarshal(metadata, &decoded) == nil && json.Valid([]byte(decoded)) {
				key.Metadata = json.RawMessage(decoded)
			} else {
				key.Metadata = nil
			}
		}
	}
	var orderValue []byte
	switch sortBy {
	case "metadata":
		orderValue = metadata
	case "permissions":
		orderValue = permissions
	}
	return key, orderValue, nil
}

func legacyKeyHash(secret string) string {
	digest := sha256.Sum256([]byte(secret))
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

func (s *Service) legacyKeyHeaderError(ctx context.Context, secret string) error {
	if passwordLength(secret) < 64 {
		return legacyKeyError{403, "INVALID_API_KEY", "Invalid API key."}
	}
	var enabled, ownerExists bool
	var expires *timestamp
	var remaining, refill *int64
	where, args := s.exactAuthValue(`"key"`, legacyKeyHash(secret))
	err := s.db.QueryRowContext(ctx, `SELECT "enabled", "expires_at", "remaining", "refill_amount",
		EXISTS (SELECT 1 FROM "user" u WHERE u."id" = "apikey"."reference_id")
		FROM "apikey" WHERE `+where+s.firstRow(), args...).Scan(&enabled, &expires, &remaining, &refill, &ownerExists)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return legacyKeyError{401, "INVALID_API_KEY", "Invalid API key."}
	case err != nil:
		return err
	case !enabled:
		return legacyKeyError{401, "KEY_DISABLED", "API Key is disabled"}
	case expires != nil && s.now().After(expires.Time):
		return legacyKeyError{401, "KEY_EXPIRED", "API Key has expired"}
	case remaining != nil && *remaining == 0 && refill == nil:
		return legacyKeyError{429, "USAGE_EXCEEDED", "API Key has reached its usage limit"}
	case !ownerExists:
		return legacyKeyError{401, "INVALID_REFERENCE_ID_FROM_API_KEY", "The reference id from the API key is invalid."}
	default:
		return legacyKeyError{403, "API_KEY_SESSION_FORBIDDEN", "API keys are managed only from a signed-in session."}
	}
}

func (s *Service) legacyKeyDate(value *timestamp) any {
	if value == nil {
		return nil
	}
	if s.postgres || s.mysql || s.oracle {
		return s.dateValue(value.Time)
	}
	return value.UTC().Format(dateFormat)
}

func (s *Service) createLegacyKey(r *http.Request, owner string, input legacyKeyInput) (any, error) {
	ctx := r.Context()
	policy := s.options.LegacyAPIKeys.policy
	if policy == nil {
		return nil, errors.New("legacy API key issuance policy is unavailable")
	}
	mayCreate, allowSameAsMe, idleDays, err := policy(ctx, owner)
	if err != nil {
		return nil, err
	}
	if !mayCreate {
		return nil, legacyKeyError{403, "API_KEY_CREATION_FORBIDDEN", "You may not create API keys of your own."}
	}
	if !allowSameAsMe {
		return nil, legacyKeyError{403, "SAME_AS_ME_DISABLED", "Keys with the same permissions as their owner are turned off: choose what the key may do."}
	}
	now := timestamp{s.now()}
	expires, err := input.validateCreate(now.Time)
	if err != nil {
		return nil, err
	}
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	// Discard values outside the largest multiple of the alphabet size to avoid bias.
	var encoded strings.Builder
	if input.prefix != nil {
		encoded.WriteString(*input.prefix)
	}
	var randomBytes [96]byte
	for letters := 0; letters < 64; {
		if _, err := rand.Read(randomBytes[:]); err != nil {
			return nil, err
		}
		for _, value := range randomBytes {
			if value >= 208 {
				continue
			}
			encoded.WriteByte(alphabet[int(value)%len(alphabet)])
			letters++
			if letters == 64 {
				break
			}
		}
	}
	secret := encoded.String()
	var metadata any
	if idleDays > 0 {
		terms, err := json.Marshal(struct {
			IdleDays int `json:"idleDisableDays"`
		}{idleDays})
		if err != nil {
			return nil, err
		}
		metadata = string(terms)
	}
	id, err := s.generateID()
	if err != nil {
		return nil, err
	}
	key, err := s.writeLegacyKey(ctx, `INSERT INTO "apikey"
		("id","config_id","name","prefix","start","key","reference_id","enabled","rate_limit_enabled","rate_limit_time_window",
		 "rate_limit_max","expires_at","created_at","updated_at","metadata")
		VALUES (?, 'default', ?, ?, ?, ?, ?, ?, ?, 86400000, 10, ?, ?, ?, ?)`, id, owner,
		id, input.name, input.prefix, secret[:6], legacyKeyHash(secret), owner, s.boolValue(true), s.boolValue(false), s.legacyKeyDate(expires),
		s.legacyKeyDate(&now), s.legacyKeyDate(&now), metadata)
	if err != nil {
		return nil, err
	}
	protocolIdentity(r, owner, id)
	// The idle-rule hook persists metadata without altering the response produced by Better Auth.
	key.Metadata = input.metadata
	return struct {
		legacyKey
		Key string `json:"key"`
	}{key, secret}, nil
}

func (s *Service) getLegacyKey(r *http.Request, owner string, input legacyKeyInput) (any, error) {
	key, err := scanLegacyKey(s.db.QueryRowContext(r.Context(), `SELECT `+legacyKeyColumns+` FROM "apikey" WHERE `+legacyKeyOwner, input.id, owner))
	if err == nil {
		s.repairLegacyKeyMetadata(r.Context(), key)
	}
	return key, err
}

func (s *Service) listLegacyKeys(r *http.Request, owner string, input legacyKeyInput) (any, error) {
	if input.organizationID != nil {
		if *input.organizationID != "" {
			return nil, legacyKeyError{500, "ORGANIZATION_PLUGIN_REQUIRED", "Organization plugin is required for organization-owned API keys. Please install and configure the organization plugin."}
		}
		return legacyKeyList{APIKeys: []legacyKey{}, Limit: input.limit, Offset: input.offset}, nil
	}
	order, err := input.sortClause()
	if err != nil {
		return nil, err
	}
	where, values := ` WHERE "reference_id" = ?`, []any{owner}
	switch input.configID {
	case "":
	case "default":
		where += ` AND ` + legacyDefaultConfig
	default:
		where += ` AND "config_id" = ?`
		values = append(values, input.configID)
	}
	ctx := r.Context()
	result := legacyKeyList{APIKeys: []legacyKey{}, Limit: input.limit, Offset: input.offset}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM "apikey"`+where, values...).Scan(&result.Total); err != nil {
		return nil, err
	}
	limit, offset := int64(math.MaxInt64), int64(0)
	if input.limit != nil {
		limit = *input.limit
	}
	if input.offset != nil {
		offset = *input.offset
	}
	if limit == 0 || offset >= result.Total {
		return result, nil
	}
	sortBy := ""
	switch {
	case s.oracle && (input.sortBy == "permissions" || input.sortBy == "metadata"):
		// Oracle cannot ORDER BY a CLOB. Sort the full stored values before paging.
		sortBy, order = input.sortBy, ` ORDER BY "id"`
	case s.oracle:
		order += ` OFFSET ? ROWS FETCH NEXT ? ROWS ONLY`
		values = append(values, offset, limit)
	default:
		order += ` LIMIT ? OFFSET ?`
		values = append(values, limit, offset)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+legacyKeyColumns+` FROM "apikey"`+where+order, values...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type sortableKey struct {
		key   legacyKey
		value []byte
	}
	var sortable []sortableKey
	for rows.Next() {
		key, value, err := scanSortableLegacyKey(rows, sortBy)
		if err != nil {
			return nil, err
		}
		if sortBy != "" {
			sortable = append(sortable, sortableKey{key, value})
		} else {
			result.APIKeys = append(result.APIKeys, key)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if sortBy != "" && offset < int64(len(sortable)) {
		direction := 1
		if input.direction == "desc" {
			direction = -1
		}
		slices.SortStableFunc(sortable, func(a, b sortableKey) int {
			switch {
			case a.value == nil && b.value != nil:
				return direction
			case a.value != nil && b.value == nil:
				return -direction
			default:
				return direction * bytes.Compare(a.value, b.value)
			}
		})
		end := offset + min(limit, int64(len(sortable))-offset)
		for _, row := range sortable[offset:end] {
			result.APIKeys = append(result.APIKeys, row.key)
		}
	}
	for _, key := range result.APIKeys {
		s.repairLegacyKeyMetadata(ctx, key)
	}
	return result, nil
}

func (s *Service) updateLegacyKey(r *http.Request, owner string, input legacyKeyInput) (any, error) {
	if input.userID != nil && *input.userID != "" && *input.userID != owner {
		return nil, legacyUnauthorized
	}
	if input.serverOnly {
		return nil, legacyServerOnly
	}
	ctx := r.Context()
	// The original returns KEY_NOT_FOUND before checking whether the update has useful values.
	var exists int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM "apikey" WHERE `+legacyKeyOwner, input.id, owner).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, legacyKeyNotFound
	}
	if err != nil {
		return nil, err
	}
	var assignments []string
	var values []any
	if input.name != nil {
		if *input.name == "" || passwordLength(*input.name) > 100 {
			return nil, legacyNameLength
		}
		assignments = append(assignments, `"name" = ?`)
		values = append(values, *input.name)
	}
	if input.enabled != nil {
		assignments = append(assignments, `"enabled" = ?`)
		values = append(values, s.boolValue(*input.enabled))
	}
	if input.hasExpiration {
		expires, err := input.expiration(s.now())
		if err != nil {
			return nil, err
		}
		assignments = append(assignments, `"expires_at" = ?`)
		values = append(values, s.legacyKeyDate(expires))
	}
	if len(assignments) == 0 {
		return nil, legacyKeyError{400, "NO_VALUES_TO_UPDATE", "No values to update."}
	}
	key, err := s.writeLegacyKey(ctx, `UPDATE "apikey" SET `+strings.Join(assignments, ", ")+` WHERE `+legacyKeyOwner,
		input.id, owner, append(values, input.id, owner)...)
	if err == nil {
		s.repairLegacyKeyMetadata(ctx, key)
	}
	return key, err
}

func (s *Service) writeLegacyKey(ctx context.Context, query, id, owner string, args ...any) (legacyKey, error) {
	if !s.mysql && !s.oracle {
		return scanLegacyKey(s.db.QueryRowContext(ctx, query+` RETURNING `+legacyKeyColumns, args...))
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return legacyKey{}, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return legacyKey{}, err
	}
	key, err := scanLegacyKey(tx.QueryRowContext(ctx, `SELECT `+legacyKeyColumns+` FROM "apikey" WHERE `+legacyKeyOwner+` FOR UPDATE`, id, owner))
	if err != nil {
		return legacyKey{}, err
	}
	return key, tx.Commit()
}

func (s *Service) repairLegacyKeyMetadata(ctx context.Context, key legacyKey) {
	if key.legacyMetadata == nil {
		return
	}
	var value any
	if len(key.Metadata) > 0 {
		value = string(key.Metadata)
	}
	// Preserve a concurrent write to metadata, including a rotation through personal key management.
	_, _ = s.db.ExecContext(ctx, `UPDATE "apikey" SET "metadata" = ? WHERE "id" = ? AND `+s.textEquals(`"metadata"`), value, key.ID, string(key.legacyMetadata))
}

func (s *Service) deleteLegacyKey(r *http.Request, owner string, input legacyKeyInput) (any, error) {
	result, err := s.db.ExecContext(r.Context(), `DELETE FROM "apikey" WHERE `+legacyKeyOwner, input.id, owner)
	if err != nil {
		return nil, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	if rows == 0 {
		return nil, legacyKeyNotFound
	}
	protocolIdentity(r, owner, input.id)
	return struct {
		Success bool `json:"success"`
	}{true}, nil
}

func (s *Service) deleteExpiredLegacyKeys(ctx context.Context, now time.Time) {
	date := s.legacyKeyDate(&timestamp{now})
	if s.postgres || s.mysql || s.oracle {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM "apikey" WHERE "expires_at" < ?`, date)
		return
	}
	_, _ = s.db.ExecContext(ctx, `DELETE FROM "apikey" WHERE "expires_at" IS NOT NULL AND julianday("expires_at") < julianday(?)`, date)
}
