package parity

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/google/uuid"
	"nocobase.local/server/internal/application"
	"nocobase.local/server/internal/config"
)

func TestPostgresMissingChannelMutationParity(t *testing.T) {
	original, native, password, databases := postgresMutationPairWithConfig(t, nil, "")
	var expected record
	for i, app := range []testApp{original, native} {
		t.Run([]string{"original", "native"}[i], func(t *testing.T) {
			login := mutationRequest(t, app, "login", "POST", "auth/sign-in/username", record{"username": "parityroot", "password": password}, "", "", 200)
			user := mutationString(t, mutationObject(t, login, "user"), "id")
			const title = "Self-assigned without an inbox channel"
			body := mutationRequest(t, app, "missing channel", "POST", "notificationExample/tasks", record{"assigneeId": user, "title": title, "description": "No configured channel"}, "", "", 500)
			if mutationObject(t, body, "error")["reason"] != "INTERNAL_ERROR" {
				t.Fatal("expected an internal error without channel configuration")
			}
			if i == 0 {
				expected = body
			} else if !reflect.DeepEqual(body, expected) {
				t.Error("missing-channel error differs from the original")
			}
			db, err := sql.Open("pgx", databases[i].String())
			if err != nil {
				t.Fatal("opening disposable task database")
			}
			defer db.Close()
			var tasks, dispatches, inbox int
			err = db.QueryRowContext(t.Context(), `SELECT
				(SELECT count(*) FROM notification_example_tasks WHERE title=$1 AND assignee_id=$2 AND creator_id=$2),
				(SELECT count(*) FROM notification_dispatches), (SELECT count(*) FROM notification_in_app_items)`, title, user).Scan(&tasks, &dispatches, &inbox)
			if err != nil || tasks != 1 || dispatches != 0 || inbox != 0 {
				t.Fatalf("missing channel should leave one task without dispatches or inbox items, got %d/%d/%d (query failed: %t)", tasks, dispatches, inbox, err != nil)
			}
		})
	}
}
func TestPostgresTaskNotificationMutationParity(t *testing.T) {
	upstream, packaged := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	host, username := os.Getenv("NB_DATABASE_TEST_PG_HOST"), os.Getenv("NB_DATABASE_TEST_PG_USERNAME")
	if upstream == "" || packaged == "" || host == "" || username == "" {
		t.Skip("requires original and native SDK distributions and a private PostgreSQL Unix socket")
	}
	requirePairedPlugin(t, upstream, packaged, "@nocobase/app-plugin-notification-example")
	requirePairedPlugin(t, upstream, packaged, "@nocobase/app-plugin-notification-in-app")
	if !filepath.IsAbs(host) {
		t.Fatal("PostgreSQL host must be an absolute Unix socket directory")
	}
	if info, err := os.Stat(filepath.Join(host, ".s.PGSQL.5432")); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatal("private PostgreSQL Unix socket unavailable")
	}
	open := func(t *testing.T, database string) *sql.DB {
		t.Helper()
		dsn := url.URL{Scheme: "postgresql", User: url.User(username), Path: "/" + database, RawQuery: url.Values{
			"host": {host}, "port": {"5432"}, "sslmode": {"disable"},
		}.Encode()}
		db, err := sql.Open("pgx", dsn.String())
		if err != nil {
			t.Fatal("could not configure PostgreSQL connection")
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	admin := open(t, "postgres")
	password, secret := rand.Text(), rand.Text()+rand.Text()
	notification := record{"channels": record{
		"inbox": record{"type": "in-app"}, "webPush": record{"type": "web-push", "enabled": false},
	}}
	var original, native map[string]any
	originalOK := t.Run("original", func(t *testing.T) {
		database := createTaskParityDatabase(t, admin)
		db := open(t, database)
		settings := record{"notification": notification, "database": record{"default": "main", "connections": record{"main": record{
			"dialect": "postgres", "database": database, "username": username, "host": host, "port": 5432, "ssl": false,
		}}}}
		original = exerciseTaskNotifications(t, startOriginalTaskExample(t, upstream, password, secret, settings), db, password, websocket.CloseError{Code: websocket.StatusPolicyViolation, Reason: "account session expired"})
	})
	nativeOK := t.Run("native", func(t *testing.T) {
		database := createTaskParityDatabase(t, admin)
		db := open(t, database)
		root := t.TempDir()
		path := taskParityConfig(t, root, record{"notification": notification})
		cfg, err := config.Load(config.Options{Root: root, CodeDir: packaged, ConfigPath: path, BaseEnv: map[string]string{
			"DB_DIALECT": "postgres", "DB_DATABASE": database, "DB_USERNAME": username, "DB_HOST": host, "DB_PORT": "5432", "DB_SSL": "false",
			"AUTH_SECRET": secret, "INITIAL_ADMIN_USERNAME": "parityroot", "INITIAL_ADMIN_PASSWORD": password,
		}})
		if err != nil {
			t.Fatal("could not configure native task application")
		}
		app, err := application.Start(t.Context(), cfg)
		if err != nil {
			t.Fatal("could not start native task application")
		}
		t.Cleanup(func() {
			if err := app.Close(); err != nil {
				t.Error("could not close native task application")
			}
		})
		server := httptest.NewServer(app)
		t.Cleanup(server.Close)
		native = exerciseTaskNotifications(t, newTestApp(t, server.URL), db, password, websocket.CloseError{Code: websocket.StatusGoingAway, Reason: "account session revoked"})
	})
	if originalOK && nativeOK {
		for step, expected := range original {
			if !reflect.DeepEqual(native[step], expected) {
				t.Errorf("%s differs between the original and native applications", step)
			}
		}
	}
}

func createTaskParityDatabase(t *testing.T, admin *sql.DB) string {
	t.Helper()
	name := "nb_task_" + strings.ToLower(rand.Text())
	if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+name+" TEMPLATE template0"); err != nil {
		t.Fatal("could not create disposable task database")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, "DROP DATABASE "+name); err != nil {
			t.Error("could not drop disposable task database")
		}
	})
	return name
}

