package tsroutes

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"nocobase.local/server/internal/caching"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/concurrency"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/notification"
	"nocobase.local/server/internal/sqlsyntax"
	"nocobase.local/server/internal/stockpg"
	"nocobase.local/server/internal/tsquery"
	"nocobase.local/server/internal/webpush"
)

func TestPostgresWebPushProvider(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db, _ := providerPostgres(t)
	_, err := stockpg.Install(ctx, db)
	check(err)
	catalog, err := collection.LoadDialect(ctx, db, "postgres", "")
	check(err)
	locks := &ConcurrencyBinding{Backends: concurrency.NativeImplementations(db, concurrency.Options{})}
	lockConfig := map[string]any{"default": "local", "backends": map[string]any{"local": map[string]any{"adapter": "mutex"}}}
	provider, err := Prepare(ctx, Options{Compiler: moe.Compiler{}, Entry: "../../../../plugins/app-plugin-concurrency/server/index.ts", AppName: "webpush", Concurrency: locks, Config: ConcurrencyConfig(nil, lockConfig)})
	check(err)
	startServiceRoutes(t, provider)
	var attempts atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "fcm.googleapis.com:443" {
			t.Error("unexpected proxy destination")
		}
		attempts.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(proxy.Close)
	newKey := func() *ecdh.PrivateKey {
		t.Helper()
		k, err := ecdh.P256().GenerateKey(rand.Reader)
		check(err)
		return k
	}
	encode := base64.RawURLEncoding.EncodeToString
	keys := []config.SecretKey{{Version: 1, Key: strings.Repeat("c", 64)}}
	settings := webpush.Settings{PrivateKey: encode(newKey().Bytes()), Contact: "mailto:offline@example.test", ProxyURL: proxy.URL, MaxDevices: 2}
	service, err := webpush.NewService(db, "/test", keys, func(context.Context) (webpush.Settings, error) { return settings, nil })
	check(err)
	cache, err := caching.New(nil)
	check(err)
	t.Cleanup(func() { check(cache.Close()) })
	counter, err := cache.GetCounter("web-push-test", "")
	check(err)
	notices := notification.New(db, notification.NewRegistry(), nil, notification.Options{SecretKeys: keys, Channels: map[string]notification.Channel{"webPush": {Name: "webPush", Type: webpush.Type, Enabled: true, Config: map[string]any{"provider": webpush.Type}}}})
	user := "owner"
	plugin, err := Prepare(ctx, Options{
		Entry: "../../../../plugins/app-plugin-notification-web-push/server/index.ts", Compiler: moe.Compiler{}, AppName: "webpush", PublicBasePath: "/test",
		Config: map[string]any{"app": map[string]any{"publicBasePath": "/test", "publicApiUrl": "/test/api"}},
		AuthenticateUser: func(*http.Request) (string, error) { return user, nil },
		WebPush: &webpush.Binding{Service: service, Counter: counter, Notices: notices}, Notifications: notices, Concurrency: locks,
		Query: tsquery.New(db, sqlsyntax.PostgreSQL, catalog, tsquery.Grants{"webPushSubscriptions": WebPushGrant()}),
	})
	check(err)
	t.Cleanup(func() { check(plugin.Shutdown(context.Background())) })
	check(plugin.Boot(ctx))
	mux := http.NewServeMux()
	check(plugin.Register(mux, http.NewServeMux()))
	check(plugin.Start(ctx))
	check(plugin.Ready(ctx))
	call := func(method, suffix string, value any, status int) map[string]any {
		t.Helper()
		var body bytes.Buffer
		if value != nil {
			check(json.NewEncoder(&body).Encode(value))
		}
		req := httptest.NewRequest(method, "/api/webPush/subscriptions"+suffix, &body)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		var reply struct {
			Data map[string]any
			Error struct{ Reason string }
		}
		check(json.Unmarshal(w.Body.Bytes(), &reply))
		if w.Code != status || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s subscription: status %d, reason %s, want %d and no-store", method, w.Code, reply.Error.Reason, status)
		}
		return reply.Data
	}
	input := map[string]any{"name": "Browser", "locale": "fr-FR", "subscription": map[string]any{"endpoint": "https://fcm.googleapis.com/send/offline", "keys": map[string]string{"p256dh": encode(newKey().PublicKey().Bytes()), "auth": encode(make([]byte, 16))}}}
	id := call("POST", "", input, 200)["id"].(string)
	user = "other"
	call("POST", "", input, 403)
	call("PATCH", "/"+id, map[string]bool{"enabled": false}, 404)
	call("POST", "/"+id+"/test", nil, 404)
	user = "owner"
	transport := pushTransport{service, plugin.services}
	targets, err := transport.ResolveUser(ctx, user)
	check(err)
	if len(targets) != 1 || targets[0].(map[string]any)["id"] != id {
		t.Fatal("did not resolve the owner's device")
	}
	message, err := transport.ComposeContext(ctx, map[string]any{"title": "Update", "key": "item", "kind": "notice", "target": map[string]string{"type": "route", "path": "/records"}}, targets[0])
	check(err)
	if message["url"] != "/test/records" || message["dedupeKey"] != "notice:item" {
		t.Fatal("invalid push content")
	}
	message["url"] = "https://example.test/outside"
	if _, _, err := transport.ValidateContext(ctx, message); err == nil {
		t.Fatal("web push accepted an external click target")
	}
	message["url"] = "/test/records"
	for range 2 {
		call("POST", "/"+id+"/test", nil, 503)
	}
	if attempts.Load() != 2 {
		t.Fatalf("failed test should release cooldown; proxy attempts %d", attempts.Load())
	}
	settings.PrivateKey = encode(newKey().Bytes())
	results, err := notices.TransientResults(ctx, "webPush", webpush.Type, message)
	check(err)
	if len(results) != 1 || results[0].Status != "failed" || attempts.Load() != 2 {
		t.Fatal("stale subscription not rejected before network access")
	}
}
