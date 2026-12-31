package messagebroker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	_ "modernc.org/sqlite"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/realtime"
)

func openBroker(t *testing.T, path string) (*sql.DB, *Broker) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(2000)")
	must(t, err)
	t.Cleanup(func() { must(t, db.Close()) })
	return db, attachBroker(t, db)
}

func attachBroker(t *testing.T, db *sql.DB) *Broker {
	t.Helper()
	broker, err := New(context.Background(), db, Options{
		PollInterval: time.Hour, RealtimePollInterval: 2 * time.Millisecond,
		OnError: func(err error) { t.Log(err) },
	})
	must(t, err)
	t.Cleanup(func() { must(t, broker.Close(context.Background())) })
	return broker
}

type openTestBroker func(name string) (*sql.DB, *Broker)

func testBrokerStorage(t *testing.T, run func(*testing.T, openTestBroker)) {
	t.Helper()
	t.Run("SQLite", func(t *testing.T) {
		dir := t.TempDir()
		run(t, func(name string) (*sql.DB, *Broker) { return openBroker(t, filepath.Join(dir, name+".sqlite")) })
	})
	t.Run("PostgreSQL", func(t *testing.T) { testPostgresBrokerStorage(t, run) })
}

func testPostgresBrokerStorage(t *testing.T, run func(*testing.T, openTestBroker)) {
	t.Helper()
	opts := postgresTestConfig(t, "NOCOBASE_TEST_POSTGRES_DSN")
	admin := openPostgresBrokerDB(t, opts, "public")
	schemas := make(map[string]string)
	run(t, func(name string) (*sql.DB, *Broker) {
		schema, exists := schemas[name]
		if !exists {
			schema = "nb_broker_" + uuid.NewString()
			quoted := pgx.Identifier{schema}.Sanitize()
			_, err := admin.Exec("CREATE SCHEMA " + quoted)
			must(t, err)
			t.Cleanup(func() { _, err := admin.Exec("DROP SCHEMA " + quoted + " CASCADE"); must(t, err) })
			schemas[name] = schema
		}
		db := openPostgresBrokerDB(t, opts, schema)
		return db, attachBroker(t, db)
	})
}

func postgresTestConfig(t *testing.T, env string) *pgx.ConnConfig {
	t.Helper()
	dsn := os.Getenv(env)
	if dsn == "" {
		t.Skipf("set %s to run the PostgreSQL integration test", env)
	}
	opts, err := pgx.ParseConfig(dsn)
	must(t, err)
	return opts
}

