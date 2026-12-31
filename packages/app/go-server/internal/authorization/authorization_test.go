package authorization

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	_ "modernc.org/sqlite"
	"nocobase.local/server/internal/collection"
)

func fixture(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	exec(t, db, `
		CREATE TABLE user (id TEXT PRIMARY KEY, kind TEXT DEFAULT 'person', level TEXT DEFAULT 'member', disabled_at TEXT, deleted_at TEXT);
		CREATE TABLE authorization_permission_sets (key TEXT UNIQUE, grants JSON);
		CREATE TABLE authorization_permission_set_assignments (subject_type TEXT, subject_id TEXT, permission_set_key TEXT);
		CREATE TABLE authorization_default_access_rules (resource_type TEXT, resource_id TEXT, actions JSON);
		CREATE TABLE authorization_sharing_rules (id TEXT PRIMARY KEY, resource_type TEXT, resource_id TEXT, actions JSON);
		CREATE TABLE authorization_sharing_rule_assignments (sharing_rule_id TEXT, subject_type TEXT, subject_id TEXT);
		CREATE TABLE authorization_restriction_rules (id TEXT PRIMARY KEY, resource_type TEXT, resource_id TEXT, actions JSON);
		CREATE TABLE authorization_restriction_rule_assignments (restriction_rule_id TEXT, subject_type TEXT, subject_id TEXT);
		INSERT INTO user (id, level) VALUES ('member','member'), ('admin','admin'), ('owner','owner');
		INSERT INTO user (id, disabled_at) VALUES ('disabled', '2026-12-01');
		INSERT INTO authorization_permission_sets VALUES ('member', '[]'), ('root', '[]');
		INSERT INTO authorization_permission_set_assignments VALUES ('user','member','member'), ('user','admin','root'), ('user','disabled','root'), ('authenticated','*','root');
	`)
	return db
}

func exec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func resolve(t *testing.T, service *Service, id string) *Permissions {
	t.Helper()
	permissions, err := service.Resolve(context.Background(), Principal{Type: UserPrincipal, ID: id})
	if err != nil {
		t.Fatal(err)
	}
	return permissions
}

