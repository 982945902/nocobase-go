package tsroutes

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authentication"
	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/routeplan"
)

func TestShippedRoutesExample(t *testing.T) {
	const token = "0123456789abcdefghijklmnopqrstuv"
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`
CREATE TABLE user (id TEXT PRIMARY KEY, kind TEXT, disabled_at TEXT, deleted_at TEXT, two_factor_enabled INTEGER, last_disabled_at TEXT);
CREATE TABLE account (id TEXT PRIMARY KEY, account_id TEXT, provider_id TEXT, user_id TEXT);
CREATE TABLE session (id TEXT PRIMARY KEY, user_id TEXT, token TEXT, expires_at TEXT);
CREATE TABLE config_entries (path TEXT PRIMARY KEY, value JSON, sealed_value TEXT);
INSERT INTO user (id, kind) VALUES ('person', 'person');
INSERT INTO session (id, user_id, token, expires_at) VALUES ('fixture', 'person', ?, '2090-01-01T00:00:00.000Z');`, token)
	if err != nil {
		t.Fatal(err)
	}
	auth, err := authentication.New(db, authentication.Options{Secret: "synthetic-routes-test-signing-key", AppName: "Main", BearerEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	entry := "../../../../examples/app-plugin-routes-example/server/plugin.ts"
	staged := filepath.Join(t.TempDir(), "staged.js")
	if err := Package(entry, staged); err != nil {
		t.Fatal(err)
	}
	t.Logf("compiled plugin artifact: %s", staged)
	for _, source := range []string{entry, staged} {
		calls := 0
		options := Options{Entry: source, Compiler: moe.Compiler{}, Authenticate: func(r *http.Request) error {
			calls++
			_, err := auth.Required(r)
			return err
		}}
		routes, err := Prepare(context.Background(), options)
		if err != nil {
			t.Fatal(err)
		}
		api, root := http.NewServeMux(), http.NewServeMux()
		if err := routes.Register(api, root); err != nil {
			t.Fatal(err)
		}
		for _, test := range []struct {
			mux        *http.ServeMux
			path, body string
		}{
			{api, "/api/routesExample", `{"data":{"scope":"api","plugin":"@nocobase/app-plugin-routes-example","message":"Hello from the routes example API route"}}`},
			{root, "/routes-example/root", `{"scope":"root","plugin":"@nocobase/app-plugin-routes-example","message":"Hello from the routes example root route"}`},
		} {
			request := httptest.NewRequest(http.MethodGet, test.path, nil)
			denied := httptest.NewRecorder()
			test.mux.ServeHTTP(denied, request)
			if denied.Code != http.StatusUnauthorized {
				t.Fatalf("%s: %d %s", test.path, denied.Code, denied.Body)
			}
			request.Header.Set("Authorization", "Bearer "+token)
			granted := httptest.NewRecorder()
			test.mux.ServeHTTP(granted, request)
			if granted.Code != http.StatusOK || granted.Body.String() != test.body {
				t.Fatalf("%s: %d %s", test.path, granted.Code, granted.Body)
			}
		}
		if calls != 4 {
			t.Fatalf("authentication was called %d times", calls)
		}
		doc := routes.OpenAPI()
		operation := string(doc.Paths["/api/routesExample"]["get"])
		if !strings.Contains(operation, `"operationId":"routesExampleGetGreeting"`) || !strings.Contains(operation, `"$ref":"#/components/schemas/RoutesExampleGreeting"`) {
			t.Fatalf("unexpected operation: %s", operation)
		}
		schema := string(doc.Schemas["RoutesExampleGreeting"])
		if !strings.Contains(schema, `"const":"api"`) || !strings.Contains(schema, `The Route scope that answered.`) || !json.Valid([]byte(schema)) {
			t.Fatalf("unexpected schema: %s", schema)
		}
		options.Authenticate = nil
		if _, err := Prepare(context.Background(), options); err == nil || !strings.Contains(err.Error(), "authentication callback") {
			t.Fatalf("missing callback: %v", err)
		}
	}
}

func TestStandaloneAuthenticationProtectsLaterPluginBodyHandlers(t *testing.T) {
	prepare := func(name, declaration string) *Prepared {
		t.Helper()
		entry := writeRouteFixture(t, `
import { Hono } from 'hono';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineApiRoutes } from '@nocobase/app-server/router';
import { authenticationToken } from '@nocobase/app-plugin-authentication';
export default defineServerPlugin({ packageName: '@test/`+name+`', baseDir: import.meta.dirname,
  routes: [defineApiRoutes(app => { const r = new Hono(); `+declaration+` return r; })],
});`)
		p, err := Prepare(context.Background(), Options{Entry: entry, Compiler: moe.Compiler{}, Authenticate: func(r *http.Request) error {
			if r.Header.Get("Authorization") != "Bearer example" {
				return apierror.NewHTTP(http.StatusUnauthorized, "Authentication required.")
			}
			return nil
		}})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	guard := prepare("guard", `r.use('/documents/*', app.container.resolve(authenticationToken).required());`)
	asyncRoutes := prepare("document", `
  r.post('/documents/:id', async c => {
    const parsed = await c.req.json();
    return c.json({id: c.req.param('id'), parsed, raw: await c.req.text()}, 201);
  });`)
	var routers []routeplan.Router
	for _, prepared := range []*Prepared{guard, asyncRoutes} {
		var router routeplan.Router
		for _, route := range prepared.OrderedRoutes() {
			router.Owner = route.Owner
			router.Routes = append(router.Routes, routeplan.Route{Pattern: route.Pattern, Handler: route.Handler, Middleware: route.Middleware})
		}
		routers = append(routers, router)
	}
	fallback := prepare("fallback", `r.mount('/documents', () => new Response('intercepted'));`)
	catchAll := routeplan.Router{Owner: fallback.Owner()}
	for _, route := range fallback.OrderedRoutes() {
		catchAll.Routes = append(catchAll.Routes, routeplan.Route{Pattern: route.Pattern, Handler: route.Handler})
	}
	for _, later := range routers {
		if _, err := routeplan.Build(routeplan.Input{Routers: []routeplan.Router{catchAll, later}}); err == nil || !strings.Contains(err.Error(), "would intercept") {
			t.Fatalf("wildcard before %s: %v", later.Owner, err)
		}
	}
	routers = append(routers, catchAll)
	plan, err := routeplan.Build(routeplan.Input{Routers: routers})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path, auth, body string
		status           int
	}{
		{"/api/documents", "", "", http.StatusUnauthorized},
		{"/api/documents/42", "", "invalid JSON", http.StatusUnauthorized},
		{"/api/documents/42/more", "", "", http.StatusUnauthorized},
		{"/api/documents/42", "Bearer example", `{"value":"NocoBase"}`, http.StatusCreated},
	} {
		request := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		request.Header.Set("Authorization", tc.auth)
		response := httptest.NewRecorder()
		plan.ServeHTTP(response, request)
		if response.Code != tc.status {
			t.Fatalf("POST %s returned %d, want %d: %s", tc.path, response.Code, tc.status, response.Body)
		}
		if tc.status == http.StatusCreated {
			var result struct {
				ID     string
				Parsed map[string]string
				Raw    string
			}
			if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || result.ID != "42" || result.Parsed["value"] != "NocoBase" || result.Raw != tc.body {
				t.Fatalf("unexpected JSON and text responses: %v %s", err, response.Body)
			}
		}
	}
}

func TestHonoMiddlewareResponseAndShortCircuit(t *testing.T) {
	entry := writeRouteFixture(t, `
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineApiRoutes } from '@nocobase/app-server/router';
import { Hono } from 'hono';
export default defineServerPlugin({ baseDir: import.meta.dirname, packageName: '@test/middleware', routes: [defineApiRoutes(() => {
  const router = new Hono({ strict: true });
  router.use('/items/*', async (c, next) => {
    c.set('marker', 'outer');
    await next();
    if (!c.finalized || !c.res.headers.has('Content-Type')) throw Error('missing response');
    c.res.headers.set('X-Result', c.res.status + ':' + c.get('marker'));
  });
  router.get('/items/:id', async (c, next) => {
    if (c.req.param('id') === 'blocked') return c.text('rejected', 403);
    c.set('marker', c.get('marker') + '-inner');
    await next();
    if (c.req.param('id') === 'replace') c.res = c.text('changed', 202);
    if (c.req.param('id') === 'twice') await next();
  }, c => c.text('accepted', 201));
  router.get('/outside', c => c.text(c.get('marker') ?? 'clean'));
  return router;
})] });`)
	mux := http.NewServeMux()
	if err := Register(t.Context(), mux, http.NewServeMux(), Options{Entry: entry, Compiler: moe.Compiler{}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path, body, header string
		status             int
	}{
		{"items/ok", "accepted", "201:outer-inner", 201},
		{"items/blocked", "rejected", "403:outer", 403},
		{"items/replace", "changed", "202:outer-inner", 202},
		{"items/twice", "", "", 500},
		{"outside", "clean", "", 200},
	} {
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, httptest.NewRequest("GET", "/api/"+tc.path, nil))
		if response.Code != tc.status || response.Header().Get("X-Result") != tc.header || tc.body != "" && response.Body.String() != tc.body {
			t.Errorf("%s returned %d, header %q and body %s", tc.path, response.Code, response.Header().Get("X-Result"), response.Body)
		}
	}
}

func TestMountedHonoOptionalParameters(t *testing.T) {
	entry := writeRouteFixture(t, `
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineApiRoutes } from '@nocobase/app-server/router';
import { authenticationToken } from '@nocobase/app-plugin-authentication';
import { Hono } from 'hono';
export default defineServerPlugin({ baseDir: import.meta.dirname, packageName: '@test/optional', routes: [defineApiRoutes(({container}) => {
  const router = new Hono({strict:false});
  router.notFound(c => c.text('child fallback', 418));
  router.get('/', c => c.text('index'));
  const child = new Hono().basePath('/items');
  child.use('/:id?/:version?', container.resolve(authenticationToken).required());
  child.get('/:id?/:version?', c => c.json(c.req.param()));
  router.route('/v1', child);
  return router;
})] });`)
	mux := http.NewServeMux()
	err := Register(t.Context(), mux, nil, Options{Entry: entry, Compiler: moe.Compiler{}, Authenticate: func(r *http.Request) error {
		if r.Header.Get("Authorization") == "" {
			return apierror.NewHTTP(http.StatusUnauthorized, "Authentication required.")
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path, body string
		status     int
	}{
		{"/api", "index", 200},
		{"/api/v1/items", `{}`, 200},
		{"/api/v1/items/folder%20A", `{"id":"folder A"}`, 200},
		{"/api/v1/items/a/3", `{"id":"a","version":"3"}`, 200},
		{"/api/v1/items/", "", 404},
		{"/api/v1/items/a/3/", "", 404},
		{"/api/v1/missing", "", 404},
	} {
		for _, authenticated := range []bool{false, true} {
			r := httptest.NewRequest("GET", tc.path, nil)
			want := tc.status
			if authenticated {
				r.Header.Set("Authorization", "Bearer example")
			} else if want == 200 && tc.path != "/api" {
				want = 401
			}
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, r)
			if w.Code != want || want == 200 && w.Body.String() != tc.body {
				t.Errorf("%s authenticated=%v returned %d %s", tc.path, authenticated, w.Code, w.Body)
			}
		}
	}
}

func TestRejectsPartiallyProtectedRoutes(t *testing.T) {
	entry := writeRouteFixture(t, `
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineApiRoutes } from '@nocobase/app-server/router';
import { authenticationToken } from '@nocobase/app-plugin-authentication';
import { Hono } from 'hono';
export default defineServerPlugin({ baseDir: import.meta.dirname, packageName: '@test/reject', routes: [defineApiRoutes(({ container }) => {
  const router = new Hono();
  router.use('/private', container.resolve(authenticationToken).required());
  return router;
}), defineApiRoutes(() => {
  const router = new Hono();
  router.get('/:name', c => c.text('private'));
  return router;
})] });`)
	_, err := Prepare(context.Background(), Options{Entry: entry, Compiler: moe.Compiler{}})
	if err == nil || !strings.Contains(err.Error(), "cover the entire route") {
		t.Fatalf("partially protected route: %v", err)
	}
}

func writeRouteFixture(t *testing.T, source string) string {
	t.Helper()
	return writeRouteFixtureWithModules(t, "../../../../examples/app-plugin-routes-example/node_modules", source)
}

func writeRouteFixtureWithModules(t *testing.T, modules, source string) string {
	t.Helper()
	dir := t.TempDir()
	dependencies, err := filepath.Abs(modules)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dependencies, filepath.Join(dir, "node_modules")); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(dir, "plugin.ts")
	if err := os.WriteFile(entry, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	return entry
}
