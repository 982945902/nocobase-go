package messagebroker

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
)

func TestOracleStockBrokerLifecycle(t *testing.T) {
	root := os.Getenv("NOCOBASE_TEST_ORACLE_BROKER_ROOT")
	if root == "" {
		t.Skip("set NOCOBASE_TEST_ORACLE_BROKER_ROOT to a dedicated, provisioned Oracle app root")
	}
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: map[string]string{}})
	must(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	open := func(t *testing.T) *sql.DB {
		t.Helper()
		manager, err := database.NewManager(cfg.Database, cfg.Paths.Storage)
		must(t, err)
		t.Cleanup(func() { must(t, manager.Close()) })
		db, err := manager.Open(ctx, "")
		must(t, err)
		if !database.IsOracle(db) {
			t.Fatal("broker integration test requires Oracle")
		}
		return db
	}
	firstDB, secondDB := open(t), open(t)
	stockObjects := func() (outbox, inbox int64) {
		t.Helper()
		must(t, firstDB.QueryRowContext(ctx, `SELECT
			MAX(CASE WHEN object_name = 'message_broker_outbox' THEN object_id END),
			MAX(CASE WHEN object_name = 'message_broker_inbox' THEN object_id END)
			FROM user_objects WHERE object_type = 'TABLE'`).Scan(&outbox, &inbox))
		return
	}
	outbox, inbox := stockObjects()
	var first *Broker
	var second *Broker
	var firstErr, secondErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		first, firstErr = New(ctx, firstDB, Options{})
	}()
	go func() {
		defer wg.Done()
		second, secondErr = New(ctx, secondDB, Options{})
	}()
	wg.Wait()
	must(t, firstErr)
	must(t, secondErr)
	if !bytes.Equal(first.identity, second.identity) {
		t.Fatal("independent broker instances did not reuse the same identity")
	}
	if reusedOutbox, reusedInbox := stockObjects(); reusedOutbox != outbox || reusedInbox != inbox {
		t.Fatal("broker startup replaced provisioned stock tables")
	}
	must(t, first.Close(ctx))
	must(t, second.Close(ctx))
	first, second = attachBroker(t, firstDB), attachBroker(t, secondDB)

	t.Run("Outbox", func(t *testing.T) {
		stream := "oracle-outbox-" + uuid.NewString()
		tx, err := secondDB.BeginTx(ctx, nil)
		must(t, err)
		defer tx.Rollback()
		_, err = first.Enqueue(ctx, tx, stream, Message{MessageID: "rollback"})
		must(t, err)
		if count, err := first.RelayOnce(ctx); count != 0 || err != nil {
			t.Fatalf("uncommitted relay count %d, error %v", count, err)
		}
		must(t, tx.Rollback())
		empty, media := "", "application/octet-stream"
		body := bytes.Repeat([]byte{0x00, 0xff, 0xfe}, MaxOutboxBodyBytes/3)
		timestamp := time.UnixMilli(1_763_000_000_000)
		must(t, first.Transaction(ctx, func(tx *sql.Tx) error {
			_, err := second.Enqueue(ctx, tx, stream, Message{
				MessageID: "binary", Body: body, ContentType: &media, Key: &empty,
				Timestamp: timestamp, Headers: map[string]string{"test": "yes"},
			})
			if err != nil {
				return err
			}
			_, err = second.Enqueue(ctx, tx, stream, Message{MessageID: "empty"})
			return err
		}))
		relays := make(chan int, 2)
		for _, broker := range []*Broker{first, second} {
			go func() {
				count, err := broker.RelayOnce(ctx)
				if err != nil {
					t.Error(err)
				}
				relays <- count
			}()
		}
		if count := next(t, ctx, relays) + next(t, ctx, relays); count != 2 {
			t.Fatalf("competing relays transferred %d messages, want 2", count)
		}
		advanced, err := second.ConsumeOne(ctx, stream, stream, func(message Message, _ *sql.Tx) error {
			if message.MessageID != "binary" || !bytes.Equal(message.Body, body) || message.Key == nil || *message.Key != "" ||
				message.ContentType == nil || *message.ContentType != media || message.CorrelationID != nil ||
				message.Headers["test"] != "yes" || !message.Timestamp.Equal(timestamp) {
				t.Error("binary outbox delivery lost its body or metadata")
			}
			return nil
		})
		must(t, err)
		if !advanced {
			t.Fatal("binary outbox message was not delivered")
		}
		advanced, err = first.ConsumeOne(ctx, stream, stream, func(message Message, _ *sql.Tx) error {
			if message.MessageID != "empty" || len(message.Body) != 0 || message.Key != nil {
				t.Error("empty outbox message lost its metadata or order")
			}
			return nil
		})
		must(t, err)
		if !advanced {
			t.Fatal("empty outbox message was not delivered")
		}
		advanced, err = second.ConsumeOne(ctx, stream, stream, func(Message, *sql.Tx) error { return nil })
		must(t, err)
		if advanced {
			t.Fatal("unexpected extra transport message")
		}
	})

	t.Run("OutboxRetryAndCleanup", func(t *testing.T) {
		stream := "oracle-retry-" + uuid.NewString()
		empty := ""
		must(t, first.Transaction(ctx, func(tx *sql.Tx) error {
			_, err := first.Enqueue(ctx, tx, stream, Message{MessageID: "retry", ReplyTo: &empty})
			if err != nil {
				return err
			}
			_, err = first.Enqueue(ctx, tx, stream, Message{MessageID: "success"})
			return err
		}))
		_, err := firstDB.ExecContext(ctx, `UPDATE "message_broker_outbox" SET "headers" = '[]' WHERE "publisher" = ? AND "message_id" = 'retry'`, stream)
		must(t, err)
		_, err = second.RelayOnce(ctx)
		must(t, err)
		var attempts int
		var lastError string
		var sent sql.NullInt64
		must(t, firstDB.QueryRowContext(ctx, `SELECT "attempts", "last_error", "sent_at" FROM "message_broker_outbox"
			WHERE "publisher" = ? AND "message_id" = 'retry'`, stream).Scan(&attempts, &lastError, &sent))
		if attempts != 1 || sent.Valid || lastError == "" {
			t.Fatalf("failed outbox row has attempts=%d, last_error=%q, sent_at=%v", attempts, lastError, sent)
		}
		consume := func(want string) {
			t.Helper()
			advanced, err := first.ConsumeOne(ctx, stream, stream, func(message Message, _ *sql.Tx) error {
				if message.MessageID != want {
					t.Errorf("delivered %q, want %q", message.MessageID, want)
				}
				return nil
			})
			must(t, err)
			if !advanced {
				t.Fatalf("missing %q", want)
			}
		}
		consume("success")
		_, err = firstDB.ExecContext(ctx, `UPDATE "message_broker_outbox" SET "headers" = '{}', "next_attempt_at" = 0
			WHERE "publisher" = ? AND "message_id" = 'retry'`, stream)
		must(t, err)
		_, err = second.RelayOnce(ctx)
		must(t, err)
		consume("retry")
		var id int64
		must(t, firstDB.QueryRowContext(ctx, `SELECT "id" FROM "message_broker_outbox"
			WHERE "publisher" = ? AND "message_id" = 'retry'`, stream).Scan(&id))
		_, err = firstDB.ExecContext(ctx, `UPDATE "message_broker_outbox" SET "sent_at" = 0 WHERE "publisher" = ?`, stream)
		must(t, err)
		must(t, second.cleanup(ctx, time.Now()))
		var markers int
		must(t, firstDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM "message_broker_outbox_empty" WHERE "id" = ?`, id).Scan(&markers))
		if markers != 0 {
			t.Fatal("outbox cleanup orphaned an empty metadata marker")
		}
		advanced, err := second.ConsumeOne(ctx, stream+"-audit", stream, func(Message, *sql.Tx) error { return nil })
		must(t, err)
		if !advanced {
			t.Fatal("cleanup removed a durable business message")
		}
	})

	t.Run("InboxAndCursor", func(t *testing.T) {
		stream := "oracle-inbox-" + uuid.NewString()
		for _, id := range []string{"seed", "initial", "initial", "next"} {
			_, err := first.Publish(ctx, stream, Message{MessageID: id})
			must(t, err)
		}
		advanced, err := first.ConsumeOne(ctx, stream, stream, func(message Message, _ *sql.Tx) error {
			if message.MessageID != "seed" {
				t.Errorf("initial cursor delivery got %q", message.MessageID)
			}
			return nil
		})
		must(t, err)
		if !advanced {
			t.Fatal("cursor did not advance to the first message")
		}
		failed := errors.New("rollback inbox handler")
		duplicate, err := first.Process(ctx, stream, "processed", func(*sql.Tx) error { return failed })
		if duplicate || !errors.Is(err, failed) {
			t.Fatalf("failed inbox handler returned %v, %v", duplicate, err)
		}
		duplicate, err = second.Process(ctx, stream, "processed", func(*sql.Tx) error { return nil })
		must(t, err)
		if duplicate {
			t.Fatal("failed handler left an inbox claim")
		}
		duplicate, err = first.Process(ctx, stream, "processed", func(*sql.Tx) error { return errors.New("inbox handler called twice") })
		must(t, err)
		if !duplicate {
			t.Fatal("committed inbox claim was not reused")
		}
		advanced, err = first.ConsumeOne(ctx, stream, stream, func(Message, *sql.Tx) error { return failed })
		if advanced || !errors.Is(err, failed) {
			t.Fatalf("failed delivery returned %v, %v", advanced, err)
		}
		started, release := make(chan string, 1), make(chan struct{})
		results := make(chan error, 2)
		go func() {
			advanced, err := first.ConsumeOne(ctx, stream, stream, func(message Message, _ *sql.Tx) error {
				started <- message.MessageID
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
			if !advanced && err == nil {
				err = errors.New("failed to redeliver rolled-back message")
			}
			results <- err
		}()
		if id := next(t, ctx, started); id != "initial" {
			t.Fatalf("unexpected redelivered message %q", id)
		}
		go func() {
			advanced, err := second.ConsumeOne(ctx, stream, stream, func(Message, *sql.Tx) error {
				return errors.New("duplicate ID reached the handler")
			})
			if !advanced && err == nil {
				err = errors.New("failed to advance across duplicate")
			}
			results <- err
		}()
		select {
		case err := <-results:
			t.Fatalf("consumer finished before cursor commit: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
		close(release)
		must(t, next(t, ctx, results))
		must(t, next(t, ctx, results))
		for subscription, want := range map[string]string{stream: "next", stream + "-audit": "seed"} {
			advanced, err := second.ConsumeOne(ctx, subscription, stream, func(message Message, _ *sql.Tx) error {
				if message.MessageID != want {
					t.Errorf("subscription %q got %q, want %q", subscription, message.MessageID, want)
				}
				return nil
			})
			must(t, err)
			if !advanced {
				t.Fatalf("subscription %q missed its message", subscription)
			}
		}
	})

	t.Run("PublishCommitOrder", func(t *testing.T) {
		stream := "oracle-publish-" + uuid.NewString()
		tx, err := firstDB.BeginTx(ctx, nil)
		must(t, err)
		defer tx.Rollback()
		must(t, first.lockTransport(ctx, tx))
		must(t, first.insertMessage(ctx, tx, stream, businessMessage, normalize(Message{MessageID: "first"}), nil))
		published := make(chan error, 1)
		go func() {
			_, err := second.Publish(ctx, stream, Message{MessageID: "second"})
			published <- err
		}()
		select {
		case err := <-published:
			t.Fatalf("second publish finished before first committed: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
		advanced, err := second.ConsumeOne(ctx, stream, stream, func(Message, *sql.Tx) error { return nil })
		must(t, err)
		if advanced {
			t.Fatal("consumer saw an uncommitted publish")
		}
		must(t, tx.Commit())
		must(t, next(t, ctx, published))
		for _, want := range []string{"first", "second"} {
			advanced, err := second.ConsumeOne(ctx, stream, stream, func(message Message, _ *sql.Tx) error {
				if message.MessageID != want {
					t.Errorf("delivered %q, want %q", message.MessageID, want)
				}
				return nil
			})
			must(t, err)
			if !advanced {
				t.Fatalf("missing publish %q", want)
			}
		}
	})

	t.Run("StartAndWake", func(t *testing.T) {
		stream := "oracle-wake-" + uuid.NewString()
		id := time.Now().UnixNano() / 10
		writer, err := New(ctx, firstDB, Options{GenerateID: func() (int64, error) { return id, nil }, PollInterval: time.Hour})
		must(t, err)
		t.Cleanup(func() { must(t, writer.Close(context.Background())) })
		must(t, writer.Start(ctx))
		must(t, writer.Transaction(ctx, func(tx *sql.Tx) error {
			_, err := writer.Enqueue(ctx, tx, stream, Message{MessageID: "wake"})
			return err
		}))
		var stored int64
		must(t, secondDB.QueryRowContext(ctx, `SELECT "id" FROM "message_broker_outbox" WHERE "publisher" = ?`, stream).Scan(&stored))
		if stored != id {
			t.Fatalf("outbox ID %d differs from generated ID %d", stored, id)
		}
		ticks := time.NewTicker(5 * time.Millisecond)
		defer ticks.Stop()
		for {
			advanced, err := second.ConsumeOne(ctx, stream, stream, func(message Message, _ *sql.Tx) error {
				if message.MessageID != "wake" {
					t.Errorf("unexpected outbox delivery %q", message.MessageID)
				}
				return nil
			})
			must(t, err)
			if advanced {
				break
			}
			next(t, ctx, ticks.C)
		}
	})

	t.Run("Realtime", func(t *testing.T) {
		opened := 0
		testRealtimeLocalAndRemoteFanoutRecoveryAndNamespace(t, func(string) (*sql.DB, *Broker) {
			opened++
			if opened == 1 {
				return firstDB, first
			}
			return secondDB, second
		})
	})
}
