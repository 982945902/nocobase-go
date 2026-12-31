package messagebroker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/go-sql-driver/mysql"
)

// Process runs a handler once per subscription and message ID within inbox
// retention. Only writes using the supplied transaction share its commit.
// It returns true when the inbox already contains the message.
func (b *Broker) Process(ctx context.Context, subscription, messageID string, handler func(*sql.Tx) error) (bool, error) {
	if subscription == "" || messageID == "" || handler == nil {
		return false, errors.New("message broker inbox requires a subscription, message ID and handler")
	}
	tx, err := b.begin(ctx)
	if err != nil {
		return false, err
	}
	b.Track(tx)
	committed := false
	defer func() { tx.Rollback(); b.Finish(tx, committed) }()
	inserted, err := b.claimInbox(ctx, tx, subscription, messageID)
	if err != nil {
		return false, err
	}
	if !inserted {
		return true, nil
	}
	if err := handler(tx); err != nil {
		return false, err
	}
	err = tx.Commit()
	committed = err == nil
	return false, err
}

func (b *Broker) claimInbox(ctx context.Context, tx *sql.Tx, subscription, messageID string) (bool, error) {
	if b.store != nil {
		return b.store.Claim(ctx, tx, subscription, messageID)
	}
	query := `INSERT INTO "message_broker_inbox" ("subscription", "message_id", "processed_at") VALUES (?, ?, ?)`
	if !b.mysql && !b.oracle {
		query += ` ON CONFLICT ("subscription", "message_id") DO NOTHING`
	}
	result, err := tx.ExecContext(ctx, query, subscription, messageID, time.Now().UnixMilli())
	if err != nil {
		var duplicate *mysql.MySQLError
		if b.mysql && errors.As(err, &duplicate) && duplicate.Number == 1062 || b.oracle && oracleDuplicate(err) {
			return false, nil
		}
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

// ConsumeOne consumes the next business message for this durable subscription and
// publisher. Independent subscriptions each receive their own copy. On handler
// error, the cursor, inbox claim and business writes all roll back, leaving the
// same message available to retry. The caller schedules retries and empty polls.
// The bool reports whether the cursor advanced, including over a duplicate.
func (b *Broker) ConsumeOne(ctx context.Context, subscription, publisher string, handler func(Message, *sql.Tx) error) (bool, error) {
	if subscription == "" || publisher == "" || handler == nil {
		return false, errors.New("message broker consumption requires a subscription, publisher and handler")
	}
	if b.postgres {
		return b.consumeSubscription(ctx, subscription, publisher, subscriptionPolicy{headOnly: true}, withoutRetryDelay(handler))
	}
	tx, err := b.begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	insert := `INSERT INTO "message_broker_sqlite_offsets" ("subscription", "publisher") VALUES (?, ?)`
	args := []any{subscription, publisher}
	if b.oracle {
		insert = `INSERT INTO "message_broker_sqlite_offsets" ("subscription", "publisher") SELECT ?, ? FROM dual
			WHERE NOT EXISTS (SELECT 1 FROM "message_broker_sqlite_offsets" WHERE "subscription" = ? AND "publisher" = ?)`
		args = append(args, subscription, publisher)
	} else {
		insert += b.ignoreConflict("position")
	}
	if _, err := tx.ExecContext(ctx, insert, args...); err != nil && !(b.oracle && oracleDuplicate(err)) {
		return false, err
	}
	query := `SELECT "position" FROM "message_broker_sqlite_offsets" WHERE "subscription" = ? AND "publisher" = ?`
	if b.mysql || b.oracle {
		// A consumer must observe the last committed cursor before selecting its message.
		query += ` FOR UPDATE`
	}
	var position int64
	if err := tx.QueryRowContext(ctx, query, subscription, publisher).Scan(&position); err != nil {
		return false, err
	}
	var id int64
	var body []byte
	if err := tx.QueryRowContext(ctx, `SELECT "id", "body" FROM "message_broker_sqlite_messages"
		WHERE "stream" = ? AND "kind" = ? AND "id" > ? ORDER BY "id"`+b.limitOne(), publisher, businessMessage, position).Scan(&id, &body); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	var message Message
	if err := json.Unmarshal(body, &message); err != nil {
		return false, fmt.Errorf("decode message %d: %w", id, err)
	}
	inserted, err := b.claimInbox(ctx, tx, subscription, message.MessageID)
	if err != nil {
		return false, err
	}
	if inserted {
		if err := handler(message, tx); err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE "message_broker_sqlite_offsets" SET "position" = ? WHERE "subscription" = ? AND "publisher" = ?`, id, subscription, publisher); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}
