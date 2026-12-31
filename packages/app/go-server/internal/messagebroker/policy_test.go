package messagebroker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestPostgreSQLSubscriptionPolicy(t *testing.T) {
	testPostgresBrokerStorage(t, func(t *testing.T, open openTestBroker) {
		ctx := t.Context()
		db, first := open("policy")
		_, peer := open("policy")
		_, err := db.ExecContext(ctx, `CREATE TABLE handled (message_id TEXT PRIMARY KEY)`)
		must(t, err)
		_, err = db.ExecContext(ctx, `INSERT INTO handled VALUES ('existing')`)
		must(t, err)

		publish := func(publisher, id string) {
			t.Helper()
			_, err := first.Publish(ctx, publisher, Message{MessageID: id, Body: []byte("body " + id), Headers: map[string]string{"test": id}})
			must(t, err)
		}
		publish("records", "recover")
		publish("records", "exhaust")
		publish("records", "reject")
		publish("records", "duplicate")
		publish("records", "next")
		publish("other", "other")

		checkMessage := func(message Message, id string, attempt int) {
			t.Helper()
			if message.MessageID != id || message.Attempt != attempt {
				t.Fatalf("delivery (%q, %d), want (%q, %d)", message.MessageID, message.Attempt, id, attempt)
			}
		}
		writeBusiness := func(message Message, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO handled VALUES (?)`, message.MessageID)
			return err
		}
		consume := func(b *Broker, subscription, publisher string, limit int, handler func(Message, *sql.Tx) error) {
			t.Helper()
			advanced, err := b.ConsumeWithPolicy(ctx, subscription, publisher, limit, handler)
			if !advanced || err != nil {
				t.Fatalf("policy result (%v, %v), want (true, nil)", advanced, err)
			}
		}
		checkWrites := func(id string, want int) {
			t.Helper()
			var business, inbox int
			must(t, db.QueryRowContext(ctx, `SELECT
				(SELECT COUNT(*) FROM handled WHERE message_id = ?),
				(SELECT COUNT(*) FROM message_broker_inbox WHERE subscription = 'indexer' AND message_id = ?)`, id, id).Scan(&business, &inbox))
			if business != want || inbox != want {
				t.Fatalf("%s writes (business %d, inbox %d), want %d of each", id, business, inbox, want)
			}
		}
		checkDeadLetter := func(id, reason string, attempts int) {
			t.Helper()
			var raw []byte
			var actualReason string
			var actualAttempts int
			var transportID, deadLetteredAt int64
			must(t, db.QueryRowContext(ctx, `SELECT transport_id, message, reason, attempts, dead_lettered_at
				FROM message_broker_dead_letters WHERE subscription = 'indexer' AND publisher = 'records' AND message_id = ?`, id).
				Scan(&transportID, &raw, &actualReason, &actualAttempts, &deadLetteredAt))
			var stored Message
			must(t, json.Unmarshal(raw, &stored))
			checkMessage(stored, id, 0)
			if string(stored.Body) != "body "+id || stored.Headers["test"] != id || stored.Timestamp.IsZero() ||
				actualReason != reason || actualAttempts != attempts || transportID <= 0 || deadLetteredAt <= 0 {
				t.Fatalf("dead letter %q: message %s, reason %q, attempts %d, transport ID %d, time %d", id, raw, actualReason, actualAttempts, transportID, deadLetteredAt)
			}
			checkWrites(id, 0)
		}

		advanced, err := first.ConsumeWithPolicy(ctx, "indexer", "records", 2, func(message Message, tx *sql.Tx) error {
			checkMessage(message, "recover", 1)
			must(t, writeBusiness(message, tx))
			_, err := tx.ExecContext(ctx, `INSERT INTO handled VALUES ('existing')`)
			return err
		})
		var pgErr *pgconn.PgError
		if advanced || !errors.As(err, &pgErr) || pgErr.Code != "23505" {
			t.Fatalf("failed SQL delivery returned (%v, %v)", advanced, err)
		}
		checkWrites("recover", 0)
		consume(peer, "indexer", "records", 2, func(message Message, tx *sql.Tx) error {
			checkMessage(message, "recover", 2)
			return writeBusiness(message, tx)
		})
		checkWrites("recover", 1)

		failure := errors.New("index unavailable")
		advanced, err = first.ConsumeWithPolicy(ctx, "indexer", "records", 2, func(message Message, tx *sql.Tx) error {
			checkMessage(message, "exhaust", 1)
			must(t, writeBusiness(message, tx))
			return failure
		})
		if advanced || err != failure {
			t.Fatalf("retry returned (%v, %v), want original error", advanced, err)
		}
		checkWrites("exhaust", 0)
		consume(peer, "indexer", "other", 2, func(message Message, _ *sql.Tx) error {
			checkMessage(message, "other", 1)
			return nil
		})
		consume(peer, "indexer", "records", 2, func(message Message, tx *sql.Tx) error {
			checkMessage(message, "exhaust", 2)
			must(t, writeBusiness(message, tx))
			return failure
		})
		checkDeadLetter("exhaust", failure.Error(), 2)
		consume(first, "indexer", "records", 5, func(message Message, tx *sql.Tx) error {
			checkMessage(message, "reject", 1)
			must(t, writeBusiness(message, tx))
			message.Body[0] = 'X'
			message.Headers["test"] = "changed by handler"
			return fmt.Errorf("validation: %w", Reject("invalid record"))
		})
		checkDeadLetter("reject", "invalid record", 1)

		duplicate, err := first.Process(ctx, "indexer", "duplicate", func(*sql.Tx) error { return nil })
		must(t, err)
		if duplicate {
			t.Fatal("expected the inbox claim to be new")
		}
		unexpected := func(Message, *sql.Tx) error {
			t.Fatal("handler called for an already processed message or empty cursor")
			return nil
		}
		consume(peer, "indexer", "records", 2, unexpected)
		consume(peer, "indexer", "records", 2, func(message Message, tx *sql.Tx) error {
			checkMessage(message, "next", 1)
			return writeBusiness(message, tx)
		})
		checkWrites("next", 1)
		advanced, err = first.ConsumeWithPolicy(ctx, "indexer", "records", 2, unexpected)
		if advanced || err != nil {
			t.Fatalf("empty poll returned (%v, %v)", advanced, err)
		}
		for _, id := range []string{"recover", "exhaust", "reject"} {
			consume(peer, "audit", "records", 2, func(message Message, _ *sql.Tx) error {
				checkMessage(message, id, 1)
				return nil
			})
		}
		var pending, letters int
		must(t, db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM message_broker_subscription_retries),
			(SELECT COUNT(*) FROM message_broker_dead_letters)`).Scan(&pending, &letters))
		if pending != 0 || letters != 2 {
			t.Fatalf("found %d pending retries and %d dead letters, want 0 and 2", pending, letters)
		}
	})
}

