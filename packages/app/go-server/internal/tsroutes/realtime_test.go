package tsroutes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/realtime"
)

func TestRealtimeTopicFamilyProvider(t *testing.T) {
	entry := writeRouteFixture(t, `
import { Hono } from 'hono';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineApiRoutes, describeRoute } from '@nocobase/app-server/router';
import { realtimeServiceToken } from '@nocobase/app-server/realtime';
import { ServiceProvider } from '@nocobase/service-provider';
let cancelled = false, signalled = false, family, unlisten, otherSession, aborts = 0;
class Rooms extends ServiceProvider {
  name = 'rooms';
  async boot() {
    const bus = this.app.container.resolve(realtimeServiceToken);
    await bus.setup();
    await bus.setup();
    const progress = bus.defineTopic('rooms:progress', {audience:'public'});
    family = bus.defineTopicFamily('rooms:{room}:updates', {
      audience:'public', authenticated:true,
      parsePayload(value) {
        if (typeof value !== 'number') throw Error('Invalid update');
        return {count:value + 1};
      },
      async authorize({params, principal, signal}) {
        signal.throwIfAborted();
        if (params.room === 'suspended') {
          const decision = new Promise(resolve => signal.addEventListener('abort', () => {
            if (signal.aborted && signal.reason.name === 'AbortError') aborts++;
            resolve(true);
          }, {once:true}));
          await progress.publish('suspended');
          return decision;
        }
        if (params.room === 'timer') {
          return new Promise(resolve => setTimeout(() => resolve(!signal.aborted), 5));
        }
        if (params.room === 'waiting') {
          signal.addEventListener('abort', () => { signalled = true; });
          await progress.publish('checking');
          while (!signal.aborted) {}
          try { signal.throwIfAborted(); } catch (error) { cancelled = error.name === 'AbortError'; }
          return false;
        }
        if (params.room === 'second' && principal?.userId === 'alice') {
          otherSession = principal.sessionId;
          return otherSession === 'tablet';
        }
        return principal?.userId === params.room && principal.sessionId === 'desktop';
      }
    });
    const topic = family.topic({room:'alice'});
    unlisten = bus.onTopicSubscriptionChange(topic, async count => {
      if (count) await bus.publish(topic, bus.subscriptionCount(topic));
    });
  }
}
export default defineServerPlugin({packageName:'@test/rooms',baseDir:import.meta.dirname,
  serviceProviders:[Rooms],routes:[defineApiRoutes(app => {
    const bus = app.container.resolve(realtimeServiceToken);
    const router = new Hono();
    router.get('/rooms', describeRoute({security:[]}), async ctx => {
      for (const attempt of [() => bus.publish('foreign:updates', 3),
        () => bus.subscriptionCount('foreign:updates'),
        () => bus.onTopicSubscriptionChange('foreign:updates', () => {}),
        () => bus.publish('rooms:alice:updates', 'bad'),
        () => bus.publish('rooms:alice:updates', 0, {userId:'alice'})]) {
        try { await attempt(); return ctx.json({unexpected:true}); } catch {}
      }
      const before = bus.diagnostics();
      await family.publish({room:'alice'}, 6);
      await Promise.all([bus.flush(), bus.flush()]);
      const after = bus.diagnostics();
      if (after.delivered !== before.delivered + 1 || after.published !== before.published + 1 ||
          after.received !== before.received + 1 || after.queuedDeliveries || after.pendingSubscriptions ||
          after.brokerState !== 'ready' || after.connections !== 1 || after.subscriptions !== 2 ||
          !(after.authorizationDurationMs > 0 && after.authorizationDurationMs < 8000)) throw Error('Delivery did not finish');
      return ctx.json({cancelled,signalled});
    });
    router.get('/aborts', describeRoute({security:[]}), ctx => ctx.json({aborts}));
    router.get('/revoke-user', describeRoute({security:[]}), async ctx => {
      return ctx.json({count:await bus.disconnectUser('alice')});
    });
    router.get('/revoke', describeRoute({security:[]}), async ctx => {
      return ctx.json({count:await bus.disconnectSession(otherSession ?? 'tablet')});
    });
    router.get('/close', describeRoute({security:[]}), async ctx => {
      unlisten(); family.close();
      try { await bus.publish('rooms:alice:updates', 1); } catch { return ctx.json({closed:true}); }
      return ctx.json({closed:false});
    });
    return router;
  })]});`)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	service, err := realtime.NewService(realtime.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { service.Close() })
	if _, err := service.DefineTopic("foreign:updates", realtime.TopicOptions{}); err != nil {
		t.Fatal(err)
	}
	plugin, err := Prepare(ctx, Options{Entry: entry, Compiler: moe.Compiler{}, Realtime: service})
	if err != nil {
		t.Fatal(err)
	}
	api := startServiceRoutes(t, plugin)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		service.ServeWebSocket(w, r, realtime.ConnectionContext{Principal: &realtime.Principal{UserID: "alice", SessionID: r.URL.Query().Get("session")}})
	}))
	defer server.Close()
	socket, _, err := websocket.Dial(ctx, server.URL+realtime.WebSocketPath+"?session=desktop", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer socket.CloseNow()
	send := func(message string) {
		t.Helper()
		if err := socket.Write(ctx, websocket.MessageText, []byte(message)); err != nil {
			t.Fatal(err)
		}
	}
	read := func(kind string) realtime.ServerMessage {
		t.Helper()
		_, data, err := socket.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		msg, err := realtime.ParseServerMessage(data)
		if err != nil || msg.Type != kind {
			t.Fatalf("expected %s, received %s (%v)", kind, data, err)
		}
		return msg
	}
	request := func(path, want string) {
		t.Helper()
		response := httptest.NewRecorder()
		api.ServeHTTP(response, httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil))
		if response.Code != http.StatusOK || response.Body.String() != want {
			t.Fatalf("%s: %d %s", path, response.Code, response.Body.String())
		}
	}
	send(`{"type":"subscribe","topic":"rooms:bob:updates"}`)
	if msg := read("error"); msg.Code != "FORBIDDEN" {
		t.Fatal(msg.Code)
	}
	send(`{"type":"subscribe","topic":"rooms:alice:updates"}`)
	read("subscribed")
	if msg := read("event"); msg.Topic != "rooms:alice:updates" || string(msg.Payload) != `{"count":2}` {
		t.Fatalf("generic publish: %+v", msg)
	}
	send(`{"type":"subscribe","topic":"rooms:progress"}`)
	read("subscribed")
	send(`{"type":"subscribe","topic":"rooms:suspended:updates"}`)
	if msg := read("event"); msg.Topic != "rooms:progress" || string(msg.Payload) != `"suspended"` {
		t.Fatalf("suspended authorization: %+v", msg)
	}
	send(`{"type":"subscribe","topic":"rooms:timer:updates"}`)
	if msg := read("subscribed"); msg.Topic != "rooms:timer:updates" {
		t.Fatalf("timer authorization: %+v", msg)
	}
	send(`{"type":"unsubscribe","topic":"rooms:suspended:updates"}`)
	if msg := read("unsubscribed"); msg.Topic != "rooms:suspended:updates" {
		t.Fatalf("cancelled authorization: %+v", msg)
	}
	send(`{"type":"unsubscribe","topic":"rooms:timer:updates"}`)
	read("unsubscribed")
	for service.Diagnostics().ActiveAuthorizations != 0 {
		select {
		case <-ctx.Done():
			t.Fatal("suspended policy held authorization capacity after unsubscribe")
		case <-time.After(time.Millisecond):
		}
	}
	request("/api/aborts", `{"aborts":1}`)
	send(`{"type":"subscribe","topic":"rooms:waiting:updates"}`)
	if msg := read("event"); msg.Topic != "rooms:progress" || string(msg.Payload) != `"checking"` {
		t.Fatalf("pending authorization: %+v", msg)
	}
	send(`{"type":"unsubscribe","topic":"rooms:waiting:updates"}`)
	if msg := read("unsubscribed"); msg.Topic != "rooms:waiting:updates" {
		t.Fatalf("unexpected pending subscription: %+v", msg)
	}
	request("/api/rooms", `{"cancelled":true,"signalled":true}`)
	if msg := read("event"); msg.Topic != "rooms:alice:updates" || string(msg.Payload) != `{"count":7}` {
		t.Fatalf("family handle publish: %+v", msg)
	}
	desktop := socket
	socket, _, err = websocket.Dial(ctx, server.URL+realtime.WebSocketPath+"?session=tablet", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer socket.CloseNow()
	send(`{"type":"subscribe","topic":"foreign:updates"}`)
	read("subscribed")
	request("/api/revoke", `{"count":0}`)
	send(`{"type":"subscribe","topic":"rooms:second:updates"}`)
	read("subscribed")
	closed := make(chan error, 1)
	go func(conn *websocket.Conn) {
		_, _, err := conn.Read(ctx)
		closed <- err
	}(socket)
	request("/api/revoke", `{"count":1}`)
	if err := <-closed; websocket.CloseStatus(err) != websocket.StatusGoingAway {
		t.Fatalf("tablet revocation: %v", err)
	}
	socket = desktop
	request("/api/revoke", `{"count":0}`)
	request("/api/rooms", `{"cancelled":true,"signalled":true}`)
	if msg := read("event"); msg.Topic != "rooms:alice:updates" || string(msg.Payload) != `{"count":7}` {
		t.Fatalf("remaining session delivery: %+v", msg)
	}
	foreign, _, err := websocket.Dial(ctx, server.URL+realtime.WebSocketPath+"?session=foreign", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer foreign.CloseNow()
	socket = foreign
	send(`{"type":"subscribe","topic":"foreign:updates"}`)
	read("subscribed")
	socket = desktop
	request("/api/close", `{"closed":true}`)
	if msg := read("unsubscribed"); msg.Topic != "rooms:alice:updates" {
		t.Fatalf("unexpected closed topic: %+v", msg)
	}
	go func() {
		_, _, err := desktop.Read(ctx)
		closed <- err
	}()
	request("/api/revoke-user", `{"count":1}`)
	if err := <-closed; websocket.CloseStatus(err) != websocket.StatusGoingAway {
		t.Fatalf("scoped user revocation: %v", err)
	}
	socket = foreign
	send(`{"type":"unsubscribe","topic":"foreign:updates"}`)
	read("unsubscribed")
	request("/api/revoke-user", `{"count":0}`)
}
