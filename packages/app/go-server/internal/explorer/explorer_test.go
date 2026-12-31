package explorer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
)

const explorerPermissions = `
		CREATE TABLE user (id TEXT PRIMARY KEY, kind TEXT DEFAULT 'person', level TEXT, disabled_at TEXT, deleted_at TEXT);
		CREATE TABLE authorization_permission_sets (key TEXT UNIQUE, grants JSON);
		CREATE TABLE authorization_permission_set_assignments (subject_type TEXT, subject_id TEXT, permission_set_key TEXT);
		CREATE TABLE authorization_default_access_rules (resource_type TEXT, resource_id TEXT, actions JSON);
		CREATE TABLE authorization_sharing_rules (id TEXT PRIMARY KEY, resource_type TEXT, resource_id TEXT, actions JSON);
		CREATE TABLE authorization_sharing_rule_assignments (sharing_rule_id TEXT, subject_type TEXT, subject_id TEXT);
		CREATE TABLE authorization_restriction_rules (id TEXT PRIMARY KEY, resource_type TEXT, resource_id TEXT, actions JSON);
		CREATE TABLE authorization_restriction_rule_assignments (restriction_rule_id TEXT, subject_type TEXT, subject_id TEXT);
		INSERT INTO user (id, level) VALUES ('reader','member'), ('member','member');
		INSERT INTO authorization_permission_sets VALUES ('explorer','[{"resource":{"type":"resource","id":"databaseExplorer"},"actions":[{"action":"read"}]}]');
		INSERT INTO authorization_permission_set_assignments VALUES ('user','reader','explorer');
`

