package approvals

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/inapp"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/notification"
)

func TestApprovalDirectoryAndNoticePreferences(t *testing.T) {
	t.Setenv("NB_APPROVAL_TEST_MYSQL_DSN_FILE", "")
	ctx := t.Context()
	db, cfg := approvalTestDB(t)
	runner, err := migration.New(db, migration.Options{Migrations: Migrations()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Latest(ctx); err != nil {
		t.Fatal(err)
	}
	at := now()
	if cfg.Database.Dialect == "postgres" {
		execute(t, db, `UPDATE "user" SET disabled_at=? WHERE disabled_at IS NULL`, at)
	}
	for _, user := range []struct{ id, nickname, account, kind string }{
		{"a", "Same Name", "owner", "person"},
		{"b", "Same Name", "taskholder", "person"},
		{"c", "Unaffiliated", "outsider", "person"},
		{"d", "Disabled", "disabled", "person"},
		{"e", "Service", "service", "service"},
	} {
		execute(t, db, `INSERT INTO "user" (id,name,email,username,kind,created_at,updated_at) VALUES (?,?,?,?,?,?,?)`, user.id, user.nickname, user.account+"@example.test", user.account, user.kind, at, at)
	}
	execute(t, db, `UPDATE "user" SET disabled_at=? WHERE id='d'`, at)
	execute(t, db, `INSERT INTO authorization_permission_sets (id,"key",title,grants,created_at,updated_at) VALUES ('catalog-root','root',?,'[]',?,?) ON CONFLICT ("key") DO UPDATE SET title=excluded.title`, `{"key":"permissionSets.builtIn.root","ns":"@nocobase/app-plugin-authorization"}`, at, at)
	execute(t, db, `INSERT INTO authorization_permission_set_assignments (id,subject_type,subject_id,permission_set_key,created_at,updated_at) VALUES ('catalog-owner','user','a','root',?,?)`, at, at)
	execute(t, db, `INSERT INTO approval_flow_tasks (run_id,node_run_id,approval_key,node_key,kind,assignee_id,status,created_at,updated_at) VALUES (1,1,'flow','review','approve','b','waiting',?,?)`, at, at)
	for index, flow := range []struct{ key, level string }{{"editable", "edit"}, {"readonly", "read"}} {
		files := map[string]string{
			"approval.json":    `{"name":"Personnel request"}`,
			"flow.json":        `{"start":{"allUsers":true},"nodes":[]}`,
			"model.json":       `{"fields":[{"name":"person","type":"belongsTo","target":"users"}]}`,
			"permissions.json": jsonText(object{"fields": object{"person": object{"start": flow.level}}}),
		}
		version := index + 1
		execute(t, db, `INSERT INTO approval_flow_versions (id,"key",no,hash,files,source,env_hash,state,created_at,updated_at) VALUES (?,?,1,'hash',?,'import','env','validated',?,?)`, version, flow.key, jsonText(files), at, at)
		execute(t, db, `INSERT INTO approval_flows ("key",current_version_id,created_at,updated_at) VALUES (?,?,?,?)`, flow.key, version, at, at)
		execute(t, db, `INSERT INTO approval_flow_settings ("key",enabled,updated_at) VALUES (?,true,?)`, flow.key, at)
	}
	authz := authorization.New(db)
	principal := func(r *http.Request) (authorization.Principal, error) {
		if r.Header.Get("X-Test-Scoped") != "" {
			return authorization.Principal{}, errors.New("this fixture supplies a scoped credential")
		}
		return authorization.Principal{Type: authorization.UserPrincipal, ID: r.Header.Get("X-Test-User")}, nil
	}
	h := &host.Host{DB: db, Config: cfg, Authz: authz, Principal: principal, Permissions: func(r *http.Request) (*authorization.Permissions, error) {
		actor := authorization.Principal{Type: authorization.UserPrincipal, ID: r.Header.Get("X-Test-User")}
		if r.Header.Get("X-Test-Scoped") == "" {
			return authz.Resolve(r.Context(), actor)
		}
		return authz.ResolveCredential(r.Context(), actor, authorization.CredentialScope{Allows: func(check authorization.Check) bool {
			return check == authorization.ActionAccess(documentsResource, "view")
		}})
	}}
	mux := http.NewServeMux()
	if err := Register(mux, h); err != nil {
		t.Fatal(err)
	}
	registry := notification.NewRegistry()
	notices := notification.New(db, registry, inapp.NewStore(db, nil), notification.Options{Channels: map[string]notification.Channel{
		"inApp": {Type: "in-app", Enabled: true},
		"email": {Type: "email", Enabled: false},
	}})
	for _, kind := range NoticeKinds() {
		if err := registry.RegisterKind(kind); err != nil {
			t.Fatal(err)
		}
	}
	if err := notices.Register(mux, principal, h.Permissions, authz); err != nil {
		t.Fatal(err)
	}
	get := func(path, user string, scoped bool, status int) object {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/api/"+path, nil)
		r.Header.Set("X-Test-User", user)
		if scoped {
			r.Header.Set("X-Test-Scoped", "1")
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		var response object
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != status {
			t.Fatalf("%s for %s returned %d: %s, decode error: %v", path, user, w.Code, w.Body.String(), err)
		}
		return response
	}
	functions := get("approvalFlows/functions", "a", false, 200)
	if len(asList(functions["data"])) != 0 || asObject(functions["meta"])["total"] != float64(0) {
		t.Fatalf("function catalog = %v", functions)
	}
	roles := asList(get("approvalFlows/roles", "a", false, 200)["data"])
	var root object
	for _, raw := range roles {
		if role := asObject(raw); role["key"] == "root" {
			root = role
			break
		}
	}
	if title := asObject(root["title"]); title["key"] != "permissionSets.builtIn.root" || len(root) != 2 {
		t.Fatalf("root role = %v", root)
	}
	owner := get("approvalFlows/people?pageSize=1&q=%20owner%20", "a", false, 200)
	want := []any{object{"id": "a", "nickname": "Same Name", "username": "owner", "email": "o***@example.test", "roles": []any{"root"}, "ambiguous": true}}
	if !reflect.DeepEqual(owner["data"], want) || !reflect.DeepEqual(owner["meta"], object{}) {
		t.Fatalf("detailed people result = %v", owner)
	}
	owner = get("approvalFlows/people", "a", false, 200)
	if len(asList(owner["data"])) != 3 {
		t.Fatalf("directory includes disabled or service accounts: %v", owner)
	}
	taskholder := get("approvalFlows/people?pageSize=1", "b", false, 200)
	want = []any{object{"id": "a", "nickname": "Same Name", "username": "owner", "ambiguous": true}}
	if !reflect.DeepEqual(taskholder["data"], want) {
		t.Fatalf("taskholder people result = %v", taskholder)
	}
	get("approvalFlows/people", "c", false, 403)
	get("approvalFlows/people?approvalKey=missing", "c", false, 403)
	get("approvalFlows/people?approvalKey=readonly", "c", false, 403)
	starter := get("approvalFlows/people?approvalKey=editable&pageSize=1", "c", false, 200)
	if !reflect.DeepEqual(starter["data"], want) {
		t.Fatalf("starter people result = %v", starter)
	}
	get("approvalFlows/people?approvalKey=editable", "c", true, 403)
	get("approvalFlows/people", "b", true, 403)
	get("approvalFlows/functions", "a", true, 403)
	get("approvalFlows/roles", "a", true, 403)
	if failure := get("approvalFlows/people?disabled=true", "a", false, 403); asObject(failure["error"])["reason"] != "FEATURE_UNAVAILABLE" {
		t.Fatalf("disabled lookup = %v", failure)
	}
	get("approvalFlows/people?pageSize=0", "a", false, 400)

	kinds := asList(get("notifications/kinds", "a", false, 200)["data"])
	if len(kinds) != 7 || asObject(kinds[0])["id"] != "users.invitation" {
		t.Fatalf("notification contributors = %v", kinds)
	}
	todo := asObject(kinds[1])
	wantPolicies := []any{object{"type": "in-app", "policy": "sender", "adjustable": false}}
	if todo["id"] != "approvalFlows.todo" || len(asList(todo["variables"])) != 16 || !reflect.DeepEqual(todo["policies"], wantPolicies) || todo["templateByChannel"] != true {
		t.Fatalf("approval kind metadata = %v", todo)
	}
	emailKinds := asList(get("notifications/kinds?channel=email", "a", false, 200)["data"])
	if len(emailKinds) != 1 || asObject(emailKinds[0])["id"] != "users.invitation" {
		t.Fatalf("kinds offering email = %v", emailKinds)
	}
	prefs := asObject(get("notifications/preferences", "a", false, 200)["data"])
	if len(asList(prefs["kinds"])) != 0 || len(asList(prefs["categories"])) != 1 || asObject(asList(prefs["categories"])[0])["categoryKey"] != "approvalFlows" {
		t.Fatalf("approval preferences = %v", prefs)
	}
	execute(t, db, `INSERT INTO notification_preferences (id,user_id,kind,channel_type,enabled,created_at,updated_at) VALUES ('catalog-preference','a','approvalFlows.todo','in-app',false,?,?)`, at, at)
	delivery, err := notices.Notify(ctx, "a", notification.Dispatch{
		Kind: "approvalFlows.todo", Message: object{"title": "Review a request", "body": "A request needs approval."},
	})
	if err != nil || delivery.Delivery == nil || delivery.Delivery.Status != "accepted" {
		t.Fatalf("sender-selected approval delivery = %+v, %v", delivery, err)
	}
}
