package organization

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/stockdb"
	"nocobase.local/server/internal/testmysql"
)

func setupDatabase(t *testing.T, postgres bool) *sql.DB {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	cfg := config.Database{Dialect: "sqlite", Filename: filepath.Join(dir, "organization.sqlite")}
	if postgres {
		socket := os.Getenv("NOCOBASE_ORGANIZATION_PG_SOCKET")
		if socket == "" {
			t.Skip("NOCOBASE_ORGANIZATION_PG_SOCKET not set")
		}
		info, err := pgx.ParseConfig("host=" + socket + " user=nbparity dbname=postgres sslmode=disable")
		if err != nil {
			t.Fatal(err)
		}
		admin, err := pgx.ConnectConfig(ctx, info)
		if err != nil {
			t.Fatal(err)
		}
		name := "org_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		if _, err = admin.Exec(ctx, "CREATE DATABASE "+name+" TEMPLATE nocobase_reference"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := admin.Exec(ctx, "DROP DATABASE "+name); err != nil {
				t.Error(err)
			}
			if err := admin.Close(ctx); err != nil {
				t.Error(err)
			}
		})
		cfg = config.Database{Dialect: "postgres", Host: socket, Username: info.User, Database: name, Port: int(info.Port)}
	} else if reference := os.Getenv("NOCOBASE_ORGANIZATION_SQLITE_REFERENCE"); reference != "" {
		data, err := os.ReadFile(reference)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(cfg.Filename, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	mgr, err := database.NewManager(cfg, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := mgr.Close(); err != nil {
			t.Error(err)
		}
	})
	db, err := mgr.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if !postgres && os.Getenv("NOCOBASE_ORGANIZATION_SQLITE_REFERENCE") == "" {
		if _, err := stockdb.Install(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func execTest(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func TestOrganizationLive(t *testing.T) {
	for _, postgres := range []bool{false, true} {
		name := "SQLite"
		if postgres {
			name = "PostgreSQL"
		}
		t.Run(name, func(t *testing.T) { organizationLive(t, setupDatabase(t, postgres)) })
	}
}

func TestMySQLOrganization(t *testing.T) {
	db := testmysql.Open(t)
	t.Cleanup(func() {
		ctx := context.Background()
		for _, query := range []string{
			`DROP TABLE IF EXISTS org_test_records`,
			`DELETE FROM __nocobase_collection_metadata WHERE name = 'orgTestRecords'`,
			`DELETE FROM authorization_permission_set_assignments WHERE id IN ('org-admin-root', 'org-team-read')`,
			`DELETE FROM authorization_permission_sets WHERE id IN ('org-test-root', 'org-team-read')`,
			`DELETE FROM "user" WHERE id IN ('org-admin', 'org-one', 'org-two', 'org-svc')`,
		} {
			if _, err := db.ExecContext(ctx, query); err != nil {
				t.Error(err)
			}
		}
	})
	runner, err := migration.New(db, migration.Options{Migrations: Migrations(), OnChecksumMismatch: migration.Error})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		result, err := runner.Rollback(ctx, false)
		if err != nil || len(result.RolledBack) != len(Migrations()) {
			t.Errorf("roll back written organization data: %+v, %v", result, err)
		}
	})
	organizationLive(t, db)
}

func TestOracleOrganization(t *testing.T) {
	root := os.Getenv("NOCOBASE_ORACLE_ORGANIZATION_TEST_ROOT")
	if root == "" {
		t.Skip("set NOCOBASE_ORACLE_ORGANIZATION_TEST_ROOT to a disposable, initialized Oracle app root")
	}
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	manager, err := database.NewManager(cfg.Database, cfg.Paths.Storage)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	db, err := manager.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if !database.IsOracle(db) {
		t.Fatal("app root did not open an Oracle database")
	}
	runner, err := migration.New(db, migration.Options{Migrations: Migrations(), OnChecksumMismatch: migration.Error})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		result, err := runner.Rollback(ctx, false)
		if err != nil || len(result.RolledBack) != len(Migrations()) {
			t.Errorf("roll back Organization: %+v, %v", result, err)
		}
		for _, query := range []string{
			`DROP TABLE IF EXISTS "org_test_records"`,
			`DELETE FROM "__nocobase_collection_metadata" WHERE "name"='orgTestRecords'`,
			`DELETE FROM "authorization_permission_set_assignments" WHERE "id" IN ('org-admin-root','org-team-read')`,
			`DELETE FROM "authorization_permission_sets" WHERE "id" IN ('org-test-root','org-team-read')`,
			`DELETE FROM "user" WHERE "id" IN ('org-admin','org-one','org-two','org-svc')`,
		} {
			if _, err := db.ExecContext(ctx, query); err != nil {
				t.Error(err)
			}
		}
	})
	organizationLive(t, db)
}