func TestPostgreSQLSubscriptionPolicyDeadLetterWriteFailure(t *testing.T) {
	testPostgresBrokerStorage(t, func(t *testing.T, open openTestBroker) {
		ctx := context.Background()
		db, broker := open("dead-letter-failure")
		_, err := broker.Publish(ctx, "records", Message{MessageID: "poison"})
		must(t, err)
		_, err = db.ExecContext(ctx, `ALTER TABLE message_broker_dead_letters ADD CONSTRAINT block_dead_letters CHECK (FALSE)`)
		must(t, err)
		reject := func(message Message, _ *sql.Tx) error {
			if message.MessageID != "poison" || message.Attempt != 1 {
				t.Fatalf("unexpected delivery: %q at attempt %d", message.MessageID, message.Attempt)
			}
			return Reject("poisoned")
		}
		advanced, err := broker.ConsumeWithPolicy(ctx, "indexer", "records", 1, reject)
		var pgErr *pgconn.PgError
		if advanced || !errors.As(err, &pgErr) || pgErr.Code != "23514" {
			t.Fatalf("failed dead-letter write returned (%v, %v)", advanced, err)
		}
		must(t, broker.Close(ctx))
		_, restarted := open("dead-letter-failure")
		_, err = db.ExecContext(ctx, `ALTER TABLE message_broker_dead_letters DROP CONSTRAINT block_dead_letters`)
		must(t, err)
		advanced, err = restarted.ConsumeWithPolicy(ctx, "indexer", "records", 1, func(Message, *sql.Tx) error {
			t.Fatal("handler ran again after deciding to dead-letter")
			return nil
		})
		if !advanced || err != nil {
			t.Fatalf("dead-letter retry returned (%v, %v)", advanced, err)
		}
		var reason string
		var attempts int
		must(t, db.QueryRowContext(ctx, `SELECT reason, attempts FROM message_broker_dead_letters WHERE message_id = 'poison'`).Scan(&reason, &attempts))
		if reason != "poisoned" || attempts != 1 {
			t.Fatalf("got dead letter %q after %d attempts", reason, attempts)
		}
	})
}
