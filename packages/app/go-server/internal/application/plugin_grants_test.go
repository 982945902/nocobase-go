package application

import (
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/foundation"
	"nocobase.local/server/internal/serverplugins"
)

func stageThirdPartyPlugins(t *testing.T, source func(owner, slug string) string, slugs ...string) (string, map[string]string) {
	t.Helper()
	return stageThirdPartyPluginPackages(t, nil, func(_, owner, slug string) string {
		return source(owner, slug)
	}, slugs...)
}

func stageThirdPartyPluginPackages(t *testing.T, stockPlugins []string, source func(pkg, owner, slug string) string, slugs ...string) (string, map[string]string) {
	t.Helper()
	ctx := t.Context()
	env := postgresEnv(t)
	env["APP_BASE_PATH"] = "/main"
	root, workspace := t.TempDir(), t.TempDir()
	stageTestApplication(t, root)
	dir := filepath.Join(root, "dist")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, foundation.CatalogFilename)
	data, err := os.ReadFile(path)
	check(err)
	var catalog map[string]any
	check(json.Unmarshal(data, &catalog))
	deps, err := filepath.Abs("../../../../examples/app-plugin-message-broker-example/node_modules")
	check(err)
	plugin, err := filepath.Abs("../../../../plugins/app-plugin-authorization")
	check(err)
	check(os.MkdirAll(filepath.Join(workspace, "node_modules/@nocobase"), 0700))
	for _, stock := range []string{"app-plugin-i18n", "app-plugin-authentication", "app-plugin-concurrency", "app-plugin-notification-providers", "app-plugin-notification-in-app", "app-plugin-message-broker", "app-plugin-authz-default-access", "app-plugin-authz-sharing-rules", "app-plugin-authz-restriction-rules", "app-plugin-table-views", "app-plugin-verification", "app-plugin-notification-web-push", "app-plugin-auth-ldap", "app-plugin-foundation", "app-plugin-database-explorer", "app-plugin-config", "app-plugin-template-print", "app-plugin-scheduler", "app-plugin-file", "app-plugin-api-keys", "app-plugin-demo-mode", "app-plugin-organization", "app-plugin-department", "app-plugin-users", "app-plugin-notification"} {
		path, err := filepath.Abs(filepath.Join("../../../../plugins", stock))
		check(err)
		check(os.Symlink(path, filepath.Join(workspace, "node_modules/@nocobase", stock)))
	}
	check(os.Symlink(plugin, filepath.Join(workspace, "node_modules/@nocobase/app-plugin-authorization")))
	register := func(name string) {
		catalog["plugins"] = append(catalog["plugins"].([]any), map[string]any{"packageName": name, "server": true, "installed": true, "entries": []string{"server"}})
	}
	for _, stock := range stockPlugins {
		register(stock)
	}
	for _, slug := range slugs {
		owner := "@local/app-plugin-" + slug
		pkg := filepath.Join(workspace, "node_modules", owner)
		check(os.MkdirAll(pkg, 0700))
		check(os.Symlink(deps, filepath.Join(pkg, "node_modules")))
		check(os.WriteFile(filepath.Join(pkg, "package.json"), []byte(`{"name":"`+owner+`","type":"module","exports":{"./server":"./server.ts"}}`), 0600))
		check(os.WriteFile(filepath.Join(pkg, "server.ts"), []byte(source(pkg, owner, slug)), 0600))
		register(owner)
	}
	data, err = json.Marshal(catalog)
	check(err)
	check(os.WriteFile(path, data, 0600))
	check(os.WriteFile(filepath.Join(dir, "openapi.json"), []byte(`{"paths":{}}`), 0600))
	const captureDSN = "NOCOBASE_TS_DATABASE_POSTGRES_DSN"
	previousDSN := os.Getenv(captureDSN)
	t.Setenv(captureDSN, "host="+env["DB_HOST"]+" user="+env["DB_USERNAME"]+" dbname=postgres sslmode=disable")
	check(serverplugins.Package(ctx, workspace, dir))
	t.Setenv(captureDSN, previousDSN)
	t.Setenv("PATH", t.TempDir())
	env["INITIAL_ADMIN_USERNAME"], env["INITIAL_ADMIN_PASSWORD"], env["AUTH_SECRET"] = "testroot", rand.Text(), rand.Text()+rand.Text()
	return root, env
}

