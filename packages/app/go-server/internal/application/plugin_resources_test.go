package application

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"nocobase.local/server/internal/config"
)

func TestPostgresAuthorizationStartup(t *testing.T) {
	for _, tc := range []struct {
		name     string
		messages []string
	}{
		{"grants", []string{"Permission set legacy grants resource:removed.export", "Permission set legacy has a write grant that no longer applies at grants.1.actions.0.policy.fields.0", "nonexistentColumn"}},
		{"placement", []string{"resource:retired.report is placed but not registered"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var plugins []string
			if tc.name == "placement" {
				plugins = []string{"retired"}
			}
			root, env := stageThirdPartyPlugins(t, func(owner, slug string) string {
				return `import {authorizationToken} from '@nocobase/app-plugin-authorization';
import {ServiceProvider} from '@nocobase/service-provider';
import {defineServerPlugin} from '@nocobase/app-server/plugins';
class Placement extends ServiceProvider {
  name = 'retired';
  boot() { this.app.container.resolve(authorizationToken).ui.place({type:'resource',id:'retired.report'},{section:'authorization'}); }
}
export default defineServerPlugin({packageName:'` + owner + `',baseDir:import.meta.dirname,serviceProviders:[Placement]});`
			}, plugins...)
			if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(`{"logging":{"file":{"enabled":true},"console":{"enabled":false}}}`), 0600); err != nil {
				t.Fatal(err)
			}
			load := func(mode string) config.Config {
				t.Helper()
				env["NODE_ENV"] = mode
				cfg, err := config.Load(config.Options{Root: root, BaseEnv: env})
				if err != nil {
					t.Fatal(err)
				}
				return cfg
			}
			dev := load("development")
			if tc.name == "grants" {
				app, err := Start(ctx, dev)
				if err != nil {
					t.Fatal(err)
				}
				_, err = app.db.ExecContext(ctx, `INSERT INTO authorization_permission_sets(id,key,grants,created_at,updated_at) VALUES ('legacy','legacy',$1,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, `[{"resource":{"type":"resource","id":"removed"},"actions":[{"action":"export"}]},{"resource":{"type":"database.collection","id":"user"},"actions":[{"action":"update","policy":{"type":"database","fields":["nonexistentColumn"]}}]}]`)
				if closeErr := app.Close(); closeErr != nil {
					t.Fatal(closeErr)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			app, err := Start(ctx, dev)
			if err == nil {
				app.Close()
				t.Fatal("invalid authorization accepted in development")
			}
			for _, msg := range tc.messages {
				if !strings.Contains(err.Error(), msg) {
					t.Fatalf("missing development diagnostic %q: %v", msg, err)
				}
			}
			prod := load("production")
			app, err = Start(ctx, prod)
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "grants" {
				var count int
				if err := app.db.QueryRowContext(ctx, `SELECT count(*) FROM authorization_permission_sets WHERE key='legacy' AND grants::text LIKE '%nonexistentColumn%'`).Scan(&count); err != nil || count != 1 {
					t.Error("startup changed the stored permission set")
				}
			}
			if err := app.Close(); err != nil {
				t.Fatal(err)
			}
			files, err := filepath.Glob(filepath.Join(prod.Paths.Storage, "logs", "app.*.*.log"))
			if err != nil {
				t.Fatal(err)
			}
			var logs strings.Builder
			for _, path := range files {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				logs.Write(data)
			}
			for _, msg := range tc.messages {
				if !strings.Contains(logs.String(), msg) {
					t.Errorf("missing production diagnostic %q", msg)
				}
			}
		})
	}
}

func TestPostgresThirdPartyResources(t *testing.T) {
	root, env := stageThirdPartyPlugins(t, func(owner, slug string) string {
		return `
import { Hono } from 'hono';
import { authenticationToken } from '@nocobase/app-plugin-authentication';
import { authorizationToken } from '@nocobase/app-plugin-authorization';
import { ServiceProvider } from '@nocobase/service-provider';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineApiRoutes } from '@nocobase/app-server/router';
let resource;
class Orders extends ServiceProvider {
  name = 'local-orders';
  async boot() {
    const {resources, ui} = this.app.container.resolve(authorizationToken);
    ui.sections.add({name:'local.orders', title:'Shipping', parent:'business'});
    ui.place({type:'resource',id:'local.orders'}, {section:'local.orders'});
    resource = resources.define({id:'local.orders',title:'Orders',description:'Local shipments',actions:{
      view:{title:'View orders'},
      dispatch:{title:'Dispatch',requires:['view'],humanOnly:'Staff only',risk:'sensitive'},
    }});
    if (resources.get(resource.id).surface !== 'app' || resources.getAction(resource.id,'dispatch').requires[0] !== 'view'
      || resources.projection(resource.id).actions.length !== 2) throw new Error('Missing resource metadata');
  }
}
export default defineServerPlugin({ packageName:'` + owner + `', baseDir:import.meta.dirname, serviceProviders:[Orders],
  routes:[defineApiRoutes(app => {
    const router = new Hono();
    const auth = app.container.resolve(authenticationToken);
    const access = app.container.resolve(authorizationToken);
    const view = {resource,action:'view'}, dispatch = {resource,action:'dispatch'};
    const any = [dispatch,view];
    router.use('/localOrders/*',auth.required(),access.middleware());
    router.use('/guarded/*',auth.required(),access.guard(any));
    router.get('/guarded/orders', async c => {
      await c.var.authz.require(any);
      return c.json({id:c.var.authz.identity.principal.id,can:await c.var.authz.can(any),empty:await c.var.authz.can([])});
    });
    router.get('/inlineOrders',auth.required(),access.guard(dispatch),c => c.json(c.var.authz.identity.principal.id));
    router.get('/emptyOrders',auth.required(),access.middleware(),async c => {
      try { await c.var.authz.require([]); } catch (error) { return c.json(error.decision.reasons[0].code); }
      return c.json('allowed');
    });
    router.get('/localOrders/both',access.guard(view),access.guard(dispatch),c => c.json(true));
    router.get('/localOrders/last',async c => {
      try { await c.var.authz.require([view,{resource,action:'absent'}]); }
      catch (error) { return c.json(error.decision.reasons[0].code); }
      return c.json('allowed');
    });
    router.get('/localOrders/view',async c => {
      const authz = c.var.authz;
      await authz.require({resource,action:'view'});
      return c.json({userId:authz.identity.principal.id,dispatch:await authz.can({resource,action:'dispatch'})});
    });
    router.get('/localOrders/unrelated',async c => c.json(await c.var.authz.can({resource:{type:'resource',id:'authorization.roles'},action:'view'})));
    return router;
  })],
});`
	}, "orders")
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: env})
	if err != nil {
		t.Fatal(err)
	}
	app, err := Start(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := app.Close(); err != nil {
			t.Error(err)
		}
	}()
	request := pluginRequests(t, &app)
	login := func(user, password string) pluginSession {
		t.Helper()
		return request(nil, "POST", "auth/sign-in/username", `{"username":"`+user+`","password":"`+password+`"}`, 200, nil)
	}
	admin := login("testroot", env["INITIAL_ADMIN_PASSWORD"])
	const sets = "authorization/permissionSets"
	const route = "localOrders/view"
	var options struct {
		Data struct {
			Sections []struct {
				Name        string
				Subsections []struct {
					Name      string
					Title     any
					Resources []struct {
						ID, Surface        string
						Title, Description any
						Actions            []struct {
							Name, Risk       string
							Title, HumanOnly any
							Requires         []string
						}
					}
				}
			}
		}
	}
	request(admin, "GET", sets+"/options", "", 200, &options)
	found := 0
	for _, section := range options.Data.Sections {
		for _, group := range section.Subsections {
			for _, resource := range group.Resources {
				if resource.ID != "local.orders" {
					continue
				}
				found++
				if section.Name != "business" || group.Name != "local.orders" || group.Title != "Shipping" || resource.Surface != "app" || resource.Title != "Orders" || resource.Description != "Local shipments" || len(resource.Actions) != 2 || resource.Actions[0].Name != "view" {
					t.Fatal("incorrect resource placement, labels or action order")
				}
				a := resource.Actions[1]
				if a.Name != "dispatch" || a.Title != "Dispatch" || a.Risk != "sensitive" || a.HumanOnly != "Staff only" || !slices.Equal(a.Requires, []string{"view"}) {
					t.Fatalf("incorrect dispatch metadata: %+v", a)
				}
			}
		}
	}
	if found != 1 {
		t.Fatalf("expected one Orders entry, got %d", found)
	}
	var catalog struct {
		Data []struct {
			Key                       string
			GroupTitle, Title, Reason map[string]string
			Grantable                 *bool
		}
	}
	request(admin, "GET", "agents/actions", "", 200, &catalog)
	index := -1
	for i, item := range catalog.Data {
		if item.Key == "local.orders/dispatch" {
			index = i
			break
		}
	}
	if index < 0 {
		t.Fatal("dispatch is missing from the agent action catalog")
	}
	dispatch := catalog.Data[index]
	if dispatch.Grantable == nil || *dispatch.Grantable {
		t.Fatal("agent must not be eligible for human-only dispatch")
	}
	for want, label := range map[string]map[string]string{"Orders": dispatch.GroupTitle, "Dispatch": dispatch.Title, "Staff only": dispatch.Reason} {
		if ns, ok := label["ns"]; !ok || ns != "" || label["key"] != want {
			t.Errorf("incorrect agent translation for %q: %v", want, label)
		}
	}
	request(nil, "GET", route, "", 401, nil)
	request(admin, "GET", "localOrders/unrelated", "", 500, nil)
	var created struct{ Data struct{ ID string } }
	password := rand.Text()
	request(admin, "POST", "users", `{"username":"orderstaff","email":"staff@example.test","password":"`+password+`","name":"Staff"}`, 201, &created)
	staff := login("orderstaff", password)
	request(staff, "GET", route, "", 403, nil)
	request(nil, "GET", "inlineOrders", "", 401, nil)
	request(nil, "GET", "guarded/orders", "", 401, nil)
	var denied struct {
		Error struct{ Reason, Message string }
	}
	request(staff, "GET", "guarded/orders", "", 403, &denied)
	if denied.Error.Reason != "AUTHORIZATION_DENIED" || denied.Error.Message != "Authorization denied" {
		t.Fatal("guard must return the generic authorization denial")
	}
	var reason string
	request(staff, "GET", "localOrders/last", "", 200, &reason)
	if reason != "UNKNOWN_RESOURCE_ACTION" {
		t.Fatal("require must retain the last denial")
	}
	request(admin, "GET", "emptyOrders", "", 200, &reason)
	if reason != "EMPTY_CHECK" {
		t.Fatal("empty require must fail closed")
	}
	request(admin, "POST", sets, `{"key":"orderreader","grants":[{"resource":{"type":"resource","id":"local.orders"},"actions":[{"action":"view"}]}]}`, 201, nil)
	const assignments = sets + "/orderreader/assignments"
	request(admin, "POST", assignments, `{"id":"staff-reader","subject":{"type":"user","id":"`+created.Data.ID+`"}}`, 201, nil)
	var guarded struct {
		ID         string
		Can, Empty bool
	}
	request(staff, "GET", "guarded/orders", "", 200, &guarded)
	if guarded.ID != created.Data.ID || !guarded.Can || guarded.Empty {
		t.Fatal("guard must use the signed-in reader and accept any permitted action")
	}
	request(staff, "GET", "inlineOrders", "", 403, nil)
	request(staff, "GET", "localOrders/both", "", 403, nil)
	request(admin, "GET", "inlineOrders", "", 200, nil)
	request(admin, "GET", "localOrders/both", "", 200, nil)
	var response struct {
		UserID   string
		Dispatch bool
	}
	request(staff, "GET", route, "", 200, &response)
	if response.UserID == "" || response.UserID != created.Data.ID || response.Dispatch {
		t.Fatal("view grant must be scoped to the signed-in reader")
	}
	request(admin, "GET", route, "", 200, &response)
	if response.UserID == created.Data.ID || !response.Dispatch {
		t.Fatal("reader access leaked across requests")
	}
	request(admin, "DELETE", assignments+"/staff-reader", "", 204, nil)
	request(staff, "GET", "guarded/orders", "", 403, nil)
	request(staff, "GET", route, "", 403, nil)
}

func TestPostgresThirdPartyPermissionHeadings(t *testing.T) {
	for _, tc := range []struct{ name, second, rejected string }{
		{"owner replaces extension", `ui.sections.add({name:'shipping',parent:'business',title:'Shipping'});`, ""},
		{"conflicting parent", `ui.sections.add({name:'shipping',parent:'administration',title:'Shipping'});`, "shipping"},
		{"conflicting group", `ui.groups.add({name:'logistics',title:'Different'});`, "logistics"},
		{"reserved page", `ui.sections.add({name:'pages.page',parent:'business',title:'Other'});`, "pages.page"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, env := stageThirdPartyPlugins(t, func(owner, slug string) string {
				declaration := tc.second
				if slug == "delivery" {
					declaration = `ui.sections.add({name:'shipping',parent:'business',title:'Placeholder',extend:true});
    ui.groups.add({name:'logistics',title:'Logistics'});
    ui.place({type:'resource',id:'delivery.track'},{section:'shipping',group:'logistics'});
    resources.define({id:'delivery.track',title:'Track',actions:{view:{title:'View'}}});`
				}
				return `import {authorizationToken} from '@nocobase/app-plugin-authorization';
import {ServiceProvider} from '@nocobase/service-provider';
import {defineServerPlugin} from '@nocobase/app-server/plugins';
class Layout extends ServiceProvider {
  name='` + slug + `';
  async boot(){
    const {ui,resources} = this.app.container.resolve(authorizationToken);
    ` + declaration + `
  }
}
export default defineServerPlugin({packageName:'` + owner + `',baseDir:import.meta.dirname,serviceProviders:[Layout]});`
			}, "delivery", "shipping")
			cfg, err := config.Load(config.Options{Root: root, BaseEnv: env})
			if err != nil {
				t.Fatal(err)
			}
			app, err := Start(t.Context(), cfg)
			if err == nil {
				defer app.Close()
			}
			if tc.rejected != "" {
				if err == nil || !strings.Contains(err.Error(), tc.rejected) {
					t.Fatalf("expected conflict for %s, got %v", tc.rejected, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			request := pluginRequests(t, &app)
			admin := request(nil, "POST", "auth/sign-in/username", `{"username":"testroot","password":"`+env["INITIAL_ADMIN_PASSWORD"]+`"}`, 200, nil)
			var result struct {
				Data struct {
					Sections []struct {
						Name        string
						Subsections []struct {
							Name, Title any
							Resources   []struct{ ID, Group string }
						}
					}
				}
			}
			request(admin, "GET", "authorization/permissionSets/options", "", 200, &result)
			for _, section := range result.Data.Sections {
				for _, sub := range section.Subsections {
					if section.Name == "business" && sub.Name == "shipping" && sub.Title == "Shipping" && len(sub.Resources) == 1 && sub.Resources[0].ID == "delivery.track" && sub.Resources[0].Group == "logistics" {
						return
					}
				}
			}
			t.Fatal("missing owner title or extension resource")
		})
	}
}

func TestPostgresThirdPartyResourceOwnership(t *testing.T) {
	for _, tc := range []struct{ name, declaration string }{
		{"builtin", `id:'authorization.roles'`},
		{"alias", `id:'local.orders',legacyAliases:[{type:'settings',id:'authorization.roles'}]`},
		{"collection", `id:'local.orders',collection:'user'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, env := stageThirdPartyPlugins(t, func(owner, _ string) string {
				return `import {authorizationToken} from '@nocobase/app-plugin-authorization';
import {ServiceProvider} from '@nocobase/service-provider';
import {defineServerPlugin} from '@nocobase/app-server/plugins';
class Conflict extends ServiceProvider {
  name='conflict';
  async boot(){this.app.container.resolve(authorizationToken).resources.define({` + tc.declaration + `,title:'Conflict',actions:{custom:{title:'Custom'}}});}
}
export default defineServerPlugin({packageName:'` + owner + `',baseDir:import.meta.dirname,serviceProviders:[Conflict]});`
			}, "conflict")
			cfg, err := config.Load(config.Options{Root: root, BaseEnv: env})
			if err != nil {
				t.Fatal(err)
			}
			app, err := Start(t.Context(), cfg)
			if err == nil {
				app.Close()
				t.Fatal("accepted unauthorized resource")
			}
			if !strings.Contains(err.Error(), "unauthorized plugin resource") {
				t.Fatal(err)
			}
		})
	}
}
