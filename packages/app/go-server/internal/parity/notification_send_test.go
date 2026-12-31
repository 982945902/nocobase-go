package parity

import (
	"database/sql"
	"reflect"
	"testing"
	"time"
)

func directNoticeFixture(slug string) providerFixture {
	name := "@local/app-plugin-" + slug
	return providerFixture{name, `
import { Hono } from 'hono';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineApiRoutes } from '@nocobase/app-server/router';
import { ServiceProvider } from '@nocobase/service-provider';
import { authenticationToken } from '@nocobase/app-plugin-authentication';
import { notificationServiceToken } from '@nocobase/app-plugin-notification/server';
class Sender extends ServiceProvider {
  name = '` + slug + `';
  boot() { this.service = this.app.container.resolve(notificationServiceToken); }
}
export default defineServerPlugin({packageName:'` + name + `',baseDir:import.meta.dirname,serviceProviders:[Sender],
  routes:[defineApiRoutes(({container}) => {
    const router = new Hono(), service = container.resolve(notificationServiceToken);
    const events = new Map(), subscriptions = new Map();
    router.use('/` + slug + `/*',container.resolve(authenticationToken).required());
    router.post('/` + slug + `/dispatch',async c=>{
      const {op,key,id,input} = await c.req.json();
      try {
        if (op === 'subscribe') {
          const seen = [];
          events.set(key, seen);
          subscriptions.set(key, service.onStatusChanged(input, async event => {
            seen.push(event);
            if (key === 'throws') throw Error('listener failure');
          }));
          return c.json({subscribed:true});
        }
        if (op === 'events') return c.json({events:events.get(key)});
        if (op === 'off') {
          subscriptions.get(key)();
          subscriptions.get(key)();
          return c.json({events:events.get(key)});
        }
        if (op === 'send') return c.json({result:await service.send(input)});
        if (op === 'retry') return c.json({result:await service.retryDelivery(input)});
        if (op === 'read') return c.json({result:await service.getNotification(id)});
        if (op === 'key') return c.json({result:await service.getByIdempotencyKey(key)});
        throw Error('unexpected operation');
      } catch(error) { return c.json({error:error.message,code:error.code,name:error.name}); }
    });
    return router;
  })],
});`}
}

