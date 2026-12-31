package demomode

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/migration"
)

func TestOracleDemoMode(t *testing.T) {
	root := os.Getenv("NOCOBASE_TEST_ORACLE_EXTRAS_ROOT")
	if root == "" {
		t.Skip("requires an isolated stock Oracle fixture")
	}
	cfg, err := config.Load(config.Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s.enabled = true
	manager, err := database.NewGuardedManager(cfg.Database, t.TempDir(), s.CheckSQL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	ctx := t.Context()
	db, err := manager.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	runner, err := migration.New(db, migration.Options{Migrations: Migrations(), OnChecksumMismatch: migration.Error})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		for _, query := range []string{
			`DELETE FROM "authorization_permission_set_assignments" WHERE "subject_id" IN (SELECT "id" FROM "user" WHERE "email" = 'oracle.demo@example.invalid')`,
			`DELETE FROM "session" WHERE "user_id" IN (SELECT "id" FROM "user" WHERE "email" = 'oracle.demo@example.invalid')`,
			`DELETE FROM "account" WHERE "user_id" IN (SELECT "id" FROM "user" WHERE "email" = 'oracle.demo@example.invalid')`,
			`DELETE FROM "user" WHERE "email" = 'oracle.demo@example.invalid'`,
			`DELETE FROM "authorization_permission_sets" WHERE "key" = 'oracle-demo-fixture'`,
		} {
			if _, err := db.ExecContext(ctx, query); err != nil {
				t.Error(err)
			}
		}
		if _, err := runner.Rollback(ctx, false); err != nil {
			t.Error(err)
		}
	})
	if result, err := runner.Latest(ctx); err != nil || len(result.Executed) != 2 {
		t.Fatalf("demo migrations: %+v, %v", result, err)
	}
	for range 2 {
		if err := s.Probe(ctx, manager); err != nil {
			t.Fatal(err)
		}
	}
	var rootID string
	if err := db.QueryRowContext(ctx, `SELECT "subject_id" FROM "authorization_permission_set_assignments" WHERE "subject_type"='user' AND "permission_set_key"='root' FETCH FIRST 1 ROW ONLY`).Scan(&rootID); err != nil {
		t.Fatal(err)
	}
	acl := authorization.New(db)
	principal := func(*http.Request) (authorization.Principal, error) {
		return authorization.Principal{Type: authorization.UserPrincipal, ID: rootID}, nil
	}
	h := &host.Host{DB: db, Authz: acl, Principal: principal, Permissions: func(r *http.Request) (*authorization.Permissions, error) {
		actor, err := principal(r)
		if err != nil {
			return nil, err
		}
		return acl.Resolve(r.Context(), actor)
	}}
	s.quickSignIn = true
	s.PasswordSession = func(*http.Request) bool { return true }
	s.IssueVisitorSession = func(http.ResponseWriter, *http.Request, string) (bool, error) {
		t.Error("listing visitor accounts must not issue a session")
		return false, nil
	}
	mux := http.NewServeMux()
	if err := s.Register(mux, h); err != nil {
		t.Fatal(err)
	}
	app := apierror.ServeMux(mux)
	call := func(method, path, body string, status int, want string) {
		t.Helper()
		w := httptest.NewRecorder()
		app.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		if w.Code != status || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("%s %s: HTTP %d %s", method, path, w.Code, w.Body)
		}
	}
	const configuration = "/api/demoMode/configuration"
	call("GET", configuration, "", 200, `"canManage":true`)
	const chat = `{"expectedRevision":0,"value":{"enabled":false,"tools":{}}}`
	call("PUT", configuration+"/chat", chat, 200, `"revision":1`)
	call("PUT", configuration+"/chat", chat, 409, "DEMO_CONFIGURATION_CONFLICT")
	if err := s.RegisterDataset(Dataset{
		ID: "oracle-extras", Languages: []string{"en-US"},
		Generate: func(ctx context.Context, op *DatasetOperation) error {
			if err := op.CreatePermissionSet(ctx, "oracle-demo-fixture", "Demo fixture", nil); err != nil {
				return err
			}
			if _, err := op.CreateAccount(ctx, AccountSpec{Username: "oracle.demo", Name: "Oracle Demo", Email: "oracle.demo@example.invalid", PermissionSets: []string{"oracle-demo-fixture"}}); err != nil {
				return err
			}
			return op.SetData(ctx, map[string]any{"loaded": true})
		},
		Clear: func(ctx context.Context, op *DatasetOperation) error { return op.Progress(ctx, 1) },
	}); err != nil {
		t.Fatal(err)
	}
	for _, operation := range []string{"import", "reset", "clear"} {
		if err := s.RunDataset(ctx, operation, "fixture-actor", "en-US"); err != nil {
			t.Fatalf("%s dataset: %v", operation, err)
		}
		status, err := s.datasetStatus(ctx, false)
		if err != nil || status["present"] != (operation != "clear") {
			t.Fatalf("%s dataset status: %+v, %v", operation, status, err)
		}
		if operation == "import" {
			call("GET", "/api/demoMode/accounts", "", 200, `"username":"oracle.demo"`)
		}
	}
	stamp := s.datasetTimestamp(time.Now())
	if _, err := db.ExecContext(ctx, `INSERT INTO "demo_mode_daily_resets" ("day","token","state","attempt","started_at","updated_at") VALUES ('2026-12-28','test','running',1,?,?)`, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if err := s.finishDaily(ctx, "2026-12-28", "test", 1, nil); err != nil {
		t.Fatal(err)
	}
	if p, err := s.readPolicy(ctx); err != nil || p.Chat.Enabled || p.LastDay.String != "2026-12-28" {
		t.Fatalf("persisted configuration: %+v, %v", p, err)
	}
	guarded := context.WithValue(ctx, requestKey{}, &requestState{owner: s, allowed: map[string]bool{"session": true}})
	for _, query := range []string{`DELETE FROM "user" WHERE 1=0`, `DELETE FROM session WHERE 1=0`, `DELETE FROM OTHER."session" WHERE 1=0`} {
		if _, err := db.ExecContext(guarded, query); !errors.Is(err, errReadOnly) {
			t.Fatalf("unexpected guard result for %q: %v", query, err)
		}
	}
	if _, err := db.ExecContext(guarded, `DELETE FROM "session" WHERE 1=0`); err != nil {
		t.Fatal(err)
	}
}