func TestExplorerRoutes(t *testing.T) {
	cfg := config.Config{Database: config.Database{Name: "main", Dialect: "sqlite", Connections: map[string]map[string]any{
		"main":  {"dialect": "sqlite", "filename": "private.sqlite", "naming": object{"tablePrefix": "demo_"}, "internalTables": []string{"demo_hidden"}},
		"other": {"dialect": "postgres", "host": t.TempDir(), "database": "logical"},
	}}}
	manager, err := database.NewManager(cfg.Database, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	db, err := manager.Open(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	execute := func(query string) {
		t.Helper()
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	execute(explorerPermissions)
	execute(`
		CREATE TABLE __nocobase_collection_metadata (name TEXT PRIMARY KEY, document TEXT NOT NULL);
		CREATE TABLE demo_customers (id INTEGER PRIMARY KEY);
		CREATE TABLE demo_orders (
			id INTEGER PRIMARY KEY,
			customer_id INTEGER REFERENCES demo_customers(id) ON DELETE CASCADE,
			order_no VARCHAR(25) NOT NULL UNIQUE,
			qty INTEGER DEFAULT 2 CHECK(qty > 0),
			options TEXT DEFAULT '{"hold":true}'
		);
		CREATE INDEX orders_expression ON demo_orders(lower(order_no) DESC) WHERE customer_id IS NOT NULL;
		CREATE VIEW demo_pending_orders AS SELECT order_no FROM demo_orders;
		CREATE TABLE demo_hidden (id INTEGER);
		INSERT INTO __nocobase_collection_metadata VALUES ('orders','{"version":1,"name":"orders","title":"Customer orders","fields":{"options":{"type":"json"}},"relations":{"customer":{"type":"belongsTo","target":"customers","foreignKey":"customerId"}}}');
	`)
	mux := http.NewServeMux()
	acl := authorization.New(db)
	resolve := func(r *http.Request) (*authorization.Permissions, error) {
		identity, scope, scoped := strings.Cut(r.Header.Get("X-Test-User"), ":")
		principal := authorization.Principal{Type: authorization.UserPrincipal, ID: identity}
		if scoped {
			return acl.ResolveCredential(r.Context(), principal, authorization.CredentialScope{Allows: func(check authorization.Check) bool {
				return scope == "explorer" && check == authorization.ActionAccess("databaseExplorer", "read")
			}})
		}
		return acl.Resolve(r.Context(), principal)
	}
	if err := Register(mux, manager, resolve, acl, cfg); err != nil {
		t.Fatal(err)
	}
	const base = "/api/databaseExplorer/connections"
	const collections = base + "/main/collections"
	request := func(path, user string, status int) object {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("X-Test-User", user)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != status || w.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("GET %s: status=%d cache=%q body=%s", path, w.Code, w.Header().Get("Cache-Control"), w.Body.String())
		}
		var body object
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body
	}
	reader := func(path string) object { return request(path, "reader", 200) }
	assertReason := func(body object, want string) {
		t.Helper()
		if body["error"].(object)["reason"] != want {
			t.Fatalf("error %#v, want reason %s", body, want)
		}
	}
	request(base, "", 401)
	request(base, "reader:explorer", 200)
	assertReason(request(base, "reader:other", 403), "DATABASE_EXPLORER_FORBIDDEN")
	assertReason(request(base, "member:explorer", 403), "DATABASE_EXPLORER_FORBIDDEN")
	assertReason(request(collections+"?refresh=invalid", "member", 403), "DATABASE_EXPLORER_FORBIDDEN")
	assertReason(request(collections+"?refresh=invalid", "reader", 400), "INVALID_INPUT")
	assertReason(request(collections+"?pageToken=invalid", "reader", 400), "INVALID_CURSOR")
	assertReason(request(base+"/missing/collections", "reader", 404), "CONNECTION_NOT_FOUND")
	assertReason(request(base+"/other/collections", "reader", 503), "CONNECTION_UNREACHABLE")
	assertReason(request(collections+"/hidden/physicalSchema", "reader", 404), "COLLECTION_NOT_FOUND")
	connections := reader(base)["data"].([]any)
	if len(connections) != 2 || connections[0].(object)["isDefault"] != true || connections[0].(object)["filename"] != nil || connections[1].(object)["host"] != nil {
		t.Fatalf("unexpected connection list %#v", connections)
	}

	var names []string
	path := collections + "?pageSize=1"
	for range 4 {
		body := reader(path)
		for _, item := range body["data"].([]any) {
			names = append(names, item.(object)["name"].(string))
		}
		token, ok := body["meta"].(object)["nextPageToken"].(string)
		if !ok {
			break
		}
		path = collections + "?pageSize=1&pageToken=" + url.QueryEscape(token)
	}
	if strings.Join(names, ",") != "customers,orders,pendingOrders" {
		t.Fatalf("unexpected names %q", names)
	}

	body := reader(collections + "/orders")
	data := body["data"].(object)
	artifact := data["collection"].(object)
	definition := artifact["collection"].(object)
	fields := definition["fields"].([]any)
	if definition["title"] != "Customer orders" || data["metadata"].(object)["version"] != float64(1) || len(fields) != 6 || fields[5].(object)["foreignKey"] != "customerId" {
		t.Fatalf("unexpected collection %#v", data)
	}
	if field := fields[4].(object); field["type"] != "json" || field["defaultValue"].(object)["hold"] != true {
		t.Fatalf("unexpected JSON field %#v", field)
	}
	if constraints := definition["constraints"].([]any); len(constraints) != 4 || constraints[2].(object)["onDelete"] != "cascade" {
		t.Fatalf("unexpected constraints %#v", constraints)
	}
	if indexes := definition["indexes"].([]any); len(indexes) != 1 || indexes[0].(object)["name"] != "orders_expression" {
		t.Fatalf("unexpected logical indexes %#v", indexes)
	}
	physical := reader(collections + "/orders/physicalSchema")["data"].(object)["schema"].(object)["physical"].(object)
	if physical["tableName"] != "demo_orders" || physical["strict"] != false || physical["primaryKey"].(object)["columns"].([]any)[0] != "id" {
		t.Fatalf("unexpected physical schema %#v", physical)
	}
	index := physical["indexes"].([]any)[0].(object)
	if index["keys"].([]any)[0].(object)["expression"] != "lower(order_no)" || index["predicate"] != "customer_id IS NOT NULL" {
		t.Fatalf("unexpected expression index %#v", index)
	}
	view := reader(collections + "/pendingOrders")["data"].(object)
	if view["metadata"] != nil || view["collection"].(object)["collection"].(object)["view"].(object)["asRaw"].(object)["sql"] != "SELECT order_no FROM demo_orders" {
		t.Fatalf("unexpected view %#v", view)
	}

	execute(`ALTER TABLE demo_orders ADD COLUMN shipped_at DATETIME; UPDATE __nocobase_collection_metadata SET document='{"version":1,"name":"orders","fields":{"missing":{"type":"string"}}}' WHERE name='orders';`)
	assertReason(request(collections+"/orders?refresh=true", "reader", 400), "COLLECTION_UNRESOLVABLE")
	updated := reader(collections + "/orders/physicalSchema?refresh=true")["data"].(object)["schema"].(object)["physical"].(object)
	if fields := updated["columns"].([]any); fields[len(fields)-1].(object)["columnName"] != "shipped_at" {
		t.Fatalf("physical schema did not reflect ALTER TABLE: %#v", updated)
	}
}
