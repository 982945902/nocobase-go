package messagebroker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const (
	relayBatchSize    = 100
	cleanupInterval   = time.Hour
	realtimeRetention = 24 * time.Hour
	wrongDatabase     = "message broker outbox requires a transaction on the broker database"
)

// Transaction runs business writes and outbox enqueues on the broker's database.
// A successful commit wakes the relay without waiting for delivery.
func (b *Broker) Transaction(ctx context.Context, run func(*sql.Tx) error) error {
	tx, err := b.begin(ctx)
	if err != nil {
		return err
	}
	b.Track(tx)
	committed := false
	defer func() { tx.Rollback(); b.Finish(tx, committed) }()
	if err := run(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

func (b *Broker) lockIdentity(ctx context.Context, tx *sql.Tx) error {
	// The identity row also serializes ID allocation across business transactions.
	databaseName := `current_database()`
	if b.mysql {
		databaseName = `DATABASE()`
	}
	var singleton int
	err := tx.QueryRowContext(ctx, `SELECT singleton FROM message_broker_sqlite_identity
			WHERE singleton = 1 AND token = ? AND `+databaseName+` = ? FOR UPDATE`, b.identity, b.databaseName).Scan(&singleton)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New(wrongDatabase)
	}
	if err != nil {
		return fmt.Errorf("identify outbox transaction database: %w", err)
	}
	return nil
}

// Enqueue writes the message in a business transaction on the broker's database.
// A rollback discards it. Use Transaction to wake the relay on commit, or call Wake
// after committing an externally managed transaction.
func (b *Broker) Enqueue(ctx context.Context, tx *sql.Tx, publisher string, message Message) (string, error) {
	if tx == nil {
		return "", errors.New("message broker outbox requires a transaction")
	}
	if publisher == "" {
		return "", errors.New("message broker publisher is required")
	}
	if len(message.Body) > MaxOutboxBodyBytes {
		return "", fmt.Errorf("message body is %d bytes; outbox accepts up to %d bytes", len(message.Body), MaxOutboxBodyBytes)
	}
	message = normalize(message)
	if b.store != nil {
		if err := b.lockIdentity(ctx, tx); err != nil {
			return "", err
		}
		b.mu.Lock()
		_, tracked := b.pending[tx]
		b.mu.Unlock()
		ticket, err := b.store.Enqueue(ctx, tx, publisher, message, tracked)
		if err != nil {
			return "", err
		}
		if tracked {
			b.mu.Lock()
			b.pending[tx] = append(b.pending[tx], ticket)
			b.mu.Unlock()
		}
		return message.MessageID, nil
	}
	headers, err := json.Marshal(message.Headers)
	if err != nil {
		return "", err
	}
	now := time.Now()
	id := now.UnixMicro()
	if b.options.GenerateID != nil {
		id, err = b.options.GenerateID()
		if err != nil {
			return "", fmt.Errorf("generate outbox ID: %w", err)
		}
	}
	if b.oracle {
		if err := b.enqueueOracle(ctx, tx, publisher, message, string(headers), now.UnixMilli(), id); err != nil {
			return "", err
		}
		return message.MessageID, nil
	}
	const insert = `INSERT INTO message_broker_outbox
		(id, publisher, message_id, body, content_type, headers, "key", correlation_id, reply_to, type, timestamp, next_attempt_at)`
	query := insert + `
		SELECT MAX(?, COALESCE((SELECT MAX(id) FROM message_broker_outbox), 0) + 1), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
		FROM message_broker_sqlite_identity WHERE singleton = 1 AND token = ?
		AND (SELECT file FROM pragma_database_list WHERE name = 'main') = ?`
	if b.options.GenerateID != nil {
		query = insert + ` SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
			FROM message_broker_sqlite_identity WHERE singleton = 1 AND token = ?
			AND (SELECT file FROM pragma_database_list WHERE name = 'main') = ?`
	}
	if b.postgres || b.mysql {
		if err := b.lockIdentity(ctx, tx); err != nil {
			return "", err
		}
		query = insert + ` VALUES (GREATEST(?, COALESCE((SELECT MAX(id) FROM message_broker_outbox), 0) + 1), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
		if b.options.GenerateID != nil {
			query = insert + ` VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
		} else if b.mysql {
			// Use a locking read to see committed IDs even if the caller's
			// transaction already established a repeatable-read snapshot.
			var last int64
			err := tx.QueryRowContext(ctx, `SELECT id FROM message_broker_outbox ORDER BY id DESC LIMIT 1 FOR UPDATE`).Scan(&last)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return "", err
			}
			id = max(id, last+1)
			query = insert + ` VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
		}
	}
	args := []any{id, publisher, message.MessageID, message.Body, message.ContentType, string(headers), message.Key,
		message.CorrelationID, message.ReplyTo, message.Type, message.Timestamp.UnixMilli(), now.UnixMilli()}
	if !b.postgres && !b.mysql {
		args = append(args, b.identity, b.databaseName)
	}
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return "", fmt.Errorf("enqueue on broker database: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return "", err
	}
	if count == 0 {
		return "", errors.New(wrongDatabase)
	}
	return message.MessageID, nil
}

func (b *Broker) run(ctx context.Context, done chan<- struct{}) {
	defer close(done)
	if b.store != nil {
		ticker := time.NewTicker(cleanupInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-b.wake:
				b.flush(ctx)
			case now := <-ticker.C:
				if _, err := b.db.ExecContext(ctx, `DELETE FROM "message_broker_sqlite_messages" WHERE "expires_at" <= ?`, now.UnixMilli()); err != nil && ctx.Err() == nil {
					b.report(err)
				}
			}
		}
	}
	ticker := time.NewTicker(b.options.PollInterval)
	defer ticker.Stop()
	var nextCleanup time.Time
	for ctx.Err() == nil {
		count, err := b.RelayOnce(ctx)
		if err != nil && ctx.Err() == nil {
			b.report(fmt.Errorf("message broker relay: %w", err))
		}
		now := time.Now()
		if ctx.Err() == nil && !now.Before(nextCleanup) {
			if err := b.cleanup(ctx, now); err != nil {
				if ctx.Err() == nil {
					b.report(fmt.Errorf("message broker cleanup: %w", err))
				}
			} else {
				nextCleanup = now.Add(cleanupInterval)
			}
		}
		if count == relayBatchSize {
			continue
		}
		select {
		case <-ctx.Done():
		case <-b.wake:
		case <-ticker.C:
		}
	}
}

type outboxRow struct {
	id        int64
	publisher string
	message   Message
	attempts  int
	decodeErr error
}

// RelayOnce transfers up to 100 due outbox rows into the database transport.
// The transport insert and the sent marker share a commit. Competing relays
// serialize through a transaction lock that releases if a process dies.
func (b *Broker) RelayOnce(ctx context.Context) (int, error) {
	if b.store != nil {
		return 0, errors.New("the registered message broker plugin owns the relay")
	}
	now := time.Now().UnixMilli()
	var pending int
	if err := b.db.QueryRowContext(ctx, `SELECT 1 FROM "message_broker_outbox" WHERE "sent_at" IS NULL AND "next_attempt_at" <= ?`+b.limitOne(), now).Scan(&pending); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return 0, err
	}
	tx, err := b.begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	// SQLite needs its writer lock before reading to avoid promoting a stale
	// read snapshot. PostgreSQL can serialize relays without blocking enqueues.
	lock := `UPDATE message_broker_outbox SET id = id WHERE 0`
	if b.postgres {
		lock = `LOCK TABLE message_broker_outbox IN SHARE UPDATE EXCLUSIVE MODE`
	}
	if b.mysql || b.oracle {
		if err := b.lockTransport(ctx, tx); err != nil {
			return 0, err
		}
	} else if _, err := tx.ExecContext(ctx, lock); err != nil {
		return 0, err
	}
	rows, err := b.readDue(ctx, tx, now)
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	if b.postgres {
		if err := b.lockTransport(ctx, tx); err != nil {
			return 0, err
		}
	}
	type orderingKey struct{ publisher, key string }
	blocked := make(map[orderingKey]bool)
	var failures []error
	for _, row := range rows {
		var key orderingKey
		if row.message.Key != nil {
			key = orderingKey{row.publisher, *row.message.Key}
			if blocked[key] {
				continue
			}
		}
		err := row.decodeErr
		if err == nil {
			var txErr error
			err, txErr = b.relayMessage(ctx, tx, row)
			if txErr != nil {
				return 0, txErr
			}
		}
		if err != nil {
			if row.message.Key != nil {
				blocked[key] = true
			}
			attempts := row.attempts + 1
			if _, updateErr := tx.ExecContext(ctx, `UPDATE "message_broker_outbox" SET "attempts" = ?, "next_attempt_at" = ?, "last_error" = ? WHERE "id" = ?`,
				attempts, time.Now().Add(backoff(attempts)).UnixMilli(), truncateError(err), row.id); updateErr != nil {
				return 0, errors.Join(err, updateErr)
			}
			failures = append(failures, fmt.Errorf("publish outbox message %q on %q (attempt %d): %w", row.message.MessageID, row.publisher, attempts, err))
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE "message_broker_outbox" SET "sent_at" = ?, "last_error" = NULL WHERE "id" = ?`, time.Now().UnixMilli(), row.id); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	for _, err := range failures {
		b.report(err)
	}
	return len(rows), nil
}

