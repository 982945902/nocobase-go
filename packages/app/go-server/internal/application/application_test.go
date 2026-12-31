package application

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/audit"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/foundation"
	"nocobase.local/server/internal/provider"
	"nocobase.local/server/internal/sampledata"
	"nocobase.local/server/internal/serverplugins"
)

func TestInstallSessionAndRestart(t *testing.T) { exerciseInstallation(t, nil) }

func checkRoutes(t *testing.T, app *Application, ops []string) {
	t.Helper()
	param := regexp.MustCompile(`\{[^/{}]+\}`)
	var missing []string
	var dynamic []string
	for _, op := range ops {
		parts := strings.Split(op, "\t")
		if len(parts) != 3 {
			t.Fatalf("invalid operation %s", op)
		}
		req := httptest.NewRequest(parts[0], param.ReplaceAllString(parts[1], "sample-id"), nil)
		mux := app.api
		if app.useRoster(req) {
			mux = app.rosterAPI
		}
		_, pattern := mux.Handler(req)
		if pattern == "" {
			missing = append(missing, op)
			continue
		}
		if param.ReplaceAllString(pattern, "{}") != parts[0]+" "+param.ReplaceAllString(parts[1], "{}") {
			dynamic = append(dynamic, op)
		}
	}
	t.Logf("%d/%d exact patterns, %d dispatched via broader patterns: %v", len(ops)-len(missing)-len(dynamic), len(ops), len(dynamic), dynamic)
	if len(missing) > 0 {
		t.Errorf("unmatched operations:\n%s", strings.Join(missing, "\n"))
	}
}

