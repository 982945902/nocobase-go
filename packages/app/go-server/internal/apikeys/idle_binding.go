package apikeys

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"

	"nocobase.local/server/internal/database"
)

var (
	errIdleInvocation = errors.New("invalid API key idle invocation")
	errIdleStorage    = errors.New("API key idle storage operation failed")
)

// IdleCall exposes the queries used by the API key idle job. The host must gate it to that job's invocation.
func (s *Service) IdleCall(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
	if s == nil || s.db == nil || !database.IsPostgres(s.db) {
		return nil, errIdleStorage
	}
	var result any
	var err error
	switch method {
	case "apiKeys.idle.selectKeys":
		if !decodeIdlePayload(payload, &struct{}{}) {
			return nil, errIdleInvocation
		}
		result, err = s.selectIdleKeys(ctx)
	case "apiKeys.idle.selectSystemKeys":
		if !decodeIdlePayload(payload, &struct{}{}) {
			return nil, errIdleInvocation
		}
		result, err = s.selectIdleSystemKeys(ctx)
	case "apiKeys.idle.updateKey":
		var input idleKeyUpdate
		if !decodeIdlePayload(payload, &input) || !input.Key.valid() || !input.valid() {
			return nil, errIdleInvocation
		}
		result, err = s.updateIdleKey(ctx, input)
	case "apiKeys.idle.remindSystemKey":
		var input struct {
			IdentityID string     `json:"identityId"`
			RemindedAt *time.Time `json:"remindedAt"`
		}
		if !decodeIdlePayload(payload, &input) || input.IdentityID == "" || input.RemindedAt == nil {
			return nil, errIdleInvocation
		}
		result, err = idleUpdatedCount(s.db.ExecContext(ctx, `UPDATE "api_key_system_keys" SET "reminded_at"=? WHERE "identity_id"=?`, *input.RemindedAt, input.IdentityID))
	case "apiKeys.idle.disableIfIdle":
		var input struct {
			IdentityID string          `json:"identityId"`
			Key        idleKeySnapshot `json:"key"`
			Days       float64         `json:"days"`
			Now        *time.Time      `json:"now"`
		}
		if !decodeIdlePayload(payload, &input) || input.IdentityID == "" || !input.Key.valid() || input.Days <= 0 || input.Now == nil {
			return nil, errIdleInvocation
		}
		result, err = s.disableSystemKeyIfIdle(ctx, input.IdentityID, input.Key, input.Days, *input.Now)
	case "apiKeys.idle.deliverNotices":
		var input struct {
			NoticeID *string `json:"noticeId"`
		}
		if !decodeIdlePayload(payload, &input) {
			return nil, errIdleInvocation
		}
		// With no manager registered, upstream leaves all notices and attempts intact.
		return json.RawMessage("0"), nil
	default:
		return nil, errIdleInvocation
	}
	if err != nil {
		if err == errIdleInvocation {
			return nil, errIdleInvocation
		}
		// Driver errors may contain row values or connection details.
		return nil, errIdleStorage
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return nil, errIdleStorage
	}
	return encoded, nil
}

