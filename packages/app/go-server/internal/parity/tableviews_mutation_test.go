package parity

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/application"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/foundation"
	"nocobase.local/server/internal/provider"
	"nocobase.local/server/internal/serverplugins"
	"nocobase.local/server/internal/tableviews"
)

const tableViewsFixtureKey = "fixture.orders"
const tableViewsFixtureResource = "authorization.roles"

const tablePermissionFixture = `
authz.ui.sections.add({name:'fixture.operations', title:'Operations', order:50.5});
authz.ui.sections.add({name:'fixture.empty', title:'Empty', order:201});
authz.ui.sections.add({name:'fixture.last', title:'Later', parent:'fixture.operations'});
authz.ui.sections.add({name:'fixture.first', title:{key:'permissions.orderList',ns:'@local/orders'}, parent:'fixture.operations', order:0});
authz.ui.groups.add({name:'fixture.root', title:'Orders', order:10});
authz.ui.groups.add({name:'fixture.parent', title:{key:'shipping.region'}, parent:'fixture.root'});
authz.ui.groups.add({name:'fixture.leaf', title:'Export', parent:'fixture.parent', order:0});
authz.ui.groups.add({name:'fixture.internal', title:'Staff', order:-1});
authz.ui.groups.add({name:'fixture.unused', title:'Unused'});
for (const [id,section,group,order] of [
  ['fixture.later','fixture.last','fixture.internal'],
  ['fixture.misc','fixture.first','fixture.internal'],
  ['fixture.read','fixture.first','fixture.leaf',1.5],
  ['fixture.write','fixture.first','fixture.internal',0],
]) {
  authz.ui.place({type:'resource',id},{section,group,order});
  authz.resources.define({id,title:id,actions:{view:{title:'View'},edit:{title:'Edit',requires:['view']}}});
}`

func TestPostgresTableViewsMutationParity(t *testing.T) {
	upstream, packaged := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	host, username := os.Getenv("NB_DATABASE_TEST_PG_HOST"), os.Getenv("NB_DATABASE_TEST_PG_USERNAME")
	if upstream == "" || packaged == "" || host == "" || username == "" {
		t.Skip("requires original and native dist directories and a private PostgreSQL Unix socket")
	}
	requirePairedPlugin(t, upstream, packaged, tableviews.PackageName)
	if !filepath.IsAbs(host) {
		t.Fatal("PostgreSQL host must be an absolute Unix socket directory")
	}
	if info, err := os.Stat(filepath.Join(host, ".s.PGSQL.5432")); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatal("private PostgreSQL Unix socket unavailable")
	}
	dsn := url.URL{Scheme: "postgresql", User: url.User(username), Path: "/postgres", RawQuery: url.Values{
		"host": {host}, "port": {"5432"}, "sslmode": {"disable"},
	}.Encode()}
	admin, err := sql.Open("pgx", dsn.String())
	if err != nil {
		t.Fatal("could not configure PostgreSQL fixture connection")
	}
	t.Cleanup(func() { admin.Close() })
	create := func(t *testing.T) string {
		t.Helper()
		name := "nb_views_" + strings.ToLower(rand.Text())
		if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+name+" TEMPLATE template0"); err != nil {
			t.Fatal("could not create disposable table views database")
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := admin.ExecContext(ctx, "DROP DATABASE "+name); err != nil {
				t.Error("could not drop disposable table views database")
			}
		})
		return name
	}
	password, secret := rand.Text(), rand.Text()+rand.Text()
	var want map[string]record
	var catalog []record
	originalOK := t.Run("original", func(t *testing.T) {
		database := record{"dialect": "postgres", "database": create(t), "username": username, "host": host, "port": 5432, "ssl": false}
		app := originalExample(t, tableViewsReferenceDist(t, upstream), password, secret, database)
		want = exerciseTableViewMutations(t, app, password)
		checkTablePermissionSection(t, app)
		catalog = tablePermissionCatalog(t, app, password)
	})
	if !originalOK {
		return
	}
	for _, mode := range []string{"native", "typescript"} {
		t.Run(mode, func(t *testing.T) {
			dir := packaged
			var extensions []provider.Provider
			if mode == "native" {
				extensions = append(extensions, provider.Provider{Name: "parity-table-views-source", Boot: registerTableViewsFixture})
			} else {
				dir = packageTableViewsFixture(t, packaged)
				t.Setenv("PATH", t.TempDir())
			}
			cfg, err := config.Load(config.Options{Root: t.TempDir(), CodeDir: dir, BaseEnv: map[string]string{
				"DB_DIALECT": "postgres", "DB_DATABASE": create(t), "DB_USERNAME": username, "DB_HOST": host, "DB_PORT": "5432", "DB_SSL": "false",
				"AUTH_SECRET": secret, "INITIAL_ADMIN_USERNAME": "parityroot", "INITIAL_ADMIN_PASSWORD": password,
			}})
			if err != nil {
				t.Fatal("could not load native table views configuration")
			}
			app, err := application.Start(t.Context(), cfg, extensions...)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := app.Close(); err != nil {
					t.Error("could not close native table views application")
				}
			})
			server := httptest.NewServer(app)
			t.Cleanup(server.Close)
			client := newTestApp(t, server.URL)
			got := exerciseTableViewMutations(t, client, password)
			if mode == "typescript" {
				checkTablePermissionSection(t, client)
				for i, got := range tablePermissionCatalog(t, client, password) {
					if !reflect.DeepEqual(got, catalog[i]) {
						t.Errorf("catalogue %d: expected %v, got %v", i, catalog[i], got)
					}
				}
			}
			for step, expected := range want {
				actual := got[step]
				for field, value := range expected {
					if got, ok := actual[field]; !ok || !reflect.DeepEqual(got, value) {
						t.Errorf("%s: native %s differs from original", step, field)
					}
				}
				if len(actual) != len(expected) {
					t.Errorf("%s: native field count differs from original", step)
				}
			}
		})
	}
}

