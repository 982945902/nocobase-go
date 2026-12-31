package notification

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/inapp"
	"nocobase.local/server/internal/jobs"
	"nocobase.local/server/internal/stockdb"
)

func TestRecipientChannelDeclarationOrder(t *testing.T) {
	for _, fixture := range []struct{ name, config string }{
		{"config.yml", "notification:\n  channels:\n    zeta: {type: in-app}\n    alpha: {type: in-app}\n"},
		{"config.yaml", "notification: {channels: {zeta: {type: in-app}, alpha: {type: in-app}}}\n"},
		{"config.json", `{"notification":{"channels":{"zeta":{"type":"in-app","label":"\uD83D\uDE00"},"alpha":{"type":"in-app"}}}}`},
		{"config.toml", "[notification.channels.zeta]\ntype = 'in-app'\n[notification.channels]\nalpha = {type = 'in-app'}\n"},
		{"inline.toml", "notification = {channels = {zeta = {type = 'in-app'}, alpha = {type = 'in-app'}}}\n"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, fixture.name), []byte(fixture.config), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Load(config.Options{Root: root, ConfigPath: fixture.name, BaseEnv: map[string]string{}})
			if err != nil {
				t.Fatal(err)
			}
			configured := cfg.Setting("notification.channels").Value.(map[string]any)
			channels := make(map[string]Channel, len(configured))
			for name, raw := range configured {
				fields := raw.(map[string]any)
				channels[name] = Channel{Type: text(fields["type"]), Enabled: fields["enabled"] != false, Config: fields}
			}
			registry := NewRegistry()
			if err := registry.Register("in-app", inboxTransport{}); err != nil {
				t.Fatal(err)
			}
			service := New(nil, registry, nil, Options{Channels: channels, ChannelOrder: cfg.NotificationChannelOrder()})
			settings := storedSettings{Channels: map[string]Channel{
				"aardvark": {Type: "in-app", Enabled: true},
			}}
			check := func(want string) {
				t.Helper()
				got := service.notifyChannel("in-app", service.recipientChannelOrder(settings), service.channels(settings), settings)
				if got.Name != want {
					t.Fatalf("recipient channel = %q, want %q", got.Name, want)
				}
			}
			check("zeta")
			settings.Channels["zeta"] = Channel{Type: "in-app", Enabled: true}
			check("zeta")
			settings.Channels["zeta"] = Channel{Type: "in-app", Enabled: false}
			check("alpha")
			settings.Channels["alpha"] = Channel{Type: "in-app", Enabled: false}
			check("aardvark")
			delete(settings.Channels, "zeta")
			check("zeta")
		})
	}
}

func TestSQLiteNotificationFlow(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "notification.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	if _, err = stockdb.Install(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	testNotificationFlow(t, db)
}