func TestPostgresInstallSessionAndRestart(t *testing.T) {
	env := postgresEnv(t)
	env["APP_CONFIG_NODE_ID"] = "install-test"
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(`{"logging":{"console":{"enabled":false},"file":{"enabled":true}},"audit":{"captureBody":true,"transports":{"gateway":{"driver":"file","options":{"path":"logs/gateway.jsonl"}}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	exerciseRoot(t, root, env)
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: env})
	if err != nil {
		t.Fatal(err)
	}
	journals, err := filepath.Glob(filepath.Join(cfg.Paths.Storage, "logs", "app.*.*.log"))
	if err != nil {
		t.Fatal(err)
	}
	var warnings, problems int
	for _, path := range journals {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		warnings += strings.Count(string(data), "Sign-up can return an accepted response for an existing email")
		problems += strings.Count(string(data), "auth.authenticators.retired An authenticator cannot be used")
	}
	if warnings != 1 || problems != 1 {
		t.Fatalf("provider diagnostics after restart: feedback=%d authenticator=%d", warnings, problems)
	}
	segments, err := filepath.Glob(filepath.Join(cfg.Paths.Storage, "logs", "gateway.*.*.jsonl"))
	if err != nil || len(segments) == 0 {
		t.Fatalf("missing audit segments: %v", err)
	}
	seen := map[string]int{}
	var actor string
	for _, segment := range segments {
		f, err := os.Open(segment)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		for dec := json.NewDecoder(f); ; {
			var event audit.Event
			if err := dec.Decode(&event); err == io.EOF {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(event.Action, "auth:") {
				continue
			}
			if event.Request != nil || event.Response != nil || len(event.Targets) != 1 || event.Targets[0].Collection != "user" || event.OperationNameI18n == nil || event.OperationNameI18n.Namespace != "@nocobase/app-plugin-authentication" {
				t.Fatal("invalid or unredacted authentication audit")
			}
			if event.Status == 401 {
				if event.Actor.Type != "anonymous" || event.Targets[0].Key != nil {
					t.Fatal("rejected login has identity")
				}
			} else {
				if actor == "" {
					actor = event.Actor.UserID
				}
				if actor == "" || event.Actor.Type != "user" || event.Actor.UserID != actor || event.Targets[0].Key != actor {
					t.Fatal("missing or inconsistent verified session actor")
				}
			}
			seen[event.Action+":"+event.Outcome]++
		}
	}
	if len(seen) != 3 || seen["auth:signIn:failure"] != 1 || seen["auth:signIn:success"] != 1 || seen["auth:signOut:success"] != 1 {
		t.Fatalf("authentication audit event counts: %v", seen)
	}
	db, err := sql.Open("pgx", "host="+env["DB_HOST"]+" user="+env["DB_USERNAME"]+" dbname="+env["DB_DATABASE"]+" sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var nodes int
	if err := db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM config_nodes").Scan(&nodes); err != nil || nodes != 0 {
		t.Fatalf("configuration nodes after shutdown: %d, %v", nodes, err)
	}
}

func postgresEnv(t *testing.T) map[string]string {
	host := os.Getenv("NB_DATABASE_TEST_PG_HOST")
	if host == "" {
		t.Skip("requires private PostgreSQL cluster with CREATE DATABASE permission")
	}
	username := os.Getenv("NB_DATABASE_TEST_PG_USERNAME")
	db, err := sql.Open("pgx", "host="+host+" user="+username+" dbname=postgres sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	name := "nb_install_" + strings.ToLower(rand.Text())
	if _, err := db.ExecContext(t.Context(), `CREATE DATABASE "`+name+`" TEMPLATE template0`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := db.ExecContext(ctx, `DROP DATABASE "`+name+`"`); err != nil {
			t.Errorf("drop test database %s: %v", name, err)
		}
	})
	return map[string]string{"DB_DIALECT": "postgres", "DB_DATABASE": name, "DB_HOST": host, "DB_USERNAME": username, "DB_PORT": "5432", "DB_SSL": "false"}
}

func exerciseInstallation(t *testing.T, env map[string]string) {
	exerciseRoot(t, t.TempDir(), env)
}

func stageTestApplication(t *testing.T, root string) {
	t.Helper()
	stageTestAssets(t, root)
	if err := serverplugins.Package(t.Context(), "../../../../..", filepath.Join(root, "dist")); err != nil {
		t.Fatal(err)
	}
}

func stageTestAssets(t *testing.T, root string) {
	t.Helper()

	access, err := os.ReadFile("../../../../plugins/app-plugin-agents/shared/access.ts")
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"runtime/agents-access.ts": string(access), "client/index.html": "<html><head></head><body></body></html>"} {
		p := filepath.Join(root, "dist", name)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	manifest, err := os.ReadFile("../../../../templates/app-template-default/dist/package.json")
	if os.IsNotExist(err) {
		t.Skip("needs original built client manifest")
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "dist/package.json"), manifest, 0600); err != nil {
		t.Fatal(err)
	}
	if err := foundation.PackageDistribution("../../../../..", filepath.Join(root, "dist")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Join(root, "dist"), "openapi.json"), []byte(`{"paths":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
}

func exerciseRoot(t *testing.T, root string, env map[string]string) {
	stageTestApplication(t, root)
	password := rand.Text()
	if env == nil {
		env = make(map[string]string)
	}
	env["APP_BASE_PATH"] = "/app/test"
	env["AUTH_SECRET"] = rand.Text() + rand.Text()
	env["INITIAL_ADMIN_USERNAME"] = "testroot"
	env["INITIAL_ADMIN_PASSWORD"] = password
	env["APP_SAMPLE_DATA"] = "true"
	ready, built := false, 0
	samples := provider.Provider{Name: "sample-owner", Boot: func(_ context.Context, scope *provider.Scope) error {
		service, err := provider.Resolve(scope, SampleData)
		if err != nil {
			return err
		}
		return service.Register(sampledata.Registration{Name: "sample-owner/demo", PackageName: "sample-owner", Run: func(context.Context) error {
			if !ready {
				t.Error("sample executed before ready")
			}
			built++
			return nil
		}})
	}, Ready: func(context.Context, *provider.Scope) error { ready = true; return nil }, Shutdown: func(context.Context, *provider.Scope) error { ready = false; return nil }}
	start := func() *Application {
		cfg, err := config.Load(config.Options{Root: root, BaseEnv: env})
		if err != nil {
			t.Fatal(err)
		}
		app, err := Start(t.Context(), cfg, samples)
		if err != nil {
			t.Fatal(err)
		}
		if env["DB_DIALECT"] == "postgres" {
			var online bool
			if err := app.db.QueryRowContext(t.Context(), "SELECT EXISTS(SELECT 1 FROM config_nodes WHERE node_id=$1)", env["APP_CONFIG_NODE_ID"]).Scan(&online); err != nil || !online {
				t.Fatalf("configuration node missing after startup: %v", err)
			}
		}
		if built != 1 {
			t.Errorf("sample ran %d times", built)
		}
		return app
	}
	app := start()
	operations, err := os.ReadFile("../parity/testdata/default.tsv")
	if err != nil {
		t.Fatal(err)
	}
	checkRoutes(t, app, strings.Split(strings.TrimSpace(string(operations)), "\n"))
	defer func() {
		if err := app.Close(); err != nil {
			t.Error(err)
		}
	}()
	var cookies []*http.Cookie
	request := func(method, path, body string, status int) *http.Response {
		req := httptest.NewRequest(method, "http://localhost:13000/app/test/api/"+path, strings.NewReader(body))
		req.Header.Set("Origin", "http://localhost:13000")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for _, c := range cookies {
			req.AddCookie(c)
		}
		w := httptest.NewRecorder()
		app.ServeHTTP(w, req)
		res := w.Result()
		if res.StatusCode != status {
			t.Fatalf("%s wanted %d got %d", path, status, res.StatusCode)
		}
		return res
	}
	request("GET", "authorization/permissions", "", 401).Body.Close()
	if env["DB_DIALECT"] == "postgres" {
		request("GET", "auth/no-such-route", "", 404).Body.Close()
		request("POST", "auth/sign-in/username/", `{"username":"testroot","password":"`+rand.Text()+`"}`, 401).Body.Close()
	}
	deferred := request("POST", "auth/get-session", "{}", 405)
	defer deferred.Body.Close()
	var denied struct{ Code string }
	if err := json.NewDecoder(deferred.Body).Decode(&denied); err != nil || denied.Code != "METHOD_NOT_ALLOWED_DEFER_SESSION_REQUIRED" {
		t.Fatalf("unexpected session refresh rejection: %+v %v", denied, err)
	}
	limitPaths := []string{"api.bodyLimit", "api.timeout"}
	if env["DB_DIALECT"] == "postgres" {
		limitPaths = append(limitPaths, "auth.emailAndPassword.autoSignIn", "auth.emailAndPassword.disableSignUp", "auth.authenticators.retired.type")
	}
	before, err := config.LoadStore(t.Context(), app.db, limitPaths)
	if err != nil {
		t.Fatal(err)
	}
	_, err = config.UpdateStore(t.Context(), app.db, limitPaths, before.Revision, "testroot", func(config.StoreSnapshot) (map[string]json.RawMessage, error) {
		changes := map[string]json.RawMessage{"api.bodyLimit": json.RawMessage(`16`), "api.timeout": json.RawMessage(`"5s"`)}
		if env["DB_DIALECT"] == "postgres" {
			changes["auth.emailAndPassword.autoSignIn"] = json.RawMessage(`false`)
			changes["auth.emailAndPassword.disableSignUp"] = json.RawMessage(`false`)
			changes["auth.authenticators.retired.type"] = json.RawMessage(`"unregistered"`)
		}
		return changes, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	login := request("POST", "auth/sign-in/username", `{"username":"testroot","password":"`+password+`"}`, 200)
	cookies = login.Cookies()
	login.Body.Close()
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	delete(env, "INITIAL_ADMIN_PASSWORD")
	app = start()
	rejected := request("POST", "auth/sign-in/username", strings.Repeat("x", 17), 413)
	var failure struct{ Error struct{ Reason string } }
	if err := json.NewDecoder(rejected.Body).Decode(&failure); err != nil || failure.Error.Reason != "BODY_TOO_LARGE" {
		t.Fatalf("body limit: %+v, %v", failure, err)
	}
	rejected.Body.Close()
	perm := request("GET", "authorization/permissions", "", 200)
	defer perm.Body.Close()
	var rights struct{ Data struct{ Unrestricted bool } }
	if err := json.NewDecoder(perm.Body).Decode(&rights); err != nil || !rights.Data.Unrestricted {
		t.Fatal("initial account did not retain root permissions", err)
	}
	request("GET", "notificationInApp/messages/unreadCount", "", 200).Body.Close()
	for _, path := range []string{"users", "departments/me", "foundation/plugins", "databaseExplorer/connections"} {
		request("GET", path, "", 200).Body.Close()
	}
	request("POST", "auth/sign-out", "{}", 200).Body.Close()
	request("GET", "authorization/permissions", "", 401).Body.Close()
	session := request("GET", "auth/get-session", "", 200)
	defer session.Body.Close()
	body, err := io.ReadAll(session.Body)
	if err != nil || strings.TrimSpace(string(body)) != "null" {
		t.Fatal("revoked session remains accessible")
	}
}
