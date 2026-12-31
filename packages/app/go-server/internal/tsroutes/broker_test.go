package tsroutes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/messagebroker"
	"nocobase.local/server/internal/script"
)

type brokerTestInstance func(context.Context, json.RawMessage) (json.RawMessage, error)

func (i brokerTestInstance) Invoke(ctx context.Context, input json.RawMessage) (json.RawMessage, error) {
	return i(ctx, input)
}

func (brokerTestInstance) Close() error { return nil }

func TestBrokerDeliveryAbandonsUnavailableInstance(t *testing.T) {
	for _, invokeErr := range []error{script.ErrClosed, context.Canceled, context.DeadlineExceeded} {
		instance := brokerTestInstance(func(context.Context, json.RawMessage) (json.RawMessage, error) {
			return nil, invokeErr
		})
		var delay time.Duration
		err := deliverMessage(t.Context(), instance, "worker", messagebroker.Message{Body: []byte(`{}`)}, nil, &delay)
		if !errors.Is(err, messagebroker.ErrDeliveryAbandoned) {
			t.Errorf("unavailable invocation %v produced %v", invokeErr, err)
		}
	}
}

func TestBrokerConsumersBoundedConcurrency(t *testing.T) {
	dsn := os.Getenv("NOCOBASE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set NOCOBASE_TEST_POSTGRES_DSN to run the PostgreSQL integration test")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	opts, err := pgx.ParseConfig(dsn)
	check(err)
	admin, err := pgx.ConnectConfig(ctx, opts)
	check(err)
	defer admin.Close(context.Background())
	schema := "nb_broker_bridge_" + uuid.NewString()
	quoted := pgx.Identifier{schema}.Sanitize()
	_, err = admin.Exec(ctx, "CREATE SCHEMA "+quoted)
	check(err)
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, err := admin.Exec(cleanup, "DROP SCHEMA "+quoted+" CASCADE")
		check(err)
	}()
	manager, err := database.NewManager(config.Database{Connections: map[string]map[string]any{"main": {
		"dialect": "postgres", "host": opts.Host, "port": int(opts.Port), "username": opts.User,
		"password": opts.Password, "database": opts.Database, "ssl": opts.TLSConfig != nil, "schema": schema,
	}}}, t.TempDir())
	check(err)
	defer manager.Close()
	db, err := manager.Open(ctx, "")
	check(err)
	service, err := messagebroker.New(ctx, db, messagebroker.Options{})
	check(err)
	defer service.Close(context.Background())
	_, err = db.ExecContext(ctx, `CREATE TABLE handled (message_id text PRIMARY KEY)`)
	check(err)

	var consumers brokerConsumers
	binding := &BrokerBinding{Service: service, Subscriptions: map[string]Subscription{
		"worker": {Topic: "events", Concurrency: 2, Ordered: true, MaxAttempts: 1},
	}}
	if err := consumers.bind(binding, []string{"other"}); err == nil {
		t.Fatal("accepted a subscription without a grant")
	}
	check(consumers.bind(binding, []string{"worker"}))
	for _, id := range []string{"one", "two", "three"} {
		_, err := service.Publish(ctx, "events", messagebroker.Message{MessageID: id, Body: []byte(`{"value":1}`)})
		check(err)
	}
	called := make(chan string, 3)
	finished := make(chan struct{}, 3)
	permits := make(chan struct{}, 3)
	instance := brokerTestInstance(func(ctx context.Context, input json.RawMessage) (json.RawMessage, error) {
		var invocation struct {
			Delivery struct {
				Name    string
				Message struct{ MessageID string }
			}
		}
		if err := json.Unmarshal(input, &invocation); err != nil {
			return nil, err
		}
		tx, ok := ctx.Value(borrowedKey{}).(*sql.Tx)
		if !ok || invocation.Delivery.Name != "worker" {
			return nil, errors.New("delivery did not receive the granted handler and inbox transaction")
		}
		id := invocation.Delivery.Message.MessageID
		if _, err := tx.ExecContext(ctx, `INSERT INTO handled VALUES (?)`, id); err != nil {
			return nil, err
		}
		called <- id
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-permits:
		}
		finished <- struct{}{}
		return json.RawMessage(`{"value":{"kind":"ack"}}`), nil
	})
	consumers.start(instance, nil)
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		check(consumers.stop(cleanup))
	}()
	for range 2 {
		select {
		case <-called:
		case <-ctx.Done():
			t.Fatal("two workers did not enter their handlers")
		}
	}
	select {
	case id := <-called:
		t.Fatalf("third delivery %q entered while both workers were busy", id)
	case <-time.After(150 * time.Millisecond):
	}
	permits <- struct{}{}
	select {
	case <-called:
	case <-ctx.Done():
		t.Fatal("third delivery did not use the freed worker")
	}
	permits <- struct{}{}
	permits <- struct{}{}
	for range 3 {
		select {
		case <-finished:
		case <-ctx.Done():
			t.Fatal("worker did not return from handler")
		}
	}
	for {
		var rows int
		check(db.QueryRowContext(ctx, `SELECT COUNT(*) FROM handled`).Scan(&rows))
		if rows == 3 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("committed %d deliveries, want 3: %v", rows, ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
}
