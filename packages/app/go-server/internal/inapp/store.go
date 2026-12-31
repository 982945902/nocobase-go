// Package inapp implements persistent, per-user notification inboxes.
package inapp

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	goora "github.com/sijms/go-ora/v2"
	"github.com/sijms/go-ora/v2/network"

	"nocobase.local/server/internal/database"
)

const (
	RealtimeTopic   = "notifications:in-app"
	timestampLayout = "2006-01-02T15:04:05.000Z"
	itemColumns     = `"id", "delivery_id", "notification_id", "user_id", "title", "body", "target", "kind", "category", "source_type", "source_id", "read_at", "created_at", "updated_at"`
)

// ErrRecipientNotFound is a permanent delivery failure for a missing or deleted user.
var ErrRecipientNotFound = errors.New("In-app notification recipient does not exist.")

// ChangeEvent is published only to the recipient and after the write commits.
type ChangeEvent struct {
	Kind        string `json:"kind"`
	Change      string `json:"change"`
	UnreadCount *int   `json:"unreadCount,omitempty"`
}

type Store struct {
	db      *sql.DB
	publish func(context.Context, string, ChangeEvent) error
}

// NewStore uses the application's migrated database. The optional publisher
// must deliver only to the user ID supplied with the event.
func NewStore(db *sql.DB, publish func(context.Context, string, ChangeEvent) error) *Store {
	return &Store{db: db, publish: publish}
}

type Item struct {
	ID             string  `json:"id"`
	DeliveryID     string  `json:"deliveryId"`
	NotificationID string  `json:"notificationId"`
	UserID         string  `json:"userId"`
	Title          *string `json:"title"`
	Body           string  `json:"body"`
	Target         *Target `json:"target,omitempty"`
	Kind           string  `json:"kind,omitempty"`
	Category       string  `json:"category,omitempty"`
	SourceType     string  `json:"sourceType,omitempty"`
	SourceID       string  `json:"sourceId,omitempty"`
	ReadAt         *string `json:"readAt,omitempty"`
	CreatedAt      string  `json:"createdAt"`
	UpdatedAt      string  `json:"updatedAt"`
}

// Delivery is one prepared notification addressed to one application user.
// A zero CreatedAt uses the current time.
type Delivery struct {
	DeliveryID     string
	NotificationID string
	UserID         string
	Title          *string
	Body           string
	Target         *Target
	Kind           string
	Category       string
	SourceType     string
	SourceID       string
	CreatedAt      time.Time
}

// Send validates a prepared delivery and verifies that its recipient still exists.
func (s *Store) Send(ctx context.Context, input Delivery) (Item, error) {
	return s.commitDelivery(ctx, input, s.SendTx)
}

