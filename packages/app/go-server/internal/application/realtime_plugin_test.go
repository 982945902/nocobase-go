package application

import (
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/foundation"
	"nocobase.local/server/internal/inapp"
	"nocobase.local/server/internal/notification"
	"nocobase.local/server/internal/realtime"
	"nocobase.local/server/internal/serverplugins"
)

type pluginMessages chan []byte

func (m pluginMessages) Send(data []byte) error  { m <- data; return nil }
func (m pluginMessages) Close(int, string) error { return nil }

func stagePostgresPlugins(t *testing.T, settings string, plugins ...string) (config.Config, string) {
	t.Helper()
	env := postgresEnv(t)
	ctx := t.Context()
	root := t.TempDir()
	stageTestApplication(t, root)
	dir := filepath.Join(root, "dist")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	examples, err := filepath.Abs("../../../../examples")
	check(err)
	workspace := t.TempDir()
	check(os.MkdirAll(filepath.Join(workspace, "node_modules/@nocobase"), 0700))
	for _, stock := range []string{"app-plugin-i18n", "app-plugin-authentication", "app-plugin-concurrency", "app-plugin-notification-providers", "app-plugin-notification-in-app", "app-plugin-message-broker", "app-plugin-authz-default-access", "app-plugin-authz-sharing-rules", "app-plugin-authz-restriction-rules", "app-plugin-table-views", "app-plugin-verification", "app-plugin-notification-web-push", "app-plugin-auth-ldap", "app-plugin-foundation", "app-plugin-database-explorer", "app-plugin-config", "app-plugin-template-print", "app-plugin-scheduler", "app-plugin-file", "app-plugin-api-keys", "app-plugin-demo-mode", "app-plugin-organization", "app-plugin-department", "app-plugin-users", "app-plugin-notification", "app-plugin-mail", "app-plugin-authorization"} {
		path, err := filepath.Abs(filepath.Join("../../../../plugins", stock))
		check(err)
		check(os.Symlink(path, filepath.Join(workspace, "node_modules/@nocobase", stock)))
	}
	path := filepath.Join(dir, foundation.CatalogFilename)
	raw, err := os.ReadFile(path)
	check(err)
	var catalog map[string]any
	check(json.Unmarshal(raw, &catalog))
	for _, folder := range plugins {
		name := "@nocobase/" + folder
		if folder == "app-plugin-mail-example" || folder == "app-plugin-demo-mode" {
			env["SECRETS_KEYS"] = "1:" + rand.Text() + rand.Text()
		}
		if folder == "app-plugin-mail-example" {
			catalog["plugins"] = append(catalog["plugins"].([]any), map[string]any{"packageName": "@nocobase/app-plugin-mail", "server": true, "installed": true, "entries": []string{"server"}})
		}
		if folder != "app-plugin-demo-mode" {
			check(os.Symlink(filepath.Join(examples, folder), filepath.Join(workspace, "node_modules", name)))
		}
		catalog["plugins"] = append(catalog["plugins"].([]any), map[string]any{"packageName": name, "server": true, "installed": true, "entries": []string{"server"}})
	}
	raw, err = json.Marshal(catalog)
	check(err)
	check(os.WriteFile(path, raw, 0600))
	check(os.WriteFile(filepath.Join(dir, "openapi.json"), []byte(`{"paths":{}}`), 0600))
	t.Setenv("NOCOBASE_TS_DATABASE_POSTGRES_DSN", "host="+env["DB_HOST"]+" user="+env["DB_USERNAME"]+" dbname=postgres sslmode=disable")
	check(serverplugins.Package(ctx, workspace, dir))
	check(os.WriteFile(filepath.Join(root, "config.json"), []byte(settings), 0600))
	t.Setenv("PATH", t.TempDir())
	t.Setenv("NOCOBASE_TS_DATABASE_POSTGRES_DSN", "")
	password := rand.Text()
	env["AUTH_SECRET"] = rand.Text() + rand.Text()
	env["INITIAL_ADMIN_USERNAME"] = "testroot"
	env["INITIAL_ADMIN_PASSWORD"] = password
	env["APP_BASE_PATH"] = "/main"
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: env})
	check(err)
	check(Provision(ctx, cfg))
	return cfg, password
}

type pluginSession []*http.Cookie

func pluginRequests(t *testing.T, app **Application) func(pluginSession, string, string, string, int, any) pluginSession {
	t.Helper()
	return pluginRequestsFrom(t, app, "192.0.2.1:1234")
}