func decodeIdlePayload(payload json.RawMessage, dest any) bool {
	payload = bytes.TrimSpace(payload)
	if len(payload) == 0 || payload[0] != '{' {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	return decoder.Decode(dest) == nil && decoder.Decode(new(any)) == io.EOF
}

type idleKeySnapshot struct {
	ID          string          `json:"id"`
	CreatedAt   *time.Time      `json:"createdAt"`
	LastRequest json.RawMessage `json:"lastRequest"`
	last        *time.Time
}

func (key *idleKeySnapshot) valid() bool {
	return key.ID != "" && key.CreatedAt != nil && json.Unmarshal(key.LastRequest, &key.last) == nil
}

const idleKeyMatch = `k."id"=? AND k."config_id"='default' AND k."enabled"=true
	AND k."created_at"=? AND k."last_request" IS NOT DISTINCT FROM ?`

const idleKeyIsSystem = `EXISTS (SELECT 1 FROM "api_key_system_keys" s WHERE s."key_id"=k."id")`

type idleMetadata struct {
	Days      json.RawMessage `json:"idleDisableDays,omitempty"`
	Reminder  json.RawMessage `json:"idleRemindedAt,omitempty"`
	Expiry    json.RawMessage `json:"expiryRemindedFor,omitempty"`
}

// API key metadata can be stored as an object or as a JSON-encoded string.
func idleObject(raw sql.NullString) (map[string]json.RawMessage, bool) {
	if !raw.Valid {
		return nil, true
	}
	value := strings.TrimSpace(raw.String)
	for strings.HasPrefix(value, `"`) {
		if json.Unmarshal([]byte(value), &value) != nil {
			return nil, false
		}
		value = strings.TrimSpace(value)
	}
	var object map[string]json.RawMessage
	if json.Unmarshal([]byte(value), &object) != nil {
		return nil, false
	}
	return object, true
}

func projectIdleMetadata(raw sql.NullString) idleMetadata {
	object, _ := idleObject(raw)
	var projected idleMetadata
	if days := object["idleDisableDays"]; idleNumber(days) {
		projected.Days = days
	}
	if value := object["idleRemindedAt"]; idleEpoch(string(value)) || idleTimestamp(value, true) {
		projected.Reminder = value
	}
	if value := object["expiryRemindedFor"]; idleTimestamp(value, false) {
		projected.Expiry = value
	}
	return projected
}

func idleNumber(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	_, err := strconv.ParseFloat(string(raw), 64)
	return err == nil
}

func idleEpoch(value string) bool {
	const maxJSMillis = 8_640_000_000_000_000
	millis, err := strconv.ParseFloat(value, 64)
	return err == nil && millis >= -maxJSMillis && millis <= maxJSMillis
}

func idleTimestamp(raw json.RawMessage, allowDigits bool) bool {
	var value string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &value) != nil {
		return false
	}
	if allowDigits && value != "" && strings.Trim(value, "0123456789") == "" {
		return idleEpoch(value)
	}
	_, err := parseTime(value)
	return err == nil
}