func taskParityConfig(t *testing.T, root string, settings record) string {
	t.Helper()
	path := filepath.Join(root, "config.json")
	data, err := json.Marshal(settings)
	if err != nil || os.WriteFile(path, data, 0600) != nil {
		t.Fatal("could not write task fixture configuration")
	}
	return path
}

func startOriginalTaskExample(t *testing.T, dist, password, secret string, settings record) testApp {
	t.Helper()
	root := t.TempDir()
	path := taskParityConfig(t, root, settings)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal("could not allocate original task application port")
	}
	address := listener.Addr().(*net.TCPAddr)
	listener.Close()
	app := newTestApp(t, "http://"+address.String())
	command := func(ctx context.Context, script string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, "node", append([]string{filepath.Join(dist, script)}, args...)...)
		cmd.Dir = root
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"), "APP_SERVER_HOST=127.0.0.1", "APP_SERVER_PORT=" + strconv.Itoa(address.Port),
			"APP_CONFIG_FILE=" + path, "APP_STORAGE_DIR=" + filepath.Join(root, "storage"),
			"AUTH_SECRET=" + secret, "INITIAL_ADMIN_USERNAME=parityroot", "INITIAL_ADMIN_PASSWORD=" + password,
		}
		return cmd
	}
	migration, finishMigration := context.WithTimeout(t.Context(), 90*time.Second)
	defer finishMigration()
	if err := command(migration, "cli/index.js", "db", "apply", "--json").Run(); err != nil {
		if migration.Err() != nil {
			t.Fatal("original task database migration canceled or timed out")
		}
		if failed, ok := err.(*exec.ExitError); ok {
			t.Fatalf("original task database migration exited with status %d", failed.ExitCode())
		}
		t.Fatal("could not launch original task database migration")
	}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	server := command(ctx, "server/standalone.js")
	if err := server.Start(); err != nil {
		t.Fatal("could not launch original task application")
	}
	done := make(chan struct{})
	go func() { server.Wait(); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	deadline := time.NewTimer(20 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		if res, err := app.client.Get(app.url + "/main/api/healthz"); err == nil {
			res.Body.Close()
			if res.StatusCode == http.StatusOK {
				return app
			}
		}
		select {
		case <-done:
			t.Fatal("original task application stopped before becoming healthy")
		case <-deadline.C:
			t.Fatal("original task application did not become healthy")
		case <-tick.C:
		}
	}
}