func tablePermissionCatalog(t *testing.T, admin testApp, password string) []record {
	t.Helper()
	const sets = "authorization/permissionSets"
	options := func(app testApp, endpoint string) record {
		t.Helper()
		data := mutationObject(t, mutationRequest(t, app, endpoint, http.MethodGet, sets+endpoint, nil, "", "", http.StatusOK), "data")
		result := record{"groups": data["resourceGroups"]}
		var order []string
		for _, raw := range data["sections"].([]any) {
			section := raw.(record)
			name := section["name"].(string)
			if strings.HasPrefix(name, "fixture.") {
				result[name] = section
			}
			order = append(order, name)
		}
		result["order"] = order
		return result
	}
	full := options(admin, "/options")
	if len(full["groups"].([]any)) != 4 || full["fixture.empty"] == nil || full["fixture.operations"] == nil {
		t.Fatal("unexpected plugin headings or unreferenced groups")
	}
	key := func() string { return fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString()) }
	const username = "paritycatalogreader"
	user := mutationObject(t, mutationRequest(t, admin, "catalog user", http.MethodPost, "users", record{
		"name": username, "username": username, "email": username + "@example.test", "password": password,
	}, key(), "", http.StatusCreated), "data")
	mutationRequest(t, admin, "catalog grants", http.MethodPost, sets, record{
		"key": username, "grants": []record{{"resource": record{"type": "resource", "id": "fixture.read"}, "actions": []record{{"action": "view"}}}},
	}, key(), "", http.StatusCreated)
	const path = sets + "/" + username + "/assignments"
	mutationRequest(t, admin, "assign catalog reader", http.MethodPost, path, record{
		"id": "fixture-reader", "subject": record{"type": "user", "id": user["id"]},
	}, "", "", http.StatusCreated)
	reader := newTestApp(t, admin.url)
	mutationRequest(t, reader, "catalog login", http.MethodPost, "auth/sign-in/username", record{"username": username, "password": password}, "", "", http.StatusOK)
	held := options(reader, "/grantableOptions")
	if len(held["groups"].([]any)) != 3 || held["fixture.empty"] != nil || held["fixture.operations"] == nil {
		t.Fatal("grantable groups must contain just the leaf and its ancestors")
	}
	mutationRequest(t, admin, "remove catalog reader", http.MethodDelete, path+"/fixture-reader", nil, "", "", http.StatusNoContent)
	revoked := options(reader, "/grantableOptions")
	if revoked["groups"] != nil || revoked["fixture.operations"] != nil {
		t.Fatal("revoked groups are still visible")
	}
	return []record{full, held, revoked}
}

