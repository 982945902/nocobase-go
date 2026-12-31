package apikeys

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"time"

	"nocobase.local/server/internal/apierror"
)

const keyColumns = `k."id", k."name", k."start", k."enabled", k."created_at", k."expires_at", k."last_request", k."reference_id", k."permissions", k."metadata"`

type keyView struct {
	ID          string          `json:"id"`
	Name        *string         `json:"name"`
	Description *string         `json:"description"`
	Start       *string         `json:"start"`
	Enabled     bool            `json:"enabled"`
	CreatedAt   string          `json:"createdAt"`
	ExpiresAt   *string         `json:"expiresAt"`
	LastUsedAt  *string         `json:"lastUsedAt"`
	Scope       any             `json:"scope"`
	Permissions *keyPermissions `json:"permissions"`
}

type keyRow struct {
	keyView
	reference, hash       string
	permissions, metadata sql.NullString
	service               bool
}

func (k *keyRow) fields() []any {
	return []any{&k.ID, &k.Name, &k.Start, &k.Enabled, &k.CreatedAt, &k.ExpiresAt, &k.LastUsedAt, &k.reference, &k.permissions, &k.metadata}
}

func (k keyRow) view() keyView {
	result := k.keyView
	var metadata struct {
		Description *string `json:"description"`
	}
	if k.metadata.Valid && readJSON(k.metadata.String, &metadata) == nil {
		result.Description = metadata.Description
	}
	result.Permissions = decodePermissions(k.permissions)
	if result.Permissions != nil {
		result.Scope = map[string]any{"groups": map[string]any{}}
		var stored storedScope
		if readJSON(k.permissions.String, &stored) == nil && len(stored.Legacy) != 0 {
			result.Scope = stored.Legacy
		}
	}
	return result
}

func noKey() error { return failure(apierror.NotFoundStatus, "KEY_NOT_FOUND", "API key not found.") }
func noSystemKey() error {
	return failure(apierror.NotFoundStatus, "SYSTEM_KEY_NOT_FOUND", "System key not found.")
}

func lookupKey(ctx context.Context, db queryer, owner, keyID string) (keyRow, error) {
	var key keyRow
	err := db.QueryRowContext(ctx, `SELECT `+keyColumns+`, k."key" FROM "apikey" k
  WHERE k."id" = ? AND k."reference_id" = ? AND k."config_id" = 'default'`, keyID, owner).Scan(append(key.fields(), &key.hash)...)
	if errors.Is(err, sql.ErrNoRows) {
		return key, noKey()
	}
	return key, err
}

func randomHex(size int) (string, error) {
	bytes := make([]byte, size)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return hex.EncodeToString(bytes), nil
}

func keyMetadata(old sql.NullString, description *string, changeDescription bool, idleDays int, rotating bool) (any, error) {
	metadata := map[string]any{}
	if old.Valid {
		if err := readJSON(old.String, &metadata); err != nil {
			return nil, err
		}
		if metadata == nil {
			metadata = map[string]any{}
		}
	}
	if changeDescription {
		delete(metadata, "description")
		if description != nil && *description != "" {
			metadata["description"] = *description
		}
	}
	if rotating {
		delete(metadata, "idleRemindedAt")
		delete(metadata, "idleDisableDays")
		if idleDays > 0 {
			metadata["idleDisableDays"] = idleDays
		}
	}
	if len(metadata) == 0 {
		return nil, nil
	}
	raw, err := json.Marshal(metadata)
	return string(raw), err
}

func (s *Service) expiration(now time.Time, days int) any {
	if days == 0 {
		return nil
	}
	return s.dateValue(now.AddDate(0, 0, days))
}

func (s *Service) issue(ctx context.Context, tx *sql.Tx, now time.Time, owner, name string, description *string, scope *keyPermissions, days, idleDays int) (string, string, error) {
	id, err := randomHex(16)
	if err != nil {
		return "", "", err
	}
	secret, err := randomHex(32)
	if err != nil {
		return "", "", err
	}
	permissions, err := encodedPermissions(scope)
	if err != nil {
		return "", "", err
	}
	metadata, err := keyMetadata(sql.NullString{}, description, true, idleDays, true)
	if err != nil {
		return "", "", err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO "apikey"
  ("id","config_id","name","start","key","reference_id","enabled","rate_limit_enabled","created_at","updated_at","expires_at","permissions","metadata")
  VALUES (?, 'default', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, name, secret[:6], keyHash(secret), owner, s.boolValue(true), s.boolValue(false), s.dateValue(now), s.dateValue(now), s.expiration(now, days), permissions, metadata)
	return id, secret, err
}

func (s *Service) rotate(ctx context.Context, tx *sql.Tx, now time.Time, key keyRow, maxDays, idleDays int) (string, error) {
	days := 0
	if key.ExpiresAt != nil {
		created, err := parseTime(key.CreatedAt)
		if err != nil {
			return "", err
		}
		expires, err := parseTime(*key.ExpiresAt)
		if err != nil {
			return "", err
		}
		days = max(1, int(math.Round(expires.Sub(created).Hours()/24)))
	}
	if maxDays > 0 && (days == 0 || days > maxDays) {
		days = maxDays
	}
	secret, err := randomHex(32)
	if err != nil {
		return "", err
	}
	start := secret[:6]
	metadata, err := keyMetadata(key.metadata, nil, false, idleDays, true)
	if err != nil {
		return "", err
	}
	result, err := tx.ExecContext(ctx, `UPDATE "apikey" SET "key"=?, "start"=?, "prefix"=NULL, "expires_at"=?, "created_at"=?, "updated_at"=?, "metadata"=?
  WHERE "id"=? AND `+s.digestMatch(`"key"`), keyHash(secret), start, s.expiration(now, days), s.dateValue(now), s.dateValue(now), metadata, key.ID, key.hash)
	if err != nil {
		return "", err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return "", err
	}
	if count != 1 {
		return "", failure(apierror.Aborted, "KEY_CHANGED", "The API key changed during rotation.")
	}
	return secret, nil
}

func (s *Service) transact(ctx context.Context, work func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := work(tx); err != nil {
		return err
	}
	return tx.Commit()
}