func openPostgresBrokerDB(t *testing.T, opts *pgx.ConnConfig, schema string) *sql.DB {
	t.Helper()
	manager, err := database.NewManager(config.Database{Connections: map[string]map[string]any{"main": {
		"dialect": "postgres", "host": opts.Host, "port": int(opts.Port), "username": opts.User,
		"password": opts.Password, "database": opts.Database, "ssl": opts.TLSConfig != nil, "schema": schema,
	}}}, t.TempDir())
	must(t, err)
	t.Cleanup(func() { must(t, manager.Close()) })
	db, err := manager.Open(t.Context(), "")
	must(t, err)
	return db
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestOutboxUsesApplicationID(t *testing.T) {
	testBrokerStorage(t, func(t *testing.T, open openTestBroker) {
		db, broker := open("generated")
		generationErr := errors.New("clock moved backwards")
		broker.options.GenerateID = func() (int64, error) { return 0, generationErr }
		enqueue := func(tx *sql.Tx) error {
			_, err := broker.Enqueue(t.Context(), tx, "orders", Message{MessageID: "event-id"})
			return err
		}
		if err := broker.Transaction(t.Context(), enqueue); !errors.Is(err, generationErr) {
			t.Fatalf("unexpected generation failure: %v", err)
		}
		broker.options.GenerateID = func() (int64, error) { return 72491, nil }
		must(t, broker.Transaction(t.Context(), enqueue))
		var id int64
		must(t, db.QueryRow(`SELECT id FROM message_broker_outbox WHERE message_id = 'event-id'`).Scan(&id))
		if id != 72491 {
			t.Fatalf("outbox used %d instead of the generated row ID", id)
		}
	})
}

func TestOutboxAtomicityAcrossIndependentConnections(t *testing.T) {
	testBrokerStorage(t, testOutboxAtomicity)
}

func testOutboxAtomicity(t *testing.T, open openTestBroker) {
	ctx := context.Background()
	writerDB, writer := open("outbox")
	peerDB, peer := open("outbox")
	otherDB, _ := open("different")
	otherTx, err := otherDB.BeginTx(ctx, nil)
	must(t, err)
	if _, err := writer.Enqueue(ctx, otherTx, "changes", Message{}); err == nil {
		t.Fatal("enqueue accepted a transaction on different broker storage")
	}
	must(t, otherTx.Commit())

	tx, err := writerDB.BeginTx(ctx, nil)
	must(t, err)
	_, err = writer.Enqueue(ctx, tx, "changes", Message{MessageID: "rolled-back"})
	must(t, err)
	if count, err := peer.RelayOnce(ctx); err != nil || count != 0 {
		t.Fatalf("uncommitted relay count %d, error %v", count, err)
	}
	must(t, tx.Rollback())

	tx, err = peerDB.BeginTx(ctx, nil)
	must(t, err)
	_, err = writer.Enqueue(ctx, tx, "changes", Message{Body: make([]byte, MaxOutboxBodyBytes+1)})
	if err == nil {
		t.Fatal("oversized body accepted")
	}
	key, mediaType := "", "application/octet-stream"
	timestamp := time.UnixMilli(1_763_000_000_000)
	id, err := writer.Enqueue(ctx, tx, "changes", Message{
		Key: &key, ContentType: &mediaType, Timestamp: timestamp,
		Headers: map[string]string{"test": "yes"}, Body: make([]byte, MaxOutboxBodyBytes),
	})
	must(t, err)
	must(t, tx.Commit())
	must(t, writer.Close(ctx))
	_, competitor := open("outbox")
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, relay := range []*Broker{peer, competitor} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := relay.RelayOnce(ctx); err != nil {
				t.Error(err)
			}
		}()
	}
	close(start)
	wg.Wait()
	advanced, err := peer.ConsumeOne(ctx, "indexer", "changes", func(message Message, _ *sql.Tx) error {
		if message.MessageID != id || message.Key == nil || *message.Key != "" || message.Headers["test"] != "yes" ||
			message.ContentType == nil || *message.ContentType != mediaType || len(message.Body) != MaxOutboxBodyBytes || !message.Timestamp.Equal(timestamp) {
			t.Error("outbox message or its metadata was lost")
		}
		return nil
	})
	must(t, err)
	if !advanced {
		t.Fatal("committed outbox row was lost")
	}
	advanced, err = peer.ConsumeOne(ctx, "indexer", "changes", func(Message, *sql.Tx) error { return nil })
	must(t, err)
	if advanced {
		t.Fatal("transport has an extra message")
	}
}

func TestFailedOutboxDeliveryPersistsRetryAndKeepsBatchMoving(t *testing.T) {
	testBrokerStorage(t, testFailedOutboxDelivery)
}

