package demomode

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/authentication"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/caching"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/stockdb"
	"nocobase.local/server/internal/stockmysql"
	"nocobase.local/server/internal/stockpg"
	"nocobase.local/server/internal/users"
)

func TestDemoDeploymentActivation(t *testing.T) {
	root := t.TempDir()
	cfgPath := filepath.Join(root, "config.json")
	manifest := filepath.Join(root, "dist", "foundation-plugins.json")
	if err := os.MkdirAll(filepath.Dir(manifest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(`{"demoMode":{"enabled":false,"allowCollections":["exampleCollection"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	load := func(env map[string]string) config.Config {
		t.Helper()
		cfg, err := config.Load(config.Options{Root: root, BaseEnv: env})
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	construct := func(cfg config.Config) *Service {
		t.Helper()
		s, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	env := map[string]string{"NOCOBASE_DEMO_MODE": "on", "NOCOBASE_DEMO_WRITABLE_COLLECTIONS": " SessionNotes,SessionNotes, verification "}
	if cfg := load(env); cfg.HasPlugin(PackageName) {
		t.Fatal("an environment flag must not install the plugin")
	}
	if err := os.WriteFile(manifest, []byte(`{"plugins":[{"packageName":"@nocobase/app-plugin-demo-mode","server":true}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg := load(map[string]string{}); !cfg.HasPlugin(PackageName) || construct(cfg).Enabled() {
		t.Fatal("installation alone must not switch Demo Mode on")
	}
	if s := construct(load(env)); !s.Enabled() || !reflect.DeepEqual(s.fixed, []string{"session", "verification", "SessionNotes"}) {
		t.Fatalf("wrong deployment environment precedence: %+v", s.fixed)
	}
	env["NOCOBASE_DEMO_WRITABLE_COLLECTIONS"] = ""
	if s := construct(load(env)); !s.Enabled() || !reflect.DeepEqual(s.fixed, []string{"session", "verification"}) {
		t.Fatalf("an empty list did not clear deployment exceptions: %+v", s.fixed)
	}
	if err := os.WriteFile(cfgPath, []byte(`{"demoMode":{"enabled":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !construct(load(map[string]string{})).Enabled() || construct(load(map[string]string{"NOCOBASE_DEMO_MODE": "off"})).Enabled() {
		t.Fatal("file enablement or environment disablement was ignored")
	}
}

func TestDemoGrantCatalogue(t *testing.T) {
	for _, name := range []string{"disabled", "enabled"} {
		t.Run(name, func(t *testing.T) {
			s := &Service{enabled: name == "enabled"}
			authz := authorization.New(nil)
			h := &host.Host{Authz: authz, Permissions: func(*http.Request) (*authorization.Permissions, error) {
				return nil, errors.New("permissions should only be resolved for a request")
			}}
			if err := s.Register(http.NewServeMux(), h); err != nil {
				t.Fatal(err)
			}
			for _, want := range []struct{ resource, action, title, risk string }{
				{configurationResource, "read", "read", ""},
				{configurationResource, "manage", "configure", "sensitive"},
				{dataResource, "read", "read", ""},
				{dataResource, "manage", "manage", "high"},
			} {
				check := authorization.ActionAccess(want.resource, want.action)
				options, exists := authz.LookupAction(check)
				if exists != s.Enabled() {
					t.Fatalf("catalogue presence for %v is %t", check, exists)
				}
				if !exists {
					continue
				}
				if options.Surface != "settings" || options.Title.Key != "authorization."+want.title || options.DisplayRisk() != want.risk {
					t.Errorf("unexpected catalogue metadata for %v: %+v", check, options)
				}
				if want.action == "manage" && !reflect.DeepEqual(options.Requires, []string{"read"}) {
					t.Errorf("unexpected prerequisites for %v: %v", check, options.Requires)
				}
			}
		})
	}
}

func TestDemoWritePolicies(t *testing.T) {
	for _, dialect := range []string{"sqlite", "postgres", "mysql"} {
		t.Run(dialect, func(t *testing.T) {
			testWritePolicies(t, dialect)
		})
	}
}

func testWritePolicies(t *testing.T, dialect string) {
	cfg := config.Database{Name: "main", Dialect: dialect, Filename: "demo.sqlite"}
	if dialect == "postgres" {
		cfg.Database = os.Getenv("NOCOBASE_DEMO_TEST_PG_DB")
		if cfg.Database == "" {
			t.Skip("requires an isolated PostgreSQL fixture database")
		}
		cfg.Host = os.Getenv("NOCOBASE_DEMO_TEST_PG_HOST")
		cfg.Username = os.Getenv("NOCOBASE_DEMO_TEST_PG_USER")
	}
	if dialect == "mysql" {
		path := os.Getenv("NOCOBASE_AUTH_DEMO_MYSQL_DSN_FILE")
		if path == "" {
			t.Skip("requires an isolated MySQL or MariaDB fixture DSN file")
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		dsn, err := mysql.ParseDSN(strings.TrimSpace(string(raw)))
		if err != nil || dsn.Net != "unix" || dsn.DBName != "nb_msettings" {
			t.Fatal("requires a local Unix socket DSN for the nb_msettings fixture")
		}
		cfg.Connections = map[string]map[string]any{"main": {
			"dialect": "mysql", "socketPath": dsn.Addr, "username": dsn.User, "password": dsn.Passwd, "database": dsn.DBName,
		}}
	}
	s, err := New(config.Config{Database: cfg})
	if err != nil || s.Enabled() {
		t.Fatal("the registered plugin must default off", err)
	}
	s.enabled = true
	s.fixed = append(s.fixed, "demoWritable")
	manager, err := database.NewGuardedManager(cfg, t.TempDir(), s.CheckSQL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	ctx := t.Context()
	db, err := manager.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	exec := func(query string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatal(query, err)
		}
	}
	if dialect == "sqlite" {
		if _, err := stockdb.Install(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	if dialect == "postgres" {
		if _, err := stockpg.Install(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	if dialect == "mysql" {
		if _, err := stockmysql.Install(ctx, db); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			fixtureUsers := `SELECT id FROM "user" WHERE id IN ('demo-test-admin','demo-test-visitor') OR username='demo.lifecycler'`
			for _, query := range []string{
				`DELETE FROM session WHERE user_id IN (` + fixtureUsers + `)`,
				`DELETE FROM authorization_permission_set_assignments WHERE subject_type='user' AND subject_id IN (` + fixtureUsers + `)`,
				`DELETE FROM account WHERE user_id IN (` + fixtureUsers + `)`,
				`DELETE FROM "user" WHERE id IN ('demo-test-admin','demo-test-visitor') OR username='demo.lifecycler'`,
				`DELETE FROM authorization_permission_sets WHERE id='demo-test-root' OR "key"='demo-test-lifecycle'`,
				`DELETE FROM __nocobase_collection_metadata WHERE name IN ('demoWritable','demoForbidden')`,
				`DROP TABLE IF EXISTS demo_writable,demo_forbidden`,
			} {
				if _, err := db.ExecContext(ctx, query); err != nil {
					t.Error(err)
				}
			}
		})
	}
	exec(`CREATE TABLE demo_writable (id varchar(64) PRIMARY KEY)`)
	exec(`CREATE TABLE demo_forbidden (id varchar(64) PRIMARY KEY)`)
	for _, name := range []string{"demoWritable", "demoForbidden"} {
		if _, err := db.ExecContext(ctx, `INSERT INTO __nocobase_collection_metadata (name, document, revision, created_at, updated_at) VALUES (?, ?, 1, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`, name, `{"version":1,"name":"`+name+`","fields":{"id":{"type":"string"}}}`); err != nil {
			t.Fatal(err)
		}
	}
	runner, err := migration.New(db, migration.Options{Migrations: Migrations()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Latest(ctx); err != nil {
		t.Fatal(err)
	}
	if dialect == "mysql" {
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			result, err := runner.Rollback(ctx, false)
			if err != nil || len(result.RolledBack) != len(Migrations()) {
				t.Fatalf("rollback demo migrations: %v, %v", result.RolledBack, err)
			}
		})
		if result, err := runner.Latest(ctx); err != nil || len(result.Executed) != 0 {
			t.Fatalf("repeat demo migrations: %v, %v", result.Executed, err)
		}
	}
	if err := s.Probe(ctx, manager); err != nil {
		t.Fatal(err)
	}
	stmt, err := db.PrepareContext(ctx, `INSERT INTO demo_forbidden (id) VALUES (?)`)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	var ended context.Context
	mux := http.NewServeMux()
	mux.HandleFunc("GET /hidden-write", func(w http.ResponseWriter, r *http.Request) {
		ended = r.Context()
		_, err := db.ExecContext(r.Context(), `INSERT INTO demo_forbidden VALUES ('blocked')`)
		if !errors.Is(err, errReadOnly) {
			t.Errorf("write was not refused by the guard: %v", err)
		}
		w.Header().Set("Content-Length", "6")
		w.Header().Set("Server-Timing", "route;dur=1")
		http.Error(w, "opaque", 500)
	})
	mux.HandleFunc("GET /best-effort", func(w http.ResponseWriter, r *http.Request) {
		var unused string
		if err := stmt.QueryRowContext(r.Context(), "prepared").Scan(&unused); !errors.Is(err, errReadOnly) {
			t.Errorf("prepared statement escaped guard: %v", err)
		}
		w.WriteHeader(204)
	})
	mux.HandleFunc("POST /allowed", func(w http.ResponseWriter, r *http.Request) {
		tx, err := db.BeginTx(r.Context(), nil)
		if err != nil {
			t.Error(err)
			w.WriteHeader(500)
			return
		}
		defer tx.Rollback()
		_, err = tx.ExecContext(r.Context(), `INSERT INTO demo_writable VALUES (?)`, "allowed")
		if err == nil {
			err = tx.Commit()
		}
		if err != nil {
			t.Error(err)
			w.WriteHeader(500)
			return
		}
		w.WriteHeader(204)
	})
	mux.HandleFunc("POST /api/users/{id}/revokeSessions", func(w http.ResponseWriter, r *http.Request) {
		_, err := db.ExecContext(r.Context(), `DELETE FROM session WHERE id = 'other-user'`)
		if !errors.Is(err, errReadOnly) {
			t.Errorf("shared session write escaped guard: %v", err)
		}
		w.WriteHeader(500)
	})
	mux.HandleFunc("GET /api/auth/list-sessions", func(http.ResponseWriter, *http.Request) {
		t.Error("session listing must never run")
	})
	exec(`INSERT INTO "user" (id,name,email,created_at,updated_at) VALUES ('demo-test-admin','Demo Admin','demo-test-admin@example.invalid',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP), ('demo-test-visitor','Demo Visitor','demo-test-visitor@example.invalid',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)
	exec(s.insertIfMissing(`INSERT INTO authorization_permission_sets (id,"key",title,grants,created_at,updated_at) VALUES ('demo-test-root','root','Root','[]',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, `"key"`, "id"))
	exec(`INSERT INTO authorization_permission_set_assignments (id,subject_type,subject_id,permission_set_key,created_at,updated_at) VALUES ('demo-test-root-assignment','user','demo-test-admin','root',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)
	acl := authorization.New(db)
	s.PasswordSession = func(r *http.Request) bool { return r.Header.Get("X-Test-Password") == "true" }
	principal := func(r *http.Request) (authorization.Principal, error) {
		return authorization.Principal{Type: authorization.UserPrincipal, ID: r.Header.Get("X-Test-User")}, nil
	}
	h := &host.Host{DB: db, Authz: acl, Principal: principal, Permissions: func(r *http.Request) (*authorization.Permissions, error) {
		actor, _ := principal(r)
		return acl.Resolve(r.Context(), actor)
	}}
	auth, err := authentication.New(db, authentication.Options{Secret: strings.Repeat("a", 32), PublicOrigin: "https://demo.example.invalid", EnableDemoPasswordSessions: true})
	if err != nil {
		t.Fatal(err)
	}
	s.PreferenceOrigin = auth.CheckMutationOrigin
	s.IssueVisitorSession = auth.IssueDemoVisitorSession
	h.Principal = func(r *http.Request) (authorization.Principal, error) {
		if r.Header.Get("X-Test-User") != "" {
			return principal(r)
		}
		identity, err := auth.BrowserOnly(r)
		if err != nil {
			return authorization.Principal{}, err
		}
		return authorization.Principal{Type: authorization.UserPrincipal, ID: identity.UserID}, nil
	}
	if err := s.Register(mux, h); err != nil {
		t.Fatal(err)
	}
	userMux := http.NewServeMux()
	if err := users.Register(userMux, db, principal, acl, users.Options{VisitorPreferences: s.VisitorPreferences}); err != nil {
		t.Fatal(err)
	}
	mux.Handle("/api/users/me/preferences", userMux)
	mux.Handle("/api/users/me/preferences/", userMux)
	serve := s.Wrap(mux)
	for _, tt := range []struct {
		method, path string
		status       int
		blocked      bool
	}{
		{"GET", "/hidden-write", 400, true}, {"GET", "/best-effort", 204, false},
		{"POST", "/allowed", 204, false}, {"POST", "/api/users/u/revokeSessions", 400, true},
		{"GET", "/api/auth/list-sessions", 403, false},
	} {
		r := httptest.NewRequest(tt.method, tt.path, nil)
		r.Header.Set("Accept-Language", "zh-CN")
		r.Header.Set("X-Request-Id", "demo-flow")
		w := httptest.NewRecorder()
		serve.ServeHTTP(w, r)
		if w.Code != tt.status || strings.Contains(strings.Join(w.Header().Values("Server-Timing"), ","), "demo-read-only") != tt.blocked {
			t.Fatalf("%s: %d %v %s", tt.path, w.Code, w.Header(), w.Body)
		}
		if tt.blocked && (!strings.Contains(w.Body.String(), "DEMO_READ_ONLY") || !strings.Contains(w.Body.String(), "演示模式不能修改") || !strings.Contains(w.Body.String(), "demo-flow") || w.Header().Get("Content-Length") != "") {
			t.Fatalf("%s: invalid refusal %v %s", tt.path, w.Header(), w.Body)
		}
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM demo_forbidden`).Scan(&count); err != nil || count != 0 {
		t.Fatal("blocked writes reached storage", count, err)
	}
	if _, err := stmt.ExecContext(ended, "after-response"); err != nil {
		t.Fatal("work after HTTP response remains writable", err)
	}
	for _, attempt := range []struct {
		user, password, body, reason string
		status                       int
	}{
		{"demo-test-admin", "false", `{"expectedRevision":0,"value":["demoForbidden"]}`, "DEMO_PASSWORD_REQUIRED", 403},
		{"demo-test-visitor", "true", `{"expectedRevision":0,"value":["demoForbidden"]}`, "PERMISSION_DENIED", 403},
		{"demo-test-admin", "true", `{"expectedRevision":0,"value":["demoForbidden","demoForbidden"]}`, "DEMO_CONFIGURATION_INVALID", 400},
		{"demo-test-admin", "true", `{"expectedRevision":0,"value":["demoForbidden"]}`, `"revision":1`, 200},
		{"demo-test-admin", "true", `{"expectedRevision":0,"value":[]}`, "DEMO_CONFIGURATION_CONFLICT", 409},
	} {
		r := httptest.NewRequest(http.MethodPut, "/api/demoMode/configuration/collections", strings.NewReader(attempt.body))
		r.Header.Set("X-Test-User", attempt.user)
		r.Header.Set("X-Test-Password", attempt.password)
		w := httptest.NewRecorder()
		serve.ServeHTTP(w, r)
		if w.Code != attempt.status || !strings.Contains(w.Body.String(), attempt.reason) {
			t.Fatalf("policy update %s/%s: %d %s", attempt.user, attempt.password, w.Code, w.Body)
		}
	}
	w := httptest.NewRecorder()
	s.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := stmt.ExecContext(r.Context(), "persisted-exception"); err != nil {
			t.Errorf("saved collection exception not effective: %v", err)
		}
		w.WriteHeader(204)
	})).ServeHTTP(w, httptest.NewRequest("POST", "/operation", nil))
	for _, route := range []struct{ path, want string }{
		{"/api/demoMode/status", `"enabled":true`},
		{"/api/demoMode/configuration", `"revision":1`},
		{"/api/demoMode/configuration/collections", `"name":"demoForbidden"`},
		{"/api/demoMode/accounts", "Demo Admin"},
	} {
		r := httptest.NewRequest("GET", route.path, nil)
		r.Header.Set("X-Test-User", "demo-test-admin")
		w := httptest.NewRecorder()
		serve.ServeHTTP(w, r)
		if w.Code != 200 || !strings.Contains(w.Body.String(), route.want) {
			t.Fatalf("GET %s: %d %s", route.path, w.Code, w.Body)
		}
	}
	verifyDemoPreferences(t, serve)
	verifyDemoQuickSignIn(t, serve, auth, acl)
	verifyDemoLifecycle(t, s, serve, dialect == "postgres")
}

func verifyDemoPreferences(t *testing.T, handler http.Handler) {
	t.Helper()
	const path = "/api/users/me/preferences"
	call := func(method, suffix, body, origin string, cookie *http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path+suffix, strings.NewReader(body))
		r.Header.Set("X-Test-User", "demo-test-admin")
		r.Header.Set("Content-Type", "application/json")
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	w := call("PUT", "/i18n.locale", `{"value":"ja-JP"}`, "https://demo.example.invalid", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "ja-JP") || len(w.Result().Cookies()) != 1 {
		t.Fatalf("cookie preference was not saved: %d %s", w.Code, w.Body)
	}
	locale := w.Result().Cookies()[0]
	if locale.Name != "nocobase_demo_%2F_i18n_locale" || !locale.HttpOnly || locale.Value != "ja-JP" || locale.Path != "/" {
		t.Fatalf("incorrect demo preference cookie %s", locale)
	}
	w = call("GET", "", "", "", locale)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"i18n.locale":"ja-JP"`) {
		t.Fatal(w.Code, w.Body)
	}
	w = call("GET", "", "", "", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"i18n.locale":"en-US"`) {
		t.Fatal("another browser must get deployment defaults", w.Code, w.Body)
	}
	w = call("PATCH", "", `{"i18n.locale":"de-DE","ordinary":"blocked"}`, "https://demo.example.invalid", locale)
	if w.Code != 400 || !strings.Contains(w.Body.String(), "DEMO_READ_ONLY") || len(w.Result().Cookies()) != 0 {
		t.Fatal("ordinary writes must prevent partial cookie changes", w.Code, w.Body)
	}
	w = call("DELETE", "/i18n.locale", "", "https://untrusted.example.invalid", locale)
	if w.Code != 403 || len(w.Result().Cookies()) != 0 {
		t.Fatal("untrusted origin could delete visitor preference", w.Code, w.Body)
	}
	w = call("DELETE", "/i18n.locale", "", "https://demo.example.invalid", locale)
	if w.Code != 204 || len(w.Result().Cookies()) != 1 || w.Result().Cookies()[0].MaxAge >= 0 {
		t.Fatal("visitor preference did not delete", w.Code, w.Body)
	}
}

func verifyDemoQuickSignIn(t *testing.T, handler http.Handler, auth *authentication.Service, acl *authorization.Service) {
	t.Helper()
	const path = "/api/demoMode/accounts/signInDefault"
	r := httptest.NewRequest(http.MethodPost, "https://demo.example.invalid"+path, nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"signedIn":true`) {
		t.Fatalf("default demo sign-in failed: %d %s", w.Code, w.Body)
	}
	second := httptest.NewRequest(http.MethodPost, "https://demo.example.invalid"+path, nil)
	second.Header.Set("Origin", "https://demo.example.invalid")
	for _, cookie := range w.Result().Cookies() {
		if !cookie.Partitioned || !cookie.Secure || cookie.SameSite != http.SameSiteNoneMode {
			t.Fatalf("HTTPS demo session cookie attributes: %s", cookie)
		}
		second.AddCookie(cookie)
	}
	identity, err := auth.BrowserOnly(second)
	if err != nil || identity == nil || auth.IsDemoPasswordSession(second) {
		t.Fatalf("default entry did not return a non-management session: %+v %v", identity, err)
	}
	permissions, err := acl.Resolve(second.Context(), authorization.Principal{Type: authorization.UserPrincipal, ID: identity.UserID})
	if err != nil || !permissions.IsUnrestricted() {
		t.Fatalf("default entry did not choose a root account: %+v %v", identity, err)
	}
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, second)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"signedIn":false`) || len(w.Result().Cookies()) != 0 {
		t.Fatalf("default entry replaced the existing session: %d %s", w.Code, w.Body)
	}
}

func verifyDemoLifecycle(t *testing.T, s *Service, handler http.Handler, postgres bool) {
	t.Helper()
	ctx := t.Context()
	password := "demo-password123"
	const origin = "https://demo.example.invalid"
	var issuer, verifier *authentication.Service
	if socket := os.Getenv("NOCOBASE_TEST_CACHE_REDIS_SOCKET"); postgres && socket != "" {
		section := map[string]any{"default": "remote", "providers": map[string]any{
			"remote": map[string]any{"driver": "redis", "connection": map[string]any{"path": socket}},
		}}
		scope := t.TempDir()
		newAuth := func() *authentication.Service {
			t.Helper()
			cache, err := caching.New(section, scope)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cache.Close() })
			opts, err := authentication.FromConfig(config.Config{App: config.App{PublicOrigin: origin}, Auth: config.Auth{
				Secret: strings.Repeat("a", 32), Settings: map[string]any{"session": map[string]any{"storeSessionInDatabase": false}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			opts.Caching = cache
			auth, err := authentication.New(s.db, opts)
			if err != nil {
				t.Fatal(err)
			}
			return auth
		}
		issuer, verifier = newAuth(), newAuth()
		s.RevokeCachedSessions = issuer.RevokeCachedSessions
	}
	// Drive scheduled resets explicitly while using the HTTP workers for imports and resets.
	s.StartWorkers(ctx)
	t.Cleanup(s.StopWorkers)
	requestData := func(method, suffix, body, want string) {
		t.Helper()
		r := httptest.NewRequest(method, "/api/demoMode/data"+suffix, strings.NewReader(body))
		r.Header.Set("X-Test-User", "demo-test-admin")
		r.Header.Set("X-Test-Password", "true")
		r.Header.Set("Origin", "https://demo.example.invalid")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != 200 || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("%s %s: %d %s", method, r.URL.Path, w.Code, w.Body)
		}
		s.jobs.Wait()
	}
	if err := s.RegisterDataset(Dataset{
		ID: "sample", Languages: []string{"en-US"},
		Accounts: func(string) []Account {
			return []Account{{Username: "demo.lifecycler", Password: password}}
		},
		Generate: func(ctx context.Context, op *DatasetOperation) error {
			if err := op.CreatePermissionSet(ctx, "demo-test-lifecycle", "Demo Lifecycle", nil); err != nil {
				return err
			}
			if _, err := op.CreateAccount(ctx, AccountSpec{Username: "demo.lifecycler", Name: "Demo Lifecycle", Email: "demo.lifecycler@example.invalid", Password: password, PermissionSets: []string{"demo-test-lifecycle"}}); err != nil {
				return err
			}
			if err := op.SetData(ctx, map[string]any{"fixture": true}); err != nil {
				return err
			}
			if _, err := op.DB.ExecContext(ctx, `INSERT INTO demo_writable VALUES ('generated')`); err != nil {
				return err
			}
			return op.Track(ctx, "demoWritable", "id", "generated")
		},
		Clear: func(ctx context.Context, op *DatasetOperation) error {
			if _, err := op.DB.ExecContext(ctx, `DELETE FROM demo_writable`); err != nil {
				return err
			}
			return op.Progress(ctx, 1)
		},
	}); err != nil {
		t.Fatal(err)
	}
	requestData("POST", "/import", `{"language":"en-US"}`, `"available":true`)
	requestData("GET", "", "", `"present":true`)
	if err := s.RunDataset(ctx, "import", "demo-test-admin", ""); err == nil || !strings.Contains(err.Error(), "already") {
		t.Fatal("a completed dataset must refuse another import", err)
	}
	status, err := s.datasetStatus(ctx, true)
	if err != nil || status["present"] != true {
		t.Fatal("generated status", status, err)
	}
	if counts := status["counts"].(map[string]int); counts["accounts"] != 1 || counts["demoWritable"] != 1 {
		t.Fatal("wrong demo account and business counts", counts)
	}
	cliStatus, err := s.DatasetStatus(ctx)
	if err != nil || cliStatus["datasetId"] != "sample" || cliStatus["present"] != true || len(cliStatus) != 7 || cliStatus["accounts"] != nil || cliStatus["accountsByLanguage"] != nil {
		t.Fatal("wrong CLI demo data status", cliStatus, err)
	}
	issueCachedSession := func() authentication.Identity {
		t.Helper()
		var id string
		if err := s.db.QueryRowContext(ctx, `SELECT id FROM "user" WHERE username='demo.lifecycler'`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		res := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, origin+"/api/auth/get-session", nil).WithContext(ctx)
		if _, err := issuer.FinishExternalSignIn(res, req, id, true); err != nil {
			t.Fatal(err)
		}
		for _, cookie := range res.Result().Cookies() {
			req.AddCookie(cookie)
		}
		session, err := verifier.BrowserOnly(req)
		if err != nil {
			t.Fatal(err)
		}
		var rows int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM session WHERE id=?`, session.SessionID).Scan(&rows); err != nil || rows != 0 {
			t.Fatalf("cache-only demo session SQL rows = %d, %v", rows, err)
		}
		return *session
	}
	assertCachedSession := func(session authentication.Identity, want bool) {
		t.Helper()
		if active, err := verifier.HasActiveSession(ctx, session.UserID, session.SessionID); err != nil || active != want {
			t.Fatalf("demo peer session active = %t, want %t, %v", active, want, err)
		}
	}
	var beforeReset, beforeRetirement authentication.Identity
	if issuer != nil {
		beforeReset = issueCachedSession()
		assertCachedSession(beforeReset, true)
	}
	now := time.Now().UTC()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO session (id,token,user_id,expires_at,created_at,updated_at) SELECT 'demo-saved-session','demo-test-token',id,?,?,? FROM "user" WHERE username='demo.lifecycler'`, s.datasetTimestamp(now.Add(time.Hour)), s.datasetTimestamp(now), s.datasetTimestamp(now)); err != nil {
		t.Fatal(err)
	}
	s.schedule.Hour, s.schedule.Minute = now.Hour(), now.Minute()
	if err := s.runDaily(ctx, now); err != nil {
		t.Fatal(err)
	}
	var dailyState string
	if err := s.db.QueryRowContext(ctx, `SELECT state FROM demo_mode_daily_resets WHERE day=?`, now.Format(time.DateOnly)).Scan(&dailyState); err != nil || dailyState != "done" {
		t.Fatal("daily reset did not finish", dailyState, err)
	}
	var hasSession bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM session WHERE id='demo-saved-session')`).Scan(&hasSession); err != nil || !hasSession {
		t.Fatal("unchanged demo credential reset revoked its session", hasSession, err)
	}
	if issuer != nil {
		assertCachedSession(beforeReset, true)
	}
	password = "new-demo-password123"
	requestData("POST", "/reset", `{}`, `"available":true`)
	requestData("GET", "", "", `"state":"ready"`)
	s.resetPassphrase = "local-demo-test-passphrase"
	if err := s.verifyResetPassphrase(ctx, "incorrect"); err == nil || !strings.Contains(err.Error(), "Incorrect reset passphrase") {
		t.Fatalf("incorrect reset passphrase was not rejected: %v", err)
	}
	requestData("POST", "/resetWithPassphrase", `{"password":"local-demo-test-passphrase"}`, `"canResetWithPassphrase":true`)
	requestData("GET", "", "", `"state":"ready"`)
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM session WHERE id='demo-saved-session')`).Scan(&hasSession); err != nil || hasSession {
		t.Fatal("demo credential reset retained the previous session", hasSession, err)
	}
	if issuer != nil {
		assertCachedSession(beforeReset, false)
		beforeRetirement = issueCachedSession()
		assertCachedSession(beforeRetirement, true)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO session (id,token,user_id,expires_at,created_at,updated_at) SELECT 'demo-saved-session','demo-test-token',id,?,?,? FROM "user" WHERE username='demo.lifecycler'`, s.datasetTimestamp(now.Add(time.Hour)), s.datasetTimestamp(now), s.datasetTimestamp(now)); err != nil {
		t.Fatal(err)
	}
	requestData("POST", "/clear", "", `"present":false`)
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM session WHERE id='demo-saved-session')`).Scan(&hasSession); err != nil || hasSession {
		t.Fatal("clear retained a demo account session", hasSession, err)
	}
	if status, err := s.datasetStatus(ctx, true); err != nil || status["available"] != true || status["present"] != false || status["state"] != nil {
		t.Fatal("cleared status", status, err)
	}
	if issuer != nil {
		assertCachedSession(beforeRetirement, false)
		requestData("POST", "/import", `{"language":"en-US"}`, `"available":true`)
		reactivated := issueCachedSession()
		if reactivated.UserID != beforeRetirement.UserID {
			t.Fatal("demo import did not reactivate the retired user")
		}
		assertCachedSession(reactivated, true)
		assertCachedSession(beforeRetirement, false)
		requestData("POST", "/clear", "", `"present":false`)
	}
	var key string
	if err := s.BindModel(ctx, "http://localhost/api/demoMode/models/v1", func(_ context.Context, name, _ string, secret string, enabled bool) (string, error) {
		if !enabled || len(secret) != 48 {
			t.Error("expected enabled provisioning with a persisted key")
		}
		key = secret
		return name, nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		bearer, payload, want string
		status                int
	}{
		{"invalid", `{"messages":[{"role":"user","content":"hello"}]}`, "DEMO_MODEL_KEY_REQUIRED", 401},
		{key, `{"messages":[{"role":"user","content":"hello"}]}`, "You asked", 200},
		{key, `{"stream":true,"messages":[{"role":"user","content":"你好"}]}`, "data: [DONE]", 200},
	} {
		r := httptest.NewRequest(http.MethodPost, "/api/demoMode/models/v1/chat/completions", strings.NewReader(tt.payload))
		r.Header.Set("Authorization", "Bearer "+tt.bearer)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != tt.status || !strings.Contains(w.Body.String(), tt.want) {
			t.Fatalf("model response %d %s", w.Code, w.Body)
		}
	}
}

func TestDemoExceptionStaysOnDefaultConnection(t *testing.T) {
	cfg := config.Database{Name: "primary", Connections: map[string]map[string]any{
		"primary": {"dialect": "sqlite", "filename": "one.sqlite"},
		"archive": {"dialect": "sqlite", "filename": "two.sqlite"},
	}}
	s, err := New(config.Config{Database: cfg})
	if err != nil {
		t.Fatal(err)
	}
	m, err := database.NewGuardedManager(cfg, t.TempDir(), s.CheckSQL)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	state := &requestState{owner: s, allowed: map[string]bool{"visitor_records": true}}
	ctx := context.WithValue(t.Context(), requestKey{}, state)
	for _, name := range []string{"primary", "archive"} {
		db, err := m.Open(t.Context(), name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.ExecContext(t.Context(), `CREATE TABLE visitor_records (id int PRIMARY KEY)`); err != nil {
			t.Fatal(err)
		}
		_, err = db.ExecContext(ctx, `INSERT INTO visitor_records VALUES (1)`)
		if name == "primary" && err != nil || name == "archive" && !errors.Is(err, errReadOnly) {
			t.Fatalf("%s exception boundary: %v", name, err)
		}
	}
}

func TestDemoProbeRefusesUnguardedPools(t *testing.T) {
	m, err := database.NewManager(config.Database{Dialect: "sqlite", Filename: "unguarded.sqlite"}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	s := &Service{enabled: true, defaultConnection: "main"}
	if err := s.Probe(t.Context(), m); err == nil || !strings.Contains(err.Error(), `could not guard database connection "main"`) {
		t.Fatal(err)
	}
}

func TestDemoEffectsProtection(t *testing.T) {
	s := &Service{enabled: true, basePath: "/suite/demo"}
	middleware, err := s.EffectsGuard([]string{"/api/outbound/*", "/api/documents/:id/share"}, []EffectException{{"post", "/api/outbound/preview"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		method, path string
		status       int
	}{
		{"POST", "/suite/demo/api/outbound?x=1", 400},
		{"POST", "/api/documents/1/share/", 400},
		{"POST", "/api/outbound/preview", 204},
		{"PATCH", "/api/outbound/preview", 400},
		{"GET", "/api/outbound/send", 204},
		{"POST", "/api/outboundOther/send", 204},
	} {
		w := httptest.NewRecorder()
		middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })).ServeHTTP(w, httptest.NewRequest(tt.method, tt.path, nil))
		if w.Code != tt.status {
			t.Errorf("%s %s: %d", tt.method, tt.path, w.Code)
		}
	}
}

func TestDemoMySQLWriteTargets(t *testing.T) {
	s := &Service{defaultConnection: "main", defaultSchema: "demo"}
	for _, dialect := range []string{"mysql", "mariadb"} {
		state := &requestState{owner: s, allowed: map[string]bool{"Allowed": true}}
		ctx := context.WithValue(t.Context(), requestKey{}, state)
		for _, tc := range []struct {
			query string
			allow bool
		}{
			{"# comment\nSELECT 1", true},
			{`INSERT INTO "demo"."Allowed" (id) VALUES (?)`, true},
			{`UPDATE "Allowed" AS a SET value=? WHERE a.id=?`, true},
			{`DELETE FROM "Allowed" WHERE id=?`, true},
			{`INSERT INTO "other"."Allowed" (id) VALUES (?)`, false},
			{`UPDATE "allowed" SET value=?`, false},
			{`UPDATE "Allowed" a JOIN "Restricted" r ON a.id=r.id SET a.value=?`, false},
		} {
			err := s.CheckSQL(ctx, "main", dialect, tc.query)
			if tc.allow && err != nil || !tc.allow && !errors.Is(err, errReadOnly) {
				t.Errorf("%s guard for %s: %v", dialect, tc.query, err)
			}
		}
	}
}

func TestDemoSQLBoundaries(t *testing.T) {
	for _, tt := range []struct{ sql, dialect, statement, table string }{
		{`SELECT '; DELETE FROM bad'; SELECT "update" FROM safe`, "sqlite", "", ""},
		{"SELECT 1 -- comment\n; DELETE FROM session", "sqlite", "delete", "session"},
		{`WITH gone AS (DELETE FROM bad RETURNING id) SELECT * FROM gone`, "postgres", "with", "bad"},
		{`WITH r AS (SELECT 1 FOR UPDATE) SELECT * FROM r`, "postgres", "", ""},
		{`SELECT $hello$ '; DELETE FROM bad $hello$`, "postgres", "", ""},
		{`/* nested /* comment */ comment */ UPDATE "main"."session" SET expires_at = ?`, "postgres", "update", "session"},
		{`DELETE FROM [dbo].[Notes] WHERE 1 = 1`, "sqlite", "delete", "notes"},
		{`SELECT 1 INTO new_table`, "postgres", "select", ""},
		{`PRAGMA writable_schema = ON`, "sqlite", "pragma", ""},
		{`PRAGMA main.user_version(123)`, "sqlite", "pragma", ""},
		{`PRAGMA main.table_info('customers')`, "sqlite", "", ""},
		{`SELECT pg_catalog."nextval"('seq')`, "postgres", "select", ""},
	} {
		var got []sqlWrite
		writes(tt.sql, tt.dialect, func(w sqlWrite) { got = append(got, w) })
		if tt.statement == "" && len(got) == 0 {
			continue
		}
		if len(got) != 1 || got[0] != (sqlWrite{statement: tt.statement, table: tt.table}) {
			t.Errorf("%s => %+v", tt.sql, got)
		}
	}
}
