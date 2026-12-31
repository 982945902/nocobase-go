package messagebroker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

type deliveryHandler func(Message, *sql.Tx) (time.Duration, error)

type subscriptionPolicy struct {
	maxAttempts int
	ordered     bool
	headOnly    bool
}

func (b *Broker) consumeSubscription(ctx context.Context, subscription, publisher string, policy subscriptionPolicy, handler deliveryHandler) (bool, error) {
	for {
		found, completed, err := b.deliverSubscription(ctx, subscription, publisher, policy, handler)
		if found || err != nil {
			return completed, err
		}
		staged, err := b.stageSubscription(ctx, subscription, publisher)
		if err != nil {
			return false, err
		}
		if !staged {
			// A peer may have staged deliveries, or a serial claim may have
			// waited for the head to be deleted since the original snapshot.
			_, completed, err := b.deliverSubscription(ctx, subscription, publisher, policy, handler)
			return completed, err
		}
	}
}

// Stage transport IDs in order under the cursor lock. Skipping an identity
// sequence gap is safe because transport inserts are serialized through commit.
// Staging in batches keeps broker memory bounded when a key has a long backlog.
func (b *Broker) stageSubscription(ctx context.Context, subscription, publisher string) (bool, error) {
	tx, err := b.begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO message_broker_sqlite_offsets (subscription, publisher) VALUES ($1, $2) ON CONFLICT DO NOTHING`, subscription, publisher); err != nil {
		return false, err
	}
	position, err := lockSubscriptionCursor(ctx, tx, subscription, publisher)
	if err != nil {
		return false, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT m.id, m.body, COALESCE(r.attempts, 0)
		FROM message_broker_sqlite_messages m
		LEFT JOIN message_broker_subscription_retries r ON r.subscription = $1 AND r.publisher = $2 AND r.transport_id = m.id
		WHERE m.stream = $2 AND m.kind = $4 AND m.id > GREATEST($3, (SELECT MAX(transport_id)
			FROM message_broker_subscription_deliveries WHERE subscription = $1 AND publisher = $2))
		ORDER BY m.id LIMIT 64`, subscription, publisher, position, businessMessage)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var ids []int64
	var keys [][]byte
	var attempts []int64
	for rows.Next() {
		var id, attempt int64
		var body []byte
		if err := rows.Scan(&id, &body, &attempt); err != nil {
			return false, err
		}
		var metadata struct{ Key *string }
		var key []byte
		// Deliveries surface malformed envelopes individually. Leave those
		// rows staged so valid envelopes in the same batch can still proceed.
		if json.Unmarshal(body, &metadata) == nil && metadata.Key != nil {
			key = []byte(*metadata.Key)
		}
		ids, keys, attempts = append(ids, id), append(keys, key), append(attempts, attempt)
	}
	if err := rows.Err(); err != nil || len(ids) == 0 {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO message_broker_subscription_deliveries
		(subscription, publisher, transport_id, ordering_key, attempts)
		SELECT $1, $2, * FROM unnest($3::bigint[], $4::bytea[], $5::bigint[])`, subscription, publisher, ids, keys, attempts); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func (b *Broker) deliverSubscription(ctx context.Context, subscription, publisher string, policy subscriptionPolicy, handler deliveryHandler) (found, completed bool, err error) {
	tx, err := b.begin(ctx)
	if err != nil {
		return false, false, err
	}
	b.Track(tx)
	committed := false
	defer func() { tx.Rollback(); b.Finish(tx, committed) }()
	query := `SELECT d.transport_id, m.body, d.attempts, d.reject_reason
		FROM message_broker_subscription_deliveries d
		JOIN message_broker_sqlite_messages m ON m.id = d.transport_id
		WHERE d.subscription = $1 AND d.publisher = $2 AND NOT d.completed
		AND (d.retry_at IS NULL OR d.retry_at <= statement_timestamp())`
	if policy.headOnly {
		query += ` AND d.transport_id = (SELECT MIN(transport_id) FROM message_broker_subscription_deliveries
			WHERE subscription = $1 AND publisher = $2 AND NOT completed)`
	} else if policy.ordered {
		query += ` AND (d.ordering_key IS NULL OR NOT EXISTS (SELECT 1 FROM message_broker_subscription_deliveries earlier
			WHERE earlier.subscription = $1 AND earlier.publisher = $2 AND NOT earlier.completed
			AND earlier.ordering_key IS NOT NULL AND md5(earlier.ordering_key) = md5(d.ordering_key)
			AND earlier.ordering_key = d.ordering_key AND earlier.transport_id < d.transport_id))`
	}
	query += ` ORDER BY d.transport_id LIMIT 1 FOR UPDATE OF d`
	if !policy.headOnly {
		query += ` SKIP LOCKED`
	}
	var id int64
	var body []byte
	var attempts int
	var reason sql.NullString
	err = tx.QueryRowContext(ctx, query, subscription, publisher).Scan(&id, &body, &attempts, &reason)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	var message Message
	if err := json.Unmarshal(body, &message); err != nil {
		return true, false, fmt.Errorf("decode message %d: %w", id, err)
	}
	if !reason.Valid {
		if policy.maxAttempts > 0 {
			message.Attempt = attempts + 1
			if _, err := tx.ExecContext(ctx, `SAVEPOINT broker_consume`); err != nil {
				return true, false, err
			}
		}
		inserted, err := b.claimInbox(ctx, tx, subscription, message.MessageID)
		if err != nil {
			return true, false, err
		}
		if inserted {
			delay, handlerErr := handler(message, tx)
			if handlerErr != nil {
				if policy.maxAttempts == 0 || errors.Is(handlerErr, ErrDeliveryAbandoned) {
					return true, false, handlerErr
				}
				if _, err := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT broker_consume`); err != nil {
					return true, false, errors.Join(handlerErr, err)
				}
				var rejection *rejection
				if errors.As(handlerErr, &rejection) {
					reason = sql.NullString{String: rejection.reason, Valid: true}
				} else if message.Attempt >= policy.maxAttempts {
					reason = sql.NullString{String: handlerErr.Error(), Valid: true}
				}
				attempts = message.Attempt
				// PostgreSQL text disallows zero bytes and requires valid UTF-8.
				reason.String = strings.ReplaceAll(strings.ToValidUTF8(reason.String, "�"), "\x00", `\x00`)
				if _, err := tx.ExecContext(ctx, `UPDATE message_broker_subscription_deliveries
					SET attempts = $4, retry_at = CASE WHEN $6::text IS NULL THEN clock_timestamp() + $5 * INTERVAL '1 millisecond' END,
					reject_reason = $6
					WHERE subscription = $1 AND publisher = $2 AND transport_id = $3`,
					subscription, publisher, id, attempts, float64(max(delay, 0))/float64(time.Millisecond), reason); err != nil {
					return true, false, errors.Join(handlerErr, err)
				}
				if !reason.Valid {
					if err := tx.Commit(); err != nil {
						return true, false, errors.Join(handlerErr, err)
					}
					return true, false, handlerErr
				}
			}
		}
	}
	if reason.Valid {
		err = deadLetterSubscriptionDelivery(ctx, tx, subscription, publisher, id, message.MessageID, body, reason.String, attempts)
	} else {
		err = completeSubscriptionDelivery(ctx, tx, subscription, publisher, id)
	}
	if err != nil {
		return true, false, err
	}
	err = tx.Commit()
	committed = err == nil && !reason.Valid
	return true, err == nil, err
}