func checkTablePermissionSection(t *testing.T, app testApp) {
	t.Helper()
	options := mutationRequest(t, app, "table view permission placement", http.MethodGet, "authorization/permissionSets/options", nil, "", "", http.StatusOK)
	sections := mutationObject(t, options, "data")["sections"].([]any)
	found := 0
	for _, section := range sections {
		for _, item := range section.(record)["subsections"].([]any) {
			sub := item.(record)
			for _, resource := range sub["resources"].([]any) {
				if resource.(record)["id"] != "tableViews" {
					continue
				}
				found++
				if section.(record)["name"] != "business" || sub["name"] != "fixture.tables" || sub["title"] != "Order tables" {
					t.Fatal("incorrect permission subsection for table settings")
				}
				actions := resource.(record)["actions"].([]any)
				if len(actions) != 2 || actions[0].(record)["name"] != "customize" || actions[1].(record)["name"] != "publish" || actions[1].(record)["risk"] != "sensitive" {
					t.Fatal("table settings permission metadata changed")
				}
			}
		}
	}
	if found != 1 {
		t.Fatalf("expected one table settings resource, got %d", found)
	}
}

func packageProviderFixture(t *testing.T, dist, name, source string, plugins ...string) string {
	t.Helper()
	return packageProviderFixtures(t, dist, []providerFixture{{name, source}}, plugins...)
}

type providerFixture struct{ name, source string }

func packageProviderFixtures(t *testing.T, dist string, fixtures []providerFixture, plugins ...string) string {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	workspace, dir := t.TempDir(), t.TempDir()
	deps, err := filepath.Abs("../../../../examples/app-plugin-message-broker-example/node_modules")
	check(err)
	for _, plugin := range plugins {
		src, err := filepath.Abs("../../../../plugins/" + plugin)
		check(err)
		check(os.MkdirAll(filepath.Join(workspace, "node_modules/@nocobase"), 0700))
		check(os.Symlink(src, filepath.Join(workspace, "node_modules/@nocobase", plugin)))
	}
	var names []string
	for _, fixture := range fixtures {
		pkg := filepath.Join(workspace, "node_modules", fixture.name)
		check(os.MkdirAll(pkg, 0700))
		check(os.Symlink(deps, filepath.Join(pkg, "node_modules")))
		check(os.WriteFile(filepath.Join(pkg, "package.json"), []byte(`{"name":"`+fixture.name+`","exports":{"./server":"./server.ts"}}`), 0600))
		check(os.WriteFile(filepath.Join(pkg, "server.ts"), []byte(fixture.source), 0600))
		names = append(names, fixture.name)
	}
	return stageProviderFixtures(t, dist, workspace, dir, names, check)
}

