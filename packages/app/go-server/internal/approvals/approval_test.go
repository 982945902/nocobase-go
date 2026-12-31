package approvals

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/inapp"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/notification"
	"nocobase.local/server/internal/runtimemodules"
	"nocobase.local/server/internal/stockdb"
	"nocobase.local/server/internal/stockmysql"
)

func approvalTestDB(t *testing.T) (*sql.DB, config.Config) {
	t.Helper()
	root := t.TempDir()
	cfg := config.Config{Paths: config.Paths{Root: root, Database: filepath.Join(root, "database"), Storage: filepath.Join(root, "storage")}, Database: config.Database{Dialect: "sqlite", Filename: filepath.Join(root, "test.sqlite")}}
	if dsnPath := os.Getenv("NB_APPROVAL_TEST_MYSQL_DSN_FILE"); dsnPath != "" {
		data, err := os.ReadFile(dsnPath)
		if err != nil {
			t.Fatal("could not read the dedicated MySQL fixture definition")
		}
		options, err := mysql.ParseDSN(strings.TrimSpace(string(data)))
		if err != nil || options.Net != "unix" || options.DBName != "nb_approvals" {
			t.Fatal("expected a dedicated MySQL or MariaDB approvals fixture")
		}
		cfg.Database = config.Database{Name: "main", Connections: map[string]map[string]any{"main": {"dialect": "mysql", "database": options.DBName, "username": options.User, "password": options.Passwd, "socketPath": options.Addr, "timezone": "+00:00"}}}
	} else if socket := os.Getenv("NB_DATABASE_TEST_PG_HOST"); socket != "" {
		cfg.Database = config.Database{Dialect: "postgres", Database: "postgres", Host: socket, Username: os.Getenv("NB_DATABASE_TEST_PG_USERNAME"), Port: 5432}
		admin, err := database.NewManager(cfg.Database, cfg.Paths.Storage)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = admin.Close() })
		connection, err := admin.Open(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		cfg.Database.Database = "approvals_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		if _, err := connection.ExecContext(t.Context(), "CREATE DATABASE "+cfg.Database.Database+" TEMPLATE nocobase_reference"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := connection.ExecContext(context.Background(), "DROP DATABASE "+cfg.Database.Database); err != nil {
				t.Error(err)
			}
		})
	}
	manager, err := database.NewManager(cfg.Database, cfg.Paths.Storage)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { manager.Close() })
	db, err := manager.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if database.IsMySQL(db) {
		if _, err := stockmysql.Install(t.Context(), db); err != nil {
			t.Fatal(err)
		}
		var applied int
		if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM __nocobase_migrations WHERE name='202612170001_approvals_create_collections'`).Scan(&applied); err != nil {
			t.Fatal(err)
		}
		if applied > 0 {
			runner, err := migration.New(db, migration.Options{Migrations: Migrations()})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := runner.Rollback(t.Context(), false); err != nil {
				t.Fatal(err)
			}
		}
		for _, statement := range []string{
			`DELETE FROM authorization_permission_set_assignments WHERE id='approval-test-root'`,
			`DELETE FROM authorization_permission_sets WHERE id IN ('approval-test-audit','approval-test-root-set')`,
			`DELETE FROM apikey WHERE id='approval-migration-key'`,
			`DELETE FROM "user" WHERE id IN ('owner-approval-test','lead-approval-test','other-approval-test')`,
			`DELETE FROM __nocobase_collection_metadata WHERE name IN ('leaveLedger','receiptFiles')`,
			`DROP TABLE IF EXISTS leave_ledger`,
			`DROP TABLE IF EXISTS receipt_files`,
		} {
			execute(t, db, statement)
		}
	} else if !database.IsPostgres(db) {
		if _, err := stockdb.Install(t.Context(), db); err != nil {
			t.Fatal(err)
		}
	}
	return db, cfg
}

func execute(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := approvalRuntimeConn(db, database.IsMySQL(db)).ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

type fixtureApprovalOutbox struct{ mysql bool }

func (fixtureApprovalOutbox) AuthorizeCollection(_ context.Context, request HookRequest, target *collection.Collection) (authorization.RecordPolicy, []string, error) {
	if request.ActorID != "owner-approval-test" {
		return authorization.RecordPolicy{}, nil, fmt.Errorf("unexpected fixture repository access")
	}
	policy := authorization.RecordPolicy{All: true, Collection: target.Name, Operation: request.Operation}
	switch target.Name {
	case "leaveLedger":
		return policy, []string{"id", "notes", "hours", "parentId", "receiptId"}, nil
	case "receiptFiles":
		if request.Operation == "create" {
			return policy, []string{"id", "disk", "key", "filename", "ext", "mimeType", "size", "createdAt", "updatedAt"}, nil
		}
	}
	return authorization.RecordPolicy{}, nil, fmt.Errorf("unexpected fixture repository access")
}

func (fixture fixtureApprovalOutbox) Invoke(ctx context.Context, request HookRequest) (any, error) {
	if request.Transaction == nil || request.Before || request.RunID == "0" || !strings.Contains(request.IdempotencyKey, "retain-hours") {
		return nil, fmt.Errorf("unexpected fixture outbox request")
	}
	var note string
	switch request.Capability {
	case "outbox":
		if request.Target == "payroll" && request.Operation == "ledger" && request.Input["method"] == "createOne" {
			note = "queued external write"
		}
	case "enqueue":
		if request.Target == "updatePayroll" && asObject(request.Input["options"])["optional"] == true && asObject(request.Input["args"])["reason"] != nil {
			note = "queued function"
		}
	}
	if note == "" {
		return nil, fmt.Errorf("unexpected fixture outbox request")
	}
	_, err := approvalRuntimeConn(request.Transaction, fixture.mysql).ExecContext(ctx, `INSERT INTO leave_ledger (notes) VALUES (?)`, note)
	return nil, err
}

func TestApprovalCatalogRefreshesManagedCollections(t *testing.T) {
	t.Setenv("NB_APPROVAL_TEST_MYSQL_DSN_FILE", "")
	db, cfg := approvalTestDB(t)
	ctx := t.Context()
	svc := &service{host: &host.Host{DB: db, Config: cfg, Authz: authorization.New(db)}}
	catalog, err := svc.approvalCatalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cached, err := svc.approvalCatalog(ctx)
	if err != nil || cached != catalog {
		t.Fatalf("unchanged approval catalog did not hit the cache: %v", err)
	}
	var at any = now().UnixMilli()
	if database.IsPostgres(db) {
		at = now()
	}
	execute(t, db, `CREATE TABLE cache_fixture (id integer PRIMARY KEY)`)
	execute(t, db, `INSERT INTO __nocobase_collection_metadata (name,document,revision,created_at,updated_at) VALUES ('cacheFixture',?,1,?,?)`, `{"version":1,"name":"cacheFixture","fields":{"id":{"type":"integer"}}}`, at, at)
	refreshed, err := svc.approvalCatalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, found := refreshed.Lookup("cacheFixture"); !found {
		t.Fatal("approval catalog did not reload after a collection was added")
	}
}

func TestApprovalImportChangedDelivery(t *testing.T) {
	db, base := approvalTestDB(t)
	ctx := t.Context()
	runner, err := migration.New(db, migration.Options{Migrations: Migrations()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Latest(ctx); err != nil {
		t.Fatal(err)
	}
	root := base.Paths.Root
	for name, contents := range map[string]string{
		"dist/foundation-plugins.json": `{"plugins":[{"packageName":"@nocobase/app-plugin-approvals","server":true}]}`,
		".env":                        "APPROVALS_DIR=flows\nAPPROVALS_IMPORT_ONLY=new\n",
		"flows/leave/model.json":       `{"fields":[{"name":"days","type":"integer"}]}`,
		"flows/leave/flow.json":        `{"start":{"allUsers":true},"nodes":[{"key":"lead","type":"approve","assignee":{"type":"env"}}]}`,
		"flows/leave/permissions.json": `{"fields":{"days":{"start":"req","lead":"read"}}}`,
	} {
		file := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, enabled, node, mode string
		versions                  int
	}{
		{"Initial", "false", "production", "online", 0},
		{"Initial", "true", "production", "online", 1},
		{"Initial", "true", "development", "development", 1},
		{"Revised", "true", "production", "online", 2},
	} {
		if err := os.WriteFile(filepath.Join(root, "flows/leave/approval.json"), []byte(jsonText(object{"name": tc.name})), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(config.Options{Root: root, BaseEnv: map[string]string{"APPROVALS_IMPORT": tc.enabled, "NODE_ENV": tc.node}})
		if err != nil || approvalMode(cfg) != tc.mode {
			t.Fatalf("mode %s: %v", approvalMode(cfg), err)
		}
		s := service{host: &host.Host{Config: cfg, DB: db}}
		if err := s.importStartup(ctx); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM approval_flow_versions WHERE key='leave' AND state='pendingActivation'`).Scan(&n); err != nil || n != tc.versions {
			t.Fatalf("%s: got %d pending versions, want %d: %v", tc.name, n, tc.versions, err)
		}
	}
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: map[string]string{"APPROVALS_IMPORT": "true", "NODE_ENV": "production"}})
	if err != nil {
		t.Fatal(err)
	}
	s := service{host: &host.Host{Config: cfg, DB: db}}
	for _, step := range []struct {
		name, outcome string
		total         int
		number        any
	}{
		{"Revised", "unchangedDelivery", 4, nil}, {"Revised", "unchangedDelivery", 4, nil}, {"Initial", "sameAsCurrent", 5, nil}, {"Revised", "matchingCandidate", 6, int64(2)}, {"Revised", "unchangedDelivery", 7, nil}, {"Revised", "unchangedDelivery", 7, nil},
	} {
		if err := os.WriteFile(filepath.Join(root, "flows/leave/approval.json"), []byte(jsonText(object{"name": step.name})), 0600); err != nil {
			t.Fatal(err)
		}
		if err := s.importDirectory(ctx, filepath.Join(root, "flows/leave")); err != nil {
			t.Fatal(err)
		}
		rows, total, err := deliveryPage(ctx, s.db(), "leave", 1, 1)
		if err != nil {
			t.Fatal(err)
		}
		if total != step.total || len(rows) != 1 || rows[0]["outcome"] != step.outcome || rows[0]["reference"] != nil || rows[0]["versionNo"] != step.number {
			t.Fatalf("%s: expected %s with %d deliveries, got %d", step.name, step.outcome, step.total, total)
		}
	}
	var selected, versions int
	if err := db.QueryRowContext(ctx, `SELECT v.no,f.last_version_no FROM approval_flows f JOIN approval_flow_versions v ON v.id=f.current_version_id WHERE f.key='leave'`).Scan(&selected, &versions); err != nil || selected != 1 || versions != 2 {
		t.Fatalf("startup changed the current selection: %d/%d, %v", selected, versions, err)
	}
	execute(t, db, `UPDATE approval_flow_versions SET env=? WHERE key='leave' AND no=1`, `{"nodes":{"lead":{"users":["assigned"]},"removed":{"users":["other"]}}}`)
	if err := os.WriteFile(filepath.Join(root, "flows/leave/approval.json"), []byte(`{"name":"Retained"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.importDirectory(ctx, filepath.Join(root, "flows/leave")); err != nil {
		t.Fatal(err)
	}
	retained, err := findVersion(ctx, s.db(), "key=? AND no=?", "leave", 3)
	if err != nil {
		t.Fatal(err)
	}
	if retained.NeedsPeople || jsonText(retained.Env) != `{"nodes":{"lead":{"users":["assigned"]}}}` {
		t.Fatal("active people were lost or obsolete assignments inherited")
	}
}

func TestApprovalLifecycle(t *testing.T) {
	ctx := t.Context()
	db, cfg := approvalTestDB(t)
	at := now()
	for _, who := range []string{"owner-approval-test", "lead-approval-test", "other-approval-test"} {
		execute(t, db, `INSERT INTO "user" (id,name,email,username,created_at,updated_at) VALUES (?,?,?,?,?,?)`, who, who, who+"@example.test", who, at, at)
	}
	execute(t, db, `INSERT INTO authorization_permission_sets (id,key,grants,created_at,updated_at) VALUES (?,'root','[]',?,?) ON CONFLICT (key) DO NOTHING`, "approval-test-root-set", at, at)
	execute(t, db, `INSERT INTO authorization_permission_set_assignments (id,subject_type,subject_id,permission_set_key,created_at,updated_at) VALUES (?,'user',?,'root',?,?)`, "approval-test-root", "owner-approval-test", at, at)
	execute(t, db, `INSERT INTO authorization_permission_sets (id,key,grants,created_at,updated_at) VALUES (?,?,?,?,?)`, "approval-test-audit", "approval-test-audit", `[{"resource":{"type":"approvalFlows","id":"approvalFlows.documents"},"actions":[{"action":"view"}]}]`, at, at)
	businessID := "integer PRIMARY KEY AUTOINCREMENT"
	var schemaTime any = at.UnixMilli()
	if database.IsPostgres(db) {
		businessID, schemaTime = "bigserial PRIMARY KEY", at
	} else if database.IsMySQL(db) {
		businessID, schemaTime = "bigint PRIMARY KEY AUTO_INCREMENT", at
	}
	execute(t, db, `CREATE TABLE receipt_files (id varchar(36) PRIMARY KEY, disk text NOT NULL, "key" text NOT NULL, filename text NOT NULL, ext text NOT NULL, mime_type text NOT NULL, size bigint NOT NULL, created_at text NOT NULL, updated_at text NOT NULL)`)
	execute(t, db, `CREATE TABLE leave_ledger (id `+businessID+`, notes text NOT NULL, hours integer NOT NULL DEFAULT 0, parent_id integer, receipt_id varchar(36))`)
	execute(t, db, `INSERT INTO leave_ledger (notes,parent_id) VALUES ('approved policy',7)`)
	execute(t, db, `INSERT INTO __nocobase_collection_metadata (name,document,revision,created_at,updated_at) VALUES ('receiptFiles',?,1,?,?)`, `{"version":1,"name":"receiptFiles","fields":{"id":{"type":"uuid"},"disk":{"type":"text"},"key":{"type":"text"},"filename":{"type":"text"},"ext":{"type":"text"},"mimeType":{"type":"text"},"size":{"type":"bigInt"},"createdAt":{"type":"text"},"updatedAt":{"type":"text"}}}`, schemaTime, schemaTime)
	execute(t, db, `INSERT INTO __nocobase_collection_metadata (name,document,revision,created_at,updated_at) VALUES ('leaveLedger',?,1,?,?)`, `{"version":1,"name":"leaveLedger","fields":{"id":{"type":"bigInt"},"notes":{"type":"text"},"hours":{"type":"integer"},"parentId":{"type":"integer"},"receiptId":{"type":"uuid"}},"relations":{"receipt":{"type":"belongsTo","target":"receiptFiles","foreignKey":"receiptId","targetKey":"id"}}}`, schemaTime, schemaTime)
	credential := `{"$v":"2","grants":[{"resource":{"type":"approvalFlows","id":"approvalFlows.documents"},"actions":[{"action":"view"}]}]}`
	execute(t, db, `INSERT INTO apikey (id,key,reference_id,permissions,created_at,updated_at) VALUES (?,?,?,?,?,?)`, "approval-migration-key", "migration-fixture", "owner-approval-test", credential, at, at)
	runner, err := migration.New(db, migration.Options{Migrations: Migrations()})
	if err != nil {
		t.Fatal(err)
	}
	result, err := runner.Latest(ctx)
	if err != nil || len(result.Executed) != 5 {
		t.Fatalf("approval migrations: %+v, %v", result, err)
	}
	var migrated string
	store := approvalRuntimeConn(db, database.IsMySQL(db))
	if err := store.QueryRowContext(ctx, `SELECT CAST(grants AS text) FROM authorization_permission_sets WHERE id='approval-test-audit'`).Scan(&migrated); err != nil || !strings.Contains(migrated, "settings.approvals") {
		t.Fatalf("migrated grants: %s %v", migrated, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT permissions FROM apikey WHERE id='approval-migration-key'`).Scan(&migrated); err != nil || !strings.Contains(migrated, `"type":"resource"`) || strings.Contains(migrated, "settings.approvals") {
		t.Fatalf("credential migration changed the allowed surfaces: %s %v", migrated, err)
	}
	dir := filepath.Join(cfg.Paths.Root, "approvals", "leave")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for name, source := range map[string]string{
		"approval.json":    `{"name":"Annual leave","title":"{{reason}}","summary":["days"]}`,
		"model.json":       `{"fields":[{"name":"reason","type":"string"},{"name":"days","type":"integer"},{"name":"attachment","type":"belongsTo","target":"files"},{"name":"decision","type":"string"},{"name":"owner","type":"belongsTo","target":"users"},{"name":"hours","type":"integer"},{"name":"ledger","type":"belongsTo","target":"leaveLedger","targetKey":"id","snapshot":[{"name":"notes","type":"text"}]},{"name":"batch","type":"hasMany","target":"leaveLedger","targetKey":"id","filter":{"parentId":{"$eq":"{{values.days}}"}},"snapshot":[{"name":"notes","type":"text"},{"name":"parentId","type":"integer"}]}]}`,
		"flow.json":        `{"start":{"allUsers":true},"nodes":[{"key":"split","type":"branch","branches":[{"key":"long","when":"values.days > 2","nodes":[{"key":"lead","type":"approve","name":"Lead","assignee":{"type":"env"},"actions":{"return":["applicant"]}}]},{"key":"short","else":true,"nodes":[]}]},{"key":"copy","type":"cc","to":[{"type":"applicant"}]}]}`,
		"env.json":         `{"nodes":{"lead":{"users":["lead-approval-test"]}}}`,
		"permissions.json": `{"fields":{"reason":{"start":"req","lead":"read","resubmit":"req","copy":"read"},"days":{"start":"edit","lead":"read","resubmit":"edit"},"decision":{"lead":"req"},"attachment":{"start":"edit","lead":"read"},"owner":{"start":"edit","lead":"read"},"hours":{"start":"read","lead":"read","resubmit":"read"},"ledger":{"start":"edit"},"batch":{"start":"edit"}}}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(source), 0644); err != nil {
			t.Fatal(err)
		}
	}
	hooks := filepath.Join(dir, "hooks")
	if err := os.MkdirAll(hooks, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooks, "beforeStart.ts"), []byte(`
import {defineHook, round} from '@nocobase/app-plugin-approvals/hooks';
export default defineHook({ id: 'compute-hours', title: 'Compute hours', kind: 'compute', description: 'Convert days to working hours', async run(ctx) {
  if (ctx.values.days > 40) return ctx.reject({field: 'days', message: 'Request fewer days'});
  const policy = await ctx.db.repository('leaveLedger').findOne({filter:{id:1}, fields:['notes']});
  if (policy.notes !== 'approved policy') throw Error('policy was not loaded from the reviewed collection');
  return {set: {hours: await Promise.resolve(round((ctx.values.days ?? 0) * 8))}};
}});`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooks, "afterStart.ts"), []byte(`
import {defineHook} from '@nocobase/app-plugin-approvals/hooks';
export default defineHook({ id: 'retain-hours', title: 'Retain hours', kind: 'write', description: 'Record the submitted leave', async run(ctx) {
  const changes = await ctx.db.repository('leaveLedger').updateMany({filter:{id:1},values:{hours:{increment:1}}});
  if (changes.updatedCount !== 1) throw Error('expected one policy record');
  await ctx.db.connection('payroll').outbox('ledger').createOne({values:{reason:ctx.values.reason}});
  await ctx.enqueue('updatePayroll', {reason:ctx.values.reason}, {optional:true});
  if (ctx.values.batch) {
    await ctx.writeBack(ctx.values.batch, {to:'leaveLedger', parentKey:'parentId'});
  } else if (ctx.values.ledger) {
    if (ctx.values.days === 10) await ctx.db.repository('leaveLedger').updateMany({filter:{id:ctx.values.ledger.id},values:{notes:'concurrent edit'}});
    await ctx.writeBack(ctx.values, {to:'leaveLedger', existing:'ledger', columns:{reason:'notes'}});
  } else {
    await ctx.writeBack(ctx.values, {to:'leaveLedger', columns:{reason:'notes',attachment:'receipt'}});
  }
  if (ctx.values.days === 11) await ctx.db.repository('approvalFlowDocuments').deleteMany({filter:{id:ctx.document.id}});
}});`), 0644); err != nil {
		t.Fatal(err)
	}
	steps := filepath.Join(dir, "steps")
	if err := os.MkdirAll(steps, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(steps, "lead.tsx"), []byte(`export default () => <p>Leader workflow form</p>`), 0644); err != nil {
		t.Fatal(err)
	}
	manifestDir := filepath.Join(cfg.Paths.Root, "client", "runtime-modules")
	if err := os.MkdirAll(manifestDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(manifestDir, "manifest.json"), []byte(`{"version":1,"modules":{"react/jsx-runtime":{"shim":"shared/jsx.js","exports":["jsx","jsxs"]}},"theme":null,"types":"types/index.d.ts"}`), 0644); err != nil {
		t.Fatal(err)
	}
	compiler := runtimemodules.New(runtimemodules.Options{Manifest: runtimemodules.DirectoryManifestSource(manifestDir)})
	t.Cleanup(compiler.Close)
	registry := notification.NewRegistry()
	for _, kind := range NoticeKinds() {
		if err := registry.RegisterKind(kind); err != nil {
			t.Fatal(err)
		}
	}
	notices := notification.New(db, registry, inapp.NewStore(db, nil), notification.Options{})
	mux := http.NewServeMux()
	h := &host.Host{DB: db, Config: cfg, Authz: authorization.New(db), Principal: func(r *http.Request) (authorization.Principal, error) {
		return authorization.Principal{Type: "user", ID: r.Header.Get("X-Approval-Test-User")}, nil
	}}
	if err := RegisterWithHookServices(mux, h, compiler, fixtureApprovalOutbox{mysql: database.IsMySQL(db)}, notices); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Authz.Resolve(ctx, authorization.Principal{Type: "user", ID: "owner-approval-test"}); err != nil {
		t.Fatal(err)
	}
	call := func(who, method, path string, payload any, status int) object {
		t.Helper()
		request := httptest.NewRequest(method, "/api/approvalFlows"+path, strings.NewReader(jsonText(payload)))
		request.Header.Set("X-Approval-Test-User", who+"-approval-test")
		request.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, request)
		if w.Code != status {
			t.Fatalf("%s %s => %d want %d: %s", method, path, w.Code, status, w.Body.String())
		}
		if status == 204 {
			return nil
		}
		var data object
		if err := json.Unmarshal(w.Body.Bytes(), &data); err != nil {
			t.Fatal(err)
		}
		return data
	}
	data := func(who, method, path string, payload any, status int) object {
		return asObject(call(who, method, path, payload, status)["data"])
	}
	data("owner", "POST", "/leave/versions/1/enable", object{"revision": 0}, 200)
	form := data("owner", "GET", "/leave/startForm", nil, 200)
	if form["draftAllowed"] != true {
		t.Fatalf("default draft permission: %v", form)
	}
	preview := call("owner", "POST", "/leave/previewPath", object{"values": object{"reason": "Trip", "days": 3}}, 200)
	if path := asList(preview["data"]); len(path) != 2 || asObject(path[0])["nodeKey"] != "lead" {
		t.Fatalf("branch preview: %v", preview)
	}
	var multipartBody bytes.Buffer
	multipartWriter := multipart.NewWriter(&multipartBody)
	part, err := multipartWriter.CreateFormFile("file", "receipt.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("approval evidence")); err != nil {
		t.Fatal(err)
	}
	if err := multipartWriter.Close(); err != nil {
		t.Fatal(err)
	}
	upload := httptest.NewRequest("POST", "/api/approvalFlows/attachments?approvalKey=leave", &multipartBody)
	upload.Header.Set("Content-Type", multipartWriter.FormDataContentType())
	upload.Header.Set("X-Approval-Test-User", "owner-approval-test")
	fileResult := httptest.NewRecorder()
	mux.ServeHTTP(fileResult, upload)
	if fileResult.Code != 201 {
		t.Fatalf("upload: %d %s", fileResult.Code, fileResult.Body.String())
	}
	var uploaded struct{ Data object }
	if err := json.Unmarshal(fileResult.Body.Bytes(), &uploaded); err != nil {
		t.Fatal(err)
	}
	related := call("owner", "GET", "/leave/relationOptions?field=owner&q=lead-approval-test", nil, 200)
	if records := asList(related["data"]); len(records) != 1 || asObject(records[0])["id"] != "lead-approval-test" {
		t.Fatalf("person picker: %v", related)
	}
	unsafe := call("owner", "POST", "/leave/documents", object{"requestId": "blocked-hook-test", "versionId": form["versionId"], "revision": form["revision"], "submit": true, "values": object{"reason": "Blocked", "days": 11}}, 400)
	if asObject(unsafe["error"])["reason"] != "HOOK_FAILED" {
		t.Fatalf("a post-hook accessed an internal collection: %v", unsafe)
	}
	var applied int
	if err := db.QueryRowContext(ctx, `SELECT hours FROM leave_ledger WHERE id=1`).Scan(&applied); err != nil || applied != 0 {
		t.Fatalf("hook error did not roll back the business mutation: %d %v", applied, err)
	}
	stale := call("owner", "POST", "/leave/documents", object{"requestId": "stale-business-write", "versionId": form["versionId"], "revision": form["revision"], "submit": true, "values": object{"reason": "Updated", "days": 10, "ledger": object{"id": "1"}}}, 409)
	if asObject(stale["error"])["reason"] != "DOCUMENT_CHANGED" {
		t.Fatalf("stale write-back response: %v", stale)
	}
	create := object{"requestId": "create-approval-test", "versionId": form["versionId"], "revision": form["revision"], "submit": true, "values": object{"reason": "Trip", "days": 3, "attachment": uploaded.Data, "owner": object{"id": "lead-approval-test", "nickname": "Forged name"}}}
	doc := data("owner", "POST", "/leave/documents", create, 201)
	docURL := "/documents/" + asString(doc["id"])
	if doc["status"] != "running" {
		t.Fatalf("running document: %v", doc)
	}
	written := asList(doc["writeBackResults"])
	if len(written) != 1 || asObject(written[0])["path"] != "values.reason" || asObject(written[0])["collection"] != "leaveLedger" {
		t.Fatalf("document write-back results: %v", written)
	}
	if got := asObject(asObject(doc["values"])["owner"])["nickname"]; got != "lead-approval-test" {
		t.Fatalf("relation snapshot accepted submitted display name: %v", got)
	}
	if got := asObject(doc["values"])["hours"]; got != float64(24) {
		t.Fatalf("beforeStart hook did not persist its computed value: %v", got)
	}
	if replay := data("owner", "POST", "/leave/documents", create, 201); replay["id"] != doc["id"] {
		t.Fatalf("idempotent create returned %v", replay)
	}
	var writes, policyUses int
	for _, note := range []string{"queued external write", "queued function"} {
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM leave_ledger WHERE notes=?`, note).Scan(&writes); err != nil || writes != 1 {
			t.Fatalf("%q did not roll back or was replayed: %d %v", note, writes, err)
		}
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM leave_ledger l JOIN receipt_files f ON f.id=l.receipt_id WHERE l.notes='Trip' AND l.hours=24 AND f.filename='receipt.txt'`).Scan(&writes); err != nil || writes != 1 {
		t.Fatalf("writeBack count %d, error %v", writes, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT hours FROM leave_ledger WHERE id=1`).Scan(&policyUses); err != nil || policyUses != 1 {
		t.Fatalf("post-hook update after replay %d, error %v", policyUses, err)
	}
	call("other", "GET", docURL, nil, 403)
	downloadReq := httptest.NewRequest("GET", "/api/approvalFlows"+docURL+"/files/"+asString(uploaded.Data["fileId"]), nil)
	downloadReq.Header.Set("X-Approval-Test-User", "lead-approval-test")
	download := httptest.NewRecorder()
	mux.ServeHTTP(download, downloadReq)
	if download.Code != 200 || download.Body.String() != "approval evidence" {
		t.Fatalf("download: %d %s", download.Code, download.Body.String())
	}
	lead := data("lead", "GET", docURL, nil, 200)
	leadTasks := asList(lead["myTasks"])
	if len(leadTasks) != 1 {
		t.Fatalf("lead task: %v", lead)
	}
	moduleURL := asString(asObject(lead["ui"])["js"])
	if moduleURL == "" {
		t.Fatalf("lead page module is missing: %v", lead)
	}
	for _, tc := range []struct {
		who    string
		status int
	}{{"lead", 200}, {"other", 404}} {
		request := httptest.NewRequest("GET", moduleURL, nil)
		request.Header.Set("X-Approval-Test-User", tc.who+"-approval-test")
		result := httptest.NewRecorder()
		mux.ServeHTTP(result, request)
		if result.Code != tc.status || tc.status == 200 && !strings.Contains(result.Body.String(), "Leader workflow form") {
			t.Fatalf("%s gets module status %d, expected %d: %s", tc.who, result.Code, tc.status, result.Body.String())
		}
	}
	var deliveries int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM notification_dispatches WHERE kind='approvalFlows.todo' AND source_reference_id=?`, doc["id"]).Scan(&deliveries); err != nil || deliveries != 1 {
		t.Fatalf("task notification count %d, error %v", deliveries, err)
	}
	taskURL := "/tasks/" + asString(asObject(leadTasks[0])["id"])
	decide := object{"requestId": "return-approval-test", "revision": asObject(lead["run"])["revision"], "target": "applicant", "comment": "Please shorten"}
	res := data("lead", "POST", taskURL+"/return", decide, 200)
	returned := asObject(res["document"])
	if returned["status"] != "returned" {
		t.Fatalf("return outcome: %v", returned)
	}
	returnRun := asObject(returned["run"])
	final := data("owner", "POST", docURL+"/resubmit", object{"requestId": "resubmit-approval-test", "runId": returnRun["id"], "revision": returnRun["revision"], "values": object{"days": 1}}, 200)
	if final["status"] != "approved" || asObject(final["run"])["seq"] != float64(2) {
		t.Fatalf("resubmission did not follow the new branch: %v", final)
	}
	counts := data("owner", "GET", "/tasks/counts", nil, 200)
	if counts["ccUnread"] != float64(1) {
		t.Fatalf("copy counts: %v", counts)
	}
	copies := asList(final["myCopies"])
	if len(copies) != 1 {
		t.Fatalf("copies: %v", final)
	}
	data("owner", "POST", "/tasks/"+asString(asObject(copies[0])["taskId"])+"/markRead", object{"requestId": "read-approval-test"}, 200)
	if counts := data("owner", "GET", "/tasks/counts", nil, 200); counts["ccUnread"] != float64(0) {
		t.Fatalf("copy counts after reading: %v", counts)
	}
	firstEvents := call("owner", "GET", docURL+"/events?pageSize=2", nil, 200)
	pageToken := asString(asObject(firstEvents["meta"])["nextPageToken"])
	if pageToken == "" || len(asList(firstEvents["data"])) != 2 {
		t.Fatalf("print timeline first page: %v", firstEvents)
	}
	moreEvents := call("owner", "GET", docURL+"/events?pageSize=2&pageToken="+pageToken, nil, 200)
	if len(asList(moreEvents["data"])) != 2 {
		t.Fatalf("print timeline second page: %v", moreEvents)
	}
	batch := data("owner", "POST", "/leave/documents", object{"requestId": "batch-business-write", "versionId": form["versionId"], "revision": form["revision"], "submit": true, "values": object{"reason": "Batch", "days": 7, "batch": []object{{"notes": "New detail"}, {"id": "1", "__removed": true}}}}, 201)
	batchResults := asList(batch["writeBackResults"])
	if len(batchResults) != 1 || asObject(batchResults[0])["path"] != "values.batch.0" {
		t.Fatalf("detail write-back results: %v", batchResults)
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM leave_ledger WHERE (notes='New detail' AND parent_id=7) OR (id=1 AND parent_id IS NULL)`).Scan(&writes); err != nil || writes != 2 {
		t.Fatalf("detail write-back did not create and unlink both records: %d %v", writes, err)
	}
	updated := data("owner", "POST", "/leave/documents", object{"requestId": "update-business-write", "versionId": form["versionId"], "revision": form["revision"], "submit": true, "values": object{"reason": "Updated policy", "days": 1, "ledger": object{"id": "1"}}}, 201)
	var notes string
	if err := db.QueryRowContext(ctx, `SELECT notes FROM leave_ledger WHERE id=1`).Scan(&notes); err != nil || notes != "Updated policy" || len(asList(updated["writeBackResults"])) != 0 {
		t.Fatalf("existing-snapshot write-back: notes %q, results %v, error %v", notes, updated["writeBackResults"], err)
	}
	if result, err := runner.Rollback(ctx, false); err != nil || len(result.RolledBack) != 5 {
		t.Fatalf("approval rollback: %+v %v", result, err)
	}
	if err := store.QueryRowContext(ctx, `SELECT CAST(grants AS text) FROM authorization_permission_sets WHERE id='approval-test-audit'`).Scan(&migrated); err != nil || strings.Contains(migrated, "settings.approvals") {
		t.Fatalf("restored grants: %s %v", migrated, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT permissions FROM apikey WHERE id='approval-migration-key'`).Scan(&migrated); err != nil || migrated != credential {
		t.Fatalf("restored credential data: %s %v", migrated, err)
	}
}
