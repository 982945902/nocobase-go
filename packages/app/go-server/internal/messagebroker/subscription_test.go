package messagebroker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestPostgreSQLOrderedSubscriptionRestart(t *testing.T) {
	testPostgresBrokerStorage(t, func(t *testing.T, open openTestBroker) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		db, first := open("ordered")
		_, peer := open("ordered")
		_, err := db.ExecContext(ctx, `CREATE TABLE handled (message_id text PRIMARY KEY)`)
		must(t, err)
		a, b := "", "key\x00b"
		for _, message := range []Message{
			{MessageID: "initial"}, {MessageID: "a1", Key: &a}, {MessageID: "a2", Key: &a},
			{MessageID: "b1", Key: &b}, {MessageID: "b2", Key: &b}, {MessageID: "unkeyed"},
		} {
			_, err := first.Publish(ctx, "events", message)
			must(t, err)
			if message.MessageID == "a2" {
				_, err := first.Publish(ctx, "other", Message{MessageID: "unrelated"})
				must(t, err)
			}
		}
		write := func(tx *sql.Tx, id string) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO handled VALUES (?)`, id)
			return err
		}
		checkCursor := func(id string) {
			t.Helper()
			var actual string
			must(t, db.QueryRowContext(ctx, `SELECT convert_from(m.body, 'UTF8')::json->>'messageId'
				FROM message_broker_sqlite_offsets o JOIN message_broker_sqlite_messages m ON o.position = m.id
				WHERE o.subscription = 'indexer' AND o.publisher = 'events'`).Scan(&actual))
			if actual != id {
				t.Fatalf("cursor at %q, want %q", actual, id)
			}
		}
		consume := func(broker *Broker, id string, attempt int) {
			t.Helper()
			done, err := broker.ConsumeSubscription(ctx, "indexer", "events", 3, true, func(message Message, tx *sql.Tx) (time.Duration, error) {
				if message.MessageID != id || message.Attempt != attempt {
					return 0, fmt.Errorf("got %s attempt %d, want %s attempt %d", message.MessageID, message.Attempt, id, attempt)
				}
				return 0, write(tx, id)
			})
			must(t, err)
			if !done {
				t.Fatalf("delivery %s did not complete", id)
			}
		}
		// Use the serial entry point to establish the existing cursor.
		done, err := first.ConsumeOne(ctx, "indexer", "events", func(message Message, tx *sql.Tx) error {
			return write(tx, message.MessageID)
		})
		must(t, err)
		if !done {
			t.Fatal("initial delivery did not complete")
		}
		checkCursor("initial")

		failed := errors.New("retry a1")
		entered := make(chan struct{})
		release := make(chan struct{})
		finished := make(chan error, 1)
		go func() {
			done, err := first.ConsumeSubscription(ctx, "indexer", "events", 3, true, func(message Message, tx *sql.Tx) (time.Duration, error) {
				if message.MessageID != "a1" || message.Attempt != 1 {
					return 0, fmt.Errorf("first delivery was %s attempt %d", message.MessageID, message.Attempt)
				}
				if err := write(tx, message.MessageID); err != nil {
					return 0, err
				}
				close(entered)
				select {
				case <-release:
					return time.Hour, failed
				case <-ctx.Done():
					return 0, ctx.Err()
				}
			})
			if done {
				err = fmt.Errorf("retry reported completion: %v", err)
			}
			finished <- err
		}()
		select {
		case <-entered:
		case err := <-finished:
			t.Fatalf("first delivery did not enter handler: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		consume(peer, "b1", 1)
		checkCursor("initial")
		close(release)
		if err := next(t, ctx, finished); err != failed {
			t.Fatalf("retry returned %v", err)
		}
		must(t, first.Close(ctx))
		_, restarted := open("ordered")
		consume(restarted, "b2", 1)
		consume(restarted, "unkeyed", 1)
		checkCursor("initial")

		var retryScheduled, handled, inbox bool
		must(t, db.QueryRowContext(ctx, `SELECT retry_at > statement_timestamp(),
			EXISTS (SELECT 1 FROM handled WHERE message_id = 'a1'),
			EXISTS (SELECT 1 FROM message_broker_inbox WHERE subscription = 'indexer' AND message_id = 'a1')
			FROM message_broker_subscription_deliveries WHERE attempts = 1`).Scan(&retryScheduled, &handled, &inbox))
		if !retryScheduled || handled || inbox {
			t.Fatalf("after restart: future retry %v, business write %v, inbox write %v", retryScheduled, handled, inbox)
		}
		// Simulate inbox retention expiring while the cursor is held at a gap.
		_, err = db.ExecContext(ctx, `DELETE FROM message_broker_inbox WHERE message_id = 'b1'`)
		must(t, err)
		unexpected := func(message Message, _ *sql.Tx) (time.Duration, error) {
			return 0, fmt.Errorf("unexpected delivery %s attempt %d", message.MessageID, message.Attempt)
		}
		done, err = restarted.ConsumeSubscription(ctx, "indexer", "events", 3, true, unexpected)
		must(t, err)
		if done {
			t.Fatal("delivery completed while its key was waiting")
		}
		_, err = db.ExecContext(ctx, `UPDATE message_broker_subscription_deliveries SET retry_at = clock_timestamp() WHERE attempts = 1`)
		must(t, err)
		consume(restarted, "a1", 2)
		checkCursor("a1")
		consume(restarted, "a2", 1)
		checkCursor("unkeyed")
		var staged int
		must(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM message_broker_subscription_deliveries`).Scan(&staged))
		if staged != 0 {
			t.Fatalf("%d completed deliveries remain after advancing cursor", staged)
		}
	})
}

