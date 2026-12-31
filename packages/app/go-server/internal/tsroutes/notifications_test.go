package tsroutes

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/inapp"
	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/notification"
)

func TestPostgresMoeRecipientNotify(t *testing.T) {
	name, host := os.Getenv("NOCOBASE_TEST_NOTIFICATION_PG_DB"), os.Getenv("NOCOBASE_TEST_NOTIFICATION_PG_HOST")
	if name == "" || host == "" {
		t.Skip("set the notification PostgreSQL database and socket directory")
	}
	manager, err := database.NewManager(config.Database{Dialect: "postgres", Database: name, Host: host, Port: 5432, Username: os.Getenv("NOCOBASE_TEST_NOTIFICATION_PG_USER")}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	ctx := t.Context()
	db, err := manager.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, table := range []string{`"user"`, "user_preferences", "notification_preferences", "config_meta", "config_entries", "notification_dispatches", "notification_deliveries", "notification_delivery_attempts", "notification_in_app_items"} {
		exec("CREATE TEMP TABLE " + table + " (LIKE public." + table + " INCLUDING ALL)")
	}
	exec(`INSERT INTO config_meta SELECT * FROM public.config_meta WHERE id='store'`)
	for _, user := range []struct{ id, email, locale string }{
		{"ann", "ann@example.test", `"zh-CN"`},
		{"ben", "ben@example.test", `"ja-JP"`},
		{"cara", "cara@example.test", `"zh-CN"`},
		{"dan", "placeholder@users.invalid", `42`},
	} {
		exec(`INSERT INTO "user" (id,name,email,created_at,updated_at) VALUES (?,?,?,'2026-01-01','2026-01-01')`, user.id, user.id, user.email)
		exec(`INSERT INTO user_preferences (id,user_id,key,value,created_at,updated_at) VALUES (?,?,'i18n.locale',?,'2026-01-01','2026-01-01')`, user.id, user.id, user.locale)
	}
	exec(`INSERT INTO notification_preferences (id,user_id,kind,channel_type,enabled,created_at,updated_at) VALUES ('ben-email','ben','fixture.notify','email',false,'2026-01-01','2026-01-01')`)
	var emailed []notification.Delivery
	registry := notification.NewRegistry()
	if err := registry.Register("email", notification.TransportFunc(func(_ context.Context, delivery notification.Delivery) error {
		emailed = append(emailed, delivery)
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	service := notification.New(db, registry, inapp.NewStore(db, nil), notification.Options{
		DefaultLocale: "en-US",
		Channels: map[string]notification.Channel{
			"inbox": {Type: "in-app", Enabled: true},
			"mail":  {Type: "email", Enabled: true},
		},
	})
	dir := t.TempDir()
	dependencies, err := filepath.Abs("../../../../examples/app-plugin-notification-example/node_modules")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dependencies, filepath.Join(dir, "node_modules")); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(dir, "plugin.ts")
	if err := os.WriteFile(entry, []byte(recipientNotifyFixture), 0600); err != nil {
		t.Fatal(err)
	}
	for _, grants := range []map[string][]string{
		{"fixture.notify": {"in-app", "email", "web-push"}},
		{"fixture.notify": {"in-app", "web-push"}, "fixture.required": {"in-app", "sms"}},
	} {
		restricted, err := Prepare(ctx, Options{Entry: entry, Compiler: moe.Compiler{}, Notifications: service, NotificationGrants: grants})
		if err != nil {
			t.Fatal(err)
		}
		if err := restricted.Boot(ctx); err == nil || !strings.Contains(err.Error(), "pluginNotificationGrants does not permit") {
			t.Fatalf("expected a refused notification grant, got %v", err)
		}
	}
	plugin, err := Prepare(ctx, Options{Entry: entry, Compiler: moe.Compiler{}, Notifications: service, TransientChannels: map[string]string{"mail": "in-app"}})
	if err != nil {
		t.Fatal(err)
	}
	startServiceRoutes(t, plugin)
	call := func(method string, args ...any) (json.RawMessage, error) {
		return plugin.CallService(ctx, nil, "fixture", method, args...)
	}
	mustCall := func(method string, args ...any) json.RawMessage {
		t.Helper()
		raw, err := call(method, args...)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	if _, err := call("transient", "inbox"); err == nil || !strings.Contains(err.Error(), "not granted") {
		t.Fatalf("ordinary kind grant allowed direct delivery: %v", err)
	}
	if _, err := call("transient", "mail"); err == nil || !strings.Contains(err.Error(), "not enabled") || len(emailed) != 0 {
		t.Fatalf("transient delivery ignored pinned channel type: %v", err)
	}
	var first struct {
		Result struct {
			Kind    string
			Skipped []notification.NotificationSkip
			Send    struct {
				NotificationID, IdempotencyKey, Status string
				Deduplicated                           bool
				Deliveries                             []struct {
					ChannelName, ChannelType, Status string
					Provider                         struct{ Type string }
				}
			}
		}
		Rendered []string
	}
	raw := mustCall("send", []string{"ann", "ben", "ann", "cara", "dan"}, "first", "same data")
	if err := json.Unmarshal(raw, &first); err != nil {
		t.Fatal(err)
	}
	if first.Result.Kind != "fixture.notify" || first.Result.Send.NotificationID == "" || first.Result.Send.IdempotencyKey != "first" || first.Result.Send.Status != "completed" || first.Result.Send.Deduplicated || len(first.Result.Send.Deliveries) != 6 || len(emailed) != 2 {
		t.Fatalf("unexpected notification result %s, email deliveries %d", raw, len(emailed))
	}
	wantRendered := []string{"in-app:zh-CN", "in-app:en-US", "email:zh-CN"}
	if !reflect.DeepEqual(first.Rendered, wantRendered) {
		t.Fatalf("rendered %v, want %v", first.Rendered, wantRendered)
	}
	if strings.Contains(string(raw), "@example.test") || strings.Contains(string(raw), "recipientKey") || !strings.Contains(string(raw), `"provider":{"type":"email"}`) {
		t.Fatalf("unexpected delivery snapshot %s", raw)
	}
	wantSkipped := []notification.NotificationSkip{
		{UserID: "ben", ChannelType: "email", Reason: "preference"},
		{UserID: "dan", ChannelType: "email", Reason: "no_recipient"},
		{UserID: "ann", ChannelType: "web-push", Reason: "no_channel"},
		{UserID: "ben", ChannelType: "web-push", Reason: "no_channel"},
		{UserID: "cara", ChannelType: "web-push", Reason: "no_channel"},
		{UserID: "dan", ChannelType: "web-push", Reason: "no_channel"},
	}
	if !reflect.DeepEqual(first.Result.Skipped, wantSkipped) {
		t.Fatalf("skipped %v, want %v", first.Result.Skipped, wantSkipped)
	}
	var storedSource, storedLabel string
	var savedSkipped []byte
	if err := db.QueryRowContext(ctx, `SELECT source_type,source_label,skipped FROM notification_dispatches WHERE id=?`, first.Result.Send.NotificationID).Scan(&storedSource, &storedLabel, &savedSkipped); err != nil {
		t.Fatal(err)
	}
	var skipped []notification.NotificationSkip
	if err := json.Unmarshal(savedSkipped, &skipped); err != nil || !reflect.DeepEqual(skipped, wantSkipped) || storedSource != "fixture" || storedLabel != "Fixture" {
		t.Fatalf("unexpected stored source and skips: %q %q %s %v", storedSource, storedLabel, savedSkipped, err)
	}
	for id, locale := range map[string]string{"ann": "zh-CN", "ben": "en-US", "cara": "zh-CN", "dan": "en-US"} {
		var title string
		if err := db.QueryRowContext(ctx, `SELECT title FROM notification_in_app_items WHERE user_id=? AND notification_id=?`, id, first.Result.Send.NotificationID).Scan(&title); err != nil || title != locale {
			t.Fatalf("user %s title = %q, %v", id, title, err)
		}
	}
	exec(`UPDATE user_preferences SET value='"en-US"' WHERE user_id='ann'`)
	exec(`UPDATE notification_preferences SET enabled=true WHERE user_id='ben'`)
	replay := mustCall("send", []string{"dan", "cara", "ben", "ann"}, "first", "same data")
	var repeated = first
	if err := json.Unmarshal(replay, &repeated); err != nil || !repeated.Result.Send.Deduplicated || repeated.Result.Send.NotificationID != first.Result.Send.NotificationID || !reflect.DeepEqual(repeated.Result.Skipped, wantSkipped) || !reflect.DeepEqual(repeated.Rendered, wantRendered) || len(emailed) != 2 {
		t.Fatalf("unexpected replay %s, %v", replay, err)
	}
	if _, err := call("send", []string{"ann", "ben", "cara", "dan"}, "first", "changed"); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Fatalf("unexpected conflict %v", err)
	}
	if _, err := call("force", "ben"); err == nil || !strings.Contains(err.Error(), "Only a sender-managed notification accepts channelTypes") {
		t.Fatalf("recipient preference bypass: %v", err)
	}
	if _, err := call("required", "ann"); err == nil || !strings.Contains(err.Error(), `channel type "sms" is unavailable`) {
		t.Fatalf("missing required channel returned %v", err)
	}
	if _, err := call("fail", "ann"); err == nil || !strings.Contains(err.Error(), "render rejected") {
		t.Fatalf("failed render returned %v", err)
	}
	for _, method := range []string{"empty", "empty", "unkeyedEmpty"} {
		empty := mustCall(method)
		if string(empty) != `{"kind":"fixture.notify","skipped":[]}` {
			t.Fatalf("unexpected empty result %s", empty)
		}
	}
	exec(`ALTER TABLE notification_deliveries ADD CHECK (recipient_key <> 'cara') NOT VALID`)
	if _, err := call("send", []string{"ann", "cara"}, "atomic", "rollback"); err == nil || !strings.Contains(err.Error(), "check constraint") || len(emailed) != 2 {
		t.Fatalf("delivery insert failure returned %v with %d email deliveries", err, len(emailed))
	}
	if raw := mustCall("unowned"); string(raw) != `true` {
		t.Fatalf("kind from another owner was not rejected: %s", raw)
	}
	if raw := mustCall("handles"); string(raw) != `true` {
		t.Fatalf("one-use or kind binding failed: %s", raw)
	}
	mustCall("keepHandle")
	if raw := mustCall("oldHandle"); string(raw) != `true` {
		t.Fatalf("cross-invocation handle was not rejected: %s", raw)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM notification_dispatches`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("dispatch rows = %d, %v", count, err)
	}
}

const recipientNotifyFixture = `
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { ServiceProvider, createServiceToken } from '@nocobase/service-provider';
import { notificationTemplateRegistryToken, notificationServiceToken } from '@nocobase/app-plugin-notification/server';
export const fixture = createServiceToken('notify-fixture');
const rendered = [];
let kept;
const openPlan = () => __nocobaseHost('notification.plan', {
  id: 'fixture.notify', to: [], request: '{"data":{},"kind":"fixture.notify","source":{"type":"fixture"},"to":[]}',
}).value.handle;
const dispatch = (id, handle) => __nocobaseHost('notification.dispatch', { id, handle, rendered: [] });
class Provider extends ServiceProvider {
  name = 'fixture';
  boot() {
    const registry = this.app.container.resolve(notificationTemplateRegistryToken);
    const {notify,sendTransient} = this.app.container.resolve(notificationServiceToken);
    for (const [id, channels] of [
      ['fixture.notify', { 'in-app': 'required', email: 'on', 'web-push': 'on' }],
      ['fixture.required', { 'in-app': 'required', sms: 'required' }],
    ]) {
      registry.register({ id, contributor: '@test/notify', contributorLabel: 'Fixture', name: 'Fixture', category: 'Fixtures',
        trigger: 'Fixture update', recipients: 'Fixture users', businessRule: 'Fixture change', languagePolicy: 'Recipient locale',
        locales: ['zh-CN', 'en-US'], variables: [], channels, sample: {},
        content({ locale, channelType, data }) {
          if (data.fail && channelType === 'email') throw new Error('render rejected');
          if (data.message) {
            if (!(data.date instanceof Date)) throw new Error('render lost Date');
            rendered.push(channelType + ':' + locale);
          }
          return { title: locale, body: 'Fixture notice' };
        },
      });
    }
    this.app.container.instance(fixture, {
      transient: channel => sendTransient({channel,message:{to:'ann',title:'test',body:'test'}}),
      async send(to, key, message) {
        const result = await notify('fixture.notify', { to, idempotencyKey: key, data: { message, date: new Date('2026-01-01') }, source: { type: 'fixture', label: ' Fixture ' } });
        return { result, rendered };
      },
      force: user => notify('fixture.notify', { to: [user], channelTypes: ['email'] }),
      required: user => notify('fixture.required', { to: [user], idempotencyKey: 'required' }),
      fail: user => notify('fixture.notify', { to: [user], data: { fail: true }, idempotencyKey: 'failed' }),
      empty: () => notify('fixture.notify', { to: [], idempotencyKey: 'empty' }),
      unkeyedEmpty: () => notify('fixture.notify', { to: [] }),
      unowned: () => Boolean(__nocobaseHost('notification.plan', { id: 'users.invitation' }).error),
      handles() {
        const handle = openPlan();
        return Boolean(dispatch('fixture.required', handle).error && dispatch('fixture.notify', handle).value && dispatch('fixture.notify', handle).error);
      },
      keepHandle() { kept = openPlan(); },
      oldHandle() { return Boolean(dispatch('fixture.notify', kept).error); },
    });
  }
}
export default defineServerPlugin({ packageName: '@test/notify', baseDir: import.meta.dirname, serviceProviders: [Provider] });`