// A PostgreSQL statement error aborts its transaction until the savepoint is
// rolled back. Keep that failure local so the retry marker can still commit.
func (b *Broker) relayMessage(ctx context.Context, tx *sql.Tx, row outboxRow) (deliveryErr, txErr error) {
	if b.postgres {
		if _, err := tx.ExecContext(ctx, `SAVEPOINT broker_delivery`); err != nil {
			return nil, err
		}
	}
	deliveryErr = b.insertMessage(ctx, tx, b.topic(row.publisher), businessMessage, row.message, nil)
	if b.postgres {
		if deliveryErr != nil {
			if _, err := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT broker_delivery`); err != nil {
				return nil, errors.Join(deliveryErr, err)
			}
		}
		if _, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT broker_delivery`); err != nil {
			return nil, errors.Join(deliveryErr, err)
		}
	}
	return deliveryErr, nil
}

func (b *Broker) readDue(ctx context.Context, tx *sql.Tx, now int64) ([]outboxRow, error) {
	query := `SELECT o."id", o."publisher", o."message_id", o."body", o."content_type", o."headers", o."key",
		o."correlation_id", o."reply_to", o."type", o."timestamp", o."attempts"`
	from := ` FROM "message_broker_outbox" o`
	if b.oracle {
		query += `, e."fields"`
		from += ` LEFT JOIN "message_broker_outbox_empty" e ON o."id" = e."id"`
	}
	rows, err := tx.QueryContext(ctx, query+from+
		` WHERE o."sent_at" IS NULL AND o."next_attempt_at" <= ? ORDER BY o."id"`+b.limitBatch(), now, relayBatchSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var batch []outboxRow
	for rows.Next() {
		var row outboxRow
		var headers []byte
		var timestamp int64
		m := &row.message
		var empty sql.NullInt64
		columns := [...]any{&row.id, &row.publisher, &m.MessageID, &m.Body, &m.ContentType, &headers,
			&m.Key, &m.CorrelationID, &m.ReplyTo, &m.Type, &timestamp, &row.attempts, &empty}
		destinations := columns[:len(columns)-1]
		if b.oracle {
			destinations = columns[:]
		}
		if err := rows.Scan(destinations...); err != nil {
			return nil, err
		}
		if empty.Valid {
			for index, field := range optionalFields(m) {
				if empty.Int64&(1<<index) != 0 {
					value := ""
					*field = &value
				}
			}
		}
		if err := json.Unmarshal(headers, &m.Headers); err != nil {
			row.decodeErr = fmt.Errorf("decode outbox headers: %w", err)
		}
		m.Timestamp = time.UnixMilli(timestamp).UTC()
		row.message = normalize(row.message)
		batch = append(batch, row)
	}
	return batch, rows.Err()
}

func backoff(attempts int) time.Duration {
	if attempts >= 9 {
		return 5 * time.Minute
	}
	return time.Second * (1 << attempts)
}

func truncateError(err error) string {
	message := err.Error()
	var chars int
	for index, char := range message {
		chars++
		if char > 0xffff {
			chars++
		}
		if chars > 1024 {
			return message[:index]
		}
	}
	return message
}

func (b *Broker) cleanup(ctx context.Context, now time.Time) error {
	tx, err := b.begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM "message_broker_outbox" WHERE "sent_at" <= ?`, now.Add(-b.outboxRetention).UnixMilli()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM "message_broker_inbox" WHERE "processed_at" < ?`, now.Add(-b.inboxRetention).UnixMilli()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM "message_broker_sqlite_messages" WHERE "expires_at" <= ?`, now.UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}
