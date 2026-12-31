package application

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/secrets"
)

func TestPostgresNotificationDeliveryRecovery(t *testing.T) {
	ctx := t.Context()
	cfg, password := stagePostgresPlugins(t, `{"notification":{"channels":{"inbox":{"type":"in-app"}}}}`)
	app, err := Start(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if app != nil {
			if err := app.Close(); err != nil {
				t.Error(err)
			}
		}
	}()
	request := pluginRequests(t, &app)
	signIn := func() pluginSession {
		return request(nil, "POST", "auth/sign-in/username", `{"username":"testroot","password":"`+password+`"}`, 200, nil)
	}
	admin := signIn()
	const runtime = "notifications/runtimeSettings"
	var settings struct {
		Data struct{ Configuration struct{ Revision string } }
	}
	request(admin, "GET", runtime, "", 200, &settings)
	revision := settings.Data.Configuration.Revision
	if revision == "" {
		t.Fatal("missing notification settings revision")
	}
	patch, _ := json.Marshal(map[string]any{"revision": revision, "values": map[string]any{"notification.retry.maxAttempts": 4, "notification.retry.intervalMs": 2000, "notification.rateLimits.channelTest": map[string]int{"max": 1, "windowMs": 60000}}})
	request(admin, "PATCH", runtime, string(patch), 200, nil)
	var conflict struct{ Error struct{ Reason string } }
	request(admin, "PATCH", runtime, string(patch), 409, &conflict)
	if conflict.Error.Reason != "CONFIG_REVISION_CONFLICT" {
		t.Fatal(conflict.Error.Reason)
	}
	const send = "notifications/channels/inbox/test"
	var receipt struct {
		Data struct{ NotificationID, Status string }
	}
	request(admin, "POST", send, "{}", 200, &receipt)
	id := receipt.Data.NotificationID
	if id == "" || receipt.Data.Status != "completed" {
		t.Fatalf("unexpected test delivery status %q", receipt.Data.Status)
	}
	request(admin, "POST", send, "{}", 429, nil)
	var delivery string
	if err := app.db.QueryRowContext(ctx, `SELECT id FROM notification_deliveries WHERE notification_id=? AND status='accepted' AND attempt_count=1`, id).Scan(&delivery); err != nil {
		t.Fatal(err)
	}
	const deliveries = "notifications/deliveries/"
	request(admin, "GET", deliveries+delivery, "", 200, nil)
	request(admin, "GET", "notifications/logs/"+id, "", 200, nil)
	request(admin, "GET", "notifications/logs?pageSize=1", "", 200, nil)
	request(admin, "GET", "notifications/deliveries?status=accepted&pageSize=1", "", 200, nil)
	// Model loss of the final acknowledgement after the transport accepted the message.
	tx, err := app.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `UPDATE notification_delivery_attempts SET status='submitting',finished_at=NULL WHERE delivery_id=?`, delivery); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, `UPDATE notification_deliveries SET status='submitting',lease_token='expired',lease_expires_at=now()-interval '1 minute' WHERE id=?`, delivery); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err = app.Close(); err != nil {
		t.Fatal(err)
	}
	app, err = Start(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	admin = signIn()
	deadline := time.Now().Add(36 * time.Second)
	for {
		var status, attempt string
		if err = app.db.QueryRowContext(ctx, `SELECT d.status,a.status FROM notification_deliveries d JOIN notification_delivery_attempts a ON a.delivery_id=d.id WHERE d.id=?`, delivery).Scan(&status, &attempt); err != nil {
			t.Fatal(err)
		}
		if status == "unknown" && attempt == "unknown" {
			break
		}
		if status != "submitting" || attempt != "submitting" || time.Now().After(deadline) {
			t.Fatalf("expired delivery %s attempt %s", status, attempt)
		}
		time.Sleep(200 * time.Millisecond)
	}
	request(admin, "POST", deliveries+delivery+"/retry", `{"reason":"ambiguous transport result"}`, 409, nil)
	var attempts, items int
	if err = app.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM notification_delivery_attempts WHERE delivery_id=?),(SELECT count(*) FROM notification_in_app_items WHERE notification_id=?)`, delivery, id).Scan(&attempts, &items); err != nil || attempts != 1 || items != 1 {
		t.Fatalf("attempts %d, inbox %d: %v", attempts, items, err)
	}
}
func TestPostgresNotificationChannelSettings(t *testing.T) {
	ctx := t.Context()
	cfg, password := stagePostgresPlugins(t, `{}`)
	cfg.SecretKeys = []config.SecretKey{{Version: 1, Key: rand.Text() + rand.Text()}}
	app, err := Start(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if app != nil {
			if err := app.Close(); err != nil {
				t.Error(err)
			}
		}
	}()
	request := pluginRequests(t, &app)
	login := func() pluginSession {
		return request(nil, "POST", "auth/sign-in/username", `{"username":"testroot","password":"`+password+`"}`, 200, nil)
	}
	account := login()
	const path = "notifications/channels"
	const row = path + "/offline"
	const entry = "notification.goRuntime"
	first, second, hook := rand.Text(), rand.Text(), rand.Text()
	create := `{"name":"offline","type":"feishu-webhook","enabled":false,"values":{"webhookUrl":"https://open.feishu.cn/open-apis/bot/v2/hook/` + hook + `","secret":"` + first + `"}}`
	request(account, "POST", path, create, 201, nil)
	request(account, "POST", path, create, 409, nil)
	read := func(want bool) string {
		t.Helper()
		var raw json.RawMessage
		request(account, "GET", path, "", 200, &raw)
		for _, value := range []string{first, second, hook, "__nocobase_notice_secret_v1_"} {
			if bytes.Contains(raw, []byte(value)) {
				t.Fatal("channel response exposed credential material")
			}
		}
		var result struct {
			Data []struct {
				Name    string
				Enabled bool
			}
			Meta struct{ Configuration struct{ Revision string } }
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, item := range result.Data {
			if item.Name == "offline" {
				if item.Enabled || found {
					t.Fatal("offline channel became enabled or duplicated")
				}
				found = true
			}
		}
		if found != want || result.Meta.Configuration.Revision == "" {
			t.Fatal("channel state or revision missing")
		}
		return result.Meta.Configuration.Revision
	}
	check := func(expected string) {
		t.Helper()
		snap, err := config.LoadStore(ctx, app.db, []string{entry})
		if err != nil {
			t.Fatal(err)
		}
		var envelope string
		if json.Unmarshal(snap.Entries[entry].Value, &envelope) != nil || strings.Contains(envelope, expected) || strings.Contains(envelope, hook) {
			t.Fatal("notification configuration is not sealed")
		}
		ring, err := secrets.New(cfg.SecretKeys, "@nocobase/app-plugin-notification/go-runtime")
		if err != nil {
			t.Fatal(err)
		}
		value, err := ring.Open(envelope, entry)
		if err != nil || !strings.Contains(value, expected) || !strings.Contains(value, hook) || strings.Contains(value, "__nocobase_notice_secret_v1_") {
			t.Fatal("sealed credentials differ from the authorized channel values")
		}
	}
	check(first)
	old := read(true)
	change := func(rev, value string, status int) {
		t.Helper()
		request(account, "PATCH", row, `{"revision":"`+rev+`","values":{"secret":"`+value+`"}}`, status, nil)
	}
	change(old, second, 200)
	change(old, first, 409)
	change(read(true), "", 200)
	check(second)
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	app, err = Start(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	account = login()
	read(true)
	check(second)
	request(account, "DELETE", row, "", 200, nil)
	read(false)
}