type paritySocket struct{ t *testing.T }

func (s paritySocket) dial(app testApp, origin string, status int) *websocket.Conn {
	t := s.t
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, res, err := websocket.Dial(ctx, app.url+"/main/ws", &websocket.DialOptions{
		HTTPClient: app.client, HTTPHeader: http.Header{"Origin": {origin}},
	})
	if conn != nil {
		t.Cleanup(func() { conn.CloseNow() })
	}
	if res == nil || res.StatusCode != status || (err == nil) != (status == http.StatusSwitchingProtocols) {
		t.Fatalf("unexpected WebSocket handshake, expected HTTP %d", status)
	}
	return conn
}
func (s paritySocket) frame(conn *websocket.Conn, send record, kind string) record {
	t := s.t
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if send != nil {
		if err := wsjson.Write(ctx, conn, send); err != nil {
			t.Fatal("could not write WebSocket frame")
		}
	}
	var result record
	if err := wsjson.Read(ctx, conn, &result); err != nil {
		t.Fatalf("expected WebSocket %s, close status %d", kind, websocket.CloseStatus(err))
	}
	if result["type"] != kind {
		t.Fatalf("expected WebSocket %s, received %v (%v)", kind, result["type"], result["code"])
	}
	if send != nil {
		if result["id"] != send["id"] {
			t.Fatal("wrong WebSocket request id")
		}
	}
	return result
}

