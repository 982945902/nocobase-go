package webpush

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/google/uuid"
	goora "github.com/sijms/go-ora/v2"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/database"
)

const defaultMaxDevices = 20

var (
	pushPublicKey = regexp.MustCompile(`^[A-Za-z0-9_-]{87}$`)
	pushAuthKey   = regexp.MustCompile(`^[A-Za-z0-9_-]{22}$`)
	uuidPattern   = regexp.MustCompile(`(?i)^(?:[a-f0-9]{8}-[a-f0-9]{4}-[1-8][a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}|00000000-0000-0000-0000-000000000000|ffffffff-ffff-ffff-ffff-ffffffffffff)$`)
)

type device struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Locale    string `json:"locale"`
	Enabled   bool   `json:"enabled"`
	CreatedAt string `json:"createdAt"`
	UpdatedAt string `json:"updatedAt"`
}

type subscription struct {
	Endpoint string `json:"endpoint"`
	Keys     struct {
		P256DH string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
	ServerKey string `json:"serverKey,omitempty"`
}

type saveInput struct {
	Name         string `json:"name"`
	Locale       string `json:"locale"`
	Replaces     string `json:"replaces,omitempty"`
	Subscription struct {
		Endpoint       string   `json:"endpoint"`
		ExpirationTime *float64 `json:"expirationTime"`
		Keys           struct {
			P256DH string `json:"p256dh"`
			Auth   string `json:"auth"`
		} `json:"keys"`
	} `json:"subscription"`
}

type subscriptionRow struct {
	device
	userID, endpointHash, sealed string
}

const columns = `"id", "name", "locale", "enabled", "created_at", "updated_at", "user_id", "endpoint_hash", "subscription_sealed"`
const table = `"web_push_subscriptions"`
const deviceByOwner = `SELECT ` + columns + ` FROM ` + table + ` WHERE "user_id" = ? AND "id" = ?`
const timestampLayout = "2006-01-02T15:04:05.000Z"

type scanner interface{ Scan(...any) error }

type queryRower interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func scanSubscription(scanner scanner) (subscriptionRow, error) {
	var row subscriptionRow
	var createdAt, updatedAt any
	err := scanner.Scan(&row.ID, &row.Name, &row.Locale, &row.Enabled, &createdAt, &updatedAt, &row.userID, &row.endpointHash, &row.sealed)
	if err != nil {
		return row, err
	}
	row.CreatedAt = timestamp(createdAt)
	row.UpdatedAt = timestamp(updatedAt)
	return row, nil
}

func timestamp(value any) string {
	switch value := value.(type) {
	case time.Time:
		return value.UTC().Format(timestampLayout)
	case string:
		return value
	case []byte:
		return string(value)
	default:
		return ""
	}
}

func endpointURL(value string) (*url.URL, error) {
	endpoint, err := url.Parse(value)
	if err != nil || !strings.EqualFold(endpoint.Scheme, "https") || endpoint.User != nil || strings.Contains(value, "#") {
		return nil, pushError("endpoint")
	}
	host := strings.ToLower(endpoint.Hostname())
	if port := endpoint.Port(); port != "" && port != "443" {
		return nil, pushError("endpoint")
	}
	switch {
	case host == "fcm.googleapis.com", host == "updates.push.services.mozilla.com", strings.HasSuffix(host, ".push.apple.com"), strings.HasSuffix(host, ".notify.windows.com"):
	default:
		return nil, pushError("endpoint")
	}
	endpoint.Scheme, endpoint.Host = "https", host
	if endpoint.Path == "" {
		endpoint.Path = "/"
	}
	return endpoint, nil
}

func getDevice(ctx context.Context, db queryRower, userID, id string) (subscriptionRow, error) {
	row, err := scanSubscription(db.QueryRowContext(ctx, deviceByOwner, userID, id))
	if errors.Is(err, sql.ErrNoRows) {
		return row, pushError("missing")
	}
	return row, err
}

func (s *Service) list(ctx context.Context, userID string) ([]device, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+columns+` FROM `+table+` WHERE "user_id" = ? ORDER BY "created_at", "id"`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	devices := make([]device, 0)
	for rows.Next() {
		row, err := scanSubscription(rows)
		if err != nil {
			return nil, err
		}
		devices = append(devices, row.device)
	}
	return devices, rows.Err()
}

func utf16Length(value string) int {
	length := 0
	for _, r := range value {
		length += utf16.RuneLen(r)
	}
	return length
}

func (i *saveInput) validate() error {
	i.Name = strings.TrimSpace(i.Name)
	i.Locale = strings.TrimSpace(i.Locale)
	var issues []apierror.InputIssue
	for _, field := range []struct{ name, value string }{{"name", i.Name}, {"locale", i.Locale}} {
		if length := utf16Length(field.value); length == 0 || length > 100 {
			issues = append(issues, apierror.InputIssue{Path: []any{field.name}, Message: "Expected a string of 1 to 100 characters."})
		}
	}
	if i.Replaces != "" && !uuidPattern.MatchString(i.Replaces) {
		issues = append(issues, apierror.InputIssue{Path: []any{"replaces"}, Message: "Invalid UUID."})
	}
	endpoint, err := url.Parse(i.Subscription.Endpoint)
	if err != nil || endpoint.Scheme == "" || utf16Length(i.Subscription.Endpoint) > 4096 {
		issues = append(issues, apierror.InputIssue{Path: []any{"subscription", "endpoint"}, Message: "Invalid URL."})
	}
	if i.Subscription.ExpirationTime != nil && *i.Subscription.ExpirationTime < 0 {
		issues = append(issues, apierror.InputIssue{Path: []any{"subscription", "expirationTime"}, Message: "Expected a nonnegative number."})
	}
	for _, field := range []struct {
		name, value string
		pattern     *regexp.Regexp
	}{{"p256dh", i.Subscription.Keys.P256DH, pushPublicKey}, {"auth", i.Subscription.Keys.Auth, pushAuthKey}} {
		if !field.pattern.MatchString(field.value) {
			issues = append(issues, apierror.InputIssue{Path: []any{"subscription", "keys", field.name}, Message: "Invalid subscription key."})
		}
	}
	if len(issues) != 0 {
		return apierror.InvalidInput(issues)
	}
	return nil
}

func (s *Service) save(ctx context.Context, userID string, input saveInput, publicKey string, limit int) (device, error) {
	endpoint, err := endpointURL(input.Subscription.Endpoint)
	if err != nil {
		return device{}, err
	}
	sub := subscription{Endpoint: endpoint.String(), Keys: input.Subscription.Keys, ServerKey: publicKey}
	digest := sha256.Sum256([]byte(sub.Endpoint))
	hash := hex.EncodeToString(digest[:])
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return device{}, err
	}
	defer tx.Rollback()
	// Serialize subscription saves and their count/ownership decisions across application instances.
	var rowLock string
	if database.IsMySQL(s.db) || database.IsOracle(s.db) {
		// The stock metadata singleton provides a transaction-scoped lock even when no devices exist.
		var id string
		if err := tx.QueryRowContext(ctx, `SELECT "id" FROM "config_meta" WHERE "id" = 'store' FOR UPDATE`).Scan(&id); err != nil {
			return device{}, err
		}
		rowLock = ` FOR UPDATE`
	} else {
		lock := `UPDATE ` + table + ` SET "enabled" = "enabled" WHERE 1 = 0`
		if database.IsPostgres(s.db) {
			lock = `LOCK TABLE ` + table + ` IN SHARE ROW EXCLUSIVE MODE`
		}
		if _, err := tx.ExecContext(ctx, lock); err != nil {
			return device{}, err
		}
	}
	var target subscriptionRow
	if input.Replaces != "" {
		target, err = scanSubscription(tx.QueryRowContext(ctx, deviceByOwner+rowLock, userID, input.Replaces))
		if errors.Is(err, sql.ErrNoRows) {
			err = pushError("missing")
		}
		if err != nil {
			return device{}, err
		}
	}
	holder, err := scanSubscription(tx.QueryRowContext(ctx, `SELECT `+columns+` FROM `+table+` WHERE "endpoint_hash" = ?`+rowLock, hash))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return device{}, err
	}
	if holder.ID != "" && holder.userID != userID {
		return device{}, pushError("owned")
	}
	if holder.ID != "" && holder.ID != target.ID {
		if target.ID != "" {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE "id" = ?`, target.ID); err != nil {
				return device{}, err
			}
		}
		target = holder
		target.Name = input.Name
	}
	var query string
	var args []any
	now := time.Now().UTC().Truncate(time.Millisecond)
	target.Locale = input.Locale
	target.UpdatedAt = now.Format(timestampLayout)
	if target.ID == "" {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM `+table+` WHERE "user_id" = ?`, userID).Scan(&count); err != nil {
			return device{}, err
		}
		if count >= limit {
			return device{}, pushError("device_limit_reached")
		}
		target.ID, target.Name, target.Enabled, target.CreatedAt = uuid.NewString(), input.Name, true, target.UpdatedAt
		sealed, err := s.sealSubscription(target.ID, userID, sub)
		if err != nil {
			return device{}, err
		}
		query = `INSERT INTO ` + table + ` ("id", "user_id", "endpoint_hash", "subscription_sealed", "name", "locale", "enabled", "created_at", "updated_at") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`
		args = []any{target.ID, userID, hash, s.sealedArg(sealed), target.Name, target.Locale, s.enabledArg(target.Enabled), s.dbTime(now), s.dbTime(now)}
	} else {
		sealed, err := s.sealSubscription(target.ID, userID, sub)
		if err != nil {
			return device{}, err
		}
		query = `UPDATE ` + table + ` SET "endpoint_hash" = ?, "subscription_sealed" = ?, "name" = ?, "locale" = ?, "updated_at" = ? WHERE "id" = ?`
		args = []any{hash, s.sealedArg(sealed), target.Name, target.Locale, s.dbTime(now), target.ID}
	}
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return device{}, err
	}
	return target.device, tx.Commit()
}