func TestPostgresThirdPartyQueryGrants(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root, env := stageThirdPartyPlugins(t, func(owner, slug string) string {
		return `
import { Hono } from 'hono';
import { authenticationToken } from '@nocobase/app-plugin-authentication';
import { authorizationToken } from '@nocobase/app-plugin-authorization';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineApiRoutes } from '@nocobase/app-server/router';
import { databaseManagerToken } from '@nocobase/db';
export default defineServerPlugin({ packageName: '` + owner + `', baseDir: import.meta.dirname,
  routes: [defineApiRoutes(app => {
    const db = app.container.resolve(databaseManagerToken);
    const router = new Hono();
    const prefix = '/` + slug + `';
    router.use(prefix + '/*', app.container.resolve(authenticationToken).required(), app.container.resolve(authorizationToken).middleware());
    router.get(prefix + '/granted', async c => {
      if (!c.var.authz.identity.principal.id) throw new Error('missing caller');
      return c.json(await db.repository('parcel').findOne({filter:{id:'a'}}));
    });
    router.get(prefix + '/unissued', async c => c.json(await db.repository('parcel').withPolicy({read:{fields:['cost']}}).findMany()));
    router.get(prefix + '/list', async c => c.json(await db.connection().query.selectFrom('parcel').selectAll().execute()));
    router.get(prefix + '/hidden', async c => c.json(await db.connection().query.selectFrom('parcel').select('cost').execute()));
    router.get(prefix + '/users', async c => c.json(await db.connection().query.selectFrom('user').selectAll().execute()));
    router.post(prefix + '/ship', async c => c.json(await db.transaction(async tx => {
      await tx.query.updateTable('parcel').set({status:'sent'}).where('id','=','a').execute();
      return tx.repository('parcel').findOne({filter:{id:'a'}});
    })));
    router.post(prefix + '/parallel', async c => {
      const root = db.connection('default');
      const rows = root.repository('parcel');
      const failure = new Error('discard first');
      let expired;
      await Promise.all([
        db.transaction(async first => {
          expired = first;
          await first.repository('parcel').updateOne({filter: {id:'a'}, values: {status:'pending'}});
          await Promise.resolve();
          throw failure;
        }).catch(error => { if (error !== failure) throw error; }),
        root.transaction(async second => {
          const visible = await second.repository('parcel').findMany({filter:{id:'a'}, limit:1});
          if (visible[0].status !== 'kept' || Object.keys(visible[0]).length !== 2) throw new Error('uncommitted or hidden data');
          await second.repository('parcel').createOne({values:{id:'b',status:'new'}});
        }),
      ]);
      let refusals = 0;
      for (const operation of [
        () => expired.afterCommit(() => {}),
        () => expired.repository('parcel').count(),
        () => rows.findMany({filter:{cost:14}}),
        () => rows.findMany({select:s => s.fields('cost')}),
        () => rows.findMany({sort:s => s.field('cost').desc()}),
        () => rows.deleteMany({filter:{status:'kept'}}),
        () => rows.deleteMany({filter:{}}),
        () => rows.updateMany({filter:{id:'b'},values:{cost:99}}),
      ]) {
        try { await operation(); } catch { refusals++; }
      }
      const page = await rows.findMany({filter:f => f.string('status').eq('new'),sort:s => s.field('id').desc(),select:s => s.fields('id'),limit:1});
      if (page[0].id !== 'b' || Object.keys(page[0]).length !== 1) throw new Error('projection leaked a field');
      const count = await db.repository('parcel').count();
      const exists = await rows.exists({filter:{id:'b'}});
      const updated = await rows.updateMany({filter:{status:'new'},values:{status:'shipped'}});
      const deleted = await rows.deleteOne({filter:{id:'b'}});
      const missing = await rows.deleteMany({filter:{id:'b'}});
      try {
        await root.transaction(async tx => {
          tx.afterCommit(() => { throw new Error('unexpected commit'); });
          tx.afterRollback(() => { refusals++; });
          await tx.repository('parcel').createOne({values:{id:'c',status:'deferred-error'}});
        });
      } catch (error) {
        if (await rows.exists({filter:{id:'c'}})) throw new Error('failed commit persisted');
      }
      return c.json([refusals,count,exists,updated.updatedCount,deleted.deleted,missing.deletedCount]);
    });
    router.post(prefix + '/savepoints', async c => {
      const events = [];
      const root = db.connection();
      const fail = new Error('undo');
      root.afterCommit(() => events.push('outside'));
      root.afterRollback(() => events.push('unexpected'));
      await root.transaction(async tx => {
        tx.afterCommit(() => { throw new Error('post-commit callback rejected'); });
        tx.afterCommit(() => events.push('parent'));
        await tx.transaction(async child => {
          child.afterRollback(() => events.push('unexpected'));
          child.afterCommit(async () => {
            if (!(await child.client()).isCompleted()) throw new Error('transaction is still active');
            const rows = await root.query.selectFrom('parcel').selectAll().execute();
            events.push(rows[0].status);
          });
          await child.query.updateTable('parcel').set({status:'kept'}).where('id','=','a').execute();
        });
        try {
          await tx.transaction(async child => {
            child.afterCommit(() => events.push('unexpected'));
            child.afterRollback(e => { if (e === fail) events.push('savepoint'); });
            await child.query.updateTable('parcel').set({status:'discarded'}).where('id','=','a').execute();
            throw fail;
          });
        } catch (e) { if (e !== fail) throw e; }
        events.push('before commit');
      });
      try {
        await db.transaction(async tx => {
          tx.afterRollback(e => { if (e === fail) events.push('abort'); });
          await tx.transaction(async child => {
            child.afterRollback(e => { if (e === fail) events.push('released'); });
            child.afterCommit(() => events.push('unexpected'));
            await child.query.updateTable('parcel').set({status:'lost'}).where('id','=','a').execute();
          });
          throw fail;
        });
      } catch (e) { if (e !== fail) throw e; }
      return c.json(events);
    });
    router.post(prefix + '/rollback', async c => c.json(await db.transaction(async tx => {
      await tx.query.updateTable('parcel').set({status:'lost'}).where('id','=','a').execute();
      return tx.query.deleteFrom('parcel').where('status','=','lost').execute();
    })));
    return router;
  })],
});`
	}, "dispatch", "other")
	load := func(settings string) config.Config {
		t.Helper()
		check(os.WriteFile(filepath.Join(root, "config.json"), []byte(settings), 0600))
		cfg, err := config.Load(config.Options{Root: root, BaseEnv: env})
		check(err)
		return cfg
	}
	const settings = `{"pluginQueryGrants":{"@local/app-plugin-dispatch":{"parcel":{"select":["id","status"],"insert":["id","status"],"update":["id","status"],"delete":["id"]}}}}`
	cfg := load(settings)
	check(Provision(ctx, cfg))
	db, err := sql.Open("pgx", "host="+env["DB_HOST"]+" user="+env["DB_USERNAME"]+" dbname="+env["DB_DATABASE"]+" sslmode=disable")
	check(err)
	defer db.Close()
	_, err = db.ExecContext(ctx, `CREATE TABLE parcel (id text PRIMARY KEY, status text NOT NULL, cost integer, unlisted text);
INSERT INTO parcel VALUES ('a','new',14,'private');
CREATE TABLE allowed_status (status text PRIMARY KEY);
INSERT INTO allowed_status VALUES ('new'),('sent'),('kept'),('lost'),('discarded'),('shipped'),('pending');
ALTER TABLE parcel ADD FOREIGN KEY (status) REFERENCES allowed_status (status) DEFERRABLE INITIALLY DEFERRED;
INSERT INTO __nocobase_collection_metadata(name,document,revision,created_at,updated_at) VALUES ('parcel','{"version":1,"name":"parcel","fields":{"id":{"type":"string"},"status":{"type":"string"},"cost":{"type":"integer"}}}',1,now(),now())`)
	check(err)
	app, err := Start(ctx, cfg)
	check(err)
	defer func() {
		if app != nil {
			check(app.Close())
		}
	}()
	send := pluginRequests(t, &app)
	send(nil, "GET", "dispatch/list", "", 401, nil)
	account := send(nil, "POST", "auth/sign-in/username", `{"username":"testroot","password":"`+env["INITIAL_ADMIN_PASSWORD"]+`"}`, 200, nil)
	var row map[string]any
	send(account, "GET", "dispatch/granted", "", 200, &row)
	if len(row) != 2 || row["status"] != "new" || row["id"] != "a" {
		t.Fatal("authorized repository ignored column grants", row)
	}
	send(account, "GET", "other/granted", "", 500, nil)
	send(account, "GET", "dispatch/unissued", "", 500, nil)
	send(account, "POST", "dispatch/ship", "{}", 200, &row)
	if len(row) != 2 || row["status"] != "sent" || row["id"] != "a" {
		t.Fatal("unexpected transactional projection", row)
	}
	send(account, "POST", "dispatch/rollback", "{}", 500, nil)
	for _, route := range []string{"dispatch/hidden", "dispatch/users", "other/list"} {
		send(account, "GET", route, "", 500, nil)
	}
	var rows []map[string]any
	send(account, "GET", "dispatch/list", "", 200, &rows)
	if len(rows) != 1 || len(rows[0]) != 2 || rows[0]["status"] != "sent" {
		t.Fatal("failed transaction changed data or exposed extra columns", rows)
	}
	var callbacks []string
	send(account, "POST", "dispatch/savepoints", "{}", 200, &callbacks)
	if got := strings.Join(callbacks, ","); got != "outside,savepoint,before commit,parent,kept,abort,released" {
		t.Fatalf("transaction callbacks in wrong phase or order: %s", got)
	}
	send(account, "GET", "dispatch/list", "", 200, &rows)
	if len(rows) != 1 || rows[0]["status"] != "kept" {
		t.Fatal("released write survived its enclosing rollback", rows)
	}
	var parallel json.RawMessage
	send(account, "POST", "dispatch/parallel", "{}", 200, &parallel)
	if string(parallel) != `[9,2,true,1,true,0]` {
		t.Fatalf("concurrent visibility or repository grants: %s", parallel)
	}
	send(account, "GET", "dispatch/list", "", 200, &rows)
	if len(rows) != 1 || rows[0]["status"] != "kept" {
		t.Fatal("parallel root transactions crossed", rows)
	}
	check(app.Close())
	app = nil
	for _, invalid := range []string{"unlisted", "missing"} {
		app, err = Start(ctx, load(strings.ReplaceAll(settings, "status", invalid)))
		if err == nil || !strings.Contains(err.Error(), "undeclared field parcel."+invalid) {
			t.Fatalf("unexpected startup result for %s: %v", invalid, err)
		}
	}
	for _, table := range []string{"session", "account", "agSecrets"} {
		app, err = Start(ctx, load(`{"pluginQueryGrants":{"@local/app-plugin-dispatch":{"`+table+`":{"select":["id"]}}}}`))
		if err == nil || !strings.Contains(err.Error(), "belongs to the application") {
			t.Fatalf("expected protected collection rejection for %s, got %v", table, err)
		}
	}
	app, err = Start(ctx, load(`{}`))
	check(err)
	send(account, "GET", "dispatch/list", "", 500, nil)
}