func (s *Service) selectIdleKeys(ctx context.Context) (any, error) {
	type idleRow struct {
		ID          string       `json:"id"`
		Name        *string      `json:"name"`
		ReferenceID string       `json:"referenceId"`
		Enabled     bool         `json:"enabled"`
		CreatedAt   time.Time    `json:"createdAt"`
		ExpiresAt   *time.Time   `json:"expiresAt"`
		LastRequest *time.Time   `json:"lastRequest"`
		Metadata    idleMetadata `json:"metadata"`
	}
	rows, err := s.db.QueryContext(ctx, `SELECT "id","name","reference_id","enabled","created_at","expires_at","last_request","metadata"
		FROM "apikey" WHERE "config_id"='default'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := []idleRow{}
	for rows.Next() {
		var key idleRow
		var raw sql.NullString
		if err := rows.Scan(&key.ID, &key.Name, &key.ReferenceID, &key.Enabled, &key.CreatedAt, &key.ExpiresAt, &key.LastRequest, &raw); err != nil {
			return nil, err
		}
		key.Metadata = projectIdleMetadata(raw)
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

func (s *Service) selectIdleSystemKeys(ctx context.Context) (any, error) {
	type idleSystemRow struct {
		IdentityID string     `json:"identityId"`
		KeyID      string     `json:"keyId"`
		OwnerID    *string    `json:"ownerId"`
		RemindedAt *time.Time `json:"remindedAt"`
	}
	rows, err := s.db.QueryContext(ctx, `SELECT "identity_id","key_id","owner_id","reminded_at" FROM "api_key_system_keys"`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := []idleSystemRow{}
	for rows.Next() {
		var key idleSystemRow
		if err := rows.Scan(&key.IdentityID, &key.KeyID, &key.OwnerID, &key.RemindedAt); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

type idleKeyUpdate struct {
	Key       idleKeySnapshot `json:"key"`
	UpdatedAt *time.Time      `json:"updatedAt"`
	Metadata  *struct {
		Reminder json.RawMessage `json:"idleRemindedAt"`
		Expiry   json.RawMessage `json:"expiryRemindedFor"`
	} `json:"metadata"`
}

func (input idleKeyUpdate) valid() bool {
	if input.UpdatedAt != nil {
		return input.Metadata == nil
	}
	return input.Metadata != nil && (idleTimestamp(input.Metadata.Reminder, false) || idleTimestamp(input.Metadata.Expiry, false))
}

type idleUpdateResult struct {
	UpdatedCount int64 `json:"updatedCount"`
}

func idleUpdatedCount(result sql.Result, err error) (idleUpdateResult, error) {
	if err != nil {
		return idleUpdateResult{}, err
	}
	count, err := result.RowsAffected()
	return idleUpdateResult{UpdatedCount: count}, err
}

func (s *Service) updateIdleKey(ctx context.Context, input idleKeyUpdate) (idleUpdateResult, error) {
	key := input.Key
	if input.UpdatedAt != nil {
		return idleUpdatedCount(s.db.ExecContext(ctx, `UPDATE "apikey" k SET "enabled"=false,"updated_at"=? WHERE `+
			idleKeyMatch+` AND NOT `+idleKeyIsSystem, *input.UpdatedAt, key.ID, *key.CreatedAt, key.last))
	}

	var result idleUpdateResult
	err := s.transact(ctx, func(tx *sql.Tx) error {
		var raw sql.NullString
		var system bool
		err := tx.QueryRowContext(ctx, `SELECT k."metadata",`+idleKeyIsSystem+` FROM "apikey" k WHERE `+idleKeyMatch+` FOR UPDATE OF k`, key.ID, *key.CreatedAt, key.last).Scan(&raw, &system)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}

		// Sweep writes only the personal idle marker or the system expiry marker.
		// The other marker may be an older copy from the sweep's initial read.
		field, value := "idleRemindedAt", input.Metadata.Reminder
		if system {
			field, value = "expiryRemindedFor", input.Metadata.Expiry
		}
		if !idleTimestamp(value, false) {
			return errIdleInvocation
		}
		object, ok := idleObject(raw)
		if !ok {
			return nil
		}
		if object == nil {
			object = make(map[string]json.RawMessage, 1)
		}
		object[field] = value
		encoded, err := json.Marshal(object)
		if err != nil {
			return err
		}
		result, err = idleUpdatedCount(tx.ExecContext(ctx, `UPDATE "apikey" SET "metadata"=? WHERE "id"=?`, string(encoded), key.ID))
		return err
	})
	return result, err
}

func (s *Service) disableSystemKeyIfIdle(ctx context.Context, identityID string, key idleKeySnapshot, days float64, now time.Time) (bool, error) {
	changed := false
	err := s.transact(ctx, func(tx *sql.Tx) error {
		result, err := idleUpdatedCount(tx.ExecContext(ctx, `UPDATE "apikey" k SET "enabled"=false,"updated_at"=? WHERE `+
			idleKeyMatch, now, key.ID, *key.CreatedAt, key.last))
		if err != nil || result.UpdatedCount == 0 {
			return err
		}
		var managedBy sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT "managed_by" FROM "api_key_system_keys" WHERE "identity_id"=? AND "key_id"=?`, identityID, key.ID).Scan(&managedBy); err != nil {
			return err
		}
		if err := s.recordEvent(ctx, tx, identityID, "disable", "", map[string]any{"reason": "idle", "idleDays": days}, now); err != nil {
			return err
		}
		if manager := idleNoticeManager(managedBy); manager != "" {
			if err := s.storeNotice(ctx, tx, identityID, manager, "", "disabled", time.Now()); err != nil {
				return err
			}
		}
		changed = true
		return nil
	})
	return changed, err
}

func idleNoticeManager(raw sql.NullString) string {
	object, _ := idleObject(raw)
	manager := make(map[string]string, 3)
	for _, field := range []string{"kind", "id", "title"} {
		var value *string
		if json.Unmarshal(object[field], &value) != nil || value == nil {
			return ""
		}
		manager[field] = *value
	}
	encoded, _ := json.Marshal(manager)
	return string(encoded)
}