func testFailedOutboxDelivery(t *testing.T, open openTestBroker) {
	ctx := context.Background()
	db, broker := open("retry")
	fail := `CREATE TRIGGER fail_message BEFORE INSERT ON message_broker_sqlite_messages
		WHEN json_extract(NEW.body, '$.messageId') = 'failing' BEGIN SELECT RAISE(ABORT, 'transport down'); END`
	drop := `DROP TRIGGER fail_message`
	if broker.postgres {
		fail = `CREATE FUNCTION fail_message() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				IF convert_from(NEW.body, 'UTF8')::json->>'messageId' = 'failing' THEN RAISE EXCEPTION 'transport down'; END IF;
				RETURN NEW;
			END $$;
			CREATE TRIGGER fail_message BEFORE INSERT ON message_broker_sqlite_messages FOR EACH ROW EXECUTE FUNCTION fail_message()`
		drop += ` ON message_broker_sqlite_messages`
	}
	_, err := db.Exec(fail)
	must(t, err)
	key := "a"
	tx, err := db.BeginTx(ctx, nil)
	must(t, err)
	for _, message := range []Message{{MessageID: "failing", Key: &key}, {MessageID: "hold", Key: &key}, {MessageID: "send"}} {
		_, err := broker.Enqueue(ctx, tx, "events", message)
		must(t, err)
	}
	must(t, tx.Commit())
	before := time.Now().UnixMilli()
	_, err = broker.RelayOnce(ctx)
	must(t, err)
	var attempts, next int64
	var lastError string
	var sent sql.NullInt64
	must(t, db.QueryRow(`SELECT attempts, next_attempt_at, last_error, sent_at FROM message_broker_outbox WHERE message_id = 'failing'`).Scan(&attempts, &next, &lastError, &sent))
	if attempts != 1 || next < before+2000 || lastError == "" || sent.Valid {
		t.Fatalf("retry state %d %d %q %v", attempts, next-before, lastError, sent)
	}
	must(t, db.QueryRow(`SELECT sent_at FROM message_broker_outbox WHERE message_id = 'hold'`).Scan(&sent))
	if sent.Valid {
		t.Fatal("same-key row bypassed the failure in the same round")
	}
	must(t, db.QueryRow(`SELECT sent_at FROM message_broker_outbox WHERE message_id = 'send'`).Scan(&sent))
	if !sent.Valid {
		t.Fatal("independent row was held back")
	}
	_, err = db.Exec(drop + `; UPDATE message_broker_outbox SET next_attempt_at = 0 WHERE message_id = 'failing'`)
	must(t, err)
	peerDB, peer := open("retry")
	must(t, peer.Start(ctx))
	deadline := time.After(2 * time.Second)
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		var pending int
		must(t, peerDB.QueryRow(`SELECT COUNT(*) FROM message_broker_outbox WHERE sent_at IS NULL`).Scan(&pending))
		if pending == 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("restarted relay did not deliver pending rows")
		case <-tick.C:
		}
	}
	must(t, peerDB.QueryRow(`SELECT attempts, COALESCE(last_error, '') FROM message_broker_outbox WHERE message_id = 'failing'`).Scan(&attempts, &lastError))
	if attempts != 1 || lastError != "" {
		t.Fatalf("sent retry retained unexpected state %d %q", attempts, lastError)
	}
	must(t, peer.Transaction(ctx, func(tx *sql.Tx) error {
		_, err := peer.Enqueue(ctx, tx, "events", Message{MessageID: "after-start"})
		return err
	}))
	for {
		must(t, peerDB.QueryRow(`SELECT sent_at FROM message_broker_outbox WHERE message_id = 'after-start'`).Scan(&sent))
		if sent.Valid {
			break
		}
		select {
		case <-deadline:
			t.Fatal("commit did not wake the running relay")
		case <-tick.C:
		}
	}
}

func TestInboxRollbackRedeliveryAndFanout(t *testing.T) {
	testBrokerStorage(t, testInboxRollbackRedeliveryAndFanout)
}