func exerciseTaskNotifications(t *testing.T, admin testApp, db *sql.DB, password string, revoked websocket.CloseError) map[string]any {
	t.Helper()
	const (
		tasks       = "notificationExample/tasks"
		inbox       = "notificationInApp/messages"
		preferences = "notifications/preferences"
		assigned    = "notification-example.task-assigned"
		updated     = "notification-example.task-updated"
		title       = "Review the itinerary"
		description = "Confirm the travel dates"
	)
	checks := map[string]any{}
	assert := func(step string, got, want any) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s did not match the expected value", step)
		}
	}
	call := func(app testApp, step, method, path string, body record, status int) record {
		t.Helper()
		return mutationRequest(t, app, step, method, path, body, "", "", status)
	}
	data := func(app testApp, step, method, path string, body record, status int) record {
		t.Helper()
		return mutationObject(t, call(app, step, method, path, body, status), "data")
	}
	list := func(step string, value any, count int) []any {
		t.Helper()
		items, ok := value.([]any)
		if !ok || len(items) != count {
			t.Fatalf("%s: expected a list of %d entries", step, count)
		}
		return items
	}
	one := func(step string, value any) record {
		t.Helper()
		item, ok := list(step, value, 1)[0].(record)
		if !ok {
			t.Fatalf("%s: expected an object", step)
		}
		return item
	}
	problem := func(app testApp, step, method, path string, body record, status int, reason string) record {
		t.Helper()
		failure := mutationObject(t, call(app, step, method, path, body, status), "error")
		assert(step+" reason", failure["reason"], reason)
		assert(step+" code", failure["code"], float64(status))
		checks[step] = record{"reason": failure["reason"], "code": failure["code"], "status": failure["status"], "domain": failure["domain"]}
		return failure
	}
	login := func(app testApp, name string) record {
		t.Helper()
		return call(app, "sign in "+name, http.MethodPost, "auth/sign-in/username", record{"username": name, "password": password}, http.StatusOK)
	}
	// The fixture administrator is outside the task, so access should still be denied.
	outsider, outsiderID := admin, mutationString(t, mutationObject(t, login(admin, "parityroot"), "user"), "id")
	person := func(username, name string) (testApp, string) {
		t.Helper()
		key := strconv.FormatInt(time.Now().UnixMilli(), 10) + "." + uuid.NewString()
		user := mutationObject(t, mutationRequest(t, admin, "create "+username, http.MethodPost, "users", record{
			"username": username, "name": name, "email": username + "@example.test", "password": password,
		}, key, "", http.StatusCreated), "data")
		app := newTestApp(t, admin.url)
		login(app, username)
		return app, mutationString(t, user, "id")
	}
	creator, creatorID := person("taskcreator", "Task Creator")
	recipient, recipientID := person("taskrecipient", "Task Recipient")
	anonymous := newTestApp(t, admin.url)
	call(anonymous, "anonymous task create", http.MethodPost, tasks, record{"title": title, "description": description, "assigneeId": recipientID}, http.StatusUnauthorized)
	call(anonymous, "anonymous inbox list", http.MethodGet, inbox, nil, http.StatusUnauthorized)
	call(anonymous, "anonymous preference read", http.MethodGet, preferences, nil, http.StatusUnauthorized)

	preferenceView := func(step string, view record) {
		t.Helper()
		assert(step+" channel types", view["channelTypes"], []any{"in-app"})
		entries, ok := view["kinds"].([]any)
		if !ok {
			t.Fatalf("%s: expected preference kinds", step)
		}
		selected := record{}
		for _, entry := range entries {
			kind, ok := entry.(record)
			if !ok {
				t.Fatalf("%s: expected a preference kind object", step)
			}
			id := mutationString(t, kind, "id")
			if id == assigned || id == updated {
				channel := one(step, kind["channels"])
				assert(step+" required inbox policy", channel, record{"type": "in-app", "policy": "required", "enabled": true, "adjustable": false})
				selected[id] = channel
			}
		}
		assert(step+" number of task kinds", len(selected), 2)
		checks[step] = selected
	}
	readPreferences := func(app testApp, step string) {
		t.Helper()
		preferenceView(step, data(app, step, http.MethodGet, preferences, nil, http.StatusOK))
	}
	readPreferences(recipient, "recipient default preferences")
	pushPreference := record{"kind": assigned, "channelType": "web-push", "enabled": false}
	checkPreferenceError := func(step, reason, message string, invalid record) {
		t.Helper()
		failure := problem(recipient, step, http.MethodPut, preferences, record{"items": []record{pushPreference, invalid}}, http.StatusBadRequest, reason)
		assert(step+" message", failure["message"], message)
		assert(step+" field violation", one(step, failure["fieldViolations"]), record{"field": "items.1", "description": message})
	}
	checkPreferenceError("required inbox preference rejects batch", "NOTIFICATION_PREFERENCE_REQUIRED",
		"This notification is always sent on this channel; it cannot be turned off.",
		record{"kind": assigned, "channelType": "in-app", "enabled": false})
	checkPreferenceError("unknown notification preference rejects batch", "NOTIFICATION_PREFERENCE_UNKNOWN",
		"This notification has no such channel.",
		record{"kind": assigned, "channelType": "unregistered", "enabled": false})
	var count int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM notification_preferences`).Scan(&count); err != nil || count != 0 {
		t.Fatal("rejected preference batch did not leave storage empty")
	}
	// Exercise an adjustable preference without configuring its transport or a device.
	preferenceView("save recipient preference", data(recipient, "save recipient preference", http.MethodPut, preferences, record{"items": []record{pushPreference}}, http.StatusOK))
	readPreferences(recipient, "read recipient preferences after change")
	readPreferences(outsider, "outsider default preferences")

	const topic = "notification-example:tasks"
	socket := paritySocket{t}
	dial, frame := socket.dial, socket.frame
	dial(creator, "https://other.example.test", http.StatusForbidden)
	subscribe := record{"type": "subscribe", "id": "tasks", "topic": topic}
	guest := dial(anonymous, admin.url, http.StatusSwitchingProtocols)
	denied := frame(guest, subscribe, "error")
	assert("anonymous subscription", denied["code"], "AUTHENTICATION_REQUIRED")
	checks["anonymous subscription"] = denied
	watch := func(app testApp) *websocket.Conn {
		t.Helper()
		conn := dial(app, admin.url, http.StatusSwitchingProtocols)
		ack := frame(conn, subscribe, "subscribed")
		assert("subscribed topic", ack["topic"], topic)
		mutationString(t, ack, "subscriptionId")
		return conn
	}
	authorSocket, recipientSocket, outsiderSocket := watch(creator), watch(recipient), watch(outsider)
	publish := frame(outsiderSocket, record{"type": "publish", "id": "write", "topic": topic, "payload": record{"changed": true}}, "error")
	assert("client publish denied", publish["code"], "PUBLISH_FORBIDDEN")
	checks["client publish denied"] = publish
	ping := func(conn *websocket.Conn) {
		t.Helper()
		assert("only pong expected", frame(conn, record{"type": "ping", "id": "barrier"}, "pong"), record{"type": "pong", "id": "barrier"})
	}
	seen := map[string]bool{}
	invalidation := func(step string) {
		t.Helper()
		for i, conn := range []*websocket.Conn{authorSocket, recipientSocket} {
			event := frame(conn, nil, "event")
			eventID := mutationString(t, event, "eventId")
			if _, err := uuid.Parse(eventID); err != nil || seen[eventID] {
				t.Fatal("missing or repeated invalidation id")
			}
			seen[eventID] = true
			if _, err := time.Parse(time.RFC3339Nano, mutationString(t, event, "publishedAt")); err != nil {
				t.Fatal("invalid realtime publication time")
			}
			delete(event, "eventId")
			delete(event, "publishedAt")
			assert(step, event, record{"type": "event", "topic": topic, "payload": record{"changed": true}})
			checks[step+strconv.Itoa(i)] = event
			ping(conn)
		}
		ping(outsiderSocket)
	}

	problem(creator, "unknown assignee", http.MethodPost, tasks, record{"title": title, "description": description, "assigneeId": uuid.NewString()}, http.StatusBadRequest, "ASSIGNEE_NOT_FOUND")
	created := data(creator, "creator creates task", http.MethodPost, tasks, record{"title": title, "description": description, "assigneeId": recipientID}, http.StatusCreated)
	invalidation("task created")
	taskID := mutationString(t, created, "id")
	taskPath := tasks + "/" + taskID
	timestamp := func(step string, value any) time.Time {
		t.Helper()
		text, ok := value.(string)
		if !ok {
			t.Fatalf("%s: expected an RFC3339 timestamp", step)
		}
		stamp, err := time.Parse(time.RFC3339Nano, text)
		if err != nil || !strings.HasSuffix(text, "Z") {
			t.Fatalf("%s: expected an RFC3339 UTC timestamp", step)
		}
		return stamp
	}
	checkTask := func(step string, task record, status string) {
		t.Helper()
		assert(step+" task ID", task["id"], taskID)
		assert(step+" creator ID", task["creatorId"], creatorID)
		assert(step+" assignee ID", task["assigneeId"], recipientID)
		assert(step+" creator reference", mutationObject(t, task, "creator"), record{"id": creatorID, "name": "Task Creator", "email": "taskcreator@example.test"})
		assert(step+" assignee reference", mutationObject(t, task, "assignee"), record{"id": recipientID, "name": "Task Recipient", "email": "taskrecipient@example.test"})
		assert(step+" title", task["title"], title)
		assert(step+" description", task["description"], description)
		assert(step+" status", task["status"], status)
		if timestamp(step+" update time", task["updatedAt"]).Before(timestamp(step+" creation time", task["createdAt"])) {
			t.Fatalf("%s: update time precedes creation time", step)
		}
		checks[step] = record{"title": task["title"], "description": task["description"], "status": task["status"]}
	}
	checkTask("created task", created, "open")
	checkTask("assignee reads task", data(recipient, "assignee reads task", http.MethodGet, taskPath, nil, http.StatusOK), "open")
	problem(outsider, "outsider cannot read task", http.MethodGet, taskPath, nil, http.StatusForbidden, "TASK_ACCESS_DENIED")
	problem(outsider, "outsider cannot change task", http.MethodPatch, taskPath, record{"status": "done"}, http.StatusForbidden, "TASK_ACCESS_DENIED")
	problem(recipient, "assignee cannot reassign task", http.MethodPatch, taskPath, record{"assigneeId": outsiderID}, http.StatusForbidden, "TASK_ASSIGNMENT_FORBIDDEN")
	outTasks := call(outsider, "outsider task list", http.MethodGet, tasks, nil, http.StatusOK)
	list("outsider task list", outTasks["data"], 0)
	assert("outsider visible task total", mutationObject(t, outTasks, "meta")["total"], float64(0))

	unread := func(app testApp, step string, want int) {
		t.Helper()
		count := data(app, step, http.MethodGet, inbox+"/unreadCount", nil, http.StatusOK)["count"]
		assert(step, count, float64(want))
		checks[step] = count
	}
	messages := func(app testApp, step, query string) any {
		t.Helper()
		return call(app, step, http.MethodGet, inbox+query, nil, http.StatusOK)["data"]
	}
	awaitUnread := func(app testApp, step string) record {
		t.Helper()
		deadline := time.NewTimer(5 * time.Second)
		defer deadline.Stop()
		tick := time.NewTicker(25 * time.Millisecond)
		defer tick.Stop()
		for {
			items := messages(app, step, "?unreadOnly=true")
			if !reflect.DeepEqual(items, []any{}) {
				return one(step, items)
			}
			select {
			case <-deadline.C:
				t.Fatalf("%s: unread inbox message was not delivered", step)
			case <-tick.C:
			}
		}
	}
	checkMessage := func(step string, message record, owner, kind, messageTitle, status string) string {
		t.Helper()
		assert(step+" recipient", message["userId"], owner)
		assert(step+" source ID", message["sourceId"], taskID)
		assert(step+" kind", message["kind"], kind)
		assert(step+" source type", message["sourceType"], kind)
		assert(step+" title", message["title"], messageTitle)
		assert(step+" body", message["body"], "Task: "+title+"\nDescription: "+description+"\nStatus: "+status)
		assert(step+" target", message["target"], record{"type": "route", "path": "/notification-example/tasks/" + taskID})
		mutationString(t, message, "deliveryId")
		mutationString(t, message, "notificationId")
		timestamp(step+" creation time", message["createdAt"])
		timestamp(step+" update time", message["updatedAt"])
		checks[step] = record{"kind": message["kind"], "sourceType": message["sourceType"], "title": message["title"], "body": message["body"], "category": message["category"]}
		return mutationString(t, message, "id")
	}
	first := awaitUnread(recipient, "recipient assigned message")
	messageID := checkMessage("recipient assigned message", first, recipientID, assigned, "New task: "+title, "open")
	assert("new assignment is unread", first["readAt"], nil)
	unread(recipient, "recipient assigned unread count", 1)
	unread(creator, "creator received no assignment", 0)
	unread(outsider, "outsider unread count", 0)
	list("outsider inbox", messages(outsider, "outsider inbox", ""), 0)
	markRead := inbox + "/" + messageID + "/markRead"
	problem(outsider, "outsider cannot mark recipient message read", http.MethodPost, markRead, nil, http.StatusNotFound, "IN_APP_NOTIFICATION_NOT_FOUND")
	unread(recipient, "outsider cannot affect recipient unread count", 1)
	read := data(recipient, "recipient marks assignment read", http.MethodPost, markRead, nil, http.StatusOK)
	assert("mark read preserves message identity", read["id"], messageID)
	readAt := timestamp("read receipt", read["readAt"])
	unread(recipient, "recipient read unread count", 0)
	list("recipient unread filter after mark read", messages(recipient, "recipient unread filter after mark read", "?unreadOnly=true"), 0)
	persisted := one("recipient reads marked message", messages(recipient, "recipient reads marked message", ""))
	assert("persisted read timestamp", timestamp("persisted read timestamp", persisted["readAt"]), readAt)
	checkMessage("recipient reads marked message", persisted, recipientID, assigned, "New task: "+title, "open")

	checkTask("assignee completes task", data(recipient, "assignee completes task", http.MethodPatch, taskPath, record{"status": "done"}, http.StatusOK), "done")
	invalidation("task completed")
	checkTask("creator sees persisted completion", data(creator, "creator sees persisted completion", http.MethodGet, taskPath, nil, http.StatusOK), "done")
	unread(recipient, "updating assignee receives no update", 0)
	update := awaitUnread(creator, "creator update message")
	unread(creator, "creator receives unread task update", 1)
	updateID := checkMessage("creator update message", update, creatorID, updated, "Task updated: "+title, "done")
	markAll := data(creator, "creator marks all read", http.MethodPost, inbox+"/markAllRead", nil, http.StatusOK)
	assert("creator marks one message read", markAll["updated"], float64(1))
	unread(creator, "creator unread count after mark all", 0)
	unread(outsider, "outsider receives no update", 0)
	creatorMessage := one("creator reads marked update", messages(creator, "creator reads marked update", ""))
	assert("mark all preserves update identity", creatorMessage["id"], updateID)
	updateReadAt := timestamp("persisted update read timestamp", creatorMessage["readAt"])

	var storedTitle, storedDescription, storedStatus, storedCreator, storedAssignee string
	if err := db.QueryRowContext(t.Context(), `SELECT title, description, status, creator_id, assignee_id FROM notification_example_tasks WHERE id=$1`, taskID).
		Scan(&storedTitle, &storedDescription, &storedStatus, &storedCreator, &storedAssignee); err != nil {
		t.Fatal("could not read stored task")
	}
	assert("stored task", []string{storedTitle, storedDescription, storedStatus, storedCreator, storedAssignee}, []string{title, description, "done", creatorID, recipientID})
	for _, item := range []struct {
		id, delivery, notification, owner, kind, title, body string
		readAt                                               time.Time
	}{
		{messageID, mutationString(t, first, "deliveryId"), mutationString(t, first, "notificationId"), recipientID, assigned, "New task: " + title, "Task: " + title + "\nDescription: " + description + "\nStatus: open", readAt},
		{updateID, mutationString(t, update, "deliveryId"), mutationString(t, update, "notificationId"), creatorID, updated, "Task updated: " + title, "Task: " + title + "\nDescription: " + description + "\nStatus: done", updateReadAt},
	} {
		var owner, kind, sourceType, sourceID, deliveryID, notificationID, subject, body string
		var read time.Time
		if err := db.QueryRowContext(t.Context(), `SELECT user_id, kind, source_type, source_id, delivery_id, notification_id, title, body, read_at FROM notification_in_app_items WHERE id=$1`, item.id).
			Scan(&owner, &kind, &sourceType, &sourceID, &deliveryID, &notificationID, &subject, &body, &read); err != nil {
			t.Fatal("could not read stored inbox item")
		}
		assert("stored inbox item", []string{owner, kind, sourceType, sourceID, deliveryID, notificationID, subject, body}, []string{item.owner, item.kind, item.kind, taskID, item.delivery, item.notification, item.title, item.body})
		assert("stored inbox read timestamp", read.Equal(item.readAt), true)
	}
	for table, want := range map[string]int{"notification_example_tasks": 1, "notification_in_app_items": 2, "notification_preferences": 1} {
		if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM "+table).Scan(&count); err != nil {
			t.Fatalf("could not count %s", table)
		}
		assert(table+" row count", count, want)
	}
	var preferenceUser, preferenceKind, preferenceChannel string
	var enabled bool
	if err := db.QueryRowContext(t.Context(), `SELECT user_id, kind, channel_type, enabled FROM notification_preferences`).Scan(&preferenceUser, &preferenceKind, &preferenceChannel, &enabled); err != nil {
		t.Fatal("could not read stored preference")
	}
	assert("stored user preference", []any{preferenceUser, preferenceKind, preferenceChannel, enabled}, []any{recipientID, assigned, "web-push", false})
	ack := frame(outsiderSocket, record{"type": "unsubscribe", "id": "leave", "topic": topic}, "unsubscribed")
	assert("unsubscribed topic", ack["topic"], topic)
	mutationString(t, ack, "subscriptionId")
	call(recipient, "sign out with active subscription", http.MethodPost, "auth/sign-out", record{}, 200)
	checkTask("reopen after sign-out", data(creator, "reopen after sign-out", http.MethodPatch, taskPath, record{"status": "open"}, http.StatusOK), "open")
	event := frame(authorSocket, nil, "event")
	assert("active session still receives updates", event["topic"], topic)
	assert("active session still receives invalidation", event["payload"], record{"changed": true})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, _, err := recipientSocket.Read(ctx)
	var closeErr websocket.CloseError
	if !errors.As(err, &closeErr) || closeErr != revoked {
		t.Fatalf("unexpected sign-out close status %d", websocket.CloseStatus(err))
	}
	ping(authorSocket)
	return checks
}
