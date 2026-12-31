package messagebroker

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const subscriptionPolicySchema = `
CREATE TABLE IF NOT EXISTS message_broker_subscription_retries (
    subscription TEXT NOT NULL, publisher TEXT NOT NULL, transport_id BIGINT NOT NULL,
    attempts BIGINT NOT NULL, PRIMARY KEY (subscription, publisher)
);
CREATE TABLE IF NOT EXISTS message_broker_dead_letters (
    subscription TEXT NOT NULL, publisher TEXT NOT NULL, transport_id BIGINT NOT NULL,
    message_id TEXT NOT NULL, message JSON NOT NULL, reason TEXT NOT NULL,
    attempts BIGINT NOT NULL, dead_lettered_at BIGINT NOT NULL,
    PRIMARY KEY (subscription, publisher, transport_id)
);
CREATE TABLE IF NOT EXISTS message_broker_subscription_deliveries (
    subscription TEXT NOT NULL, publisher TEXT NOT NULL, transport_id BIGINT NOT NULL,
    ordering_key BYTEA, attempts BIGINT NOT NULL, retry_at TIMESTAMPTZ,
    completed BOOLEAN NOT NULL DEFAULT FALSE, reject_reason TEXT,
    PRIMARY KEY (subscription, publisher, transport_id)
);
CREATE INDEX IF NOT EXISTS idx_broker_delivery_pending ON message_broker_subscription_deliveries
    (subscription, publisher, transport_id) WHERE NOT completed;
CREATE INDEX IF NOT EXISTS idx_broker_delivery_key ON message_broker_subscription_deliveries
    (subscription, publisher, md5(ordering_key), transport_id) WHERE NOT completed AND ordering_key IS NOT NULL;`

type rejection struct{ reason string }

func (err *rejection) Error() string { return err.reason }

// Reject marks a handler failure as permanent. The broker records the reason
// and rolls back the handler's transaction writes before advancing the cursor.
func Reject(reason string) error { return &rejection{reason: reason} }

// ConsumeWithPolicy consumes a PostgreSQL subscription message with a durable
// attempt limit. maxAttempts includes the initial attempt and must be positive.
// A retryable failure rolls back inbox and handler writes, commits the attempt
// count, and returns false and the handler error for caller-managed backoff.
// Rejection and exhaustion atomically record a dead letter and advance the
// cursor. As with ConsumeOne, true reports a committed advance, including over
// duplicate inbox messages. An empty poll returns false and nil.
func (b *Broker) ConsumeWithPolicy(ctx context.Context, subscription, publisher string, maxAttempts int, handler func(Message, *sql.Tx) error) (bool, error) {
	if handler == nil {
		return false, errors.New("message broker consumption requires a handler")
	}
	return b.consumeWithPolicy(ctx, subscription, publisher, subscriptionPolicy{maxAttempts: maxAttempts, headOnly: true}, withoutRetryDelay(handler))
}

// ErrDeliveryAbandoned rolls back a delivery whose handler could not run. It
// remains available with the same attempt number.
var ErrDeliveryAbandoned = errors.New("message broker delivery abandoned")

// SubscriptionWorkers bounds the configured concurrency by the available
// connection pool capacity because each active delivery needs a transaction.
func (b *Broker) SubscriptionWorkers(concurrency int) int {
	if limit := b.db.Stats().MaxOpenConnections; limit > 0 {
		return min(concurrency, limit)
	}
	return concurrency
}

// ConsumeSubscription tries one eligible PostgreSQL delivery. Callers can run
// several workers for the same subscription and publisher. With ordered enabled,
// the earliest unfinished delivery for each key owns that key, including while
// waiting for retry. A nil key does not participate in ordering.
// The handler returns the delay to persist with a retryable error. A true result
// means the delivery completed, even if an earlier delivery holds the cursor.
func (b *Broker) ConsumeSubscription(ctx context.Context, subscription, publisher string, maxAttempts int, ordered bool, handler func(Message, *sql.Tx) (time.Duration, error)) (bool, error) {
	return b.consumeWithPolicy(ctx, subscription, publisher, subscriptionPolicy{maxAttempts: maxAttempts, ordered: ordered}, handler)
}

func (b *Broker) consumeWithPolicy(ctx context.Context, subscription, publisher string, policy subscriptionPolicy, handler deliveryHandler) (bool, error) {
	if !b.postgres {
		return false, errors.New("message broker subscription policies require PostgreSQL")
	}
	if policy.maxAttempts <= 0 {
		return false, errors.New("message broker subscription policy requires positive maxAttempts")
	}
	if subscription == "" || publisher == "" || handler == nil {
		return false, errors.New("message broker consumption requires a subscription, publisher and handler")
	}
	return b.consumeSubscription(ctx, subscription, publisher, policy, handler)
}

func withoutRetryDelay(handler func(Message, *sql.Tx) error) deliveryHandler {
	return func(message Message, tx *sql.Tx) (time.Duration, error) { return 0, handler(message, tx) }
}