func pluginRequestsFrom(t *testing.T, app **Application, address string) func(pluginSession, string, string, string, int, any) pluginSession {
	t.Helper()
	return func(cookies pluginSession, method, route, body string, want int, out any) pluginSession {
		t.Helper()
		const origin = "http://localhost:13000"
		r := httptest.NewRequest(method, origin+"/main/api/"+route, strings.NewReader(body))
		r.RemoteAddr = address
		r.Header.Set("Origin", origin)
		if method != http.MethodGet && (route == "users" || strings.HasPrefix(route, "authorization/") || route == "authorizationExample/salesProjects/updateOne") {
			r.Header.Set("Idempotency-Key", strconv.FormatInt(time.Now().UnixMilli(), 10)+"."+uuid.NewString())
		}
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		for _, cookie := range cookies {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		(*app).ServeHTTP(w, r)
		if w.Code != want {
			var reply struct {
				Error struct{ Reason, Message string }
			}
			json.Unmarshal(w.Body.Bytes(), &reply)
			t.Fatalf("%s %s: got %d want %d (%s %s)", method, route, w.Code, want, reply.Error.Reason, reply.Error.Message)
		}
		if out != nil {
			if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
		return w.Result().Cookies()
	}
}

func TestPostgresNotificationExampleDefaultChannels(t *testing.T) {
	const tasks = "notificationExample/tasks"
	const kind = "notification-example.task-assigned"
	const title = "Assign a task to the administrator"
	for _, tc := range []struct {
		name, settings string
		status         int
	}{
		{"unconfigured", `{}`, http.StatusInternalServerError},
		{"configured inbox", `{"notification":{"channels":{"inbox":{"type":"in-app"}}}}`, http.StatusCreated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cfg, password := stagePostgresPlugins(t, tc.settings, "app-plugin-notification-example")
			app, err := Start(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := app.Close(); err != nil {
					t.Error(err)
				}
			}()
			send := pluginRequests(t, &app)
			var login struct{ User struct{ ID string } }
			account := send(nil, "POST", "auth/sign-in/username", `{"username":"testroot","password":"`+password+`"}`, 200, &login)
			adminID := login.User.ID
			if adminID == "" {
				t.Fatal("the sign-in response did not identify the administrator")
			}
			send(account, "PUT", "notifications/preferences", `{"items":[{"kind":"`+kind+`","channelType":"email","enabled":true}]}`, 200, nil)
			var receipt struct {
				Data  struct{ ID string }
				Error struct{ Reason string }
			}
			send(account, "POST", tasks, `{"title":"`+title+`","description":"Default delivery settings","assigneeId":"`+adminID+`"}`, tc.status, &receipt)
			var listed struct {
				Data []struct{ ID, Title, AssigneeID string }
			}
			send(account, "GET", tasks, "", 200, &listed)
			if len(listed.Data) != 1 || listed.Data[0].ID == "" || listed.Data[0].Title != title || listed.Data[0].AssigneeID != adminID {
				t.Fatalf("unexpected persisted tasks: %+v", listed.Data)
			}
			taskID := listed.Data[0].ID
			if tc.status == http.StatusInternalServerError {
				if receipt.Error.Reason != "INTERNAL_ERROR" {
					t.Fatalf("unexpected missing-required-channel response: %+v", receipt.Error)
				}
				var count int
				if err := app.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM "notification_dispatches" WHERE "source_reference_id"=?`, taskID).Scan(&count); err != nil || count != 0 {
					t.Fatalf("missing required channel recorded %d dispatches: %v", count, err)
				}
				return
			}
			if receipt.Data.ID != taskID {
				t.Fatalf("task receipt %q differs from persisted task %q", receipt.Data.ID, taskID)
			}
			var channel string
			var rawSkipped []byte
			var count int
			if err := app.db.QueryRowContext(ctx, `SELECT d."channel_name", n."skipped", COUNT(*) OVER () FROM "notification_deliveries" d JOIN "notification_dispatches" n ON n."id"=d."notification_id" WHERE n."source_reference_id"=?`, taskID).Scan(&channel, &rawSkipped, &count); err != nil {
				t.Fatal(err)
			}
			var skipped []notification.NotificationSkip
			if err := json.Unmarshal(rawSkipped, &skipped); err != nil {
				t.Fatal(err)
			}
			wantSkipped := []notification.NotificationSkip{
				{UserID: adminID, ChannelType: "web-push", Reason: "no_recipient"},
				{UserID: adminID, ChannelType: "email", Reason: "no_channel"},
			}
			if count != 1 || channel != "inbox" || !slices.Equal(skipped, wantSkipped) {
				t.Fatalf("found %d deliveries starting with %q and skips %+v", count, channel, skipped)
			}
			var messages struct{ Data []inapp.Item }
			deadline := time.Now().Add(3 * time.Second)
			for {
				send(account, "GET", "notificationInApp/messages", "", 200, &messages)
				for _, item := range messages.Data {
					if item.SourceID == taskID && item.Kind == kind && item.Title != nil && *item.Title == "New task: "+title {
						return
					}
				}
				if time.Now().After(deadline) {
					t.Fatal("the configured inbox did not receive the assignment")
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

func TestPostgresRealtimePlugin(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	cfg, password := stagePostgresPlugins(t, `{"notification":{"channels":{"inApp":{"type":"in-app","provider":"in-app"},"secondary":{"type":"in-app","provider":"in-app"}}}}`, "app-plugin-notification-example", "app-plugin-realtime-example")
	pools, err := database.NewManager(cfg.Database, cfg.Paths.Storage)
	check(err)
	defer pools.Close()
	db, err := pools.Open(ctx, cfg.Database.Name)
	check(err)
	app, err := Start(ctx, cfg)
	check(err)
	defer func() {
		if app != nil {
			if err := app.Close(); err != nil {
				t.Error(err)
			}
		}
	}()
	type session = pluginSession
	send := pluginRequests(t, &app)
	const base = "realtimeExample/"
	send(nil, "GET", base+"state", "", 401, nil)
	owner := send(nil, "POST", "auth/sign-in/username", `{"username":"testroot","password":"`+password+`"}`, 200, nil)
	other := send(nil, "POST", "auth/sign-up/email", `{"name":"Other","username":"other","email":"other@example.org","password":"`+rand.Text()+`"}`, 200, nil)
	type state struct {
		Data struct {
			UserID string
			Room   struct{ ID string }
		}
	}
	third := send(nil, "POST", "auth/sign-up/email", `{"name":"Third","username":"third","email":"third@example.org","password":"`+rand.Text()+`"}`, 200, nil)
	var one, two, three state
	send(third, "GET", base+"state", "", 200, &three)
	send(owner, "GET", base+"state", "", 200, &one)
	send(other, "GET", base+"state", "", 200, &two)
	id, peer := one.Data.UserID, two.Data.UserID
	if id == "" || peer == "" || id == peer || one.Data.Room.ID == two.Data.Room.ID {
		t.Fatal("missing or shared identity")
	}
	room := base + "rooms/" + one.Data.Room.ID
	send(owner, "GET", base+"rooms/invalid", "", 400, nil)
	send(owner, "GET", room, "", 403, nil)
	send(other, "PATCH", room+"/access", `{"allowed":true}`, 404, nil)
	send(owner, "PATCH", room+"/access", `{"allowed":true}`, 200, nil)
	send(owner, "GET", room, "", 200, nil)
	stream := make(pluginMessages, 32)
	connect := func(user string, messages pluginMessages) *realtime.Connection {
		conn, err := app.sockets.Connect(messages, realtime.ConnectionContext{Principal: &realtime.Principal{UserID: user, SessionID: uuid.NewString()}})
		check(err)
		return conn
	}
	conn := connect(id, stream)
	peerStream := make(pluginMessages, 32)
	otherConn := connect(peer, peerStream)
	topic := "realtime-example:rooms:" + one.Data.Room.ID
	if _, err := app.sockets.Subscribe(otherConn, topic, "peer"); err == nil {
		t.Fatal("peer subscribed to a private room")
	}
	_, err = app.sockets.Subscribe(conn, topic, "owner")
	check(err)
	receiveOn := func(stream pluginMessages, topic string) {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case data := <-stream:
				msg, err := realtime.ParseServerMessage(data)
				check(err)
				if msg.Type == realtime.TypeEvent && msg.Topic == topic {
					if topic == "notification-example:tasks" && string(msg.Payload) != `{"changed":true}` {
						t.Fatal("unexpected task invalidation", string(msg.Payload))
					}
					return
				}
			case <-deadline:
				t.Fatal("no event for", topic)
			}
		}
	}
	receive := func(topic string) { receiveOn(stream, topic) }
	send(owner, "POST", room+"/events", `{}`, 200, nil)
	receive(topic)
	send(owner, "PATCH", room+"/access", `{"allowed":false}`, 200, nil)
	send(owner, "POST", room+"/events", `{}`, 403, nil)
	deadline := time.Now().Add(3 * time.Second)
	for app.sockets.SubscriptionCount(topic) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("room subscription survived revocation")
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, err = app.sockets.Subscribe(conn, "clock:now", "clock")
	check(err)
	receive("clock:now")
	app.sockets.Unsubscribe(conn, realtime.SubscriptionSelector{Topic: "clock:now"})
	const tasks = "notificationExample/tasks"
	const assignedKind = "notification-example.task-assigned"
	var kinds struct {
		Data []struct {
			ID       string
			Policies []struct{ Type string }
		}
	}
	send(owner, "GET", "notifications/kinds", "", 200, &kinds)
	var policyTypes []string
	for _, kind := range kinds.Data {
		if kind.ID == assignedKind {
			for _, policy := range kind.Policies {
				policyTypes = append(policyTypes, policy.Type)
			}
		}
	}
	if strings.Join(policyTypes, ",") != "in-app,web-push,email" {
		t.Fatalf("unexpected task notification policy order: %v", policyTypes)
	}
	send(nil, "GET", tasks, "", 401, nil)
	send(owner, "GET", tasks+"?pageSize=101", "", 400, nil)
	var preview struct {
		Data struct {
			EffectiveLocale string
			Content         struct{ Title string }
		}
	}
	send(owner, "POST", "notifications/kinds/"+assignedKind+"/preview", `{"locale":"zh-CN","channelType":"in-app"}`, 200, &preview)
	if preview.Data.EffectiveLocale != "en-US" || preview.Data.Content.Title != "New task: Review the sample proposal" {
		t.Fatal("unexpected task template preview", preview)
	}
	send(other, "PUT", "notifications/preferences", `{"items":[{"kind":"`+assignedKind+`","channelType":"in-app","enabled":false}]}`, 400, nil)
	var denied struct {
		Error struct {
			Reason          string
			FieldViolations []struct{ Field string }
		}
	}
	send(owner, "POST", tasks, `{"title":"invalid","description":"test","assigneeId":"missing"}`, 400, &denied)
	if denied.Error.Reason != "ASSIGNEE_NOT_FOUND" || len(denied.Error.FieldViolations) != 1 || denied.Error.FieldViolations[0].Field != "assigneeId" {
		t.Fatal(denied)
	}
	createTask := func(actor session, title, assignee string) string {
		t.Helper()
		var result struct {
			Data struct{ ID, CreatedAt, AssigneeID string }
		}
		send(actor, "POST", tasks, `{"title":"`+title+`","description":"test","assigneeId":"`+assignee+`"}`, 201, &result)
		createdAt, err := time.Parse(time.RFC3339Nano, result.Data.CreatedAt)
		check(err)
		if result.Data.ID == "" || result.Data.AssigneeID != assignee || time.Since(createdAt).Abs() > time.Minute {
			t.Fatal("invalid task receipt")
		}
		return result.Data.ID
	}
	const changes = "notification-example:tasks"
	thirdStream := make(pluginMessages, 32)
	thirdConn := connect(three.Data.UserID, thirdStream)
	for _, client := range []*realtime.Connection{conn, otherConn, thirdConn} {
		_, err = app.sockets.Subscribe(client, changes, "tasks")
		check(err)
	}
	first := createTask(owner, "created,here", peer)
	receive(changes)
	receiveOn(peerStream, changes)
	send(third, "GET", tasks+"/"+first, "", 403, nil)
	send(other, "GET", tasks+"/"+strings.ToUpper(first), "", 200, nil)
	send(other, "PATCH", tasks+"/"+first, `{"assigneeId":"`+id+`"}`, 403, &denied)
	if denied.Error.Reason != "TASK_ASSIGNMENT_FORBIDDEN" {
		t.Fatal(denied)
	}
	send(other, "PATCH", tasks+"/"+first, `{"status":"done"}`, 200, nil)
	checkInbox := func(account session, kind, title string) {
		t.Helper()
		var messages struct{ Data []inapp.Item }
		deadline := time.Now().Add(3 * time.Second)
		for {
			send(account, "GET", "notificationInApp/messages", "", 200, &messages)
			if len(messages.Data) != 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("notification missing", kind)
			}
			time.Sleep(10 * time.Millisecond)
		}
		item := messages.Data[0]
		if len(messages.Data) != 1 || item.Kind != kind || item.Title == nil || *item.Title != title || item.SourceID != first || item.Target == nil || item.Target.Path != "/notification-example/tasks/"+first || strings.Contains(item.Body, "Open task:") {
			t.Fatal("unexpected inbox recipient, content or target", kind)
		}
	}
	checkInbox(other, assignedKind, "New task: created,here")
	checkInbox(owner, "notification-example.task-updated", "Task updated: created,here")
	receive(changes)
	receiveOn(peerStream, changes)
	send(owner, "PATCH", tasks+"/"+first, `{"assigneeId":"`+three.Data.UserID+`"}`, 200, nil)
	receive(changes)
	receiveOn(peerStream, changes)
	receiveOn(thirdStream, changes)
	send(other, "GET", tasks+"/"+first, "", 403, nil)
	send(other, "PATCH", tasks+"/"+first, `{"status":"done"}`, 403, nil)
	send(third, "GET", tasks+"/"+first, "", 200, nil)
	checkInbox(third, "notification-example.task-updated", "Task updated: created,here")
	checkInbox(owner, "notification-example.task-updated", "Task updated: created,here")
	createTask(other, "assigned", id)
	private := createTask(other, "private", peer)
	for _, key := range []string{private, "missing", uuid.NewString()} {
		send(owner, "GET", tasks+"/"+key, "", 403, &denied)
		if denied.Error.Reason != "TASK_ACCESS_DENIED" {
			t.Fatal(denied)
		}
	}
	var list struct {
		Data []struct{ ID string }
		Meta struct{ Page, PageSize, Total int }
	}
	send(owner, "GET", tasks+"?page=99&pageSize=1", "", 200, &list)
	if list.Meta.Total != 2 || list.Meta.Page != 2 || list.Meta.PageSize != 1 || len(list.Data) != 1 || list.Data[0].ID == private {
		t.Fatal("incorrect visible page", list.Meta)
	}
	const exports = "realtime-example:exports"
	_, err = app.sockets.Subscribe(otherConn, exports, "peer-exports")
	check(err)
	_, err = app.sockets.Subscribe(conn, exports, "exports")
	check(err)
	var created struct{ Data struct{ ID string } }
	send(owner, "POST", base+"exports", `{}`, 202, &created)
	receive(exports)
	verify := func(exportID string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			var status string
			check(db.QueryRowContext(ctx, `SELECT status FROM realtime_example_exports WHERE id = ?`, exportID).Scan(&status))
			if status == "completed" {
				break
			}
			if status == "failed" || time.Now().After(deadline) {
				t.Fatal("unexpected export state", status)
			}
			time.Sleep(15 * time.Millisecond)
		}
		file := base + "exports/" + exportID + "/file"
		send(other, "GET", file, "", 404, nil)
		var csv struct{ Data struct{ Content string } }
		send(owner, "GET", file, "", 200, &csv)
		text := csv.Data.Content
		if !strings.Contains(text, `"created,here"`) || !strings.Contains(text, "assigned") || strings.Contains(text, "private") || strings.Count(text, "\r\n") != 3 {
			t.Fatal("unexpected exported task visibility or CSV encoding")
		}
	}
	verify(created.Data.ID)
	check(app.Close())
	for len(thirdStream) > 0 {
		msg, err := realtime.ParseServerMessage(<-thirdStream)
		check(err)
		if msg.Type == realtime.TypeEvent && msg.Topic == changes {
			t.Fatal("unrelated task invalidation delivered")
		}
	}
	for len(peerStream) > 0 {
		msg, err := realtime.ParseServerMessage(<-peerStream)
		check(err)
		if msg.Type == realtime.TypeEvent && msg.Topic == exports {
			t.Fatal("peer received a private export notification")
		}
	}
	app = nil
	pending := uuid.NewString()
	_, err = db.ExecContext(ctx, `INSERT INTO realtime_example_exports (id,user_id,active_user_id,status,created_at) VALUES (?,?,?,'queued',?)`, pending, id, id, time.Now().UTC().Format(time.RFC3339Nano))
	check(err)
	app, err = Start(ctx, cfg)
	check(err)
	verify(pending)
}
