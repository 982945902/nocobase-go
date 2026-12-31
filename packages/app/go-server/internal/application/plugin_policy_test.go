package application

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/sqlsyntax"
	"nocobase.local/server/internal/tsquery"
	"nocobase.local/server/internal/tsroutes"
)

func TestPostgresPluginActionScopes(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	workspace := t.TempDir()
	deps, err := filepath.Abs("../../../../examples/app-plugin-authorization-example/node_modules")
	check(err)
	check(os.Symlink(deps, filepath.Join(workspace, "node_modules")))
	entry := filepath.Join(workspace, "plugin.ts")
	check(os.WriteFile(entry, []byte(`
import { Hono } from 'hono';
import { authenticationToken } from '@nocobase/app-plugin-authentication';
import { authorizationToken } from '@nocobase/app-plugin-authorization';
import { ServiceProvider } from '@nocobase/service-provider';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineApiRoutes } from '@nocobase/app-server/router';
import { databaseManagerToken } from '@nocobase/db';
import { defineRecordAccess } from '@nocobase/authorization/core';
import { buildFilter } from '@nocobase/repository-input';
class Ledger extends ServiceProvider {
  name = 'local-ledger';
  async boot() {
    const {resources,recordAccess} = this.app.container.resolve(authorizationToken);
    recordAccess.define(defineRecordAccess('ledger.mine', access => access
      .title({ns:'ledger',key:'mine'}).collections('ledgerNotes').personal()
      .resolver(({principal,collection,action,params}) => {
        if (collection !== 'ledgerNotes') throw Error('incorrect selector collection');
        if (action === 'update' && params === undefined) return false;
        if (action !== 'read') throw Error('incorrect selector operation');
        if (params !== undefined) return params.filter;
        return buildFilter(f => f.string('authorId').eq(principal.id));
      })));
    const shared = {key:'customFilter',params:{filter:buildFilter(f => f.boolean('shared').isTrue())}};
    resources.define({id:'ledger', title:'Ledger', collection:'ledgerEntries', actions:{
      view:{}, create:{}, approve:{}, archive:{on:'delete'},
    }});
    const malformed = {kind:'condition',operator:'$eq',path:['entry','status'],value:'pending'};
    const invalid = {
      path:malformed,
      wrongVersion:{kind:'filter',version:2,root:{kind:'group',logic:'and',items:[]}},
      wrongTarget:{kind:'filter',version:1,collection:'ledgerEntries',root:{kind:'group',logic:'and',items:[]}},
      wrongRoot:{kind:'filter',version:1,root:{...malformed,path:['title']}},
    };
    resources.define({id:'workflow', title:'Workflow', collections:{entry:'ledgerEntries',note:'ledgerNotes'}, actions:{
      ...Object.fromEntries(Object.entries(invalid).map(([name,filter]) => [name,{scopes:[{slot:'entry',on:'read',
        relations:{notes:{fields:['title'],recordAccess:['allRecords',{key:'ledger.mine',params:{filter}}]}}}]}])),
      both:{scopes:[{slot:'entry',on:'read',fields:['id','status']},{slot:'note',on:'read',fields:['title']}]},
      amend:{scopes:[{slot:'entry',on:'update',fields:['status'],relations:{notes:{recordAccess:['ledger.mine'],connect:{}}}}]},
      noConnect:{scopes:[{slot:'entry',on:'update',fields:['status'],relations:{notes:{connect:false,set:false}}}]},
      edit:{scopes:[{slot:'entry',on:'update',fields:['status']}]},
      inspect:{scopes:[{slot:'entry',on:'read',fields:['id'],relations:{
        notes:{fields:['title'],recordAccess:['ledger.mine',shared],relations:{
          entry:{fields:['status'],recordAccess:['allRecords']},
        }},
      }}]},
      hidden:{scopes:[{slot:'entry',on:'read',fields:['id'],relations:{notes:{fields:'*',recordAccess:[]}}}]},
    }});
  }
}
export default defineServerPlugin({ packageName:'@local/ledger', baseDir:import.meta.dirname, serviceProviders:[Ledger],
  routes:[defineApiRoutes(app => {
    const router = new Hono();
    const repo = app.container.resolve(databaseManagerToken).repository('ledgerEntries');
    router.use('/ledger/*', app.container.resolve(authenticationToken).required(), app.container.resolve(authorizationToken).middleware());
    router.post('/ledger/:step', async c => {
      const auth = c.var.authz, step = c.req.param('step');
      const check = (action,id='ledger') => ({resource:{type:'resource',id},action});
      const filter = {id:'a'};
      if (step === 'single') {
        try { await auth.policy(check('edit','workflow')); } catch (error) { return c.json(error.decision.reasons[0].code); }
      }
      if (['path','wrongVersion','wrongTarget','wrongRoot'].includes(step)) {
        await auth.policies(check(step,'workflow'));
        return c.json(true);
      }
      if (step === 'amend' || step === 'noConnect') {
        const {entry:read} = await auth.policies(check('inspect','workflow'));
        const {entry:write} = await auth.policies(check(step,'workflow'));
        return c.json([read.read.relations.notes.scope.collection,write.update.relations]);
      }
      if (step === 'both') {
        const {entry} = await auth.policies(check('inspect','workflow'));
        const action = check('both','workflow');
        if (!(await auth.can(action))) throw Error('action not available');
        try {
          const policies = await auth.policies(action);
          const notes = app.container.resolve(databaseManagerToken).repository('ledgerNotes');
          return c.json([await repo.withPolicy(policies.entry).count(),await notes.withPolicy(policies.note).count()]);
        } catch (error) {
          if (error.decision?.reasons[0].code !== 'NO_RECORD_ACCESS' || error.decision.slots) throw error;
        }
        const guessed = {read:{scope:true,fields:['id','status'],relations:false},create:false,update:false,delete:false};
        let blocked = false;
        try { await repo.withPolicy(guessed).count(); } catch { blocked = true; }
        return c.json({blocked,retained:await repo.withPolicy(entry).count()});
      }
      if (step === 'inspect' || step === 'hidden') {
        const {entry} = await auth.policies(check(step,'workflow'));
        if (step === 'hidden') return c.json(!!entry.read.relations.notes);
        const row = await repo.withPolicy(entry).findOne({filter,select:{kind:'select',version:1,root:{
          kind:'selection',fields:['id'],includes:[{kind:'include',relation:'notes',select:{kind:'selection',fields:['title'],
            includes:[{kind:'include',relation:'entry',select:{kind:'selection',fields:['status']}}]}}]}}});
        row.notes.sort((a,b) => a.title.localeCompare(b.title));
        return c.json(row);
      }
      if (step === 'limited') {
        const {entry} = await auth.policies(check('edit','workflow'));
        return c.json(await repo.withPolicy(entry).updateOne({filter,values:{status:'limited'}}));
      }
      const policy = await auth.policy(check(step === 'forged' || step === 'textGroup' ? 'view' : step));
      if (step === 'create') return c.json(policy);
      if (step === 'forged') return c.json(await repo.withPolicy({...policy,delete:{scope:true}}).deleteOne({filter}));
      const bound = repo.withPolicy(policy);
      if (step === 'approve') return c.json(await bound.updateOne({filter,values:{status:'approved'}}));
      if (step === 'archive') { await bound.deleteOne({filter}); return c.json({deleted:true}); }
      const aggregate = {kind:'aggregate',version:1,items:[{kind:'count',alias:'total'}]};
      if (step === 'textGroup') return c.json(await bound.groupBy({by:['id'],aggregate}));
      return c.json({exists:await bound.exists({filter}), stats:await bound.aggregate({aggregate}), groups:await bound.groupBy({by:['status'],aggregate})});
    });
    return router;
  })] });`), 0600))
	bundle := filepath.Join(workspace, "plugin.js")
	check(tsroutes.Package(entry, bundle))
	cfg, password := stagePostgresPlugins(t, `{}`)
	app, err := Start(ctx, cfg)
	check(err)
	defer func() { check(app.Close()) }()
	_, err = app.db.ExecContext(ctx, `CREATE TABLE ledger_entries (id text PRIMARY KEY DEFAULT 'new', status varchar(32) NOT NULL);
		INSERT INTO ledger_entries VALUES ('a','pending');
		CREATE TABLE ledger_notes (id varchar(32) PRIMARY KEY, entry_id text REFERENCES ledger_entries ON DELETE CASCADE, author_id varchar(128), title text NOT NULL, shared boolean NOT NULL);
		INSERT INTO __nocobase_collection_metadata (name,document,revision,created_at,updated_at) VALUES
		('ledgerEntries','{"version":1,"name":"ledgerEntries","relations":{"notes":{"type":"hasMany","target":"ledgerNotes","foreignKey":"entryId"}}}',1,now(),now()),
		('ledgerNotes','{"version":1,"name":"ledgerNotes","relations":{"entry":{"type":"belongsTo","target":"ledgerEntries","foreignKey":"entryId"}}}',1,now(),now())`)
	check(err)
	catalog, err := collection.LoadDialect(ctx, app.db, "postgres", "public")
	check(err)
	plugin, err := tsroutes.Prepare(ctx, tsroutes.Options{
		Entry: bundle, Compiler: moe.Compiler{}, AuthenticateUser: func(r *http.Request) (string, error) {
			principal, err := app.principal(r)
			return principal.ID, err
		},
		Authorization: &tsroutes.AuthorizationBinding{
			Service: app.authz, Permissions: app.permissions, Catalog: catalog,
			Resources: []string{"ledger", "workflow"}, Collections: []string{"ledgerEntries", "ledgerNotes"},
			Selectors: []string{"ledger.mine"}, SelectorQuery: tsquery.New(app.db, sqlsyntax.PostgreSQL, catalog, nil),
		},
	})
	check(err)
	defer func() { check(plugin.Shutdown(context.Background())) }()
	check(plugin.Boot(ctx))
	mux := http.NewServeMux()
	check(plugin.Register(mux, nil))
	check(plugin.Start(ctx))
	check(plugin.Ready(ctx))
	request := pluginRequests(t, &app)
	var login struct{ User struct{ ID string } }
	admin := request(nil, http.MethodPost, "auth/sign-in/username", fmt.Sprintf(`{"username":"testroot","password":%q}`, password), 200, &login)
	var staff struct{ Data struct{ ID string } }
	request(admin, "POST", "users", fmt.Sprintf(`{"username":"ledgerstaff","name":"Ledger","email":"ledger@example.test","password":%q}`, password), 201, &staff)
	reader := request(nil, "POST", "auth/sign-in/username", fmt.Sprintf(`{"username":"ledgerstaff","password":%q}`, password), 200, nil)
	_, err = app.db.ExecContext(ctx, `INSERT INTO ledger_notes VALUES ('one','a',?,'admin',false), ('two','a',?,'staff',false), ('three','a',null,'shared',true), ('four','a',null,'private',false)`, login.User.ID, staff.Data.ID)
	check(err)
	call := func(session pluginSession, step string, status int, expected string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "http://localhost:13000/api/ledger/"+step, nil)
		r.Header.Set("Origin", "http://localhost:13000")
		for _, cookie := range session {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != status {
			var problem struct{ Error struct{ Reason string } }
			_ = json.Unmarshal(w.Body.Bytes(), &problem)
			t.Fatalf("%s: HTTP %d (%s), want %d", step, w.Code, problem.Error.Reason, status)
		}
		if step == "textGroup" {
			var problem struct{ Error struct{ Reason string } }
			check(json.Unmarshal(w.Body.Bytes(), &problem))
			if problem.Error.Reason != "FIELD_CAPABILITY_NOT_SUPPORTED" {
				t.Fatalf("unexpected text grouping rejection: %s", problem.Error.Reason)
			}
		}
		if expected != "" {
			var got, want any
			check(json.Unmarshal(w.Body.Bytes(), &got))
			check(json.Unmarshal([]byte(expected), &want))
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s: unexpected policy or repository result", step)
			}
		}
	}
	call(nil, "archive", 401, "")
	call(admin, "single", 200, `"SINGLE_COLLECTION_REQUIRED"`)
	call(admin, "create", 200, `{"read":false,"create":{"scope":true,"fields":["status"],"relations":false},"update":false,"delete":false}`)
	call(admin, "forged", 500, "")
	call(admin, "textGroup", 400, "")
	call(admin, "view", 200, `{"exists":true,"stats":{"total":1},"groups":[{"status":"pending","total":1}]}`)
	call(admin, "hidden", 200, `false`)
	const adminNotes = `{"id":"a","notes":[{"title":"admin","entry":{"status":"pending"}},{"title":"shared","entry":{"status":"pending"}}]}`
	call(admin, "inspect", 200, adminNotes)
	call(reader, "inspect", 403, "")
	call(admin, "both", 200, `[1,4]`)
	call(admin, "amend", 200, `["ledgerNotes",false]`)
	call(admin, "noConnect", 200, `["ledgerNotes",{"notes":{"scope":true}}]`)
	for _, step := range []string{"path", "wrongVersion", "wrongTarget", "wrongRoot"} {
		call(admin, step, 500, "")
	}
	request(admin, "POST", "authorization/permissionSets", `{"key":"ledgerreader","grants":[{"resource":{"type":"resource","id":"workflow"},"actions":[{"action":"inspect","policy":{"type":"composite","scopes":{"entry":{"type":"all"}}}},{"action":"both","policy":{"type":"composite","scopes":{"entry":{"type":"all"}}}}]}]}`, 201, nil)
	request(admin, "POST", "authorization/permissionSets/ledgerreader/assignments", `{"id":"staff-ledger","subject":{"type":"user","id":"`+staff.Data.ID+`"}}`, 201, nil)
	call(reader, "inspect", 200, `{"id":"a","notes":[{"title":"shared","entry":{"status":"pending"}},{"title":"staff","entry":{"status":"pending"}}]}`)
	call(reader, "both", 200, `{"blocked":true,"retained":1}`)
	call(admin, "inspect", 200, adminNotes)
	call(admin, "limited", 200, `{"record":{"status":"limited"},"createdTargets":[]}`)
	call(admin, "approve", 200, `{"record":{"status":"approved","id":"a"},"createdTargets":[]}`)
	call(admin, "archive", 200, `{"deleted":true}`)
	call(admin, "view", 200, `{"exists":false,"stats":{"total":0},"groups":[]}`)
}
