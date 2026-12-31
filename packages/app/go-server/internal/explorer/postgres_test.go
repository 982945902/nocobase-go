package explorer_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/explorer"
	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/testpg"
	"nocobase.local/server/internal/tsroutes"
)

type object = map[string]any

func TestPostgresExplorerRoutes(t *testing.T) {
	dsn := os.Getenv("STOCKPG_TEST_ADMIN_DSN")
	if dsn == "" {
		t.Skip("STOCKPG_TEST_ADMIN_DSN is unset")
	}
	pg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid PostgreSQL integration connection settings")
	}
	admin := stdlib.OpenDB(*pg)
	t.Cleanup(func() { _ = admin.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	name := "explorer_test_" + hex.EncodeToString(suffix[:])
	template := os.Getenv("EXPLORER_TEST_TEMPLATE")
	if template == "" {
		template = "template0"
	}
	execute := func(db *sql.DB, stmt string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	execute(admin, `CREATE DATABASE `+name+` TEMPLATE `+pgx.Identifier{template}.Sanitize())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, `DROP DATABASE `+name); err != nil {
			t.Error(err)
		}
	})
	const tenant = `tenant "schema"`
	pgConnection := func(schema any) object {
		return object{
			"dialect": "postgres", "database": name, "host": pg.Host, "port": pg.Port,
			"username": pg.User, "password": pg.Password, "schema": schema,
			"naming": object{"tablePrefix": "demo_"},
		}
	}
	cfg := config.Config{Database: config.Database{Name: "main", Dialect: "postgres", Connections: map[string]map[string]any{
		"main": pgConnection("public"), "tenant": pgConnection([]string{tenant, "aux"}),
		"offline": {"dialect": "postgres", "database": name, "host": filepath.Join(t.TempDir(), "missing"), "username": "fixture-private"},
	}}}
	manager, err := database.NewManager(cfg.Database, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	open := func(name string) *sql.DB {
		t.Helper()
		db, err := manager.Open(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	main := open("")
	execute(main, `CREATE TABLE public.demo_orders (id integer PRIMARY KEY)`)
	execute(main, `CREATE SCHEMA "tenant ""schema"""`)
	execute(main, `CREATE SCHEMA aux`)
	tenantDB := open("tenant")
	execute(tenantDB, `CREATE TABLE __nocobase_collection_metadata (name text PRIMARY KEY, revision bigint NOT NULL, document text NOT NULL)`)
	execute(tenantDB, `CREATE TABLE aux.demo_customers (id bigint PRIMARY KEY)`)
	execute(tenantDB, `CREATE TABLE custom_orders (
		id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
		customer_id bigint CONSTRAINT order_customer REFERENCES aux.demo_customers(id) DEFERRABLE INITIALLY DEFERRED,
		order_no varchar(25) NOT NULL,
		amount numeric(9,2) NOT NULL,
		status varchar(16) DEFAULT 'pending',
		options jsonb DEFAULT '{"hold":true}'::jsonb,
		CONSTRAINT positive_amount CHECK (amount > 0)
	)`)
	execute(tenantDB, `COMMENT ON TABLE custom_orders IS 'Orders in the tenant database'`)
	execute(tenantDB, `CREATE INDEX orders_sort ON custom_orders (order_no DESC NULLS LAST) INCLUDE (customer_id)`)
	execute(tenantDB, `CREATE MATERIALIZED VIEW demo_order_numbers AS SELECT order_no FROM custom_orders`)
	execute(tenantDB, `INSERT INTO __nocobase_collection_metadata VALUES ('orders',1,'{"version":1,"name":"orders","title":"Customer orders","naming":{"tablePrefix":"custom_"},"fields":{"status":{"type":"enum","values":["pending","complete"]}}}')`)

	db := testpg.Open(t)
	for _, stmt := range []string{
		`INSERT INTO "user" (id,name,email,created_at,updated_at) VALUES ('reader','reader','reader@example.test',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP),('member','member','member@example.test',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
		`INSERT INTO authorization_permission_sets (id,"key",title,grants,created_at,updated_at) VALUES ('readers','readers','"Readers"','[{"resource":{"type":"resource","id":"databaseExplorer"},"actions":[{"action":"read"}]}]',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
		`INSERT INTO authorization_permission_set_assignments (id,subject_type,subject_id,permission_set_key,created_at,updated_at) VALUES ('assignment','user','reader','readers',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	entry := filepath.Join(t.TempDir(), "routes.js")
	if err := tsroutes.Package("../../../../plugins/app-plugin-database-explorer/server/index.ts", entry); err != nil {
		t.Fatal(err)
	}
	binding := explorer.NewBinding(manager, cfg.Database)
	settings := binding.Settings()
	encoded, err := json.Marshal(settings)
	if err != nil || strings.Contains(string(encoded), pg.Host) || strings.Contains(string(encoded), "fixture-private") {
		t.Fatal("connection settings exposed private fields")
	}
	user := "reader"
	acl := authorization.New(db)
	prepared, err := tsroutes.Prepare(ctx, tsroutes.Options{
		Entry: entry, Compiler: moe.Compiler{}, Config: settings, Explorer: binding,
		AuthenticateUser: func(r *http.Request) (string, error) { return user, nil },
		Authorization: &tsroutes.AuthorizationBinding{
			Service: acl, ScopedRead: authorization.ActionAccess("databaseExplorer", "read"), Resources: []string{"databaseExplorer", "settings.databaseExplorer"},
			Permissions: func(r *http.Request) (*authorization.Permissions, error) {
				return acl.Resolve(r.Context(), authorization.Principal{Type: authorization.UserPrincipal, ID: user})
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := prepared.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	mux := http.NewServeMux()
	if err := prepared.Boot(ctx); err != nil {
		t.Fatal(err)
	}
	if err := prepared.Register(mux, nil); err != nil {
		t.Fatal(err)
	}
	if err := prepared.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := prepared.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	const base = "/api/databaseExplorer/connections"
	const collections = base + "/tenant/collections"
	get := func(path string, status int) object {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != status || w.Header().Get("Cache-Control") != "private, no-store" || strings.Contains(w.Body.String(), pg.Host) || strings.Contains(w.Body.String(), "fixture-private") {
			t.Fatalf("GET %s: expected private status %d, got %d", path, status, w.Code)
		}
		var body object
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body
	}
	user = "member"
	get(collections+"?pageSize=0", 403)
	user = "reader"
	get(collections+"?pageSize=0", 400)
	get(base+"/toString/collections", 404)
	get(base+"/offline/collections", 503)
	connections := get(base, 200)["data"].([]any)
	tenantInfo := connections[2].(object)
	if tenantInfo["name"] != "tenant" || tenantInfo["dialect"] != "postgres" || tenantInfo["databaseName"] != name || tenantInfo["host"] != nil || tenantInfo["password"] != nil || tenantInfo["schemas"].([]any)[0] != tenant {
		t.Fatalf("unexpected connection summary %#v", tenantInfo)
	}
	get(collections+"?pageToken=broken", 400)
	get(collections+"/__nocobase_collection_metadata", 404)
	lock, err := tenantDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback()
	if _, err := lock.ExecContext(ctx, `LOCK TABLE __nocobase_collection_metadata IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	short, stop := context.WithTimeout(ctx, 250*time.Millisecond)
	defer stop()
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequestWithContext(short, http.MethodGet, collections, nil))
	if recorder.Code != http.StatusGatewayTimeout || short.Err() != context.DeadlineExceeded {
		t.Fatalf("blocked inspection did not respect caller deadline: %d", recorder.Code)
	}
	if err := lock.Rollback(); err != nil {
		t.Fatal(err)
	}
	first := get(collections+"?pageSize=1", 200)
	if item := first["data"].([]any)[0].(object); item["name"] != "customers" || item["schema"] != "aux" {
		t.Fatalf("unexpected first catalog row %#v", item)
	}
	token := first["meta"].(object)["nextPageToken"].(string)
	get(base+"/main/collections?pageToken="+url.QueryEscape(token), 400)
	second := get(collections+"?pageSize=1&pageToken="+url.QueryEscape(token), 200)
	if item := second["data"].([]any)[0].(object); item["name"] != "orders" || item["schema"] != tenant || item["title"] != "Customer orders" {
		t.Fatalf("unexpected second catalog row %#v", item)
	}
	physical := func(path string) object {
		return get(path, 200)["data"].(object)["schema"].(object)["physical"].(object)
	}
	native := physical(collections + "/orders/physicalSchema")
	if native["schema"] != tenant || native["tableName"] != "custom_orders" || native["comment"] != "Orders in the tenant database" {
		t.Fatalf("unexpected physical relation %#v", native)
	}
	columns := native["columns"].([]any)
	if columns[0].(object)["autoIncrement"] != true || columns[3].(object)["nativeType"] != "numeric(9,2)" || columns[3].(object)["scale"] != float64(2) {
		t.Fatalf("unexpected native columns %#v", columns)
	}
	key := native["foreignKeys"].([]any)[0].(object)
	if key["initiallyDeferred"] != true || key["referencedCollection"].(object)["schema"] != "aux" {
		t.Fatalf("unexpected native foreign key %#v", key)
	}
	if other := physical(base + "/main/collections/orders/physicalSchema"); other["schema"] != "public" || other["tableName"] != "demo_orders" {
		t.Fatalf("default connection resolved to the wrong relation %#v", other)
	}
	if view := physical(collections + "/orderNumbers/physicalSchema"); view["kind"] != "materializedView" || view["viewDefinition"] == "" {
		t.Fatalf("missing materialized view definition %#v", view)
	}
	detail := get(collections+"/orders", 200)["data"].(object)
	definition := detail["collection"].(object)["collection"].(object)
	fields := definition["fields"].([]any)
	if definition["title"] != "Customer orders" || detail["metadata"].(object)["name"] != "orders" || fields[4].(object)["type"] != "enum" || fields[5].(object)["defaultValue"].(object)["hold"] != true {
		t.Fatalf("managed metadata was not resolved %#v", detail)
	}
	idx := definition["indexes"].([]any)[0].(object)
	if idx["type"] != "btree" || idx["db"].(object)["includeFields"].([]any)[0] != "customerId" {
		t.Fatalf("unexpected logical index %#v", idx)
	}
	execute(tenantDB, `UPDATE __nocobase_collection_metadata SET revision=2, document = '{"version":1,"name":"orders","naming":{"tablePrefix":"custom_"},"fields":{"missing":{"type":"string"}}}' WHERE name = 'orders'`)
	if err := get(collections+"/orders?refresh=true", 400)["error"].(object); err["reason"] != "COLLECTION_UNRESOLVABLE" {
		t.Fatalf("unexpected managed metadata error %#v", err)
	}
	physical(collections + "/orders/physicalSchema")
	var initialized bool
	if err := main.QueryRowContext(ctx, `SELECT to_regclass('public.__nocobase_collection_metadata') IS NOT NULL`).Scan(&initialized); err != nil || initialized {
		t.Fatal("inspection changed an unmanaged schema")
	}
}