// SendTx creates the inbox item in the caller's transaction. Call PublishCreated
// after that transaction commits.
func (s *Store) SendTx(ctx context.Context, tx *sql.Tx, input Delivery) (Item, error) {
	if err := validateDelivery(input); err != nil {
		return Item{}, err
	}
	var exists int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM "user" WHERE "id" = ? AND "deleted_at" IS NULL`, input.UserID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return Item{}, ErrRecipientNotFound
	}
	if err != nil {
		return Item{}, err
	}
	return s.deliverTx(ctx, tx, input)
}

// Deliver stores a prepared delivery. Retrying the same delivery for the same
// user returns the original item, including its current read state.
func (s *Store) Deliver(ctx context.Context, input Delivery) (Item, error) {
	return s.commitDelivery(ctx, input, s.deliverTx)
}

func (s *Store) commitDelivery(ctx context.Context, input Delivery, deliver func(context.Context, *sql.Tx, Delivery) (Item, error)) (Item, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Item{}, err
	}
	defer tx.Rollback()
	item, err := deliver(ctx, tx, input)
	if err != nil {
		return Item{}, err
	}
	if err := tx.Commit(); err != nil {
		return Item{}, err
	}
	s.PublishCreated(ctx, input.UserID)
	return item, nil
}

// PublishCreated tells the recipient to refresh their inbox after a commit.
func (s *Store) PublishCreated(ctx context.Context, userID string) {
	s.publishChange(ctx, userID, "created", nil)
}

func (s *Store) deliverTx(ctx context.Context, tx *sql.Tx, input Delivery) (Item, error) {
	if input.DeliveryID == "" || input.NotificationID == "" || input.UserID == "" {
		return Item{}, errors.New("in-app delivery requires delivery, notification, and user IDs")
	}
	target, err := normalizeTarget(input.Target)
	if err != nil {
		return Item{}, err
	}
	var targetJSON any
	if target != nil {
		encoded, err := json.Marshal(target)
		if err != nil {
			return Item{}, err
		}
		targetJSON = string(encoded)
	}
	createdAt := input.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	instant := s.timestampArg(createdAt)
	query := `INSERT INTO "notification_in_app_items"
		("id", "delivery_id", "notification_id", "user_id", "title", "body", "target", "kind", "category", "source_type", "source_id", "created_at", "updated_at")
		VALUES (?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, ?)`
	isMySQL, isOracle := database.IsMySQL(s.db), database.IsOracle(s.db)
	var body any = input.Body
	if isOracle {
		body = goora.Clob{String: input.Body, Valid: true}
	}
	args := []any{uuid.NewString(), input.DeliveryID, input.NotificationID, input.UserID, input.Title, body, targetJSON,
		input.Kind, input.Category, input.SourceType, input.SourceID, instant, instant}
	var item Item
	switch {
	case isOracle:
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			var duplicate *network.OracleError
			if !errors.As(err, &duplicate) || duplicate.ErrCode != 1 {
				return Item{}, err
			}
		}
	case isMySQL:
		if _, err := tx.ExecContext(ctx, query+` ON DUPLICATE KEY UPDATE "id" = "id"`, args...); err != nil {
			return Item{}, err
		}
	default:
		item, err = s.scanItem(tx.QueryRowContext(ctx, query+` ON CONFLICT("delivery_id") DO NOTHING RETURNING `+itemColumns, args...))
	}
	if isMySQL || isOracle || errors.Is(err, sql.ErrNoRows) {
		item, err = s.scanItem(tx.QueryRowContext(ctx, `SELECT `+itemColumns+` FROM "notification_in_app_items" WHERE "delivery_id" = ? AND "user_id" = ?`, input.DeliveryID, input.UserID))
		if errors.Is(err, sql.ErrNoRows) {
			return Item{}, errors.New("in-app delivery ID belongs to a different recipient")
		}
	}
	return item, err
}

type Cursor struct {
	CreatedAt string `json:"createdAt"`
	ID        string `json:"id"`
}

type ListOptions struct {
	UnreadOnly bool
	Category   string
	Limit      int
	Before     *Cursor
}

func (s *Store) List(ctx context.Context, userID string, options ListOptions) ([]Item, error) {
	query := `SELECT ` + itemColumns + ` FROM "notification_in_app_items" WHERE "user_id" = ?`
	args := []any{userID}
	if options.UnreadOnly {
		query += ` AND "read_at" IS NULL`
	}
	if options.Category != "" {
		query += ` AND "category" = ?`
		args = append(args, options.Category)
	}
	createdKey := `"created_at"`
	if database.IsPostgres(s.db) {
		// Cursor timestamps use millisecond precision, including for existing rows.
		createdKey = `date_trunc('milliseconds', "created_at")`
	}
	isOracle := database.IsOracle(s.db)
	if options.Before != nil {
		var before any = options.Before.CreatedAt
		if database.IsPostgres(s.db) || database.IsMySQL(s.db) || isOracle {
			instant, err := time.Parse(timestampLayout, options.Before.CreatedAt)
			if err != nil {
				return nil, err
			}
			before = instant
		}
		if isOracle {
			query += ` AND ("created_at" < ? OR ("created_at" = ? AND "id" < ?))`
			args = append(args, before, before, options.Before.ID)
		} else {
			query += ` AND (` + createdKey + `, "id") < (?, ?)`
			args = append(args, before, options.Before.ID)
		}
	}
	limit := options.Limit
	if limit <= 0 {
		limit = 25
	}
	query += ` ORDER BY ` + createdKey + ` DESC, "id" DESC`
	if isOracle {
		query += ` FETCH FIRST ? ROWS ONLY`
	} else {
		query += ` LIMIT ?`
	}
	rows, err := s.db.QueryContext(ctx, query, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Item{}
	for rows.Next() {
		item, err := s.scanItem(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Store) CountUnread(ctx context.Context, userID string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM "notification_in_app_items" WHERE "user_id" = ? AND "read_at" IS NULL`, userID).Scan(&count)
	return count, err
}

type CategoryCount struct {
	Category *string `json:"category,omitempty"`
	Count    int     `json:"count"`
}