func testInboxRollbackRedeliveryAndFanout(t *testing.T, open openTestBroker) {
	ctx := context.Background()
	db, first := open("inbox")
	_, second := open("inbox")
	_, err := db.Exec(`CREATE TABLE handled (message TEXT PRIMARY KEY)`)
	must(t, err)
	for range 2 {
		_, err := first.Publish(ctx, "records", Message{MessageID: "repeat", Body: []byte("updated")})
		must(t, err)
	}
	failed := errors.New("handler failed after writing")
	handle := func(message Message, tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO handled (message) VALUES (?)`, string(message.Body))
		return err
	}
	advanced, err := first.ConsumeOne(ctx, "search", "records", func(message Message, tx *sql.Tx) error {
		if err := handle(message, tx); err != nil {
			return err
		}
		return failed
	})
	if advanced || !errors.Is(err, failed) {
		t.Fatalf("failed delivery returned %v, %v", advanced, err)
	}
	advanced, err = second.ConsumeOne(ctx, "search", "records", handle)
	must(t, err)
	if !advanced {
		t.Fatal("failed transaction did not redeliver across instances")
	}
	advanced, err = first.ConsumeOne(ctx, "search", "records", handle)
	must(t, err)
	if !advanced {
		t.Fatal("durable cursor did not advance over the duplicate")
	}
	advanced, err = first.ConsumeOne(ctx, "audit", "records", func(message Message, _ *sql.Tx) error {
		if message.MessageID != "repeat" {
			t.Fatalf("unexpected fanout message ID %q", message.MessageID)
		}
		return nil
	})
	must(t, err)
	if !advanced {
		t.Fatal("independent subscription missed the message")
	}
	duplicate, err := second.Process(ctx, "search", "unrelated", func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO handled (message) VALUES ('updated')`)
		return err
	})
	if duplicate || err == nil {
		t.Fatalf("handler unique violation returned duplicate=%v, error=%v", duplicate, err)
	}
	duplicate, err = first.Process(ctx, "search", "unrelated", func(*sql.Tx) error { return nil })
	must(t, err)
	if duplicate {
		t.Fatal("handler failure left an inbox claim")
	}
}

