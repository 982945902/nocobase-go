package application

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/messagebroker"
)

func TestPostgresMessageBrokerPlugin(t *testing.T) {
	ctx := t.Context()
	cfg, _ := stagePostgresPlugins(t, `{"messageBroker":{"default":"memory","backends":{"memory":{"adapter":"inMemory","subscriptions":{"orderShipments":{"topic":"orderEvents"},"customerOrderStats":{"topic":"orderEvents"}}}}}}`, "app-plugin-message-broker-example")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	app, err := Start(ctx, cfg)
	check(err)
	defer func() {
		if app != nil {
			if err := app.Close(); err != nil {
				t.Error(err)
			}
		}
	}()
	const owner = "@nocobase/app-plugin-message-broker-example"
	const token = "messageBrokerExampleServiceToken"
	place := func(tx *sql.Tx, id string, total int) error {
		t.Helper()
		out, err := app.plugins.CallService(ctx, owner, tx, token, "placeOrder", map[string]any{"id": id, "customer": "shop", "total": total})
		if err != nil {
			return err
		}
		var row struct {
			ID, Customer, Status string
			Total                int
		}
		if err := json.Unmarshal(out, &row); err != nil {
			return err
		}
		if row.ID != id || row.Status != "placed" || row.Total != total || row.Customer != "shop" {
			return errors.New("wrong order receipt")
		}
		return nil
	}
	if _, err := app.plugins.CallService(ctx, owner, nil, "databaseManagerToken", "transaction"); err == nil {
		t.Fatal("internal service was exposed")
	}
	if _, err := app.plugins.CallService(ctx, owner, nil, token, "constructor"); err == nil {
		t.Fatal("unsafe service method")
	}
	abort := errors.New("cancel business change")
	err = app.broker.Transaction(ctx, func(tx *sql.Tx) error {
		if err := place(tx, "aborted", 333); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM message_broker_outbox WHERE message_id='order-placed:aborted'`).Scan(&count); err != nil {
			return err
		}
		if count != 1 {
			return errors.New("missing outbox record before rollback")
		}
		return abort
	})
	if !errors.Is(err, abort) {
		t.Fatal(err)
	}
	await := func(query string, want int) {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		for {
			var value int
			check(app.db.QueryRowContext(ctx, query).Scan(&value))
			if value == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s = %d, want %d", query, value, want)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	await(`SELECT count(*) FROM message_broker_example_orders`, 0)
	await(`SELECT count(*) FROM message_broker_outbox WHERE publisher='orderEvents'`, 0)
	payload := bytes.Repeat([]byte{0, 128, 255}, messagebroker.MaxOutboxBodyBytes/3)
	binary := func(tx *sql.Tx, body []byte) error {
		_, err := app.broker.Enqueue(ctx, tx, "binary", messagebroker.Message{MessageID: "raw", Body: body, Headers: map[string]string{"name": "订单"}})
		return err
	}
	if err := app.broker.Transaction(ctx, func(tx *sql.Tx) error { return binary(tx, append(payload, 0)) }); err == nil || !strings.Contains(err.Error(), "65535") {
		t.Fatalf("oversized broker body: %v", err)
	}
	check(app.broker.Transaction(ctx, func(tx *sql.Tx) error { return binary(tx, payload) }))
	await(`SELECT count(*) FROM message_broker_outbox WHERE publisher='binary' AND sent_at IS NOT NULL`, 1)
	var wire []byte
	check(app.db.QueryRowContext(ctx, `SELECT body FROM message_broker_sqlite_messages WHERE stream='binary'`).Scan(&wire))
	var received messagebroker.Message
	check(json.Unmarshal(wire, &received))
	if !bytes.Equal(received.Body, payload) || received.Headers["name"] != "订单" || received.MessageID != "raw" {
		t.Fatal("binary message changed in relay")
	}
	check(place(nil, "one", 1200))
	if err := place(nil, "one", 700); err == nil {
		t.Fatal("duplicate primary key accepted")
	}
	await(`SELECT count(*) FROM message_broker_inbox WHERE message_id='order-placed:one'`, 2)
	publish := func(topic, id, body string) {
		t.Helper()
		_, err := app.broker.Publish(ctx, topic, messagebroker.Message{MessageID: id, Body: []byte(body)})
		check(err)
	}
	publish("orderEvents", "order-placed:one", `{"orderId":"one","customer":"shop","total":1200}`)
	check(app.broker.Transaction(ctx, func(tx *sql.Tx) error { return place(tx, "two", 300) }))
	await(`SELECT count(*) FROM message_broker_inbox WHERE message_id='order-placed:two'`, 2)
	await(`SELECT count(*) FROM message_broker_example_shipments`, 2)
	await(`SELECT count(*) FROM message_broker_example_customer_stats WHERE customer='shop' AND order_count=2 AND total_spent=1500`, 1)
	await(`SELECT count(*) FROM message_broker_outbox WHERE publisher='orderEvents' AND sent_at IS NOT NULL`, 2)
	publish("paymentEvents", "p1", `{"paymentId":"p1","orderId":"one","amount":1200}`)
	publish("paymentEvents", "p1", `{"paymentId":"p1","orderId":"two","amount":300}`)
	publish("paymentEvents", "p2", `{"paymentId":"p2","orderId":"absent","amount":10}`)
	publish("paymentEvents", "p3", `{"paymentId":"p3","orderId":"two","amount":-1}`)
	publish("paymentEvents", "p4", `invalid`)
	await(`SELECT count(*) FROM message_broker_dead_letters WHERE subscription='paymentEvents' AND attempts=1`, 3)
	await(`SELECT count(*) FROM message_broker_example_orders WHERE id='one' AND status='paid'`, 1)
	await(`SELECT count(*) FROM message_broker_example_orders WHERE id='two' AND status='placed'`, 1)
	await(`SELECT count(*) FROM message_broker_inbox WHERE subscription='paymentEvents'`, 1)
	for id, text := range map[string]string{"p2": "unknown order absent", "p3": "does not match the schema", "p4": "Cannot decode"} {
		var reason string
		check(app.db.QueryRowContext(ctx, `SELECT reason FROM message_broker_dead_letters WHERE message_id=?`, id).Scan(&reason))
		if !strings.Contains(reason, text) {
			t.Fatal("unexpected rejection for", id, reason)
		}
	}
	_, err = app.db.ExecContext(ctx, `ALTER TABLE message_broker_sqlite_messages ADD CONSTRAINT broker_test_unavailable CHECK (stream <> 'outage')`)
	check(err)
	started := time.Now().UnixMilli()
	check(app.broker.Transaction(ctx, func(tx *sql.Tx) error {
		for _, topic := range []string{"outage", "unaffected"} {
			if _, err := app.broker.Enqueue(ctx, tx, topic, messagebroker.Message{MessageID: "retry-" + topic, Body: []byte{1, 2, 3}}); err != nil {
				return err
			}
		}
		return nil
	}))
	await(`SELECT count(*) FROM message_broker_outbox WHERE publisher='unaffected' AND sent_at IS NOT NULL`, 1)
	var tries int
	var next int64
	check(app.db.QueryRowContext(ctx, `SELECT attempts,next_attempt_at FROM message_broker_outbox WHERE publisher='outage' AND sent_at IS NULL AND last_error IS NOT NULL`).Scan(&tries, &next))
	if tries != 1 || next < started+2000 {
		t.Fatalf("retry not persisted: attempts=%d, delay=%d", tries, next-started)
	}
	_, err = app.db.ExecContext(ctx, `ALTER TABLE message_broker_sqlite_messages DROP CONSTRAINT broker_test_unavailable`)
	check(err)
	_, err = app.db.ExecContext(ctx, `UPDATE message_broker_outbox SET next_attempt_at=0 WHERE publisher='outage'`)
	check(err)
	check(app.Close())
	app, err = Start(ctx, cfg)
	check(err)
	await(`SELECT count(*) FROM message_broker_outbox WHERE publisher='outage' AND attempts=1 AND sent_at IS NOT NULL AND last_error IS NULL`, 1)
	await(`SELECT count(*) FROM message_broker_sqlite_messages WHERE stream IN ('outage','unaffected')`, 2)
	publish("paymentEvents", "p1", `{"paymentId":"p1","orderId":"two","amount":300}`)
	publish("paymentEvents", "p5", `{"paymentId":"p5","orderId":"one","amount":1200}`)
	await(`SELECT count(*) FROM message_broker_inbox WHERE subscription='paymentEvents'`, 2)
	await(`SELECT count(*) FROM message_broker_example_orders WHERE id='two' AND status='placed'`, 1)
	await(`SELECT count(*) FROM message_broker_dead_letters`, 3)
}