func packageTableViewsFixture(t *testing.T, dist string) string {
	t.Helper()
	const name = "@local/app-plugin-order-tables"
	return packageProviderFixture(t, dist, name, `
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { ServiceProvider } from '@nocobase/service-provider';
import { authorizationToken } from '@nocobase/app-plugin-authorization/server';
import { defineTableSource, operationTableViewAccess, registerTableViewPermissions, tableViewSourcesToken } from '@nocobase/app-plugin-table-views/server';
import { tableViewSourcesToken as token } from '@nocobase/app-plugin-table-views/server/tokens';
class Tables extends ServiceProvider {
  name = 'orders/tables';
  async boot() {
    const authz = this.app.container.resolve(authorizationToken);
    authz.ui.sections.add({name:'fixture.tables', title:'Order tables', parent:'business'});
    registerTableViewPermissions(authz, {section:'fixture.tables'});
    `+tablePermissionFixture+`
    const registry = this.app.container.resolve(token);
    const source = defineTableSource({key: '`+tableViewsFixtureKey+`', fields: {
      title: {type:'string', filter:['contains'], sort:true}, amount: {type:'number', filter:['gte'], sort:true}
    }});
    const check = action => ({resource:{type:'resource',id:'`+tableViewsFixtureResource+`'},action});
    const access = operationTableViewAccess({read:check('view'), customize:check('create'), publish:check('delete')});
    this.release = registry.register(source, {...access, canRead: async reader => {
      if (reader.app !== this.app || reader.userId !== reader.authz.identity.principal.id) throw new Error('reader mismatch');
      await access.canRead(reader);
    }});
    if (this.app.container.resolve(tableViewSourcesToken).get(source.key).source !== source) throw new Error('wrong registry');
  }
  async shutdown() { this.release?.(); }
}
export default defineServerPlugin({packageName:'`+name+`',baseDir:import.meta.dirname,serviceProviders:[Tables]});`)
}

func stageProviderFixtures(t *testing.T, dist, workspace, dir string, names []string, check func(error)) string {
	t.Helper()
	check(os.MkdirAll(filepath.Join(workspace, "node_modules/@nocobase"), 0700))
	for _, stock := range []string{"app-plugin-i18n", "app-plugin-authentication", "app-plugin-concurrency", "app-plugin-notification-providers", "app-plugin-notification-in-app", "app-plugin-message-broker", "app-plugin-authz-default-access", "app-plugin-authz-sharing-rules", "app-plugin-authz-restriction-rules", "app-plugin-table-views", "app-plugin-verification", "app-plugin-notification-web-push", "app-plugin-auth-ldap", "app-plugin-foundation", "app-plugin-database-explorer", "app-plugin-config", "app-plugin-template-print", "app-plugin-scheduler", "app-plugin-file", "app-plugin-api-keys", "app-plugin-demo-mode", "app-plugin-organization", "app-plugin-department", "app-plugin-users", "app-plugin-notification", "app-plugin-authorization", "app-plugin-mail", "app-plugin-knowledge", "app-plugin-approvals"} {
		path, err := filepath.Abs(filepath.Join("../../../../plugins", stock))
		check(err)
		check(os.Symlink(path, filepath.Join(workspace, "node_modules/@nocobase", stock)))
	}
	data, err := os.ReadFile(filepath.Join(dist, foundation.CatalogFilename))
	check(err)
	var catalog map[string]any
	check(json.Unmarshal(data, &catalog))
	for _, name := range names {
		catalog["plugins"] = append(catalog["plugins"].([]any), map[string]any{"packageName": name, "installed": true, "server": true, "entries": []string{"server"}})
	}
	data, err = json.Marshal(catalog)
	check(err)
	check(os.WriteFile(filepath.Join(dir, foundation.CatalogFilename), data, 0600))
	check(os.WriteFile(filepath.Join(dir, "openapi.json"), []byte(`{"paths":{}}`), 0600))
	check(serverplugins.Package(t.Context(), workspace, dir))
	for _, path := range []string{".", "runtime"} {
		entries, err := os.ReadDir(filepath.Join(dist, path))
		check(err)
		for _, entry := range entries {
			if entry.Name() == foundation.CatalogFilename || entry.Name() == "openapi.json" || entry.Name() == "runtime" || entry.Name() == "plugins" {
				continue
			}
			check(os.Symlink(filepath.Join(dist, path, entry.Name()), filepath.Join(dir, path, entry.Name())))
		}
	}
	return dir
}

