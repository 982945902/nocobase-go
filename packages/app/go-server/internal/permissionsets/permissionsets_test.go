package permissionsets

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/realtime"
)

type eventRecorder struct {
	realtime.Broker
	events []realtime.BrokerEvent
}

func (b *eventRecorder) Publish(ctx context.Context, event realtime.BrokerEvent) error {
	b.events = append(b.events, event)
	return b.Broker.Publish(ctx, event)
}

func setup(t *testing.T, brokers ...realtime.Broker) http.Handler {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`
		CREATE TABLE user (id TEXT PRIMARY KEY, kind TEXT NOT NULL DEFAULT 'person', name TEXT, username TEXT, email TEXT, created_at TEXT, disabled_at TEXT, deleted_at TEXT);
		INSERT INTO user (id, name, email) VALUES ('admin', 'Admin', 'admin@example.com'), ('alex', 'Alex', 'alex@example.com'), ('disabled', 'Disabled', 'disabled@example.com');
		UPDATE user SET disabled_at = '2026-01-01' WHERE id = 'disabled';
		CREATE TABLE authorization_permission_sets (id TEXT PRIMARY KEY, key TEXT UNIQUE, grants JSON, title TEXT, revision TEXT, created_at TEXT, updated_at TEXT);
		INSERT INTO authorization_permission_sets (id, key, grants, title, revision) VALUES ('1', 'root', '"[]"', '{"key":"permissionSets.builtIn.root","ns":"@nocobase/app-plugin-authorization"}', 'initial'), ('2', 'member', '[]', NULL, 'initial');
		CREATE TABLE authorization_permission_set_assignments (id TEXT PRIMARY KEY, subject_type TEXT, subject_id TEXT, permission_set_key TEXT, created_at TEXT, updated_at TEXT, UNIQUE(subject_type,subject_id,permission_set_key));
		INSERT INTO authorization_permission_set_assignments (id, subject_type, subject_id, permission_set_key) VALUES ('root-admin','user','admin','root'), ('root-disabled','user','disabled','root');
		CREATE TABLE authorization_default_access_rules (resource_type TEXT, resource_id TEXT, actions JSON);
		CREATE TABLE api_key_prefix_exemptions (permission_set_key TEXT PRIMARY KEY);
		CREATE TABLE mutation_receipts (id TEXT PRIMARY KEY, digest TEXT, result JSON, expires_at TEXT);
		CREATE TABLE __nocobase_collection_metadata (name TEXT PRIMARY KEY, document JSON, revision INTEGER NOT NULL DEFAULT 1);
		INSERT INTO __nocobase_collection_metadata (name, document) VALUES ('user','{"name":"user","version":1,"fields":{"id":{"type":"string"},"name":{"type":"string"}}}');
	`)
	if err != nil {
		t.Fatal(err)
	}
	authz := authorization.New(db)
	if len(brokers) != 0 {
		service, err := realtime.NewService(realtime.Options{Broker: brokers[0]})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = service.Close() })
		if err := authz.RegisterRealtime(service); err != nil {
			t.Fatal(err)
		}
	}
	mux := http.NewServeMux()
	if err := Register(mux, db, func(r *http.Request) (authorization.Principal, error) {
		id := r.Header.Get("X-Actor")
		if id == "" {
			id = "admin"
		}
		return authorization.Principal{Type: "user", ID: id}, nil
	}, authz, config.Config{}); err != nil {
		t.Fatal(err)
	}
	return apierror.ServeMux(mux)
}

func operationKey() string { return fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString()) }

func call(t *testing.T, app http.Handler, method, path, actor, key, body string, status int, contains string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, base+path, strings.NewReader(body))
	r.Header.Set("X-Actor", actor)
	r.Header.Set("Idempotency-Key", key)
	w := httptest.NewRecorder()
	app.ServeHTTP(w, r)
	if w.Code != status || !strings.Contains(w.Body.String(), contains) {
		t.Fatalf("%s %s = %d %s, want %d containing %q", method, path, w.Code, w.Body.String(), status, contains)
	}
	return w
}