func TestPermissionsRouteAndProtectedRoot(t *testing.T) {
	db := fixture(t)
	service := New(db)
	mux := http.NewServeMux()
	service.RegisterRoutes(mux, func(r *http.Request) (Principal, error) {
		return Principal{Type: UserPrincipal, ID: r.Header.Get("X-Test-User")}, nil
	})
	for _, tc := range []struct {
		id           string
		status       int
		unrestricted bool
	}{
		{"admin", 200, true}, {"member", 200, false}, {"owner", 200, false},
		{"disabled", 401, false}, {"missing", 401, false}, {"", 401, false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			request := httptest.NewRequest("GET", "/api/authorization/permissions", nil)
			request.Header.Set("X-Test-User", tc.id)
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, request)
			if response.Code != tc.status {
				t.Fatalf("status %d, body %s", response.Code, response.Body)
			}
			if tc.status != 200 {
				return
			}
			var result struct {
				Data Snapshot `json:"data"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(result.Data, Snapshot{Unrestricted: tc.unrestricted, Permissions: []Permission{}}) {
				t.Fatalf("unexpected snapshot %+v", result.Data)
			}
		})
	}
	ctx := context.Background()
	admin := resolve(t, service, "admin")
	if !admin.Can(ctx, ActionAccess("authorization.roles", "assign")) || admin.Can(ctx, ActionAccess("unknown", "assign")) {
		t.Fatal("root should only bypass grants for supported actions")
	}
	custom, err := NewWithRootSet(db, "owner")
	if err != nil {
		t.Fatal(err)
	}
	exec(t, db, `INSERT INTO authorization_permission_sets VALUES ('owner', '[]'); INSERT INTO authorization_permission_set_assignments VALUES ('user', 'owner', 'owner')`)
	if !resolve(t, custom, "owner").IsUnrestricted() || resolve(t, custom, "admin").IsUnrestricted() {
		t.Fatal("the configured owner set should replace root")
	}
}

func TestSnapshotAndRecordPolicyUseOriginalGrants(t *testing.T) {
	db := fixture(t)
	service := New(db)
	if err := service.RegisterSubjectSource("department", func(_ context.Context, principal Principal) ([]string, error) {
		if principal.ID == "member" {
			return []string{"sales"}, nil
		}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	grants := `[
		{"resource":{"type":"resource","id":"users"},"actions":[
			{"action":"view","policy":{"type":"composite","scopes":{"user":{"type":"records","ids":["member","first"]}}}},
			{"action":"edit","policy":{"type":"composite","scopes":{"users":"allRecords"}}}
		]},
		{"resource":{"type":"settings","id":"authorization.permission-sets"},"actions":[{"action":"read"}]},
		{"resource":{"type":"page","id":"orders"},"actions":[{"action":"access"},{"action":"delete"}]}
	]`
	encoded, err := json.Marshal(grants)
	if err != nil {
		t.Fatal(err)
	}
	exec(t, db, `INSERT INTO authorization_permission_sets VALUES ('sales', ?)`, string(encoded))
	exec(t, db, `INSERT INTO authorization_permission_set_assignments VALUES ('department','sales','sales')`)
	exec(t, db, `INSERT INTO authorization_sharing_rules VALUES ('share','resource','users',
		'[{"action":"view","scopeKey":"user","selection":{"type":"records","ids":["second"]}}]');
		INSERT INTO authorization_sharing_rule_assignments VALUES ('share','department','sales');
		INSERT INTO authorization_restriction_rules VALUES ('limit','database.collection','user',
		'[{"action":"read","selection":{"type":"records","ids":["member","second","third"]}}]');
		INSERT INTO authorization_restriction_rule_assignments VALUES ('limit','user','member');`)
	ctx := context.Background()
	p := resolve(t, service, "member")
	snapshot, err := p.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []Permission{
		{Resource{"page", "orders"}, []string{"access"}},
		{Resource{"resource", "authorization.roles"}, []string{"view"}},
		{Resource{"resource", "users"}, []string{"edit", "view"}},
	}
	if !reflect.DeepEqual(want, snapshot.Permissions) {
		t.Fatalf("permissions = %+v", snapshot.Permissions)
	}
	view := ActionAccess("users", "view")
	if !p.Can(ctx, view) || p.Require(ctx, view) == nil {
		t.Fatal("conditional record access must use the record policy")
	}
	policy, err := p.Policy(ctx, view)
	if err != nil || !reflect.DeepEqual(policy.IDs, []string{"member", "second"}) || policy.All || !policy.Allows("second") || policy.Allows("third") {
		t.Fatalf("policy = %+v, err = %v", policy, err)
	}
	if !resolve(t, service, "admin").Can(ctx, view) || resolve(t, service, "owner").Can(ctx, view) {
		t.Fatal("subject assignment should only reach its members")
	}
}

func TestCredentialCannotBroadenHolderAccess(t *testing.T) {
	db := fixture(t)
	service := New(db)
	ctx := context.Background()
	view := ActionAccess("users", "view")
	assign := ActionAccess("authorization.roles", "assign")
	unmarked := ActionAccess("example", "open")
	if err := service.Register(unmarked, ActionOptions{}); err != nil {
		t.Fatal(err)
	}
	scope := CredentialScope{
		Allows: func(Check) bool { return true },
		Records: func(_ Check, collection string) (RecordLimit, error) {
			if collection != "user" {
				t.Fatalf("unexpected collection %s", collection)
			}
			return RecordLimit{IDs: []string{"member", "outside"}}, nil
		},
	}
	resolveCredential := func(id string) *Permissions {
		t.Helper()
		permissions, err := service.ResolveCredential(ctx, Principal{Type: UserPrincipal, ID: id}, scope)
		if err != nil {
			t.Fatal(err)
		}
		return permissions
	}
	admin := resolveCredential("admin")
	if admin.IsUnrestricted() || admin.Can(ctx, PageAccess("orders")) || admin.Can(ctx, unmarked) || admin.Can(ctx, assign) {
		t.Fatal("a root holder's credential bypassed its action boundaries")
	}
	policy, err := admin.Policy(ctx, view)
	if err != nil || policy.All || !policy.Allows("member") || policy.Allows("admin") {
		t.Fatalf("root credential record scope = %+v, err = %v", policy, err)
	}
	scope.FollowsPerson = true
	if !resolveCredential("admin").Can(ctx, assign) || resolveCredential("member").Can(ctx, assign) {
		t.Fatal("a Same as me personal key should follow the holder on high-risk actions")
	}
	scope.Personless = true
	if resolveCredential("admin").Can(ctx, assign) {
		t.Fatal("a personless credential should require an explicit high-risk grant")
	}
	scope.FollowsPerson = false
	scope.Personless = false
	scope.Explicit = func(check Check) bool { return check == assign }
	if !resolveCredential("admin").Can(ctx, assign) || resolveCredential("member").Can(ctx, assign) {
		t.Fatal("explicit key grant should require the holder to have the action")
	}
	exec(t, db, `INSERT INTO user (id, kind) VALUES ('service-key', 'service');
		INSERT INTO authorization_permission_sets VALUES ('own-user',
		'[{
			"resource":{"type":"resource","id":"users"},
			"actions":[{"action":"view","policy":{"type":"composite","scopes":{"user":"users.self"}}}]
		}]');
		INSERT INTO authorization_permission_set_assignments VALUES ('user','member','own-user'), ('user','service-key','own-user')`)
	policy, err = resolveCredential("member").Policy(ctx, view)
	if err != nil || !reflect.DeepEqual(policy.IDs, []string{"member"}) {
		t.Fatalf("intersection record scope = %+v, err = %v", policy, err)
	}
	scope.Records = func(Check, string) (RecordLimit, error) { return RecordLimit{All: true}, nil }
	if _, err := resolveCredential("service-key").Policy(ctx, view); err == nil {
		t.Fatal("a service account inherited personal record access")
	}
	if _, err := service.Resolve(ctx, Principal{Type: UserPrincipal, ID: "service-key"}); err == nil {
		t.Fatal("a service account was accepted as a person session")
	}
}

func TestCollectionSelectorRejectsUnrelatedGrants(t *testing.T) {
	service := New(nil)
	resolve := func(_ context.Context, _ Principal, scope DataScope, _ json.RawMessage) (RecordLimit, error) {
		if scope.Collection != "quotes" || scope.Operation != "delete" {
			t.Fatalf("unexpected selector scope: %+v", scope)
		}
		return RecordLimit{All: true}, nil
	}
	collections := []string{"quotes"}
	if err := service.RegisterCollectionSelector("prepared", Label{}, collections, false, resolve); err != nil {
		t.Fatal(err)
	}
	collections[0] = "user"
	permissions := Permissions{service: service}
	access := selection{Type: "recordAccess", Key: "prepared"}
	for _, name := range []string{"quotes", "user"} {
		err := service.ValidateRecordAccess(&collection.Collection{Name: name}, access.Key, nil)
		if (err == nil) != (name == "quotes") {
			t.Fatalf("validation for %s: %v", name, err)
		}
		set, err := permissions.selectRecords(t.Context(), access, DataScope{Collection: name, Operation: "delete"}, true)
		if (err == nil) != (name == "quotes") || set.all != (name == "quotes") {
			t.Fatalf("record access for %s: all=%t err=%v", name, set.all, err)
		}
	}
}

func TestInstalledSelectorMayReadSQLiteFromRule(t *testing.T) {
	db := fixture(t)
	service := New(db)
	if err := service.RegisterRecordSelector("fixture.active", false, func(ctx context.Context, principal Principal, scope DataScope, params json.RawMessage) (RecordLimit, error) {
		collection := scope.Collection
		if collection != "user" || principal.ID != "member" || string(params) != `{"id":"member"}` {
			t.Fatalf("unexpected selector call: %+v, %s, %s", principal, collection, params)
		}
		var id string
		err := db.QueryRowContext(ctx, `SELECT id FROM user WHERE id = ?`, principal.ID).Scan(&id)
		return RecordLimit{IDs: []string{id}}, err
	}); err != nil {
		t.Fatal(err)
	}
	exec(t, db, `UPDATE authorization_permission_sets SET grants =
		'[{"resource":{"type":"resource","id":"users"},"actions":[{"action":"view"}]}]' WHERE key = 'member';
		INSERT INTO authorization_default_access_rules VALUES ('resource','users',
		'[{"action":"view","scopeKey":"user","selection":{"type":"recordAccess","key":"fixture.active","params":{"id":"member"}}}]')`)
	policy, err := resolve(t, service, "member").Policy(context.Background(), ActionAccess("users", "view"))
	if err != nil || !reflect.DeepEqual(policy.IDs, []string{"member"}) {
		t.Fatalf("registered rule record scope = %+v, err = %v", policy, err)
	}
}

func TestNamedCollectionSlotsEnforceTheirOwnRecords(t *testing.T) {
	db := fixture(t)
	service := New(db)
	check := ActionAccess("test.report", "view")
	options := ActionOptions{CredentialAllowed: true, DataScopes: []DataScope{
		{Key: "authors", Collection: "user", Operation: "read", RecordAccess: []string{"allRecords"}},
		{Key: "entries", Collection: "entry", Operation: "read"},
		{Key: "notes", Collection: "note", Operation: "read", DefaultValue: "allRecords"},
	}}
	if err := service.Register(check, options); err != nil {
		t.Fatal(err)
	}
	exec(t, db, `UPDATE authorization_permission_sets SET grants = '[
		{"resource":{"type":"resource","id":"test.report"},"actions":[
			{"action":"view","policy":{"type":"composite","scopes":{"authors":{"type":"records","ids":["member","owner"]},"entries":{"type":"records","ids":["entry-1"]}}}}
		]}
	]' WHERE key='member';
	INSERT INTO authorization_restriction_rules VALUES ('restrict','database.collection','entry',
		'[{"action":"read","selection":{"type":"records","ids":["entry-2"]}}]');
	INSERT INTO authorization_restriction_rule_assignments VALUES ('restrict','user','member');`)
	p := resolve(t, service, "member")
	decision := p.Authorize(t.Context(), check)
	if decision.Effect != Conditional || decision.Conditions != nil || len(decision.Slots) != 3 ||
		!reflect.DeepEqual(decision.Slots["authors"].IDs, []string{"member", "owner"}) ||
		len(decision.Slots["entries"].IDs) != 0 || decision.Slots["entries"].All || !decision.Slots["notes"].All {
		t.Fatalf("unexpected collection policies: %+v", decision)
	}
	if _, err := p.Policy(t.Context(), check); err == nil {
		t.Fatal("multi-slot actions require a named policy")
	}
	if _, err := p.SlotPolicy(t.Context(), check, "unknown"); err == nil {
		t.Fatal("unknown slot was allowed")
	}
	if ValidGrantPolicy([]byte(`{"type":"composite","scopes":{"authors":"allRecords","extra":"allRecords"}}`), check, options) {
		t.Fatal("unknown slot accepted in stored policy")
	}
	if ValidGrantPolicy([]byte(`{"type":"composite","scopes":{"authors":"users.self"}}`), check, options) {
		t.Fatal("selector outside the slot's choices was accepted")
	}
	credential, err := service.ResolveCredential(t.Context(), Principal{Type: UserPrincipal, ID: "member"}, CredentialScope{
		Allows: func(candidate Check) bool { return candidate == check },
		RecordsBySlot: func(_ Check, slot, collection string) (RecordLimit, error) {
			if slot == "authors" && collection == "user" {
				return RecordLimit{IDs: []string{"member"}}, nil
			}
			return RecordLimit{}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	limited, err := credential.SlotPolicy(t.Context(), check, "authors")
	if err != nil || !reflect.DeepEqual(limited.IDs, []string{"member"}) {
		t.Fatalf("credential authors = %+v, %v", limited, err)
	}
	if _, err := credential.SlotPolicy(t.Context(), check, "notes"); err == nil {
		t.Fatal("credential reached a slot it was never given")
	}
}

func TestDanglingAssignmentFailsClosed(t *testing.T) {
	db := fixture(t)
	exec(t, db, `INSERT INTO authorization_permission_set_assignments VALUES ('user','admin','missing')`)
	if _, err := New(db).Resolve(context.Background(), Principal{Type: UserPrincipal, ID: "admin"}); err == nil {
		t.Fatal("a dangling assignment must fail permission resolution")
	}
}