// Commit the rejection separately if finalizing it fails. A later worker will
// retry the dead-letter write and cursor update without invoking the handler.
func deadLetterSubscriptionDelivery(ctx context.Context, tx *sql.Tx, subscription, publisher string, id int64, messageID string, body []byte, reason string, attempts int) error {
	if _, err := tx.ExecContext(ctx, `SAVEPOINT broker_dead_letter`); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO message_broker_dead_letters
		(subscription, publisher, transport_id, message_id, message, reason, attempts, dead_lettered_at)
		VALUES ($1, $2, $3, $4, $5::json, $6, $7, $8)`,
		subscription, publisher, id, messageID, string(body), reason, attempts, time.Now().UnixMilli())
	if err == nil {
		err = completeSubscriptionDelivery(ctx, tx, subscription, publisher, id)
	}
	if err == nil {
		return nil
	}
	if _, rollbackErr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT broker_dead_letter`); rollbackErr != nil {
		return errors.Join(err, rollbackErr)
	}
	return errors.Join(err, tx.Commit())
}

func lockSubscriptionCursor(ctx context.Context, tx *sql.Tx, subscription, publisher string) (int64, error) {
	var position int64
	err := tx.QueryRowContext(ctx, `SELECT position FROM message_broker_sqlite_offsets
		WHERE subscription = $1 AND publisher = $2 FOR UPDATE`, subscription, publisher).Scan(&position)
	return position, err
}

func completeSubscriptionDelivery(ctx context.Context, tx *sql.Tx, subscription, publisher string, id int64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE message_broker_subscription_deliveries SET completed = TRUE
		WHERE subscription = $1 AND publisher = $2 AND transport_id = $3`, subscription, publisher, id); err != nil {
		return err
	}
	position, err := lockSubscriptionCursor(ctx, tx, subscription, publisher)
	if err != nil {
		return err
	}
	var next int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(transport_id), $3) FROM message_broker_subscription_deliveries
		WHERE subscription = $1 AND publisher = $2 AND completed AND transport_id < ALL (SELECT MIN(transport_id)
			FROM message_broker_subscription_deliveries WHERE subscription = $1 AND publisher = $2 AND NOT completed
			HAVING MIN(transport_id) IS NOT NULL)`, subscription, publisher, position).Scan(&next); err != nil {
		return err
	}
	if next == position {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE message_broker_sqlite_offsets SET position = $3
		WHERE subscription = $1 AND publisher = $2`, subscription, publisher, next); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM message_broker_subscription_retries
		WHERE subscription = $1 AND publisher = $2 AND transport_id <= $3`, subscription, publisher, next); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM message_broker_subscription_deliveries
		WHERE subscription = $1 AND publisher = $2 AND transport_id <= $3`, subscription, publisher, next)
	return err
}
