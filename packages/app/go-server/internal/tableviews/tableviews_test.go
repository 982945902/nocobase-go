package tableviews

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	goora "github.com/sijms/go-ora/v2"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/permissionsets"
	"nocobase.local/server/internal/repoinput"
	"nocobase.local/server/internal/submission"
	"nocobase.local/server/internal/testmysql"
)

func openDB(t *testing.T, cfg config.Database) *sql.DB {
	t.Helper()
	manager, err := database.NewManager(cfg, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	db, err := manager.Open(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func sqliteDB(t *testing.T) *sql.DB {
	t.Helper()
	return openDB(t, config.Database{Dialect: "sqlite", Filename: "tableviews.sqlite"})
}

func exec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func migrator(t *testing.T, db *sql.DB) *migration.Runner {
	t.Helper()
	runner, err := migration.New(db, migration.Options{Migrations: Migrations(), OnChecksumMismatch: migration.Error})
	if err != nil {
		t.Fatal(err)
	}
	return runner
}

func latest(t *testing.T, db *sql.DB) {
	t.Helper()
	result, err := migrator(t, db).Latest(context.Background())
	if err != nil || len(result.Executed) != 3 {
		t.Fatalf("migrations: %+v, %v", result, err)
	}
}

const testKey = "fixture.orders"

func testSource() TableSource {
	return TableSource{Key: testKey, Fields: map[string]TableSourceField{
		"title":    {Type: "string", Sort: true, Filter: []string{"eq", "contains"}},
		"status":   {Type: "enum", Filter: []string{"eq", "ne"}, Values: []string{"open", "closed"}},
		"amount":   {Type: "number", Filter: []string{"gte", "lte"}},
		"placedAt": {Type: "datetimeTz", Filter: []string{"gte", "lte"}},
		"placedOn": {Type: "date", Filter: []string{"gte", "lte"}},
		"wallTime": {Type: "datetime", Filter: []string{"gte", "lte"}},
		"assignee": {Type: "user", Filter: []string{"eq"}},
	}}
}

func testConfig() TableViewConfig {
	return TableViewConfig{Version: 1, Columns: []Column{{ID: "title", Visible: true, Label: "Title"}}, Sort: []Sort{}, Filters: []Filter{}, Density: "standard", PageSize: 20}
}

func setupRoutes(t *testing.T) (http.Handler, *sql.DB, *Registry, Access) {
	t.Helper()
	db := sqliteDB(t)
	latest(t, db)
	exec(t, db, `CREATE TABLE user (id TEXT PRIMARY KEY, kind TEXT NOT NULL DEFAULT 'person', disabled_at TEXT, deleted_at TEXT);
		INSERT INTO user (id) VALUES ('reader'), ('alice'), ('bob'), ('publisher'), ('outsider');
		CREATE TABLE authorization_permission_sets (key TEXT PRIMARY KEY, grants JSON);
		CREATE TABLE authorization_permission_set_assignments (id TEXT PRIMARY KEY, subject_type TEXT, subject_id TEXT, permission_set_key TEXT);
		CREATE TABLE authorization_default_access_rules (resource_type TEXT, resource_id TEXT, actions JSON);
		CREATE TABLE mutation_receipts (id TEXT PRIMARY KEY, digest TEXT, result JSON, expires_at TEXT);`)
	acl := authorization.New(db)
	read := authorization.ActionAccess("fixture.orders", "read")
	if err := acl.Register(read, authorization.ActionOptions{CredentialAllowed: true}); err != nil {
		t.Fatal(err)
	}
	if err := RegisterTableViewPermissions(acl); err != nil {
		t.Fatal(err)
	}
	grant := func(check authorization.Check) authorization.Grant {
		return authorization.Grant{Resource: check.Resource, Actions: []authorization.GrantAction{{Action: check.Action}}}
	}
	for _, actor := range []string{"reader", "alice", "bob", "publisher", "outsider"} {
		grants := []authorization.Grant{}
		if actor != "outsider" {
			grants = append(grants, grant(read))
		}
		if actor == "alice" || actor == "bob" {
			grants = append(grants, grant(authorization.ActionAccess("tableViews", "customize")))
		}
		if actor == "publisher" {
			grants = append(grants, grant(authorization.ActionAccess("tableViews", "publish")), grant(authorization.ActionAccess("authorization.roles", "view")))
		}
		wire, err := json.Marshal(grants)
		if err != nil {
			t.Fatal(err)
		}
		exec(t, db, `INSERT INTO authorization_permission_sets (key, grants) VALUES (?, ?)`, actor, string(wire))
		exec(t, db, `INSERT INTO authorization_permission_set_assignments (id, subject_type, subject_id, permission_set_key) VALUES (?, 'user', ?, ?)`, actor, actor, actor)
	}
	registry := new(Registry)
	access := OperationAccess(read, authorization.Check{}, authorization.Check{})
	if _, err := registry.Register(testSource(), access); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	h := &host.Host{DB: db, Authz: acl, Permissions: func(r *http.Request) (*authorization.Permissions, error) {
		principal := authorization.Principal{Type: authorization.UserPrincipal, ID: r.Header.Get("X-Actor")}
		if principal.ID == "" {
			return nil, apierror.New(apierror.Options{Status: apierror.Unauthenticated, Reason: "AUTHENTICATION_REQUIRED", Domain: "authentication", Message: "Authentication required."})
		}
		if r.Header.Get("X-Credential") != "" {
			return acl.ResolveCredential(r.Context(), principal, authorization.CredentialScope{Allows: func(check authorization.Check) bool { return check == read }})
		}
		return acl.Resolve(r.Context(), principal)
	}}
	if err := RegisterWithSources(mux, h, registry); err != nil {
		t.Fatal(err)
	}
	if err := permissionsets.RegisterWithResolver(mux, db, func(r *http.Request) (authorization.Principal, error) {
		return authorization.Principal{Type: authorization.UserPrincipal, ID: r.Header.Get("X-Actor")}, nil
	}, acl, config.Config{}, h.Permissions); err != nil {
		t.Fatal(err)
	}
	return apierror.ServeMux(mux), db, registry, access
}

func operationKey() string { return fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString()) }

func jsonConfig(t *testing.T, config TableViewConfig) string {
	t.Helper()
	data, err := json.Marshal(saveInput{Table: testKey, Config: config})
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func request(app http.Handler, method, path, actor, key, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Actor", actor)
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	if strings.HasSuffix(actor, "-key") {
		r.Header.Set("X-Actor", strings.TrimSuffix(actor, "-key"))
		r.Header.Set("X-Credential", "1")
	}
	w := httptest.NewRecorder()
	app.ServeHTTP(w, r)
	return w
}

func expect(t *testing.T, w *httptest.ResponseRecorder, code int, value string) {
	t.Helper()
	if w.Code != code || !strings.Contains(w.Body.String(), value) {
		t.Fatalf("status %d, body %s, want %d containing %q", w.Code, w.Body.String(), code, value)
	}
}

func responseData[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	expect(t, w, 200, `"data"`)
	var resp struct {
		Data T `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp.Data
}

func TestSettingsVisibilityAndReceipts(t *testing.T) {
	app, db, _, _ := setupRoutes(t)
	path := settingsPath + "?table=" + testKey
	get := func(actor string) Settings {
		return responseData[Settings](t, request(app, "GET", path, actor, "", ""))
	}
	expect(t, request(app, "GET", path, "", "", ""), 401, "AUTHENTICATION_REQUIRED")
	expect(t, request(app, "GET", path, "outsider", "", ""), 403, "AUTHORIZATION_DENIED")
	expect(t, request(app, "GET", settingsPath+"?table=fixture.unknown", "reader", "", ""), 404, "TABLE_NOT_FOUND")
	if initial := get("reader"); initial != (Settings{}) {
		t.Fatalf("initial settings: %+v", initial)
	}
	if constrained := get("alice-key"); constrained.CanCustomize || constrained.CanPublish {
		t.Fatalf("credential exceeds its grants: %+v", constrained)
	}
	cfg := testConfig()
	body := jsonConfig(t, cfg)
	expect(t, request(app, "PUT", settingsPath, "reader", operationKey(), body), 403, "TABLE_VIEW_CUSTOMIZE_DENIED")
	expect(t, request(app, "PUT", defaultsPath, "alice", operationKey(), body), 403, "TABLE_VIEW_PUBLISH_DENIED")
	expect(t, request(app, "PUT", settingsPath, "alice", "", body), 400, "idempotency-key")
	cfg.PageSize = 50
	published := responseData[TableView](t, request(app, "PUT", defaultsPath, "publisher", operationKey(), jsonConfig(t, cfg)))
	if published.OwnerID != Everyone || published.Scope != defaultScope {
		t.Fatalf("published default: %+v", published)
	}
	key := operationKey()
	first := request(app, "PUT", settingsPath, "alice", key, body)
	personal := responseData[TableView](t, first)
	replay := request(app, "PUT", settingsPath, "alice", key, body)
	if first.Header().Get("Idempotency-Replayed") != "false" || replay.Header().Get("Idempotency-Replayed") != "true" || first.Body.String() != replay.Body.String() {
		t.Fatalf("unexpected replay: %d %s", replay.Code, replay.Body)
	}
	expect(t, request(app, "PUT", settingsPath, "alice", key, jsonConfig(t, cfg)), 409, "OPERATION_CONFLICT")
	expect(t, request(app, "PUT", settingsPath, "alice-key", key, body), 403, "TABLE_VIEW_CUSTOMIZE_DENIED")
	if s := get("alice"); s.Personal == nil || s.Personal.OwnerID != "alice" || s.Personal.Config.PageSize != 20 || s.TableDefault.ID != published.ID || !s.CanCustomize || s.CanPublish {
		t.Fatalf("Alice's settings: %+v", s)
	}
	if s := get("bob"); s.Personal != nil || s.TableDefault == nil || s.TableDefault.Config.PageSize != 50 {
		t.Fatalf("Bob's settings: %+v", s)
	}
	changed := responseData[TableView](t, request(app, "PUT", settingsPath, "alice", operationKey(), jsonConfig(t, cfg)))
	if changed.ID != personal.ID {
		t.Fatalf("update changed identity: %s to %s", personal.ID, changed.ID)
	}
	other := responseData[TableView](t, request(app, "PUT", settingsPath, "bob", key, body))
	if other.ID == personal.ID || other.OwnerID != "bob" {
		t.Fatalf("receipt crossed users: %+v", other)
	}
	resetKey := operationKey()
	deleted := responseData[*TableView](t, request(app, "DELETE", path, "alice", resetKey, ""))
	if deleted == nil || deleted.ID != personal.ID || get("alice").Personal != nil {
		t.Fatalf("reset returned %+v", deleted)
	}
	if replay := request(app, "DELETE", path, "alice", resetKey, ""); replay.Header().Get("Idempotency-Replayed") != "true" || responseData[TableView](t, replay).ID != personal.ID {
		t.Fatalf("delete replay: %s", replay.Body)
	}
	expect(t, request(app, "DELETE", path, "alice", operationKey(), ""), 200, `"data":null`)
	exec(t, db, `DELETE FROM authorization_permission_set_assignments WHERE subject_id = 'alice'`)
	expect(t, request(app, "PUT", settingsPath, "alice", key, body), 403, "AUTHORIZATION_DENIED")
	responseData[TableView](t, request(app, "DELETE", defaultsPath+"?table="+testKey, "publisher", operationKey(), ""))
	if s := get("bob"); s.TableDefault != nil || s.Personal == nil || s.Personal.ID != other.ID {
		t.Fatalf("default reset changed personal settings: %+v", s)
	}
}

func TestTableViewPermissionCatalogue(t *testing.T) {
	app, _, _, _ := setupRoutes(t)
	type action struct {
		Name  string              `json:"name"`
		Title authorization.Label `json:"title"`
		Risk  string              `json:"risk"`
	}
	type resource struct {
		authorization.Resource
		Title       authorization.Label `json:"title"`
		Description authorization.Label `json:"description"`
		Surface     string              `json:"surface"`
		Actions     []action            `json:"actions"`
	}
	type subsection struct {
		Name      string              `json:"name"`
		Title     authorization.Label `json:"title"`
		Resources []resource          `json:"resources"`
	}
	type section struct {
		Name        string            `json:"name"`
		Subsections []json.RawMessage `json:"subsections"`
	}
	label := func(key string) authorization.Label {
		return authorization.Label{Key: "tableViews.permissions." + key, Namespace: PackageName}
	}
	for _, tc := range []struct {
		path    string
		actions []action
	}{
		{"options", []action{{"customize", label("customize"), ""}, {"publish", label("publish"), "sensitive"}}},
		{"grantableOptions", []action{{"publish", label("publish"), "sensitive"}}},
	} {
		w := request(app, "GET", "/api/authorization/permissionSets/"+tc.path, "publisher", "", "")
		data := responseData[struct {
			Sections []section `json:"sections"`
		}](t, w)
		var found subsection
		for _, section := range data.Sections {
			if section.Name != "business" {
				continue
			}
			for _, raw := range section.Subsections {
				var identity struct {
					Name string `json:"name"`
				}
				if err := json.Unmarshal(raw, &identity); err != nil {
					t.Fatal(err)
				}
				if identity.Name == "tableViews" {
					if err := json.Unmarshal(raw, &found); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
		expected := subsection{Name: "tableViews", Title: label("section"), Resources: []resource{{
			Resource: authorization.Resource{Type: "resource", ID: "tableViews"},
			Title:    label("title"), Description: label("description"), Surface: "app", Actions: tc.actions,
		}}}
		if !reflect.DeepEqual(found, expected) {
			t.Fatalf("%s table views subsection: %+v", tc.path, found)
		}
	}
}

func TestConcurrentSaveAndChangedSource(t *testing.T) {
	app, db, registry, access := setupRoutes(t)
	source := testSource()
	source.Key = "fixture.changed"
	remove, err := registry.Register(source, access)
	if err != nil {
		t.Fatal(err)
	}
	config := testConfig()
	config.Filters = []Filter{{"status", "eq", "open"}, {"title", "contains", "foo"}}
	config.Sort = []Sort{{"title", true}}
	body := strings.Replace(jsonConfig(t, config), testKey, source.Key, 1)
	var workers sync.WaitGroup
	results := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		workers.Go(func() { results <- request(app, "PUT", settingsPath, "alice", operationKey(), body) })
	}
	workers.Wait()
	close(results)
	var id string
	for answer := range results {
		view := responseData[TableView](t, answer)
		if id != "" && id != view.ID {
			t.Fatal("two first saves created two views")
		}
		id = view.ID
	}
	remove()
	delete(source.Fields, "title")
	if _, err := registry.Register(source, access); err != nil {
		t.Fatal(err)
	}
	remove() // An old teardown must not unregister this replacement.
	settings := responseData[Settings](t, request(app, "GET", settingsPath+"?table="+source.Key, "alice", "", ""))
	if settings.Personal.ID != id || len(settings.Personal.Config.Sort) != 0 || !reflect.DeepEqual(settings.Personal.Config.Filters, config.Filters[:1]) {
		t.Fatalf("changed source did not sanitize response: %+v", settings.Personal)
	}
	var stored string
	if err := db.QueryRow(`SELECT config FROM table_views WHERE id = ?`, id).Scan(&stored); err != nil || !strings.Contains(stored, `"op":"contains"`) {
		t.Fatalf("reading settings mutated persisted configuration: %s %v", stored, err)
	}
}

func TestValidation(t *testing.T) {
	app, _, _, _ := setupRoutes(t)
	valid := jsonConfig(t, testConfig())
	for _, tc := range []struct{ name, body, reason string }{
		{"wrong version", strings.Replace(valid, `"version":1`, `"version":2`, 1), "INVALID_INPUT"},
		{"owner spoof", strings.Replace(valid, `"table":`, `"ownerId":"bob","table":`, 1), "INVALID_INPUT"},
		{"invalid width", strings.Replace(valid, `"visible":true`, `"visible":true,"width":1201`, 1), "INVALID_INPUT"},
		{"null option", strings.Replace(valid, `"freezeFirst":false`, `"freezeFirst":false,"freezeCount":null`, 1), "INVALID_INPUT"},
		{"duplicate sort", strings.Replace(valid, `"sort":[]`, `"sort":[{"id":"title","desc":false},{"id":"title","desc":true}]`, 1), "TABLE_VIEW_QUERY_INVALID"},
		{"unknown field", strings.Replace(valid, `"sort":[]`, `"sort":[{"id":"private","desc":false}]`, 1), "TABLE_VIEW_FIELD_NOT_ALLOWED"},
		{"invalid enum", strings.Replace(valid, `"filters":[]`, `"filters":[{"field":"status","op":"eq","value":"missing"}]`, 1), "TABLE_VIEW_FILTER_VALUE_INVALID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expect(t, request(app, "PUT", settingsPath, "alice", operationKey(), tc.body), 400, tc.reason)
		})
	}
	config := testConfig()
	config.Columns = make([]Column, 100)
	for i := range config.Columns {
		config.Columns[i] = Column{ID: strings.Repeat("a", 100), Label: strings.Repeat("b", 100), Visible: true}
	}
	expect(t, request(app, "PUT", defaultsPath, "publisher", operationKey(), jsonConfig(t, config)), 400, "The view configuration is too large.")
	expect(t, request(app, "PUT", defaultsPath, "publisher", operationKey(), strings.Repeat("x", bodyLimit+1)), 413, "BODY_TOO_LARGE")
}

func TestQueryHelpers(t *testing.T) {
	source := testSource()
	params := url.Values{"filter": {`[{"field":"placedAt","op":"within","value":"today"},{"field":"amount","op":"gte","value":8},{"field":"title","op":"notEmpty","value":""}]`}, "orderBy": {" title desc "}, "search": {" 50%_ "}}
	query, err := ParseViewQuery(source, params)
	if err != nil {
		t.Fatal(err)
	}
	zone, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	today := time.Date(2026, 3, 8, 14, 0, 0, 0, zone)
	filter := ViewFilter(source, "orders", query, today)
	wire, err := json.Marshal(filter)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"2026-03-08T05:00:00.000Z", "2026-03-09T03:59:59.999Z", `"operator":"$notEmpty"`, `"value":"50%_"`, `"mode":"insensitive"`} {
		if !strings.Contains(string(wire), value) {
			t.Fatalf("filter lacks %q: %s", value, wire)
		}
	}
	sort := ViewSort("orders", query.Sort, nil, "id")
	input := &repoinput.Collection{Name: "orders", Fields: map[string]repoinput.Field{
		"id": {Type: "string"}, "title": {Type: "string"}, "amount": {Type: "integer"}, "placedAt": {Type: "datetimeTz"},
	}}
	if _, err := repoinput.Normalize(repoinput.FindMany, repoinput.Object{"filter": filter, "sort": sort}, input, nil); err != nil {
		t.Fatal(err)
	}
	items := sort["items"].([]any)
	if !reflect.DeepEqual(items, []any{sortItem("title", "desc"), sortItem("id", "asc")}) {
		t.Fatalf("sort = %v", items)
	}
	for _, f := range []Filter{{"placedOn", "gte", "2026-02-29"}, {"placedAt", "lte", "2026-12-01T12:00:00-00:00"}, {"placedAt", "lte", "1000-01-01T00:00:00+01:00"}, {"wallTime", "gte", "2026-12-01T12:00:00Z"}, {"placedOn", "within", 367}} {
		if problem := CheckViewQuery(source, []Filter{f}, nil); problem == nil || problem.Reason != "invalidValue" {
			t.Fatalf("accepted invalid filter %+v: %v", f, problem)
		}
	}
	resolved := ResolveViewFilters(source, []Filter{{"assignee", "eq", CurrentUser}, {"placedOn", "within", "thisWeek"}}, today, "alice")
	if !reflect.DeepEqual(resolved, []Filter{{"assignee", "eq", "alice"}, {"placedOn", "gte", "2026-03-02"}, {"placedOn", "lte", "2026-03-08"}}) {
		t.Fatalf("resolved filters: %+v", resolved)
	}
}

func TestUpgradeAndRollback(t *testing.T) { testUpgradeAndRollback(t, sqliteDB(t)) }

func TestMySQLUpgradeAndRollback(t *testing.T) {
	db := testmysql.Open(t)
	testUpgradeAndRollback(t, db)
	if result, err := migrator(t, db).Rollback(t.Context(), false); err != nil || len(result.RolledBack) != len(Migrations()) {
		t.Fatalf("rollback after reinstall: %+v, %v", result, err)
	}
}

func TestOracleTableViewsUpgrade(t *testing.T) {
	root := os.Getenv("NOCOBASE_TEST_ORACLE_EXTRAS_ROOT")
	if root == "" {
		t.Skip("requires an isolated stock Oracle fixture")
	}
	cfg, err := config.Load(config.Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	db := openDB(t, cfg.Database)
	runner := migrator(t, db)
	t.Cleanup(func() {
		if result, err := runner.Rollback(context.Background(), false); err != nil || len(result.RolledBack) != len(Migrations()) {
			t.Errorf("roll back reapplied table view migrations: %+v, %v", result, err)
		}
	})
	testUpgradeAndRollback(t, db)
	t.Run("routes", func(t *testing.T) { testOracleRoutes(t, db) })
}

func testOracleRoutes(t *testing.T, db *sql.DB) {
	t.Helper()
	var user string
	if err := db.QueryRowContext(t.Context(), `SELECT "subject_id" FROM "authorization_permission_set_assignments" WHERE "subject_type"='user' AND "permission_set_key"='root' FETCH FIRST 1 ROW ONLY`).Scan(&user); err != nil {
		t.Fatal(err)
	}
	acl := authorization.New(db)
	read := authorization.ActionAccess("fixture.orders", "read")
	if err := acl.Register(read, authorization.ActionOptions{CredentialAllowed: true}); err != nil {
		t.Fatal(err)
	}
	if err := RegisterTableViewPermissions(acl); err != nil {
		t.Fatal(err)
	}
	source := testSource()
	source.Key = "fixture.oracleRoutes"
	registry := new(Registry)
	if _, err := registry.Register(source, OperationAccess(read, authorization.Check{}, authorization.Check{})); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	h := &host.Host{DB: db, Authz: acl, Permissions: func(r *http.Request) (*authorization.Permissions, error) {
		return acl.Resolve(r.Context(), authorization.Principal{Type: authorization.UserPrincipal, ID: user})
	}}
	if err := RegisterWithSources(mux, h, registry); err != nil {
		t.Fatal(err)
	}
	app := apierror.ServeMux(mux)
	cfg := testConfig()
	body, err := json.Marshal(saveInput{Table: source.Key, Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	keyFor := func(path, verb string) string {
		t.Helper()
		key := operationKey()
		id, err := submission.Digest([]string{":" + user, strings.TrimPrefix(path, "/api/") + "/" + source.Key + "/" + verb, key})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := db.Exec(`DELETE FROM "mutation_receipts" WHERE "id"=?`, id); err != nil {
				t.Error(err)
			}
		})
		return key
	}
	published := responseData[TableView](t, request(app, "PUT", defaultsPath, user, keyFor(defaultsPath, "save"), string(body)))
	personalKey := keyFor(settingsPath, "save")
	personal := responseData[TableView](t, request(app, "PUT", settingsPath, user, personalKey, string(body)))
	if replay := request(app, "PUT", settingsPath, user, personalKey, string(body)); replay.Header().Get("Idempotency-Replayed") != "true" || responseData[TableView](t, replay).ID != personal.ID {
		t.Fatalf("personal save replay: %d %s", replay.Code, replay.Body)
	}
	path := settingsPath + "?table=" + source.Key
	settings := responseData[Settings](t, request(app, "GET", path, user, "", ""))
	if settings.Personal == nil || settings.Personal.ID != personal.ID || settings.TableDefault == nil || settings.TableDefault.ID != published.ID {
		t.Fatalf("stored settings: %+v", settings)
	}
	deleted := responseData[TableView](t, request(app, "DELETE", path, user, keyFor(settingsPath, "reset"), ""))
	if deleted.ID != personal.ID {
		t.Fatalf("reset removed %s, want %s", deleted.ID, personal.ID)
	}
}

func testUpgradeAndRollback(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := context.Background()
	runner := migrator(t, db)
	migrations := Migrations()
	if _, err := runner.UpTo(ctx, migrations[0].Name); err != nil {
		t.Fatal(err)
	}
	exec(t, db, `UPDATE "__nocobase_migrations" SET "checksum" = ? WHERE "name" = ?`, migrations[0].LegacyChecksum, migrations[0].Name)
	cfg, err := json.Marshal(testConfig())
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		id, scope, owner, date string
		marked                 bool
	}{
		{"a-old", "personal", "alice", "2026-01-01", false}, {"a-new", "personal", "alice", "2026-01-02", false},
		{"b-old", "personal", "bob", "2026-01-01", true}, {"b-new", "personal", "bob", "2026-01-02", false},
		{"c-b", "personal", "clara", "2026-01-02", true}, {"c-a", "personal", "clara", "2026-01-02", true},
		{"d-old", "default", "publisher1", "2026-01-01", true}, {"d-new", "default", "publisher2", "2026-01-03", false},
		{"shared", "shared", "publisher2", "2026-01-04", true},
	} {
		var flag any = row.marked
		var stamp any = database.UTCDateTime(row.date + "T00:00:00.000Z")
		if database.IsOracle(db) {
			at, err := time.Parse(time.DateOnly, row.date)
			if err != nil {
				t.Fatal(err)
			}
			stamp = goora.TimeStampTZ(at)
			flag = 0
			if row.marked {
				flag = 1
			}
		}
		exec(t, db, `INSERT INTO "table_views" ("id", "table_key", "name", "scope", "owner_id", "is_default", "config", "created_at", "updated_at") VALUES (?, ?, 'old', ?, ?, ?, ?, ?, ?)`,
			row.id, testKey, row.scope, row.owner, flag, string(cfg), stamp, stamp)
	}
	if _, err := runner.UpTo(ctx, migrations[1].Name); err != nil {
		t.Fatal(err)
	}
	var checksum string
	if err := db.QueryRow(`SELECT "checksum" FROM "__nocobase_migrations" WHERE "name" = ?`, migrations[0].Name).Scan(&checksum); err != nil || checksum != migrations[0].Checksum {
		t.Fatalf("legacy checksum was not upgraded: %s, %v", checksum, err)
	}
	var marked string
	if err := db.QueryRow(`SELECT "id" FROM "table_view_settings_marked"`).Scan(&marked); err != nil || marked != "a-new" {
		t.Fatalf("marked row = %s, %v", marked, err)
	}
	if _, err := runner.Latest(ctx); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query(`SELECT "id", "owner_id" FROM "table_views" ORDER BY "id"`)
	if err != nil {
		t.Fatal(err)
	}
	var actual []string
	for rows.Next() {
		var id, owner string
		if err := rows.Scan(&id, &owner); err != nil {
			t.Fatal(err)
		}
		actual = append(actual, id+":"+owner)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(actual, []string{"a-new:alice", "b-old:bob", "c-a:clara", "d-new:*"}) {
		t.Fatalf("surviving views: %v", actual)
	}
	dialect := "sqlite"
	if database.IsPostgres(db) {
		dialect = "postgres"
	} else if database.IsMySQL(db) {
		dialect = "mysql"
	} else if database.IsOracle(db) {
		dialect = "oracle"
	}
	catalog, err := collection.LoadDialect(ctx, db, dialect, "")
	if err != nil {
		t.Fatal(err)
	}
	views, ok := catalog.Lookup("tableViews")
	if !ok || views.Fields["updatedAt"].Type != "datetimeTz" || views.Fields["config"].Type != "json" {
		t.Fatalf("collection metadata: %+v", views)
	}
	if _, ok := catalog.Lookup("tableViewSettingsMarked"); !ok {
		t.Fatal("missing marked collection")
	}
	s := store{postgres: database.IsPostgres(db), mysql: database.IsMySQL(db), oracle: database.IsOracle(db)}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	changedConfig := testConfig()
	changedConfig.PageSize = 50
	view, err := s.save(ctx, tx, testKey, personalScope, "alice", changedConfig)
	if err != nil || view.ID != "a-new" || view.Config.PageSize != 50 {
		t.Fatalf("upsert legacy view: %+v, %v", view, err)
	}
	if v, err := s.reset(ctx, tx, testKey, defaultScope, Everyone); err != nil || v.ID != "d-new" {
		t.Fatalf("reset existing default: %+v, %v", v, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	settings, err := s.settings(ctx, db, testSource(), "alice")
	if err != nil || settings.Personal == nil || settings.Personal.Config.PageSize != 20 || settings.TableDefault == nil || settings.TableDefault.ID != "d-new" {
		t.Fatalf("transaction rollback did not restore settings: %+v, %v", settings, err)
	}
	for range 2 {
		if _, err := runner.Rollback(ctx, false); err != nil {
			t.Fatal(err)
		}
	}
	var aliceDefault, bobDefault bool
	if err := db.QueryRow(`SELECT "is_default" FROM "table_views" WHERE "id" = 'a-new'`).Scan(&aliceDefault); err != nil || aliceDefault {
		t.Fatalf("automatic mark survived rollback: %v, %v", aliceDefault, err)
	}
	if err := db.QueryRow(`SELECT "is_default" FROM "table_views" WHERE "id" = 'b-old'`).Scan(&bobDefault); err != nil || !bobDefault {
		t.Fatalf("original mark was changed by rollback: %v, %v", bobDefault, err)
	}
	if _, err := runner.Rollback(ctx, false); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM "__nocobase_collection_metadata" WHERE "name" IN ('tableViews','tableViewSettingsMarked')`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("rollback left metadata: %d, %v", count, err)
	}
	latest(t, db)
}

func TestPostgresUpgrade(t *testing.T) {
	address := os.Getenv("TABLEVIEWS_TEST_POSTGRES_HOST")
	if address == "" {
		t.Skip("TABLEVIEWS_TEST_POSTGRES_HOST is not configured")
	}
	user := os.Getenv("TABLEVIEWS_TEST_POSTGRES_USER")
	admin := openDB(t, config.Database{Dialect: "postgres", Host: address, Username: user, Database: "postgres"})
	name := "nb_tableviews_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	exec(t, admin, `CREATE DATABASE `+name+` TEMPLATE nocobase_reference`)
	t.Cleanup(func() { exec(t, admin, `DROP DATABASE `+name) })
	db := openDB(t, config.Database{Dialect: "postgres", Host: address, Username: user, Database: name})
	testUpgradeAndRollback(t, db)
}