func (s *Service) sealedArg(value string) any {
	if database.IsOracle(s.db) {
		return goora.Clob{String: value, Valid: true}
	}
	return value
}

func (s *Service) enabledArg(value bool) any {
	if database.IsOracle(s.db) {
		if value {
			return 1
		}
		return 0
	}
	return value
}

func (s *Service) dbTime(value time.Time) any {
	if database.IsPostgres(s.db) || database.IsMySQL(s.db) || database.IsOracle(s.db) {
		return value
	}
	return value.Format(timestampLayout)
}

func (s *Service) update(ctx context.Context, userID, id string, enabled bool) (device, error) {
	query := `UPDATE ` + table + ` SET "enabled" = ?, "updated_at" = ? WHERE "user_id" = ? AND "id" = ?`
	now := s.dbTime(time.Now().UTC().Truncate(time.Millisecond))
	if database.IsMySQL(s.db) || database.IsOracle(s.db) {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return device{}, err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, query, s.enabledArg(enabled), now, userID, id); err != nil {
			return device{}, err
		}
		row, err := getDevice(ctx, tx, userID, id)
		if err != nil {
			return device{}, err
		}
		return row.device, tx.Commit()
	}
	row, err := scanSubscription(s.db.QueryRowContext(ctx, query+` RETURNING `+columns, enabled, now, userID, id))
	if errors.Is(err, sql.ErrNoRows) {
		err = pushError("missing")
	}
	return row.device, err
}

func (s *Service) remove(ctx context.Context, userID, id string) error {
	result, err := s.db.ExecContext(ctx, `DELETE FROM `+table+` WHERE "user_id" = ? AND "id" = ?`, userID, id)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count == 0 {
		return pushError("missing")
	}
	return err
}