func TestConcurrentConsumersAdvanceOneDurableCursor(t *testing.T) {
	testBrokerStorage(t, func(t *testing.T, open openTestBroker) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		_, first := open("cursor")
		_, second := open("cursor")
		for _, id := range []string{"initial", "first", "second"} {
			_, err := first.Publish(ctx, "changes", Message{MessageID: id})
			must(t, err)
		}
		consume := func(b *Broker, handler func(Message, *sql.Tx) error) error {
			advanced, err := b.ConsumeOne(ctx, "index", "changes", handler)
			if err == nil && !advanced {
				return errors.New("durable cursor did not advance")
			}
			return err
		}
		must(t, consume(first, func(Message, *sql.Tx) error { return nil }))
		started := make(chan string, 1)
		release := make(chan struct{})
		firstResult := make(chan error, 1)
		go func() {
			firstResult <- consume(first, func(message Message, _ *sql.Tx) error {
				started <- message.MessageID
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
		}()
		if id := next(t, ctx, started); id != "first" {
			t.Fatalf("first consumer delivered %q", id)
		}
		secondStarted := make(chan struct{})
		secondResult := make(chan error, 1)
		secondMessage := make(chan string, 1)
		go func() {
			close(secondStarted)
			secondResult <- consume(second, func(message Message, _ *sql.Tx) error {
				secondMessage <- message.MessageID
				return nil
			})
		}()
		<-secondStarted
		select {
		case err := <-secondResult:
			t.Fatalf("competing consumer finished before the first committed: %v", err)
		case <-time.After(15 * time.Millisecond):
		}
		close(release)
		must(t, next(t, ctx, firstResult))
		must(t, next(t, ctx, secondResult))
		if id := next(t, ctx, secondMessage); id != "second" {
			t.Fatalf("second consumer delivered %q", id)
		}
	})
}

func TestCleanupPreservesPendingRowsAndDurableMessages(t *testing.T) {
	testBrokerStorage(t, testCleanupPreservesPendingRowsAndDurableMessages)
}

func testCleanupPreservesPendingRowsAndDurableMessages(t *testing.T, open openTestBroker) {
	ctx := context.Background()
	db, broker := open("retention")
	pending, err := db.BeginTx(ctx, nil)
	must(t, err)
	_, err = broker.Enqueue(ctx, pending, "records", Message{MessageID: "pending"})
	must(t, err)
	_, err = broker.Enqueue(ctx, pending, "records", Message{MessageID: "sent"})
	must(t, err)
	must(t, pending.Commit())
	_, err = db.Exec(`UPDATE message_broker_outbox SET next_attempt_at = ? WHERE message_id = 'pending'`, time.Now().Add(24*time.Hour).UnixMilli())
	must(t, err)
	_, err = broker.RelayOnce(ctx)
	must(t, err)
	_, err = broker.Process(ctx, "index", "seen", func(*sql.Tx) error { return nil })
	must(t, err)
	past := time.Now().Add(-time.Hour).UnixMilli()
	must(t, broker.insertMessage(ctx, db, "records", realtimeControl, realtime.BrokerControl{Namespace: "records"}, &past))
	must(t, broker.cleanup(ctx, time.Now().Add(8*24*time.Hour)))
	var row string
	must(t, db.QueryRow(`SELECT message_id FROM message_broker_outbox`).Scan(&row))
	if row != "pending" {
		t.Fatalf("cleanup preserved %q instead of pending row", row)
	}
	duplicate, err := broker.Process(ctx, "index", "seen", func(*sql.Tx) error { return nil })
	must(t, err)
	if duplicate {
		t.Fatal("expired inbox claim survived cleanup")
	}
	advanced, err := broker.ConsumeOne(ctx, "index", "records", func(message Message, _ *sql.Tx) error {
		if message.MessageID != "sent" {
			t.Fatalf("unexpected retained message %q", message.MessageID)
		}
		return nil
	})
	must(t, err)
	if !advanced {
		t.Fatal("outbox cleanup erased the durable business message")
	}
	var expired int
	must(t, db.QueryRow(`SELECT COUNT(*) FROM message_broker_sqlite_messages WHERE kind = ?`, realtimeControl).Scan(&expired))
	if expired != 0 {
		t.Fatal("expired realtime control survived cleanup")
	}
}

func TestRealtimeLocalAndRemoteFanoutRecoveryAndNamespace(t *testing.T) {
	testBrokerStorage(t, testRealtimeLocalAndRemoteFanoutRecoveryAndNamespace)
}

func testRealtimeLocalAndRemoteFanoutRecoveryAndNamespace(t *testing.T, open openTestBroker) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, first := open("realtime")
	_, second := open("realtime")
	sender := first.Realtime("one")
	peer := second.Realtime("one")
	other := second.Realtime("two")
	local := make(chan realtime.BrokerEvent, 4)
	remote := make(chan realtime.BrokerEvent, 4)
	otherEvents := make(chan realtime.BrokerEvent, 4)
	controls := make(chan realtime.BrokerControl, 4)
	states := make(chan realtime.BrokerState, 4)
	recovered := make(chan struct{}, 1)
	setup := func(adapter *RealtimeAdapter, receive func(realtime.BrokerEvent) error, callbacks realtime.BrokerCallbacks) {
		t.Helper()
		must(t, adapter.Setup(ctx, receive, callbacks))
		t.Cleanup(func() { must(t, adapter.Shutdown(context.Background())) })
	}
	setup(sender, func(event realtime.BrokerEvent) error { local <- event; return nil }, realtime.BrokerCallbacks{})
	event := func(id, namespace string) realtime.BrokerEvent {
		return realtime.BrokerEvent{EventID: id, Namespace: namespace, Payload: json.RawMessage(`{"state":1}`)}
	}
	must(t, sender.Publish(ctx, event("historical", "one")))
	if got := next(t, ctx, local); got.EventID != "historical" {
		t.Fatalf("expected local publisher delivery, got %q", got.EventID)
	}
	failed := false
	setup(peer, func(event realtime.BrokerEvent) error {
		if !failed && event.EventID == "retry" {
			failed = true
			return errors.New("temporary delivery failure")
		}
		remote <- event
		return nil
	}, realtime.BrokerCallbacks{
		OnStateChange: func(state realtime.BrokerState) { states <- state },
		OnRecovery:    func() { recovered <- struct{}{} }, OnControl: func(control realtime.BrokerControl) { controls <- control },
	})
	setup(other, func(event realtime.BrokerEvent) error { otherEvents <- event; return nil }, realtime.BrokerCallbacks{})
	must(t, sender.Publish(ctx, event("retry", "one")))
	must(t, sender.Publish(ctx, event("after", "one")))
	control := realtime.BrokerControl{Namespace: "one", Origin: "sender", Kind: realtime.DisconnectSession, SubjectID: "session"}
	must(t, sender.PublishControl(ctx, control))
	if got := next(t, ctx, remote); got.EventID != "retry" || string(got.Payload) != `{"state":1}` {
		t.Fatalf("unexpected remote event %+v", got)
	}
	if got := next(t, ctx, remote); got.EventID != "after" {
		t.Fatalf("out-of-order delivery %q", got.EventID)
	}
	if got := next(t, ctx, controls); got != control {
		t.Fatalf("unexpected control %+v", got)
	}
	next(t, ctx, recovered)
	for _, want := range []realtime.BrokerState{realtime.BrokerReady, realtime.BrokerRecovering, realtime.BrokerReady} {
		if got := next(t, ctx, states); got != want {
			t.Fatalf("expected state %q, got %q", want, got)
		}
	}
	must(t, other.Publish(ctx, event("isolated", "two")))
	if got := next(t, ctx, otherEvents); got.EventID != "isolated" {
		t.Fatalf("namespace leaked event %q", got.EventID)
	}
}