func registerTableViewsFixture(_ context.Context, scope *provider.Scope) error {
	sources, err := provider.Resolve(scope, application.TableViewSources)
	if err != nil {
		return err
	}
	read := authorization.ActionAccess(tableViewsFixtureResource, "view")
	customize := authorization.ActionAccess(tableViewsFixtureResource, "create")
	publish := authorization.ActionAccess(tableViewsFixtureResource, "delete")
	_, err = sources.Register(tableviews.TableSource{Key: tableViewsFixtureKey, Fields: map[string]tableviews.TableSourceField{
		"title":  {Type: "string", Filter: []string{"contains"}, Sort: true},
		"amount": {Type: "number", Filter: []string{"gte"}, Sort: true},
	}}, tableviews.OperationAccess(read, customize, publish))
	return err
}

// The stock template enables the plugin but leaves the table registry empty. Register only the
// fixture source on the deployed server, keeping its API routes, service and database CLI intact.
func tableViewsReferenceDist(t *testing.T, dist string) string {
	t.Helper()
	root := t.TempDir()
	for _, dir := range []string{"cli", "node_modules"} {
		if err := os.Symlink(filepath.Join(dist, dir), filepath.Join(root, dir)); err != nil {
			t.Fatalf("could not link the reference %s directory", dir)
		}
	}
	server := filepath.Join(root, "server")
	if err := os.Mkdir(server, 0700); err != nil {
		t.Fatal("could not create the reference fixture entrypoint directory")
	}
	entry := fmt.Sprintf(`
import { pathToFileURL } from 'node:url';
import { startNodeAppServer } from '@nocobase/app-server/node';
import { actionAccess } from '@nocobase/authorization/core';
import { authorizationToken } from '@nocobase/app-plugin-authorization/server';
import { defineTableSource, operationTableViewAccess, registerTableViewPermissions, tableViewSourcesToken } from '@nocobase/app-plugin-table-views/server';
const { createStandaloneServer } = await import(pathToFileURL(%s));
const server = await createStandaloneServer();
const authz = server.application.container.resolve(authorizationToken);
authz.ui.sections.add({name:'fixture.tables', title:'Order tables', parent:'business'});
registerTableViewPermissions(authz, {section:'fixture.tables'});
`+tablePermissionFixture+`
const check = (action) => actionAccess(%s, action);
server.application.container.resolve(tableViewSourcesToken).register(defineTableSource({
  key: %s,
  fields: {
    title: { type: 'string', filter: ['contains'], sort: true },
    amount: { type: 'number', filter: ['gte'], sort: true },
  },
}), operationTableViewAccess({ read: check('view'), customize: check('create'), publish: check('delete') }));
await startNodeAppServer(server, { ...server.listenOptions, ...server.shutdownOptions });
`, strconv.Quote(filepath.Join(dist, "server", "standalone.js")), strconv.Quote(tableViewsFixtureResource), strconv.Quote(tableViewsFixtureKey))
	if err := os.WriteFile(filepath.Join(server, "standalone.js"), []byte(entry), 0600); err != nil {
		t.Fatal("could not write the reference fixture entrypoint")
	}
	return root
}