func exerciseNotificationSend(t *testing.T, original, native testApp, password string, databases [2]*sql.DB) {
	t.Helper()
	var baseline record
	for index, app := range []testApp{original, native} {
		t.Run([]string{"original-send", "native-send"}[index], func(t *testing.T) {
			db := databases[index]
			user := mutationString(t, mutationObject(t, app.post(t, "auth/sign-in/username", record{"username": "parityroot", "password": password}, "", 200), "user"), "id")
			results := record{}
			call := func(body record) record {
				t.Helper()
				return app.post(t, "notice-sender/dispatch", body, "", 200)
			}
			send := func(input record) record { return call(record{"op": "send", "input": input}) }
			read := func(op, id, key string) record { return call(record{"op": op, "id": id, "key": key}) }
			for _, op := range []string{"key", "read"} {
				if len(read(op, "absent", "absent")) != 0 {
					t.Fatal("unknown receipt did not return undefined")
				}
			}
			for step, input := range map[string]record{
				"key": {"idempotencyKey": " invalid "}, "messages": {"idempotencyKey": "draft", "messages": record{}},
				"body":   {"idempotencyKey": "draft", "messages": record{"inbox": record{"to": user, "title": "Hello"}}},
				"source": {"idempotencyKey": "draft", "source": record{"type": ""}},
				"atomic": {"idempotencyKey": "draft", "messages": record{"inbox": record{"to": user, "title": "Draft", "body": "Invalid"}, "second": record{"to": []string{}}}},
			} {
				reply := send(input)
				if reply["error"] == nil {
					t.Fatalf("accepted invalid %s", step)
				}
				results[step] = reply
			}
			if len(read("key", "", "draft")) != 0 {
				t.Fatal("invalid message persisted")
			}
			const key = "direct-dispatch"
			subscribe := func(label string, filter record) {
				t.Helper()
				if call(record{"op": "subscribe", "key": label, "input": filter})["subscribed"] != true {
					t.Fatal("could not register status listener", label)
				}
			}
			waitForEvent := func(label string, state record) {
				t.Helper()
				deadline := time.Now().Add(4 * time.Second)
				for {
					events := call(record{"op": "events", "key": label})["events"].([]any)
					if len(events) != 0 && reflect.DeepEqual(events[len(events)-1], state) {
						return
					}
					if time.Now().After(deadline) {
						t.Fatalf("%s did not deliver matching status after %d events", label, len(events))
					}
					time.Sleep(20 * time.Millisecond)
				}
			}
			for _, filter := range []record{{}, {"idempotencyKey": " untrimmed"}} {
				reply := call(record{"op": "subscribe", "key": "invalid", "input": filter})
				if reply["error"] == nil {
					t.Fatal("invalid subscription accepted")
				}
				results["bad subscription "+mutationString(t, reply, "error")] = reply
			}
			subscribe("throws", record{"idempotencyKey": key})
			subscribe("changing", record{"idempotencyKey": key})
			subscribe("unrelated", record{"idempotencyKey": "other-dispatch"})
			if _, err := db.ExecContext(t.Context(), `INSERT INTO "user" (id,name,email,created_at,updated_at) VALUES ('parcel-recipient','Receiver','receiver@example.test',NOW(),NOW())`); err != nil {
				t.Fatal("could not create dispatch recipient")
			}
			msg := record{"to": []string{"parcel-recipient", "missing-recipient"}, "title": "Parcel", "body": "Confirm receipt"}
			input := record{"idempotencyKey": key, "messages": record{"inbox": msg}, "source": record{"type": "shipping", "referenceId": "A17", "label": "  Shipping  ", "path": "/shipments/A17"}}
			first := mutationObject(t, send(input), "result")
			id := mutationString(t, first, "notificationId")
			if first["deduplicated"] != false || first["idempotencyKey"] != key || len(first["deliveries"].([]any)) != 2 {
				t.Fatal("invalid send receipt")
			}
			settle := func(attempt int) record {
				t.Helper()
				deadline := time.Now().Add(5 * time.Second)
				for {
					state := mutationObject(t, read("read", id, ""), "result")
					if state["terminal"] == true && state["status"] == "partial" {
						for _, raw := range state["deliveries"].([]any) {
							item := raw.(record)
							if item["status"] == "failed" && item["attemptCount"] == float64(attempt) {
								return state
							}
						}
					}
					if time.Now().After(deadline) {
						t.Fatalf("terminal state %v, summary %v", state["status"], state["summary"])
					}
					time.Sleep(20 * time.Millisecond)
				}
			}
			status := settle(1)
			waitForEvent("changing", status)
			waitForEvent("throws", status)
			subscribe("current", record{"notificationId": id})
			waitForEvent("current", status)
			before := call(record{"op": "off", "key": "changing"})["events"]
			if !reflect.DeepEqual(status, mutationObject(t, read("key", "", key), "result")) || status["requiresAction"] != true || status["idempotencyKey"] != key || status["notificationId"] != id {
				t.Fatal("receipt differs by lookup")
			}
			results["summary"] = status["summary"]
			if _, err := time.Parse(time.RFC3339Nano, mutationString(t, status, "updatedAt")); err != nil {
				t.Fatal("status timestamp invalid")
			}
			ids := map[string]string{}
			for _, raw := range status["deliveries"].([]any) {
				item := raw.(record)
				state := mutationString(t, item, "status")
				ids[state] = mutationString(t, item, "id")
				if item["messageSnapshot"] != nil || item["recipientSnapshot"] != nil || item["channelName"] != "inbox" || item["channelType"] != "in-app" || mutationObject(t, item, "provider")["type"] != "in-app" {
					t.Fatal("unexpected delivery projection")
				}
				if state == "failed" {
					results["failure"] = item["error"]
				}
			}
			if ids["failed"] == "" || ids["accepted"] == "" {
				t.Fatal("missing terminal delivery")
			}
			input["source"].(record)["label"] = "Updated"
			msg["actionUrl"] = "/ignored"
			msg["target"] = nil
			again := mutationObject(t, send(input), "result")
			if again["deduplicated"] != true || again["notificationId"] != id || !reflect.DeepEqual(status["deliveries"], again["deliveries"]) {
				t.Fatal("deduplicated dispatch changed deliveries")
			}
			if index == 1 {
				observer := app.post(t, "notice-observer/dispatch", record{"op": "subscribe", "key": "watch", "input": record{"notificationId": id}}, "", 200)
				if observer["subscribed"] != true {
					t.Fatal("observer subscription failed")
				}
				for _, body := range []record{{"op": "read", "id": id}, {"op": "key", "key": key}, {"op": "send", "input": input}, {"op": "retry", "input": record{"deliveryId": ids["failed"], "reason": "foreign"}}} {
					response := app.post(t, "notice-observer/dispatch", body, "", 200)
					if len(response) != 0 && response["error"] == nil {
						t.Fatalf("cross-plugin %s succeeded", body["op"])
					}
				}
			}
			msg["body"] = "Changed"
			conflict := send(input)
			if conflict["code"] != "IDEMPOTENCY_KEY_CONFLICT" {
				t.Fatal("changed input did not conflict")
			}
			results["conflict"] = conflict
			retry := func(id, reason, actor string) record {
				return call(record{"op": "retry", "input": record{"deliveryId": id, "reason": reason, "requestedBy": actor}})
			}
			for step, reply := range map[string]record{"reason": retry(ids["failed"], " ", user), "already sent": retry(ids["accepted"], "again", user), "absent": retry("unknown", "again", user)} {
				if reply["code"] != "NOTIFICATION_DELIVERY_RETRY_NOT_ALLOWED" {
					t.Fatalf("invalid retry for %s", step)
				}
				results[step] = reply
			}
			if index == 1 && retry(ids["failed"], "again", "someone-else")["error"] == nil {
				t.Fatal("forged retry actor")
			}
			retried := mutationObject(t, retry(ids["failed"], "  Try again  ", user), "result")
			if retried["id"] != ids["failed"] {
				t.Fatal("retry did not retain delivery")
			}
			after := settle(2)
			waitForEvent("current", after)
			waitForEvent("throws", after)
			if !reflect.DeepEqual(before, call(record{"op": "events", "key": "changing"})["events"]) || len(call(record{"op": "events", "key": "unrelated"})["events"].([]any)) != 0 {
				t.Fatal("removed or unrelated subscription received a status update")
			}
			var attempts, items int
			var actor, reason string
			err := db.QueryRowContext(t.Context(), `SELECT (r.resolution::jsonb#>>'{}')::jsonb->>'requestedBy', (r.resolution::jsonb#>>'{}')::jsonb->>'reason',
			 (SELECT count(*) FROM notification_delivery_attempts WHERE delivery_id=$1),
			 (SELECT count(*) FROM notification_in_app_items WHERE notification_id=$2)
			 FROM notification_deliveries d JOIN notification_delivery_retry_audits r ON r.delivery_id=d.id
			 JOIN notification_delivery_attempts a ON a.delivery_id=d.id AND a.sequence=2
			 WHERE d.id=$1 AND d.retry_resolution IS NULL AND a.retry_resolution::jsonb=r.resolution::jsonb
			 AND (SELECT count(*) FROM notification_delivery_retry_audits WHERE delivery_id=$1)=1`, ids["failed"], id).Scan(&actor, &reason, &attempts, &items)
			if err != nil || attempts != 2 || items != 1 || actor != user || reason != "Try again" {
				t.Fatalf("retry audit, attempts %d inbox %d: %v", attempts, items, err)
			}
			var fingerprint string
			if err := db.QueryRowContext(t.Context(), `SELECT request_fingerprint FROM notification_dispatches WHERE id=$1`, id).Scan(&fingerprint); err != nil || len(fingerprint) != 67 {
				t.Fatal("invalid send fingerprint")
			}
			results["fingerprint"] = fingerprint
			if index == 1 {
				observer := app.post(t, "notice-observer/dispatch", record{"op": "off", "key": "watch"}, "", 200)
				if len(observer["events"].([]any)) != 0 {
					t.Fatal("cross-plugin subscriber received a delivery")
				}
			}
			if index == 0 {
				baseline = results
			} else {
				for step, expected := range baseline {
					if !reflect.DeepEqual(results[step], expected) {
						t.Errorf("%s differed from original", step)
					}
				}
			}
		})
	}
}