func TestPostgreSQLBrokerUsesPreparedSchema(t *testing.T) {
	opts := postgresTestConfig(t, "NOCOBASE_TEST_POSTGRES_DSN")
	ctx := t.Context()
	admin := openPostgresBrokerDB(t, opts, "public")
	schema := "nb_broker_" + uuid.NewString()
	quoted := pgx.Identifier{schema}.Sanitize()
	_, err := admin.ExecContext(ctx, "CREATE SCHEMA " + quoted)
	must(t, err)
	t.Cleanup(func() {
		_, err := admin.Exec("DROP SCHEMA " + quoted + " CASCADE")
		must(t, err)
	})
	db := openPostgresBrokerDB(t, opts, schema)
	_, err = db.ExecContext(ctx, `CREATE TABLE message_broker_sqlite_identity (
		singleton integer PRIMARY KEY, token bytea NOT NULL)`)
	must(t, err)
	broker, err := New(ctx, db, Options{SkipSchemaInstall: true})
	must(t, err)
	defer func() { must(t, broker.Close(ctx)) }()
	var installed bool
	must(t, db.QueryRowContext(ctx, `SELECT to_regclass('message_broker_outbox') IS NOT NULL`).Scan(&installed))
	if installed {
		t.Fatal("opening the broker changed the prepared schema")
	}
	installer, err := New(ctx, db, Options{})
	must(t, err)
	defer func() { must(t, installer.Close(ctx)) }()
	must(t, broker.Transaction(ctx, func(tx *sql.Tx) error {
		_, err := broker.Enqueue(ctx, tx, "orders", Message{MessageID: "prepared-broker"})
		return err
	}))
}

func TestPostgreSQLStockBrokerLifecycle(t *testing.T) {
	opts := postgresTestConfig(t, "NOCOBASE_TEST_POSTGRES_STOCK_DSN")
	db := openPostgresBrokerDB(t, opts, "public")
	// Stock already has the migration-managed outbox and inbox.
	var stockOutbox, stockInbox bool
	must(t, db.QueryRow(`SELECT to_regclass('message_broker_outbox') IS NOT NULL,
		to_regclass('message_broker_inbox') IS NOT NULL`).Scan(&stockOutbox, &stockInbox))
	if !stockOutbox || !stockInbox {
		t.Fatal("stock broker migrations have not been applied")
	}
	broker := attachBroker(t, db)
	ctx := t.Context()
	publisher := "stock-test-" + uuid.NewString()
	must(t, broker.Start(ctx))
	must(t, broker.Transaction(ctx, func(tx *sql.Tx) error {
		_, err := broker.Enqueue(ctx, tx, publisher, Message{MessageID: "migrated-stock"})
		return err
	}))
	deadline, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	ticks := time.NewTicker(5 * time.Millisecond)
	defer ticks.Stop()
	for {
		advanced, err := broker.ConsumeOne(deadline, publisher, publisher, func(message Message, _ *sql.Tx) error {
			if message.MessageID != "migrated-stock" {
				t.Fatalf("delivered unexpected stock message %q", message.MessageID)
			}
			return nil
		})
		must(t, err)
		if advanced {
			break
		}
		next(t, deadline, ticks.C)
	}
	must(t, broker.Close(ctx))
}

func next[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		var zero T
		return zero
	}
}