func organizationLive(t *testing.T, db *sql.DB) {
	ctx := t.Context()
	runner, err := migration.New(db, migration.Options{Migrations: Migrations(), OnChecksumMismatch: migration.Error})
	if err != nil {
		t.Fatal(err)
	}
	var installed int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM "__nocobase_migrations" WHERE "package_name"=?`, PackageName).Scan(&installed); err != nil {
		t.Fatal(err)
	}
	result, err := runner.Latest(ctx)
	if err != nil || len(result.Executed) != 3-installed || len(result.Skipped) != installed {
		t.Fatalf("install organization (%d previously installed): %+v %v", installed, result, err)
	}
	if installed == 0 {
		if result, err := runner.Rollback(ctx, false); err != nil || len(result.RolledBack) != 3 {
			t.Fatalf("rollback organization: %+v %v", result, err)
		}
		if result, err := runner.Latest(ctx); err != nil || len(result.Executed) != 3 {
			t.Fatalf("reinstall organization: %+v %v", result, err)
		}
	}
	execTest(t, db, `INSERT INTO "authorization_permission_sets" ("id","key","title","grants","created_at","updated_at") VALUES ('org-test-root','org-test-root',NULL,'[]',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)
	execTest(t, db, `INSERT INTO "authorization_permission_set_assignments" ("id","subject_type","subject_id","permission_set_key","created_at","updated_at") VALUES ('org-admin-root','user','org-admin','org-test-root',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)
	for _, person := range []struct{ id, name, kind string }{{"org-admin", "Admin", "person"}, {"org-one", "One", "person"}, {"org-two", "Two", "person"}, {"org-svc", "Service", "service"}} {
		execTest(t, db, `INSERT INTO "user"("id","name","email","kind","created_at","updated_at") VALUES (?,?,?,?,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, person.id, person.name, person.id+"@example.invalid", person.kind)
	}
	authz, err := authorization.NewWithRootSet(db, "org-test-root")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	host := &host.Host{DB: db, Authz: authz, Principal: func(r *http.Request) (authorization.Principal, error) {
		if id := r.Header.Get("X-Actor"); id != "" {
			return authorization.Principal{Type: authorization.UserPrincipal, ID: id}, nil
		}
		return authorization.Principal{}, apierror.New(apierror.Options{Status: apierror.Unauthenticated, Domain: "auth", Reason: "SIGN_IN_REQUIRED", Message: "Sign in."})
	}}
	action := authorization.ActionAccess("organization", "read")
	if err = RegisterWithSources(mux, host, map[string]DepartmentSource{"members": {Action: action, Scenario: "filter", Scope: "memberships"}}); err != nil {
		t.Fatal(err)
	}
	call := func(method, path, actor, body string, status int) map[string]any {
		t.Helper()
		r := httptest.NewRequest(method, prefix+path, strings.NewReader(body))
		r.Header.Set("X-Actor", actor)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: %d instead of %d: %s", method, path, w.Code, status, w.Body.String())
		}
		var decoded map[string]any
		if w.Body.Len() > 0 {
			if err := json.Unmarshal(w.Body.Bytes(), &decoded); err != nil {
				t.Fatal(err)
			}
		}
		return decoded
	}
	const admin = "org-admin"
	call("POST", "/departments", "", `{}`, 401)
	call("POST", "/departments", "org-one", `{}`, 403)
	create := func(name, parent string) string {
		body := fmt.Sprintf(`{"name":%q,"parentId":%q}`, name, parent)
		if parent == "" {
			body = fmt.Sprintf(`{"name":%q,"parentId":null}`, name)
		}
		return call("POST", "/departments", admin, body, 201)["data"].(map[string]any)["id"].(string)
	}
	roots := make(chan *httptest.ResponseRecorder, 2)
	for _, name := range []string{"Company", "Concurrent company"} {
		go func() {
			r := httptest.NewRequest("POST", prefix+"/departments", strings.NewReader(fmt.Sprintf(`{"name":%q,"parentId":null}`, name)))
			r.Header.Set("X-Actor", admin)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, r)
			roots <- w
		}()
	}
	root := ""
	var rootStatuses []int
	for range 2 {
		w := <-roots
		rootStatuses = append(rootStatuses, w.Code)
		if w.Code == http.StatusCreated {
			var reply struct{ Data Department }
			if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
				t.Fatal(err)
			}
			root = reply.Data.ID
		}
	}
	slices.Sort(rootStatuses)
	if !slices.Equal(rootStatuses, []int{201, 409}) || root == "" {
		t.Fatalf("concurrent roots: %v, created ID %q", rootStatuses, root)
	}
	team := create("Research", root)
	elsewhere := create("Operations", root)
	child := create("Team", team)
	call("POST", "/departments/"+team+"/move", admin, fmt.Sprintf(`{"parentId":%q}`, child), 400)
	call("POST", "/departments/"+team+"/members", admin, `{"userIds":["org-one","org-svc"]}`, 404)
	call("POST", "/departments/"+team+"/members", admin, `{"userIds":["org-one","org-one","org-two"]}`, 200)
	call("PATCH", "/departments/"+team+"/members/org-one", admin, `{"isHead":true}`, 200)
	call("PATCH", "/departments/"+team+"/members/org-two", admin, `{"isHead":true}`, 200)
	call("POST", "/departments/"+child+"/members", admin, `{"userIds":["org-one"]}`, 200)
	if err := WithDirectory(ctx, db, nil, func(q *DirectoryQueries) error {
		chains, err := q.ManagementChainsOf(ctx, []string{"org-one", "absent"}, child)
		if err != nil {
			return err
		}
		chain := chains["org-one"]
		if q.Revision() == "" || len(chain) != 1 || chain[0].DepartmentID != team || !slices.Equal(chain[0].People, []OrganizationPerson{{UserID: "org-two"}}) || len(chains["absent"]) != 0 {
			return fmt.Errorf("unexpected management chains: %+v", chains)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	members := call("GET", "/departments/"+team+"/members?includeDescendants=true&includePeopleTotal=true", admin, "", 200)
	if counts := members["meta"].(map[string]any)["counts"].(map[string]any); counts["own"] != 2.0 || counts["withDescendants"] != 2.0 {
		t.Fatalf("incorrect distinct counts: %v", counts)
	}
	paged := call("GET", "/members?q=org-&page=2&pageSize=1", admin, "", 200)["data"].([]any)
	if len(paged) != 1 || paged[0].(map[string]any)["user"].(map[string]any)["id"] != "org-one" {
		t.Fatalf("unexpected paged members: %v", paged)
	}
	search := call("GET", "/search?q=org-one", admin, "", 200)["data"].(map[string]any)
	if found := search["users"].([]any); len(found) != 1 || found[0].(map[string]any)["id"] != "org-one" {
		t.Fatalf("unexpected member search results: %v", found)
	}
	unassigned := call("GET", "/members?unassigned=true&q=org-one", admin, "", 200)["data"].([]any)
	if len(unassigned) != 0 {
		t.Fatalf("assigned user appeared in unassigned results: %v", unassigned)
	}
	memberships := call("GET", "/users/org-one/departments", admin, "", 200)["data"].([]any)
	if len(memberships) != 2 {
		t.Fatalf("unexpected current memberships: %v", memberships)
	}
	subs, err := ResolveDepartmentMemberships(ctx, db, "org-one")
	if err != nil || len(subs) != 3 || !slices.Contains(subs, root) {
		t.Fatalf("inherited subjects = %v %v", subs, err)
	}
	if database.IsOracle(db) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		requested := append([]string{child}, slices.Repeat([]string{"00000000-0000-0000-0000-000000000000"}, 1200)...)
		requested = append(requested, team, child)
		valid, err := FilterActiveDepartmentSubjects(ctx, tx, requested, false)
		if err != nil || !slices.Equal(valid, []string{child, team, child}) {
			t.Fatalf("direct subjects = %v, %v", valid, err)
		}
		if directory, err := LoadDirectoryQueries(ctx, tx, false, nil); err != nil || directory.Revision() == "" {
			t.Fatalf("load directory in caller's transaction: %v", err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
	execTest(t, db, `INSERT INTO "authorization_permission_sets" ("id","key","title","grants","created_at","updated_at") VALUES ('org-team-read','org-team-read',NULL,?,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, `[{"resource":{"type":"resource","id":"organization"},"actions":[{"action":"read"}]}]`)
	execTest(t, db, `INSERT INTO "authorization_permission_set_assignments" ("id","subject_type","subject_id","permission_set_key","created_at","updated_at") VALUES ('org-team-read','organization.department',?,'org-team-read',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, team)
	if entries, total, err := ListDepartmentSubjects(ctx, db, "Research", 1, 20); err != nil || total != 2 || len(entries) != 2 || !strings.Contains(entries[1].Description, "Research / Team") {
		t.Fatalf("unexpected role subject picker: %v %d %v", entries, total, err)
	}
	execTest(t, db, `CREATE TABLE "org_test_records" ("id" varchar(64) PRIMARY KEY, "owner_id" varchar(64), "department_id" varchar(36))`)
	execTest(t, db, `INSERT INTO "__nocobase_collection_metadata"("name","document","revision","created_at","updated_at") VALUES ('orgTestRecords',?,1,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, `{"version":1,"name":"orgTestRecords","fields":{"id":{"type":"string"},"ownerId":{"type":"string"},"departmentId":{"type":"string"}}}`)
	for _, record := range []struct {
		id         string
		owner      any
		department string
	}{{"owned", "org-two", elsewhere}, {"team", nil, team}, {"child", nil, child}, {"outside", nil, elsewhere}} {
		execTest(t, db, `INSERT INTO "org_test_records" VALUES (?,?,?)`, record.id, record.owner, record.department)
	}
	service := Service{db: db, authz: authz}
	for _, scope := range []struct {
		below bool
		want  []string
	}{{false, []string{"owned", "team"}}, {true, []string{"child", "owned", "team"}}} {
		limit, err := service.recordScope(ctx, "org-two", "orgTestRecords", scope.below)
		slices.Sort(limit.IDs)
		if err != nil || !slices.Equal(limit.IDs, scope.want) {
			t.Fatalf("record scope below=%v: %+v %v", scope.below, limit, err)
		}
	}
	call("GET", "/departments", "org-one", "", 200)
	options := call("GET", "/departmentSources/members/options", "org-one", "", 200)
	if items := options["data"].([]any); len(items) != 2 {
		t.Fatalf("scope exposed unrelated entries: %v", items)
	}
	names := call("POST", "/departmentSources/members/resolveNames", "org-one", fmt.Sprintf(`{"ids":[%q,%q]}`, team, elsewhere), 200)
	if items := names["data"].([]any); len(items) != 1 {
		t.Fatalf("names exposed unrelated entries: %v", items)
	}
	transfer := func(dry bool) map[string]any {
		return call("POST", "/members/transfer", admin, fmt.Sprintf(`{"departmentId":%q,"previousMain":"end","dryRun":%v,"userIds":["org-one"]}`, elsewhere, dry), 200)
	}
	primary := func() string {
		t.Helper()
		var value string
		if err := db.QueryRowContext(ctx, `SELECT "department_id" FROM "user" WHERE "id"='org-one'`).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	preview := transfer(true)
	if primary() != team {
		t.Fatal("dry run changed projected department")
	}
	applied := transfer(false)
	if fmt.Sprint(preview) != fmt.Sprint(applied) || primary() != elsewhere {
		t.Fatalf("preview %v or projection differed from save %v", preview, applied)
	}
	call("POST", "/departments/"+child+"/move", admin, fmt.Sprintf(`{"parentId":%q}`, elsewhere), 200)
	call("GET", "/departments", "org-one", "", 403)
	call("PUT", "/users/org-one/departments", admin, `{"rows":[{"departmentId":"bad","isMain":true,"isHead":false}]}`, 400)
	call("PUT", "/users/org-one/departments", admin, `{"rows":[]}`, 200)
	call("DELETE", "/departments/"+child, admin, "", 204)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = EndUserAssignments(ctx, tx, "org-two"); err != nil {
		t.Fatal(err)
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	call("GET", "/departments", "org-two", "", 200)
	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = EndUserAssignments(ctx, tx, "org-two"); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	call("GET", "/departments", "org-two", "", 403)
	if limit, err := service.recordScope(ctx, "org-two", "orgTestRecords", true); err != nil || len(limit.IDs) != 0 {
		t.Fatalf("personal branch without active assignment: %+v %v", limit, err)
	}
	call("DELETE", "/departments/"+team, admin, "", 204)
}
