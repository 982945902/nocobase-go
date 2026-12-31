package application

import (
	"testing"
	"time"

	"nocobase.local/server/internal/inapp"
)

func TestPostgresAPIKeyIdleSchedule(t *testing.T) {
	ctx := t.Context()
	cfg, password := stagePostgresPlugins(t, `{"apiKeys":{"idleDisableDays":14},"notification":{"channels":{"inbox":{"type":"in-app"}}}}`)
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
			check(app.Close())
		}
	}()
	send := pluginRequests(t, &app)
	session := send(nil, "POST", "auth/sign-in/username", `{"username":"testroot","password":"`+password+`"}`, 200, nil)
	var issued struct {
		Data struct{ Key struct{ ID string } }
	}
	send(session, "POST", "apiKeys", `{"name":"Dormant client","expiresInDays":90,"permissions":{"grants":[{"resource":{"type":"resource","id":"users"},"actions":[{"action":"view"}]}]}}`, 201, &issued)
	key := issued.Data.Key.ID
	if key == "" {
		t.Fatal("missing key id")
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		result, err := app.db.ExecContext(ctx, sql, args...)
		check(err)
		n, err := result.RowsAffected()
		check(err)
		if n != 1 {
			t.Fatal("expected exactly one updated row")
		}
	}
	exec(`UPDATE apikey SET created_at=now()-interval '10 days' WHERE id=? AND metadata::json->>'idleDisableDays'='14'`, key)
	run := func(n int, reminded, disabled int) {
		t.Helper()
		exec(`UPDATE schedule_definitions SET next_run_at=now() WHERE scope='@nocobase/app-plugin-api-keys' AND job_name='idle' AND lifecycle_state='active'`)
		for until := time.Now().Add(6 * time.Second); ; {
			var count, r, d int
			var failed bool
			check(app.db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(bool_or(o.status='failed'),false),COALESCE(sum((o.result_summary::json->>'reminded')::int),0),COALESCE(sum((o.result_summary::json->>'disabled')::int),0) FROM schedule_occurrences o JOIN schedule_definitions d ON o.schedule_id=d.id WHERE d.scope='@nocobase/app-plugin-api-keys' AND d.job_name='idle' AND o.status IN ('succeeded','failed')`).Scan(&count, &failed, &r, &d))
			if count == n && !failed && r == reminded && d == disabled {
				return
			}
			if failed || count >= n || time.Now().After(until) {
				t.Fatalf("idle sweep %d: completed=%d failed=%t reminded=%d disabled=%d", n, count, failed, r, d)
			}
			time.Sleep(30 * time.Millisecond)
		}
	}
	run(1, 1, 0)
	var enabled, reminded bool
	check(app.db.QueryRowContext(ctx, `SELECT enabled,metadata::json->>'idleRemindedAt' IS NOT NULL FROM apikey WHERE id=?`, key).Scan(&enabled, &reminded))
	if !enabled || !reminded {
		t.Fatal("reminder must precede disabling")
	}
	check(app.Close())
	app, err = Start(ctx, cfg)
	check(err)
	run(2, 1, 0)
	var messages struct{ Data []inapp.Item }
	send(session, "GET", "notificationInApp/messages", "", 200, &messages)
	matches := 0
	for _, msg := range messages.Data {
		if msg.SourceID == key && msg.SourceType == "api-keys" && msg.Title != nil && *msg.Title != "" && msg.Target != nil && msg.Target.Path == "/me/api-keys/"+key {
			matches++
		}
	}
	if matches != 1 {
		t.Fatalf("expected one reminder after restart, got %d", matches)
	}
	exec(`UPDATE apikey SET created_at=now()-interval '22 days',metadata=jsonb_set(metadata::jsonb,'{idleRemindedAt}',to_jsonb(now()-interval '8 days'))::text WHERE id=?`, key)
	exec(`UPDATE apikey SET last_request=now() WHERE id=?`, key)
	run(3, 1, 0)
	exec(`UPDATE apikey SET last_request=now()-interval '21 days' WHERE id=?`, key)
	run(4, 1, 1)
	check(app.db.QueryRowContext(ctx, `SELECT enabled FROM apikey WHERE id=?`, key).Scan(&enabled))
	if enabled {
		t.Fatal("expired grace period did not disable key")
	}
}