func TestPermissionSetLifecycleAndReceipts(t *testing.T) {
	app := setup(t)
	call(t, app, "GET", "/root", "alex", "", "", 403, "AUTHORIZATION_DENIED")
	call(t, app, "GET", "/root", "", "", "", 200, `"unrestricted":true`)
	call(t, app, "POST", "", "", "", `{"key":"plain","grants":[]}`, 400, "OPERATION_KEY_REQUIRED")
	call(t, app, "POST", "", "", operationKey(), `{"key":"wrong","grants":[{"resource":{"type":"resource","id":"users"},"actions":[{"action":"wrong"}]}]}`, 400, "INVALID_AUTHORIZATION_INPUT")
	create := `{"key":"plain","title":{"key":"roles.plain","ns":"app"},"grants":[{"resource":{"type":"page","id":"sample"},"actions":[{"action":"access"}]}]}`
	key := operationKey()
	original := call(t, app, "POST", "", "", key, create, 201, `"key":"plain"`)
	replay := call(t, app, "POST", "", "", key, create, 201, `"key":"plain"`)
	if original.Body.String() != replay.Body.String() || replay.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatal("request did not replay saved response")
	}
	call(t, app, "POST", "", "", key, `{"key":"other","grants":[]}`, 409, "OPERATION_CONFLICT")
	var captured struct{ Data permissionSet }
	if err := json.Unmarshal(original.Body.Bytes(), &captured); err != nil {
		t.Fatal(err)
	}
	call(t, app, "POST", "/plain/assignments", "", "", `{"subject":{"type":"user","id":"alex"}}`, 201, "user:alex:plain")
	revision := captured.Data.Revision
	call(t, app, "PATCH", "/plain", "", operationKey(), fmt.Sprintf(`{"expectedRevision":%q,"key":"renamed","title":null}`, revision), 200, `"key":"renamed"`)
	call(t, app, "PATCH", "/renamed", "", operationKey(), fmt.Sprintf(`{"expectedRevision":%q,"title":"stale"}`, revision), 409, "PERMISSION_SET_CONFLICT")
	call(t, app, "GET", "/renamed/assignments", "", "", "", 200, `"permissionSet":"renamed"`)
	call(t, app, "GET", "?subjectType=user&subjectId=alex", "", "", "", 200, `"key":"renamed"`)
	key = operationKey()
	call(t, app, "DELETE", "/renamed", "", key, "", 204, "")
	call(t, app, "DELETE", "/renamed", "", key, "", 204, "")
	call(t, app, "GET", "/renamed/assignments", "", "", "", 404, "PERMISSION_SET_NOT_FOUND")
	call(t, app, "GET", "?subjectType=user&subjectId=alex", "", "", "", 200, `"total":0`)
}

func TestRootProtectionAndDirectory(t *testing.T) {
	app := setup(t)
	call(t, app, "PATCH", "/root", "", operationKey(), `{"grants":[]}`, 400, "PROTECTED_PERMISSION_SET")
	call(t, app, "PATCH", "/root", "", operationKey(), `{"title":"Administrators"}`, 200, `"title":"Administrators"`)
	call(t, app, "DELETE", "/root", "", operationKey(), "", 400, "PROTECTED_PERMISSION_SET")
	call(t, app, "POST", "/root/assignments", "", "", `{"subject":{"type":"authenticated","id":"*"}}`, 400, "PERMISSION_SET_SUBJECT_NOT_ALLOWED")
	call(t, app, "DELETE", "/root/assignments/root-admin", "", "", "", 400, "LAST_ASSIGNMENT")
	call(t, app, "POST", "/root/assignments", "", "", `{"id":"root-alex","subject":{"type":"user","id":"alex"}}`, 201, "root-alex")
	call(t, app, "DELETE", "/member/assignments/root-admin", "alex", "", "", 404, "ASSIGNMENT_NOT_FOUND")
	call(t, app, "DELETE", "/root/assignments/root-admin", "alex", "", "", 204, "")
	call(t, app, "GET", "/options", "alex", "", "", 200, `"id":"authorization.roles"`)
	call(t, app, "GET", "/grantableOptions", "admin", "", "", 200, `"subjectTypes":[]`)
	call(t, app, "GET", "/subjects/user?q=alex&pageSize=1", "alex", "", "", 200, `"description":"alex@example.com"`)
	call(t, app, "GET", "/subjects/authenticated", "alex", "", "", 404, "UNKNOWN_SUBJECT_TYPE")
	call(t, app, "POST", "/subjects/user/resolve", "alex", "", `{"ids":["disabled","missing"]}`, 200, `"id":"disabled"`)
}

func TestNotificationsFollowCommittedPermissionChanges(t *testing.T) {
	broker := &eventRecorder{Broker: realtime.NewMemoryBroker()}
	app := setup(t, broker)
	call(t, app, "POST", "", "", operationKey(), `{"key":"plain","grants":[]}`, 201, "")
	call(t, app, "DELETE", "/root/assignments/root-admin", "", "", "", 400, "LAST_ASSIGNMENT")
	call(t, app, "POST", "/plain/assignments", "", "", `{"id":"direct","subject":{"type":"user","id":"alex"}}`, 201, "")
	call(t, app, "POST", "/plain/assignments", "", "", `{"id":"all","subject":{"type":"authenticated","id":"*"}}`, 201, "")
	key := operationKey()
	call(t, app, "PATCH", "/plain", "", key, `{"title":"Changed"}`, 200, "")
	call(t, app, "PATCH", "/plain", "", key, `{"title":"Changed"}`, 200, "")
	call(t, app, "DELETE", "/plain/assignments/direct", "", "", "", 204, "")
	call(t, app, "DELETE", "/plain", "", operationKey(), "", 204, "")
	want := []string{"alex", "", "alex", "", "alex", ""}
	if len(broker.events) != len(want) {
		t.Fatalf("got %d notifications, want %d", len(broker.events), len(want))
	}
	for i, userID := range want {
		topic := authorization.PermissionsChangedTopic
		if userID == "" {
			topic = authorization.GlobalPermissionsChangedTopic
		}
		event := broker.events[i]
		if event.UserID != userID || event.Topic != topic || string(event.Payload) != `{"type":"permissions-changed"}` {
			t.Fatalf("notification %d = %+v", i, event)
		}
	}
}