func TestPostgreSQLSubscriptionResumesPreviousRetry(t *testing.T) {
	testPostgresBrokerStorage(t, func(t *testing.T, open openTestBroker) {
		ctx := t.Context()
		db, broker := open("previous-retry")
		for _, id := range []string{"already-consumed", "previously-attempted"} {
			_, err := broker.Publish(ctx, "events", Message{MessageID: id})
			must(t, err)
		}
		_, err := db.ExecContext(ctx, `INSERT INTO message_broker_sqlite_offsets (subscription, publisher, position)
			SELECT 'worker', 'events', MIN(id) FROM message_broker_sqlite_messages WHERE stream = 'events';
			INSERT INTO message_broker_subscription_retries (subscription, publisher, transport_id, attempts)
			SELECT 'worker', 'events', MAX(id), 2 FROM message_broker_sqlite_messages WHERE stream = 'events'`)
		must(t, err)
		done, err := broker.ConsumeSubscription(ctx, "worker", "events", 3, true, func(message Message, _ *sql.Tx) (time.Duration, error) {
			if message.MessageID != "previously-attempted" || message.Attempt != 3 {
				return 0, fmt.Errorf("got %s attempt %d after upgrade", message.MessageID, message.Attempt)
			}
			return 0, nil
		})
		must(t, err)
		if !done {
			t.Fatal("previous retry did not complete")
		}
		var retries int
		must(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM message_broker_subscription_retries`).Scan(&retries))
		if retries != 0 {
			t.Fatalf("%d legacy retry rows remain after completion", retries)
		}
	})
}

func TestPostgreSQLAbandonedDeliveryPreservesAttempt(t *testing.T) {
	testPostgresBrokerStorage(t, func(t *testing.T, open openTestBroker) {
		ctx := t.Context()
		_, first := open("abandon")
		_, peer := open("abandon")
		_, err := first.Publish(ctx, "events", Message{MessageID: "available"})
		must(t, err)
		done, err := first.ConsumeSubscription(ctx, "worker", "events", 1, false, func(Message, *sql.Tx) (time.Duration, error) {
			return 0, ErrDeliveryAbandoned
		})
		if done || !errors.Is(err, ErrDeliveryAbandoned) {
			t.Fatalf("abandoned delivery returned %v, %v", done, err)
		}
		done, err = peer.ConsumeSubscription(ctx, "worker", "events", 1, false, func(message Message, _ *sql.Tx) (time.Duration, error) {
			if message.MessageID != "available" || message.Attempt != 1 {
				return 0, fmt.Errorf("got %s attempt %d after abandonment", message.MessageID, message.Attempt)
			}
			return 0, nil
		})
		must(t, err)
		if !done {
			t.Fatal("abandoned delivery did not become available")
		}
	})
}
