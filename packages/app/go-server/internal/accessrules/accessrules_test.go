package accessrules

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/stockdb"
)

func ruleDatabase(t *testing.T) *sql.DB {
	t.Helper()
	ctx := t.Context()
	storage := t.TempDir()
	settings := config.Database{Dialect: "sqlite", Database: filepath.Join(storage, "access-rules.sqlite")}
	if socket := os.Getenv("ACCESS_RULES_POSTGRES_SOCKET"); socket != "" {
		settings = config.Database{Dialect: "postgres", Database: "postgres", Host: socket, Port: 5432, Username: "nbparity"}
		adminManager, err := database.NewManager(settings, storage)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = adminManager.Close() })
		admin, err := adminManager.Open(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		name := "nb_rules_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		if _, err := admin.ExecContext(ctx, `CREATE DATABASE `+name+` TEMPLATE nocobase_reference`); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := admin.ExecContext(ctx, `DROP DATABASE `+name); err != nil {
				t.Error(err)
			}
		})
		settings.Database = name
	}
	manager, err := database.NewManager(settings, storage)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	db, err := manager.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if settings.Dialect == "sqlite" {
		if _, err := stockdb.Install(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func TestRuleLifecycleAndPolicy(t *testing.T) {
	db := ruleDatabase(t)
	ctx := t.Context()
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, person := range []struct{ id, name, kind, department, level string }{
		{"rules-admin", "Rules Admin", "person", "rules-dept", "member"},
		{"rules-member", "Rules Member", "person", "rules-dept", "member"},
		{"rules-second", "Rules Second", "person", "rules-other", "member"},
		{"rules-outsider", "Rules Outsider", "person", "rules-other", "executive"},
		{"rules-service", "Rules Service", "service", "rules-dept", "member"},
	} {
		exec(`INSERT INTO "user" (id, name, username, email, kind, department_id, level, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
			person.id, person.name, person.id, person.id+"@example.test", person.kind, person.department, person.level)
	}
	exec(`INSERT INTO authorization_permission_sets (id, key, grants, created_at, updated_at) VALUES (?, 'root', '[]', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP) ON CONFLICT(key) DO NOTHING`, uuid.NewString())
	exec(`INSERT INTO authorization_permission_sets (id, key, grants, created_at, updated_at) VALUES (?, ?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`, uuid.NewString(), "rule-fixture", `[
        {"resource":{"type":"resource","id":"users"},"actions":[{"action":"view","policy":{"type":"composite","scopes":{"user":"users.self"}}}]},
		{"resource":{"type":"resource","id":"authorization.sharingRules"},"actions":[{"action":"view"}]},
		{"resource":{"type":"composite","id":"fixture.people"},"actions":[{"action":"read","policy":{"type":"composite","scopes":{"audience":{"type":"records","ids":["rules-member"]}}}}]}
    ]`)
	for id, key := range map[string]string{"rules-admin": "root", "rules-member": "rule-fixture"} {
		exec(`INSERT INTO authorization_permission_set_assignments (id, permission_set_key, subject_type, subject_id, created_at, updated_at) VALUES (?, ?, 'user', ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`, uuid.NewString(), key, id)
	}
	authz := authorization.New(db)
	view := authorization.ActionAccess("users", "view")
	named := authorization.Check{Resource: authorization.Resource{Type: "composite", ID: "fixture.people"}, Action: "read"}
	if err := authz.Register(named, authorization.ActionOptions{Collection: "user", Operation: "read", ScopeKey: "audience", CredentialAllowed: true}); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	if err := Register(mux, db, func(r *http.Request) (authorization.Principal, error) {
		return authorization.Principal{Type: authorization.UserPrincipal, ID: r.Header.Get("X-Test-Principal")}, nil
	}, nil, authz, config.Config{}); err != nil {
		t.Fatal(err)
	}
	operationKey := func() string { return fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString()) }
	call := func(id, method, path, body, key string, status int, reason string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "/api/authorization/"+path, strings.NewReader(body))
		r.Header.Set("X-Test-Principal", id)
		r.Header.Set("Content-Type", "application/json")
		if key != "" {
			r.Header.Set("Idempotency-Key", key)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != status || reason != "" && !strings.Contains(w.Body.String(), `"reason":"`+reason+`"`) {
			t.Fatalf("%s %s => %d %s, want %d %s", method, path, w.Code, w.Body.String(), status, reason)
		}
		return w
	}
	admin := "rules-admin"
	resource := `"resource":{"type":"resource","id":"users"}`
	collection := `"resource":{"type":"database.collection","id":"user"}`
	listSubject := `"subjects":[{"type":"user","id":"rules-member"}]`
	editAction := `"actions":[{"action":"edit","scopeKey":"user","selection":{"type":"all"}}]`
	call("", "GET", "defaultAccess", "", "", 401, "")
	call("rules-member", "POST", "sharingRules", "{", "", 403, "")
	call(admin, "POST", "defaultAccess", `{"key":"one",`+resource+`,`+editAction+`}`, "", 400, "OPERATION_KEY_REQUIRED")
	call(admin, "POST", "defaultAccess", `{"key":"options",`+resource+`,`+editAction+`}`, operationKey(), 400, "INVALID_INPUT")
	call(admin, "POST", "defaultAccess", `{"key":"one",`+resource+`,"actions":[{"action":"view","scopeKey":"users","selection":{"type":"all"}}]}`, operationKey(), 400, "INVALID_AUTHORIZATION_INPUT")
	call(admin, "POST", "defaultAccess", `{"key":"one",`+collection+`,"actions":[{"action":"create","selection":{"type":"all"}}]}`, operationKey(), 400, "INVALID_AUTHORIZATION_INPUT")

	defaultBody := `{"key":"primary",` + resource + `,"actions":[{"action":"view","scopeKey":"user","selection":{"type":"records","ids":["rules-admin"]}}]}`
	receipt := operationKey()
	created := call(admin, "POST", "defaultAccess", defaultBody, receipt, 201, "")
	replayed := call(admin, "POST", "defaultAccess", defaultBody, receipt, 201, "")
	if created.Body.String() != replayed.Body.String() || replayed.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatal("default rule create did not replay its committed result")
	}
	call(admin, "POST", "defaultAccess", strings.Replace(defaultBody, "primary", "another", 1), operationKey(), 409, "DEFAULT_ACCESS_CONFLICT")
	call(admin, "POST", "defaultAccess", defaultBody, operationKey(), 409, "RULE_ALREADY_EXISTS")

	shareBody := `{"key":"share","title":{"key":"assignment","ns":"testing"},"reason":"secondary",` + resource + `,` + listSubject + `,"actions":[{"action":"view","scopeKey":"user","selection":{"type":"records","ids":["rules-second","rules-outsider"]}}]}`
	call(admin, "POST", "sharingRules", strings.Replace(shareBody, listSubject, `"subjects":[]`, 1), operationKey(), 400, "INVALID_INPUT")
	call(admin, "POST", "sharingRules", strings.Replace(shareBody, "rules-member", "rules-service", 1), operationKey(), 400, "INVALID_AUTHORIZATION_INPUT")
	call(admin, "POST", "sharingRules", `{"key":"all",`+resource+`,`+listSubject+`,`+editAction+`}`, operationKey(), 400, "INVALID_AUTHORIZATION_INPUT")
	call(admin, "POST", "sharingRules", shareBody, operationKey(), 201, "")
	call(admin, "PATCH", "sharingRules/share", `{"reason":"updated"}`, operationKey(), 400, "INVALID_INPUT")
	call(admin, "PATCH", "sharingRules/share", `{"key":"share-renamed","title":null,"reason":null,`+listSubject+`}`, operationKey(), 200, "")
	listed := call(admin, "GET", "sharingRules", "", "", 200, "")
	if strings.Contains(listed.Body.String(), `"title"`) || strings.Contains(listed.Body.String(), `"reason"`) || !strings.Contains(listed.Body.String(), `"key":"share-renamed"`) {
		t.Fatalf("unexpected persisted rule: %s", listed.Body.String())
	}
	filter := `{"type":"recordAccess","key":"customFilter","params":{"filter":{"kind":"condition","path":["level"],"operator":"$eq","value":"member"}}}`
	restrictBody := `{"key":"limit","title":"Members only",` + collection + `,` + listSubject + `,"actions":[{"action":"read","selection":` + filter + `}]}`
	call(admin, "POST", "restrictionRules", strings.Replace(restrictBody, `["level"]`, `["unknownField"]`, 1), operationKey(), 400, "INVALID_AUTHORIZATION_INPUT")
	call(admin, "POST", "restrictionRules", restrictBody, operationKey(), 201, "")

	policy := func(id string) (authorization.RecordPolicy, error) {
		t.Helper()
		permissions, err := authz.Resolve(ctx, authorization.Principal{Type: authorization.UserPrincipal, ID: id})
		if err != nil {
			t.Fatal(err)
		}
		return permissions.Policy(ctx, view)
	}
	assertIDs := func(want ...string) {
		t.Helper()
		scope, err := policy("rules-member")
		if err != nil || scope.All || !reflect.DeepEqual(scope.IDs, want) {
			t.Fatalf("policy = %+v, %v, want IDs %v", scope, err, want)
		}
	}
	assertIDs("rules-admin", "rules-member", "rules-second")
	memberExplanation, err := authz.Resolve(ctx, authorization.Principal{Type: authorization.UserPrincipal, ID: "rules-member"})
	if err != nil {
		t.Fatal(err)
	}
	explained := memberExplanation.ExplainAuthorization(ctx, view)
	if explained.Effect != authorization.Conditional || len(explained.Reasons) != 4 {
		t.Fatalf("unexpected access explanation: %+v", explained)
	}
	for _, want := range []struct{ code, source string }{
		{"SELECTION_RESTRICTED", "restriction-rules:limit"},
		{"SELECTION_EXPANDED", "default-access:primary"},
		{"SELECTION_EXPANDED", "sharing-rules:share-renamed"},
	} {
		matched := false
		for _, reason := range explained.Reasons {
			if reason.Code == want.code && reason.Message == want.source && reason.Plugin == "database" {
				matched = true
			}
		}
		if !matched {
			t.Fatalf("explanation omitted %s: %+v", want.source, explained.Reasons)
		}
	}
	fullFilter := `{"type":"recordAccess","key":"customFilter","params":{"filter":{"kind":"filter","version":1,"collection":"user","root":{"kind":"group","logic":"and","items":[{"kind":"condition","path":["level"],"operator":"$eq","value":"member"}]}}}}`
	call(admin, "PATCH", "restrictionRules/limit", `{"actions":[{"action":"read","selection":`+fullFilter+`}]}`, operationKey(), 200, "")
	assertIDs("rules-admin", "rules-member", "rules-second")
	if scope, err := policy(admin); err != nil || !scope.All {
		t.Fatalf("root scope = %+v, %v", scope, err)
	}
	if _, err := policy("rules-outsider"); err == nil {
		t.Fatal("default access granted a resource action by itself")
	}
	call(admin, "PATCH", "restrictionRules/limit", `{"actions":[{"action":"read","selection":{"type":"records","ids":[]}}]}`, operationKey(), 200, "")
	assertIDs([]string{}...)
	call(admin, "PATCH", "restrictionRules/limit", `{"actions":[{"action":"read","selection":{"type":"recordAccess","key":"users.nonProtected"}}]}`, operationKey(), 200, "")
	assertIDs("rules-admin", "rules-member", "rules-second")
	call(admin, "PATCH", "restrictionRules/limit", `{"actions":[{"action":"read","selection":{"type":"recordAccess","key":"users.myDepartment"}}]}`, operationKey(), 200, "")
	assertIDs("rules-admin", "rules-member")
	call(admin, "PATCH", "restrictionRules/limit", `{"subjects":[]}`, operationKey(), 200, "")
	assertIDs("rules-admin", "rules-member", "rules-outsider", "rules-second")

	namedRule := `{"key":"named", "resource":{"type":"composite","id":"fixture.people"},"actions":[{"action":"read","scopeKey":"audience","selection":{"type":"records","ids":["rules-second"]}}]}`
	call(admin, "POST", "defaultAccess", strings.Replace(namedRule, `"audience"`, `"user"`, 1), operationKey(), 400, "INVALID_AUTHORIZATION_INPUT")
	call(admin, "POST", "defaultAccess", namedRule, operationKey(), 201, "")
	member, err := authz.Resolve(ctx, authorization.Principal{Type: authorization.UserPrincipal, ID: "rules-member"})
	if err != nil {
		t.Fatal(err)
	}
	scope, err := member.Policy(ctx, named)
	if err != nil || !reflect.DeepEqual(scope.IDs, []string{"rules-member", "rules-second"}) {
		t.Fatalf("named composite scope = %+v, %v", scope, err)
	}
	options := call(admin, "GET", "defaultAccess/options", "", "", 200, "")
	if !strings.Contains(options.Body.String(), `"key":"audience"`) || !strings.Contains(options.Body.String(), `"key":"recordsIOwn"`) || strings.Contains(options.Body.String(), `"wideDefault"`) {
		t.Fatalf("unexpected rule options: %s", options.Body.String())
	}
	call(admin, "GET", "sharingRules/options", "", "", 200, "")
	call(admin, "GET", "restrictionRules/options", "", "", 200, "")
	picker := call(admin, "GET", "sharingRules/records/user?pageSize=3", "", "", 200, "")
	var records struct {
		Data []recordOption
		Meta map[string]int64
	}
	if err := json.Unmarshal(picker.Body.Bytes(), &records); err != nil || len(records.Data) != 3 || records.Meta["pageSize"] != 3 || records.Meta["total"] < 5 {
		t.Fatalf("record picker response: %s", picker.Body.String())
	}
	call(admin, "GET", "defaultAccess/records/unknown", "", "", 404, "COLLECTION_NOT_FOUND")
	call(admin, "GET", "defaultAccess/records/account", "", "", 404, "COLLECTION_NOT_FOUND")
	call(admin, "GET", "restrictionRules/records/user?pageSize=101", "", "", 400, "INVALID_INPUT")
	directory := call("rules-member", "GET", "sharingRules/subjects/user?q=Rules", "", "", 200, "")
	if strings.Contains(directory.Body.String(), "rules-service") {
		t.Fatal("subject picker included a service account")
	}
	call(admin, "POST", "restrictionRules/subjects/user/resolve", `{"ids":["rules-admin","none"]}`, "", 200, "")
	call(admin, "GET", "sharingRules/subjects/unknown", "", "", 404, "UNKNOWN_SUBJECT_TYPE")

	call(admin, "DELETE", "sharingRules/share-renamed", "", operationKey(), 204, "")
	call(admin, "DELETE", "restrictionRules/limit", "", operationKey(), 204, "")
	call(admin, "DELETE", "defaultAccess/primary", "", operationKey(), 204, "")
	call(admin, "DELETE", "defaultAccess/named", "", operationKey(), 204, "")
	call(admin, "DELETE", "defaultAccess/primary", "", operationKey(), 404, "RULE_NOT_FOUND")
	assertIDs("rules-member")

	concurrentResults := make(chan int, 2)
	for _, key := range []string{"concurrent-a", "concurrent-b"} {
		go func() {
			body := strings.Replace(defaultBody, "primary", key, 1)
			r := httptest.NewRequest("POST", "/api/authorization/defaultAccess", strings.NewReader(body))
			r.Header.Set("X-Test-Principal", admin)
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Idempotency-Key", operationKey())
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, r)
			if w.Code == 409 && !strings.Contains(w.Body.String(), `"reason":"DEFAULT_ACCESS_CONFLICT"`) {
				t.Errorf("concurrent default rule conflict: %s", w.Body.String())
			}
			concurrentResults <- w.Code
		}()
	}
	first, second := <-concurrentResults, <-concurrentResults
	if first+second != 201+409 || first != 201 && second != 201 {
		t.Fatalf("concurrent default rule responses were %d and %d", first, second)
	}
	assertIDs("rules-admin", "rules-member")
	for _, table := range []string{"authorization_sharing_rule_assignments", "authorization_restriction_rule_assignments"} {
		var count int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM `+table+` WHERE subject_id = 'rules-member'`).Scan(&count); err != nil || count != 0 {
			t.Fatalf("orphaned rule assignments in %s: %d, %v", table, count, err)
		}
	}
}