func (s *Store) CountUnreadByCategory(ctx context.Context, userID string) ([]CategoryCount, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT "category", count(*) FROM "notification_in_app_items" WHERE "user_id" = ? AND "read_at" IS NULL GROUP BY "category" ORDER BY CASE WHEN "category" IS NULL THEN 0 ELSE 1 END, "category"`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := []CategoryCount{}
	for rows.Next() {
		var count CategoryCount
		if err := rows.Scan(&count.Category, &count.Count); err != nil {
			return nil, err
		}
		counts = append(counts, count)
	}
	return counts, rows.Err()
}

// SetRead updates an item owned by userID or returns sql.ErrNoRows.
func (s *Store) SetRead(ctx context.Context, userID, id string, read bool) (Item, error) {
	now := s.timestampArg(time.Now())
	var readAt any
	change := "unread"
	if read {
		readAt = now
		change = "read"
	}
	query := `UPDATE "notification_in_app_items" SET "read_at" = ?, "updated_at" = ? WHERE "user_id" = ? AND "id" = ?`
	var item Item
	var err error
	if database.IsMySQL(s.db) || database.IsOracle(s.db) {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return Item{}, err
		}
		defer tx.Rollback()
		if _, err = tx.ExecContext(ctx, query, readAt, now, userID, id); err != nil {
			return Item{}, err
		}
		item, err = s.scanItem(tx.QueryRowContext(ctx, `SELECT `+itemColumns+` FROM "notification_in_app_items" WHERE "user_id" = ? AND "id" = ?`, userID, id))
		if err != nil {
			return Item{}, err
		}
		if err = tx.Commit(); err != nil {
			return Item{}, err
		}
	} else {
		item, err = s.scanItem(s.db.QueryRowContext(ctx, query+` RETURNING `+itemColumns, readAt, now, userID, id))
	}
	if err == nil {
		s.publishChange(ctx, userID, change, nil)
	}
	return item, err
}

// Delete removes an item owned by userID or returns sql.ErrNoRows.
func (s *Store) Delete(ctx context.Context, userID, id string) error {
	result, err := s.db.ExecContext(ctx, `DELETE FROM "notification_in_app_items" WHERE "user_id" = ? AND "id" = ?`, userID, id)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return sql.ErrNoRows
	}
	s.publishChange(ctx, userID, "deleted", nil)
	return nil
}

func (s *Store) MarkAllRead(ctx context.Context, userID string) (int64, error) {
	now := s.timestampArg(time.Now())
	result, err := s.db.ExecContext(ctx, `UPDATE "notification_in_app_items" SET "read_at" = ?, "updated_at" = ? WHERE "user_id" = ? AND "read_at" IS NULL`, now, now, userID)
	if err != nil {
		return 0, err
	}
	count, err := result.RowsAffected()
	if err == nil && count > 0 {
		zero := 0
		s.publishChange(ctx, userID, "read-all", &zero)
	}
	return count, err
}

func (s *Store) publishChange(ctx context.Context, userID, change string, count *int) {
	if s.publish == nil {
		return
	}
	if count == nil {
		unread, err := s.CountUnread(ctx, userID)
		if err == nil {
			count = &unread
		} else {
			slog.ErrorContext(ctx, "Failed to count unread in-app notifications for a realtime event", "err", err)
		}
	}
	if err := s.publish(ctx, userID, ChangeEvent{Kind: "inbox.changed", Change: change, UnreadCount: count}); err != nil {
		slog.ErrorContext(ctx, "Failed to publish in-app notification realtime event", "err", err)
	}
}

func (s *Store) timestampArg(instant time.Time) any {
	instant = instant.UTC()
	if database.IsPostgres(s.db) || database.IsMySQL(s.db) || database.IsOracle(s.db) {
		return instant.Truncate(time.Millisecond)
	}
	return instant.Format(timestampLayout)
}

func (s *Store) scanItem(row interface{ Scan(...any) error }) (Item, error) {
	var item Item
	var target []byte
	var kind, category, sourceType, sourceID sql.NullString
	var readTime sql.NullTime
	var createdTime, updatedTime time.Time
	var readAt, createdAt, updatedAt any = &item.ReadAt, &item.CreatedAt, &item.UpdatedAt
	nativeTime := database.IsPostgres(s.db) || database.IsMySQL(s.db) || database.IsOracle(s.db)
	if nativeTime {
		readAt, createdAt, updatedAt = &readTime, &createdTime, &updatedTime
	}
	err := row.Scan(&item.ID, &item.DeliveryID, &item.NotificationID, &item.UserID, &item.Title, &item.Body, &target,
		&kind, &category, &sourceType, &sourceID, readAt, createdAt, updatedAt)
	if err != nil {
		return Item{}, err
	}
	if nativeTime {
		if readTime.Valid {
			formatted := readTime.Time.UTC().Format(timestampLayout)
			item.ReadAt = &formatted
		}
		item.CreatedAt = createdTime.UTC().Format(timestampLayout)
		item.UpdatedAt = updatedTime.UTC().Format(timestampLayout)
	}
	item.Kind, item.Category, item.SourceType, item.SourceID = kind.String, category.String, sourceType.String, sourceID.String
	if len(target) > 0 {
		var decoded *Target
		if err := json.Unmarshal(target, &decoded); err != nil {
			return Item{}, fmt.Errorf("decode in-app notification target: %w", err)
		}
		item.Target, err = normalizeTarget(decoded)
		if err != nil {
			return Item{}, err
		}
	}
	return item, nil
}