func exerciseTableViewMutations(t *testing.T, admin testApp, password string) map[string]record {
	t.Helper()
	const personal = "tableViewSettings"
	const shared = "tableViewDefaults"
	const query = "?table=" + tableViewsFixtureKey
	const permissionSets = "authorization/permissionSets"
	key := func() string { return fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString()) }
	call := func(app testApp, step, method, path string, payload record, operation string, status int) record {
		t.Helper()
		return mutationRequest(t, app, step, method, path, payload, operation, "", status)
	}
	login := func(app testApp, username string) string {
		t.Helper()
		return mutationString(t, mutationObject(t, call(app, "sign in "+username, http.MethodPost, "auth/sign-in/username", record{
			"username": username, "password": password,
		}, "", http.StatusOK), "user"), "id")
	}
	adminID := login(admin, "parityroot")
	createUser := func(username string, actions ...string) (testApp, string) {
		t.Helper()
		user := mutationObject(t, call(admin, "create "+username, http.MethodPost, "users", record{
			"name": username, "username": username, "email": username + "@example.test", "password": password,
		}, key(), http.StatusCreated), "data")
		id := mutationString(t, user, "id")
		if len(actions) != 0 {
			grants := make([]record, 0, len(actions))
			for _, action := range actions {
				grants = append(grants, record{"action": action})
			}
			call(admin, "create "+username+" permissions", http.MethodPost, permissionSets, record{
				"key": username, "grants": []record{{"resource": record{"type": "resource", "id": tableViewsFixtureResource}, "actions": grants}},
			}, key(), http.StatusCreated)
			call(admin, "assign "+username+" permissions", http.MethodPost, permissionSets+"/"+username+"/assignments", record{
				"id": username + "-assignment", "subject": record{"type": "user", "id": id},
			}, "", http.StatusCreated)
		}
		client := newTestApp(t, admin.url)
		if login(client, username) != id {
			t.Fatal("fixture user sign-in returned a different identity")
		}
		return client, id
	}
	member, memberID := createUser("parityviewmember", "view", "create")
	reader, _ := createUser("parityviewreader", "view")
	outsider, _ := createUser("parityviewoutsider")
	anonymous := newTestApp(t, admin.url)

	problems := map[string]record{}
	reject := func(app testApp, step, method, path string, input record, operation string, status int, reason string) {
		t.Helper()
		problem := mutationObject(t, call(app, step, method, path, input, operation, status), "error")
		if problem["reason"] != reason || problem["code"] != float64(status) || problem["requestId"] != mutationRequestID {
			t.Fatalf("%s: expected structured %s error", step, reason)
		}
		problems[step] = problem
	}
	assert := func(step string, got, want any) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: response differs from expected state", step)
		}
	}
	read := func(app testApp, step string, own, everyone any, customize, publish bool) {
		t.Helper()
		assert(step, call(app, step, http.MethodGet, personal+query, nil, "", http.StatusOK), record{"data": record{
			"personal": own, "tableDefault": everyone, "canCustomize": customize, "canPublish": publish,
		}})
	}
	config := func(first, second string, descending bool, density string, pageSize int) record {
		return record{
			"version": float64(1), "columns": []any{
				record{"id": first, "visible": true, "label": "Primary", "width": float64(180)},
				record{"id": second, "visible": false},
			}, "freezeFirst": true, "freezeCount": float64(1),
			"sort":    []any{record{"id": first, "desc": descending}, record{"id": second, "desc": !descending}},
			"filters": []any{record{"field": "title", "op": "contains", "value": "Open"}, record{"field": "amount", "op": "gte", "value": float64(10)}},
			"density": density, "pageSize": float64(pageSize),
		}
	}
	input := func(config record) record { return record{"table": tableViewsFixtureKey, "config": config} }
	save := func(app testApp, step, path, scope, owner string, config record, operation string) record {
		t.Helper()
		response := call(app, step, http.MethodPut, path, input(config), operation, http.StatusOK)
		view := mutationObject(t, response, "data")
		id := mutationString(t, view, "id")
		stamp := mutationString(t, view, "updatedAt")
		if _, err := time.Parse("2006-01-02T15:04:05.000Z", stamp); err != nil {
			t.Fatalf("%s: expected a UTC timestamp with millisecond precision", step)
		}
		assert(step, response, record{"data": record{"id": id, "tableKey": tableViewsFixtureKey, "scope": scope,
			"ownerId": owner, "config": config, "updatedAt": stamp}})
		return view
	}
	reset := func(app testApp, step, path string, expected any) {
		t.Helper()
		assert(step, call(app, step, http.MethodDelete, path+query, nil, key(), http.StatusOK), record{"data": expected})
	}

	read(admin, "initial administrator settings", nil, nil, true, true)
	read(member, "initial member settings", nil, nil, true, false)
	read(reader, "initial read-only settings", nil, nil, false, false)
	reject(anonymous, "anonymous read", http.MethodGet, personal+query, nil, "", 401, "AUTHENTICATION_REQUIRED")
	reject(outsider, "table access denied", http.MethodGet, personal+query, nil, "", 403, "AUTHORIZATION_DENIED")
	reject(admin, "unknown table", http.MethodGet, personal+"?table=fixture.unknown", nil, "", 404, "TABLE_NOT_FOUND")

	first := config("title", "amount", false, "compact", 20)
	reject(member, "oversized settings before validation", http.MethodPut, personal, record{"table": tableViewsFixtureKey, "config": strings.Repeat("a", 65536)}, key(), 413, "BODY_TOO_LARGE")
	second := config("amount", "title", true, "comfortable", 50)
	third := config("title", "amount", true, "standard", 100)
	memberKey := key()
	memberView := save(member, "create personal settings", personal, "personal", memberID, first, memberKey)
	read(member, "persisted member settings", memberView, nil, true, false)
	read(admin, "member settings are private from administrator", nil, nil, true, true)
	reset(admin, "administrator cannot delete the member's settings by resetting their own", personal, nil)
	read(member, "member settings survive another user's reset", memberView, nil, true, false)
	adminView := save(admin, "create separate administrator settings", personal, "personal", adminID, second, key())
	read(admin, "persisted administrator settings", adminView, nil, true, true)
	read(reader, "reader cannot see either private view", nil, nil, false, false)

	everyone := save(admin, "publish everyone default", shared, "default", "*", third, key())
	read(reader, "reader sees persisted everyone default", nil, everyone, false, false)
	read(member, "private settings coexist with everyone default", memberView, everyone, true, false)
	reject(reader, "reader cannot save personal settings", http.MethodPut, personal, input(first), key(), 403, "TABLE_VIEW_CUSTOMIZE_DENIED")
	reject(reader, "reader cannot reset personal settings", http.MethodDelete, personal+query, nil, key(), 403, "TABLE_VIEW_CUSTOMIZE_DENIED")
	reject(member, "member cannot overwrite everyone default", http.MethodPut, shared, input(first), key(), 403, "TABLE_VIEW_PUBLISH_DENIED")
	reject(member, "member cannot delete everyone default", http.MethodDelete, shared+query, nil, key(), 403, "TABLE_VIEW_PUBLISH_DENIED")
	invalid := config("unregistered", "title", false, "compact", 20)
	reject(member, "reject an unsupported sort field", http.MethodPut, personal, input(invalid), key(), 400, "TABLE_VIEW_FIELD_NOT_ALLOWED")
	read(member, "denied writes leave both settings intact", memberView, everyone, true, false)

	updated := save(member, "replace personal settings and column order", personal, "personal", memberID, second, key())
	assert("personal replacement keeps row identity", updated["id"], memberView["id"])
	read(member, "persisted personal replacement", updated, everyone, true, false)
	replayed := save(member, "replay original personal write", personal, "personal", memberID, first, memberKey)
	assert("replay returns original saved row", replayed, memberView)
	reject(member, "same key cannot change input", http.MethodPut, personal, input(third), memberKey, 409, "OPERATION_CONFLICT")
	read(member, "replay and conflict leave the newer configuration persisted", updated, everyone, true, false)

	updatedEveryone := save(admin, "replace everyone default", shared, "default", "*", first, key())
	assert("shared replacement keeps row identity", updatedEveryone["id"], everyone["id"])
	read(reader, "reader sees persisted shared replacement", nil, updatedEveryone, false, false)
	reset(member, "reset personal settings", personal, updated)
	read(member, "reset member falls back to everyone default", nil, updatedEveryone, true, false)
	reset(member, "reset already empty personal settings", personal, nil)
	reset(admin, "remove everyone default", shared, updatedEveryone)
	read(reader, "reader sees persisted default removal", nil, nil, false, false)
	read(member, "member remains reset after default removal", nil, nil, true, false)
	read(admin, "default removal preserves administrator settings", adminView, nil, true, true)
	call(admin, "revoke table permission", http.MethodDelete, permissionSets+"/parityviewmember/assignments/parityviewmember-assignment", nil, "", http.StatusNoContent)
	reject(member, "revoked member cannot replay saved settings", http.MethodPut, personal, input(first), memberKey, 403, "AUTHORIZATION_DENIED")
	return problems
}