func TestJobQueueRecoversPersistedDelivery(t *testing.T) {
	root := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(root, "notification.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := stockdb.Install(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{App: config.App{Name: "notification-fixture"}, Paths: config.Paths{Storage: root}}
	executors, err := jobs.NewService(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer executors.Shutdown()
	calls := make(chan string, 2)
	registry := NewRegistry()
	if err := registry.Register("fixture", TransportFunc(func(_ context.Context, delivery Delivery) error {
		calls <- delivery.ID
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	channel := Channel{Name: "fixture", Type: "fixture", Enabled: true}
	service := New(db, registry, nil, Options{Channels: map[string]Channel{"fixture": channel}})
	if err := service.ConfigureJobs(executors); err != nil {
		t.Fatal(err)
	}
	if err := service.StartJobs(); err != nil {
		t.Fatal(err)
	}
	result, err := service.dispatch(t.Context(), Dispatch{}, []target{{channel: channel, recipient: "example"}})
	if err != nil {
		t.Fatal(err)
	}
	waitForDelivery := func(id string) {
		t.Helper()
		select {
		case delivered := <-calls:
			if delivered != id {
				t.Fatalf("delivered %s, want %s", delivered, id)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("notification job did not run")
		}
	}
	id := result.Delivery.ID
	waitForDelivery(id)
	deadline := time.After(3 * time.Second)
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		var status string
		if err := db.QueryRowContext(t.Context(), `SELECT status FROM notification_deliveries WHERE id=?`, id).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status == "accepted" && executors.DescribeQueues()[0].Counts.Active == 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("queued delivery status = %s", status)
		case <-ticker.C:
		}
	}
	if _, err := db.ExecContext(t.Context(), `UPDATE notification_deliveries SET status='pending', next_run_at=NULL WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if err := service.drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitForDelivery(id)
}

func TestPostgresNotificationFlow(t *testing.T) {
	name, host := os.Getenv("NOCOBASE_TEST_NOTIFICATION_PG_DB"), os.Getenv("NOCOBASE_TEST_NOTIFICATION_PG_HOST")
	if name == "" || host == "" {
		t.Skip("set the notification PostgreSQL database and socket directory")
	}
	manager, err := database.NewManager(config.Database{Dialect: "postgres", Database: name, Host: host, Port: 5432, Username: os.Getenv("NOCOBASE_TEST_NOTIFICATION_PG_USER")}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	db, err := manager.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	for _, table := range []string{`"user"`, "config_meta", "config_entries", "authorization_permission_sets", "authorization_permission_set_assignments", "notification_dispatches", "notification_deliveries", "notification_delivery_attempts", "notification_delivery_retry_audits", "notification_in_app_items", "notification_preferences"} {
		if _, err = db.ExecContext(t.Context(), "CREATE TEMP TABLE "+table+" (LIKE public."+table+" INCLUDING ALL)"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = db.ExecContext(t.Context(), "INSERT INTO config_meta SELECT * FROM public.config_meta WHERE id='store'"); err != nil {
		t.Fatal(err)
	}
	testNotificationFlow(t, db)
	t.Run("encrypted plugin receipts", func(t *testing.T) {
		ctx := t.Context()
		options := Options{
			SecretKeys: []config.SecretKey{{Version: 1, Key: strings.Repeat("F", 48)}},
			Channels:   map[string]Channel{"inbox": {Type: "in-app", Enabled: true}, "second": {Type: "in-app", Enabled: true}},
		}
		open := func(owner string) PluginSender {
			return PluginSender{Service: New(db, nil, inapp.NewStore(db, nil), options), Owner: owner, Channels: map[string]string{"inbox": "in-app", "second": "in-app"}}
		}
		request := SendRequest{IdempotencyKey: "private-receipt", Channels: []string{"inbox", "second"}, Canonical: `{"messages":{"inbox":{"body":"First","title":"Package","to":"notify-flow"},"second":{"body":"Second","title":"Package","to":"new-recipient"}},"source":{"type":"application"}}`}
		first, err := open("shipping").Send(ctx, request)
		if err != nil || first.Status != "completed" || len(first.Deliveries) != 2 {
			t.Fatalf("two-channel send failed: %v", err)
		}
		var total, encrypted int
		if err := db.QueryRowContext(ctx, `SELECT count(*),count(*) FILTER (WHERE jsonb_typeof(message_snapshot::jsonb)='string' AND message_snapshot::text NOT LIKE '%shipping%') FROM notification_deliveries WHERE notification_id=?`, first.NotificationID).Scan(&total, &encrypted); err != nil || total != 2 || encrypted != 2 {
			t.Fatalf("encrypted rows %d/%d: %v", encrypted, total, err)
		}
		options.SecretKeys[0].Key = strings.Repeat("R", 48)
		if _, err := open("shipping").Send(ctx, request); err == nil || err.Error() != "Could not load notification settings." {
			t.Fatal("settings decryption failure was not isolated")
		}
		options.SecretKeys[0].Key = strings.Repeat("F", 48)
		reopened := open("shipping")
		state, err := reopened.Status(ctx, "", request.IdempotencyKey)
		if err != nil || state["notificationId"] != first.NotificationID || state["terminal"] != true {
			t.Fatalf("receipt lost after reopening: %v", err)
		}
		if replay, err := reopened.Send(ctx, request); err != nil || !replay.Deduplicated || replay.NotificationID != first.NotificationID {
			t.Fatalf("replay after reopening: %v", err)
		}
		delete(reopened.Channels, "second")
		for _, sender := range []PluginSender{reopened, open("other")} {
			if state, err := sender.Status(ctx, first.NotificationID, ""); err != nil || state != nil {
				t.Fatalf("unauthorized status: %v", err)
			}
			if _, err := sender.Send(ctx, request); err == nil {
				t.Fatal("unauthorized replay accepted")
			}
		}
	})
}

func TestOracleNotificationFlow(t *testing.T) {
	root := os.Getenv("NOCOBASE_TEST_NOTICES_ORACLE_ROOT")
	if root == "" {
		t.Skip("set NOCOBASE_TEST_NOTICES_ORACLE_ROOT to a dedicated stock Oracle application")
	}
	ctx := t.Context()
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	manager, err := database.NewManager(cfg.Database, cfg.Paths.Storage)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	db, err := manager.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	var user string
	if err := db.QueryRowContext(ctx, `SELECT "id" FROM "user" WHERE "username"='parityroot'`).Scan(&user); err != nil {
		t.Fatal(err)
	}
	kind := "oracle-notices." + uuid.NewString()
	registry := NewRegistry()
	if err := registry.RegisterKind(Kind{ID: kind, Contributor: "example", CategoryKey: "alerts", Name: "Alert", Category: "Alerts", Channels: map[string]string{"in-app": "on"}, Templates: map[string]map[string]map[string]string{"in-app": {"en-US": {"title": "Alert", "body": "Oracle test message"}}}}); err != nil {
		t.Fatal(err)
	}
	inbox := inapp.NewStore(db, nil)
	channel := Channel{Type: "in-app", Enabled: true}
	fixture := Channel{Name: "fixture", Type: "fixture", Enabled: true}
	reject := true
	if err := registry.Register("fixture", TransportFunc(func(_ context.Context, _ Delivery) error {
		if reject {
			return &DeliveryError{Code: "RECIPIENT_NOT_FOUND", Category: "recipient"}
		}
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	service := New(db, registry, inbox, Options{Channels: map[string]Channel{"inApp": channel, "fixture": fixture}, SecretKeys: []config.SecretKey{{Version: 1, Key: strings.Repeat("F", 48)}}})
	t.Cleanup(func() {
		for _, query := range []string{
			`DELETE FROM "notification_preferences" WHERE "kind"=?`,
			`DELETE FROM "notification_in_app_items" WHERE "kind"=?`,
			`DELETE FROM "notification_delivery_attempts" WHERE "delivery_id" IN (SELECT d."id" FROM "notification_deliveries" d JOIN "notification_dispatches" n ON n."id"=d."notification_id" WHERE n."kind"=?)`,
			`DELETE FROM "notification_delivery_retry_audits" WHERE "delivery_id" IN (SELECT d."id" FROM "notification_deliveries" d JOIN "notification_dispatches" n ON n."id"=d."notification_id" WHERE n."kind"=?)`,
			`DELETE FROM "notification_deliveries" WHERE "notification_id" IN (SELECT "id" FROM "notification_dispatches" WHERE "kind"=?)`,
			`DELETE FROM "notification_dispatches" WHERE "kind"=?`,
		} {
			if _, err := db.ExecContext(context.Background(), query, kind); err != nil {
				t.Error(err)
			}
		}
	})
	settingsBefore, err := config.LoadStore(ctx, db, settingsPaths)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := settingsBefore.Entries[settingsPath]; !exists {
		if err := service.updateSettings(ctx, settingsBefore.Revision, user, func(data *storedSettings) error {
			data.Values["notification.retry.maxAttempts"] = 3
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := db.ExecContext(context.Background(), `DELETE FROM "config_entries" WHERE "path"=?`, settingsPath); err != nil {
				t.Error(err)
			}
		})
		settings, _, err := service.settings(ctx)
		if err != nil || number(settings.Values["notification.retry.maxAttempts"], 0) != 3 {
			t.Fatalf("notification settings did not round trip: %v", err)
		}
	}
	for _, enabled := range []string{"false", "true"} {
		body := `{"items":[{"kind":"` + kind + `","channelType":"in-app","enabled":` + enabled + `}]}`
		r := httptest.NewRequestWithContext(ctx, "PUT", "/api/notifications/preferences", strings.NewReader(body))
		if err := service.updatePreferencesRoute(httptest.NewRecorder(), request{Request: r, userID: user}); err != nil {
			t.Fatal(err)
		}
		prefs, err := service.preferences(ctx, user)
		if err != nil || prefs[preferenceKey{kind, "in-app"}] != (enabled == "true") {
			t.Fatalf("preference upsert: %v, %v", prefs, err)
		}
	}
	first := Dispatch{Kind: kind, SourcePath: "/oracle/notices", IdempotencyKey: kind}
	sent, err := service.Notify(ctx, user, first)
	if err != nil || sent.Status != "completed" {
		t.Fatalf("notify = %#v, %v", sent, err)
	}
	dup, err := service.Notify(ctx, user, first)
	if err != nil || dup.NotificationID != sent.NotificationID {
		t.Fatalf("idempotent notification = %#v, %v", dup, err)
	}
	first.IdempotencyKey += ".second"
	if result, err := service.Notify(ctx, user, first); err != nil || result.Status != "completed" {
		t.Fatalf("second notification = %#v, %v", result, err)
	}
	items, err := inbox.List(ctx, user, inapp.ListOptions{Category: "Alerts"})
	if err != nil || len(items) < 2 {
		t.Fatalf("delivered inbox items = %#v, %v", items, err)
	}
	for _, list := range []func(context.Context, url.Values) ([]map[string]any, map[string]any, error){service.listDeliveries, service.listLogs} {
		q := url.Values{"pageSize": {"1"}, "kind": {kind}, "status": {"accepted"}}
		page, meta, err := list(ctx, q)
		if err != nil || len(page) != 1 || text(meta["nextPageToken"]) == "" {
			t.Fatalf("first page = %#v, %#v, %v", page, meta, err)
		}
		q.Set("pageToken", text(meta["nextPageToken"]))
		if next, _, err := list(ctx, q); err != nil || len(next) != 1 {
			t.Fatalf("next page = %#v, %v", next, err)
		}
	}
	if details, err := service.deliveryDetails(ctx, sent.Delivery.ID); err != nil || details["sourcePath"] != first.SourcePath {
		t.Fatalf("delivery details = %#v, %v", details, err)
	}
	failed, err := service.dispatch(ctx, Dispatch{Kind: kind}, []target{{channel: fixture, recipient: "example"}})
	if err != nil || failed.Status != "failed" {
		t.Fatalf("fixture dispatch = %#v, %v", failed, err)
	}
	reject = false
	jobConfig := config.Config{App: config.App{Name: "oracle-notices"}, Paths: config.Paths{Storage: t.TempDir()}}
	executors, err := jobs.NewService(jobConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer executors.Shutdown()
	if err := service.ConfigureJobs(executors); err != nil {
		t.Fatal(err)
	}
	if err := service.StartJobs(); err != nil {
		t.Fatal(err)
	}
	if _, err := service.retry(ctx, failed.Delivery.ID, user, "Retry after resolving the recipient."); err != nil {
		t.Fatal(err)
	}
	if err := service.drain(ctx); err != nil {
		t.Fatal(err)
	}
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		details, err := service.deliveryDetails(ctx, failed.Delivery.ID)
		if err != nil {
			t.Fatal(err)
		}
		if details["delivery"].(DeliveryView).Status == "accepted" {
			if len(details["attempts"].([]map[string]any)) != 2 || len(details["retryAudits"].([]map[string]any)) != 1 {
				t.Fatalf("retry history = %#v", details)
			}
			break
		}
		select {
		case <-deadline.C:
			t.Fatalf("queued Oracle retry did not complete: %#v", details)
		case <-ticker.C:
		}
	}
}

func testNotificationFlow(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, `INSERT INTO "user" (id,name,email,created_at,updated_at) VALUES ('notify-flow','Notification User','notification@example.test','2026-01-01','2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry()
	if err := reg.RegisterKind(Kind{ID: "example.alert", Contributor: "example", CategoryKey: "alerts", Name: "Alert", Category: "Alerts", Channels: map[string]string{"in-app": "on"}, Templates: map[string]map[string]map[string]string{"in-app": {"en-US": {"title": "{{topic}}", "body": "Review {{topic}}."}}}, Variables: map[string]any{"topic": "Sample request"}}); err != nil {
		t.Fatal(err)
	}
	inbox := inapp.NewStore(db, nil)
	options := Options{SecretKeys: []config.SecretKey{{Version: 1, Key: strings.Repeat("F", 48)}}}
	unconfigured := New(db, reg, inbox, options)
	view, err := unconfigured.preferenceView(ctx, "notify-flow")
	if err != nil || len(view["channelTypes"].([]string)) != 0 {
		t.Fatalf("unconfigured preferences = %v, %v", view, err)
	}
	options.Channels = map[string]Channel{"inApp": {Type: "in-app", Enabled: true}}
	service := New(db, reg, inbox, options)
	_, rev, err := service.settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = service.updateSettings(ctx, rev, "notify-flow", func(data *storedSettings) error { data.Values["notification.retry.maxAttempts"] = 3; return nil }); err != nil {
		t.Fatal(err)
	}
	send := Dispatch{Kind: "example.alert", SourceType: "example", SourceID: "123", IdempotencyKey: "example-flow", Context: map[string]any{"topic": "private example topic"}}
	result, err := service.Notify(ctx, "notify-flow", send)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != "completed" || result.Delivery == nil || result.Delivery.Status != "accepted" {
		t.Fatalf("notify = %#v", result)
	}
	duplicate, err := service.Notify(ctx, "notify-flow", send)
	if err != nil || duplicate.NotificationID != result.NotificationID {
		t.Fatalf("duplicate = %#v, %v", duplicate, err)
	}
	var snapshot, body string
	if err = db.QueryRowContext(ctx, `SELECT message_snapshot FROM notification_deliveries WHERE id=?`, result.Delivery.ID).Scan(&snapshot); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(snapshot, "private example topic") || !strings.Contains(snapshot, "nbs1.") {
		t.Fatal("message snapshot was not sealed")
	}
	if err = db.QueryRowContext(ctx, `SELECT body FROM notification_in_app_items WHERE delivery_id=?`, result.Delivery.ID).Scan(&body); err != nil || body != "Review private example topic." {
		t.Fatalf("inbox body = %q, %v", body, err)
	}
	if _, err = service.deliveryDetails(ctx, result.Delivery.ID); err != nil {
		t.Fatal(err)
	}
	if items, _, err := service.listDeliveries(ctx, nil); err != nil || len(items) != 1 {
		t.Fatalf("deliveries = %v, %v", items, err)
	}
	transient := map[string]any{"to": "notify-flow", "title": "Transient", "body": "Deliver without creating a dispatch log."}
	if accepted, err := service.SendTransientForType(ctx, "inApp", "sms", transient); err == nil || accepted {
		t.Fatalf("transient send with wrong type = %v, %v", accepted, err)
	}
	if accepted, err := service.SendTransientForType(ctx, "inApp", "in-app", transient); err != nil || !accepted {
		t.Fatalf("transient send = %v, %v", accepted, err)
	}
	if logs, _, err := service.listLogs(ctx, nil); err != nil || len(logs) != 1 {
		t.Fatalf("logs = %v, %v", logs, err)
	}
	if _, err = db.ExecContext(ctx, `INSERT INTO authorization_permission_sets (id,key,grants,created_at,updated_at) VALUES ('root','root','[]','2026-01-01','2026-01-01') ON CONFLICT DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, `INSERT INTO authorization_permission_set_assignments (id,subject_type,subject_id,permission_set_key,created_at,updated_at) VALUES ('notify-flow-root','user','notify-flow','root','2026-01-01','2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	principal := authorization.Principal{Type: authorization.UserPrincipal, ID: "notify-flow"}
	authz := authorization.New(db)
	if _, err = authz.Resolve(ctx, principal); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	if err := service.Register(mux, func(*http.Request) (authorization.Principal, error) {
		return principal, nil
	}, nil, authz); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/channels", "/runtimeSettings", "/kinds/example.alert", "/logs", "/logs/" + result.NotificationID, "/deliveries", "/deliveries/" + result.Delivery.ID} {
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, httptest.NewRequest("GET", "/api/notifications"+path, nil))
		if res.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, res.Code, res.Body.String())
		}
	}
	catalog := httptest.NewRecorder()
	mux.ServeHTTP(catalog, httptest.NewRequest("GET", "/api/notifications/kinds", nil))
	var kinds struct {
		Data []struct{ ID string }
	}
	if err := json.Unmarshal(catalog.Body.Bytes(), &kinds); err != nil || catalog.Code != http.StatusOK || len(kinds.Data) != 2 || kinds.Data[0].ID != "example.alert" || kinds.Data[1].ID != "users.invitation" {
		t.Fatalf("kind catalog = %d %s (%v)", catalog.Code, catalog.Body.String(), err)
	}
	invitation := httptest.NewRecorder()
	mux.ServeHTTP(invitation, httptest.NewRequest("GET", "/api/notifications/kinds?category=Accounts&channel=system-email&search=person+being+invited", nil))
	var invitations struct {
		Data []struct {
			CategoryKey      string
			Locales          []string
			ContributorLabel localizedText
			BusinessRule     localizedText
			Channels         []struct {
				Name       string
				Configured bool
				Enabled    *bool
			}
		}
	}
	if err := json.Unmarshal(invitation.Body.Bytes(), &invitations); err != nil || invitation.Code != http.StatusOK || len(invitations.Data) != 1 {
		t.Fatalf("filtered invitations = %d %s (%v)", invitation.Code, invitation.Body.String(), err)
	}
	kind := invitations.Data[0]
	if kind.CategoryKey != "accounts" || len(kind.Locales) != 12 || kind.Locales[0] != "en-US" || kind.Locales[11] != "ko-KR" || kind.ContributorLabel.DefaultValue != "Users" || kind.BusinessRule.DefaultValue == "" {
		t.Fatalf("invitation metadata = %+v", kind)
	}
	if len(kind.Channels) != 1 || kind.Channels[0].Name != "system-email" || kind.Channels[0].Configured || kind.Channels[0].Enabled != nil {
		t.Fatalf("invitation channels = %+v", kind.Channels)
	}
	request := httptest.NewRequest("PUT", "/api/notifications/preferences", strings.NewReader(`{"items":[{"kind":"example.alert","channelType":"in-app","enabled":false}]}`))
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != 200 || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("preferences response = %d %s", response.Code, response.Body.String())
	}
	var pref struct {
		Data struct {
			Kinds []struct{ Channels []struct{ Enabled bool } }
		}
	}
	if err = json.Unmarshal(response.Body.Bytes(), &pref); err != nil || len(pref.Data.Kinds) != 1 || len(pref.Data.Kinds[0].Channels) != 1 || pref.Data.Kinds[0].Channels[0].Enabled {
		t.Fatalf("preferences = %s, %v", response.Body.String(), err)
	}
	send.IdempotencyKey = "example-flow-opt-out"
	result, err = service.Notify(ctx, "notify-flow", send)
	if err != nil || result.Delivery != nil {
		t.Fatalf("opted-out notify = %#v, %v", result, err)
	}
	failed, err := service.Send(ctx, Dispatch{ChannelName: "inApp", Message: map[string]any{"to": "new-recipient", "title": "Retry", "body": "Retry once recipient exists."}})
	if err != nil || failed.Delivery == nil || failed.Delivery.Status != "failed" {
		t.Fatalf("failed delivery = %#v, %v", failed, err)
	}
	if _, err = db.ExecContext(ctx, `INSERT INTO "user" (id,name,email,created_at,updated_at) VALUES ('new-recipient','New Recipient','new-recipient@example.test','2026-01-01','2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	if _, err = service.retry(ctx, failed.Delivery.ID, "notify-flow", "The recipient exists now."); err != nil {
		t.Fatal(err)
	}
	if err = service.drain(ctx); err != nil {
		t.Fatal(err)
	}
	retried, err := service.deliveryDetails(ctx, failed.Delivery.ID)
	if err != nil {
		t.Fatal(err)
	}
	if retried["delivery"].(DeliveryView).Status != "accepted" || len(retried["attempts"].([]map[string]any)) != 2 || len(retried["retryAudits"].([]map[string]any)) != 1 {
		t.Fatalf("retried delivery = %#v", retried)
	}
}
