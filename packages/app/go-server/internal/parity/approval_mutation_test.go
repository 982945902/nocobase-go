package parity

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/application"
	"nocobase.local/server/internal/approvals"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/provider"
)

const approvalParityKey = "travel-request"

const travelPluginName = "@local/app-plugin-travel-functions"
const travelPlugin = `import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { ServiceProvider } from '@nocobase/service-provider';
import { z } from 'zod';
import { defineApprovalFunction, approvalFunctionsToken } from '@nocobase/app-plugin-approvals/server';
import { approvalFunctionsToken as token } from '@nocobase/app-plugin-approvals/server/tokens';
class Travel extends ServiceProvider {
  name = 'travel/functions';
  async boot() {
    const registry = this.app.container.resolve(approvalFunctionsToken);
    if (this.app.container.resolve(token) !== registry) throw Error('Registry mismatch');
    let committed = 0;
    const delivered = new Set();
    let firstAttempt;
    function receive(ctx, hours) {
      if (ctx.delivery !== 'async' || 'transaction' in ctx || 'db' in ctx || 'afterCommit' in ctx || 'setRefKey' in ctx ||
          ctx.container.resolve(token) !== registry || ctx.signal.aborted || !ctx.actor.id || !ctx.idempotencyKey.startsWith('approvalFlows:document:v1:') ||
          hours !== 24 || delivered.has(ctx.idempotencyKey)) throw Error('Invalid delivery');
      delivered.add(ctx.idempotencyKey);
    }
    registry.register(defineApprovalFunction({name:'travel.notify', title:'Notify applicant', delivery:'async', readOnly:false,
      args:z.object({hours:z.number().positive()}), result:z.boolean(), async run(ctx,{hours}) {
        if (!firstAttempt) { firstAttempt = ctx.idempotencyKey; return 'invalid result'; }
        if (firstAttempt !== ctx.idempotencyKey) throw Error('Changed retry identity');
        receive(ctx,hours);
        return true;
      }}));
    registry.register(defineApprovalFunction({name:'travel.submit', title:'Submit trip', readOnly:false,
      args:z.object({hours:z.number().int().positive()}), result:z.string(),
      async run(ctx, {hours}) {
        if (ctx.delivery !== 'sync' || ctx.transaction !== ctx.db || !ctx.db || !ctx.actor.id ||
            ctx.container.resolve(token) !== registry || !ctx.idempotencyKey.includes('afterStart') || ctx.signal.aborted) throw Error('Missing context');
        const ledger = ctx.transaction.repository('travelLedger');
        const filter = {id:'1'};
        const before = await ledger.findOne({filter});
        if ((await ledger.findMany({filter,limit:1})).length !== 1) throw Error('Missing ledger');
        const changed = await ledger.updateMany({filter,values:{hours:{increment:hours}}});
        const after = await ctx.db.repository('travelLedger').findOne({filter});
        if (before.hours !== 0 || changed.updatedCount !== 1 || after.hours !== hours) throw Error('Ledger mismatch');
        await ctx.setRefKey('travel:submitted:' + (hours + 77));
        ctx.afterCommit(async () => { throw Error('Delivery failed'); });
        ctx.afterCommit(() => { committed++; });
        return ctx.actor.id;
      }}));
    registry.register(defineApprovalFunction({name:'travel.hours', title:'Working hours', delivery:'both', readOnly:true, timeoutMs:400,
      args:z.object({days:z.number().int(), perDay:z.number().default(8)}), result:z.number().int(),
      async run(ctx, {days,perDay}) { if (ctx.delivery === 'async') receive(ctx,days * perDay); return days * perDay; }}));
    registry.register(defineApprovalFunction({name:'travel.committed', title:'Committed trips', readOnly:true,
      args:z.object({}), result:z.number().int(), run() { return committed + delivered.size; }}));
  }
}
export default defineServerPlugin({packageName:'` + travelPluginName + `',baseDir:import.meta.dirname,serviceProviders:[Travel]});`

const travelOutbox = `import { approvalExtensionsToken, approvalLifecycleRuntimeToken } from '@nocobase/app-plugin-approvals/server/tokens';
import { enqueueEffect, latestTransition, lifecycleDefinitionName, readEffects } from '@nocobase/app-plugin-approvals/server/spi';
import { databaseManagerToken } from '@nocobase/db';
class TravelOutbox extends ServiceProvider {
  name = 'travel/outbox';
  register() {
    const container = this.app.container, lifecycle = lifecycleDefinitionName(), effect = 'travel:delivery';
    container.resolve(approvalExtensionsToken).hookAdapter = () => ({
      async execute() { throw Error('No external adapter'); },
      async enqueueFunction(input,name,args,optional) {
        const db = input.tx.handle, recordId = input.context.document.id, now = input.tx.now;
        const transitionId = await latestTransition(db,lifecycle,recordId);
        const id = await enqueueEffect(db,{transitionId,lifecycle,recordId,effect,stayBound:false,status:'queued',attempts:0,
          maxAttempts:2,createdAt:now,updatedAt:now,payload:{name,args,actor:input.context.actor,optional}});
        input.tx.afterCommit(() => container.resolve(approvalLifecycleRuntimeToken).dispatchEffect(id));
      },
      effect(deliver) {
        return {name:effect, async run({idempotencyKey,signal}) {
          const db = container.resolve(databaseManagerToken).connection();
          const {payload} = await readEffects(db).findOne({filter:{id:idempotencyKey.split(':').pop()}});
          await deliver({...payload,idempotencyKey},signal);
        }};
      },
    });
  }
}
`

func originalTravelProvider(t *testing.T, dist string) string {
	t.Helper()
	original := travelOutbox + strings.Replace(travelPlugin, "serviceProviders:[Travel]", "serviceProviders:[TravelOutbox,Travel]", 1)
	return originalProviderFixtures(t, dist, providerFixture{travelPluginName, original})
}

func originalProviderFixtures(t *testing.T, dist string, fixtures ...providerFixture) string {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	entries, err := os.ReadDir(dist)
	check(err)
	for _, entry := range entries {
		from, to := filepath.Join(dist, entry.Name()), filepath.Join(root, entry.Name())
		if entry.Name() == "server" || entry.Name() == "cli" {
			check(os.CopyFS(to, os.DirFS(from)))
		} else {
			check(os.Symlink(from, to))
		}
	}
	server := filepath.Join(root, "server")
	check(os.Rename(filepath.Join(server, "plugins.js"), filepath.Join(server, "stock.js")))
	entry := `import stock from './stock.js';
import {defineServerPlugins} from '@nocobase/app-server/plugins';
const plugins = [...stock.plugins];
`
	for i, fixture := range fixtures {
		name := fmt.Sprintf("fixture%d", i)
		plugin := filepath.Join(server, name)
		check(os.Mkdir(plugin, 0700))
		check(os.WriteFile(filepath.Join(plugin, "package.json"), []byte(`{"name":"`+fixture.name+`","type":"module","version":"1.0.0"}`), 0600))
		check(os.WriteFile(filepath.Join(plugin, "index.js"), []byte(fixture.source), 0600))
		entry += fmt.Sprintf("import %s from './%s/index.js';\nplugins.push(%s);\n", name, name, name)
	}
	check(os.WriteFile(filepath.Join(server, "plugins.js"), []byte(entry+`export default defineServerPlugins(plugins);`), 0600))
	return root
}

type travelPolicy struct{}

func (travelPolicy) AuthorizeCollection(_ context.Context, req approvals.HookRequest, target *collection.Collection) (authorization.RecordPolicy, []string, error) {
	if req.Transaction == nil || req.ApprovalKey != approvalParityKey || req.ActorID == "" || req.Event != "afterStart" || target.Name != "travelLedger" || (req.Operation != "read" && req.Operation != "update") {
		return authorization.RecordPolicy{}, nil, errors.New("unavailable travel ledger operation")
	}
	return authorization.RecordPolicy{Collection: target.Name, Operation: req.Operation, IDs: []string{"1"}}, []string{"id", "hours"}, nil
}

func (travelPolicy) EffectName() string { return "travel:delivery" }

func (p travelPolicy) Invoke(ctx context.Context, req approvals.HookRequest) (any, error) {
	if req.Capability != "enqueue" || req.Transaction == nil || req.Event != "afterStart" || req.Before {
		return nil, errors.New("no external travel adapter")
	}
	payload, err := json.Marshal(record{"name": req.Target, "args": req.Input["args"], "actor": record{"id": req.ActorID}, "optional": req.Input["options"].(record)["optional"] == true})
	if err != nil {
		return nil, err
	}
	_, err = req.Transaction.ExecContext(ctx, `INSERT INTO approval_flow_effect_runs
		(transition_id,lifecycle,record_id,effect,stay_bound,status,attempts,max_attempts,payload,created_at,updated_at)
		SELECT id,lifecycle,record_id,$1,false,'queued',0,2,$2,now(),now() FROM approval_flow_transitions
		WHERE lifecycle='approvalFlows:document:v1' AND record_id=$3 ORDER BY id DESC LIMIT 1`, p.EffectName(), string(payload), req.DocumentID)
	return nil, err
}

func (travelPolicy) Deliver(_ context.Context, effect approvals.HookEffect, deliver func(string, any, map[string]any) error) error {
	var item struct {
		Name  string
		Actor record
		Args  any
	}
	if err := json.Unmarshal(effect.Payload, &item); err != nil {
		return err
	}
	return deliver(item.Name, item.Args, item.Actor)
}

func TestPostgresApprovalMutationParity(t *testing.T) {
	t.Run("standard", func(t *testing.T) { compareApprovalFlow(t, false) })
	t.Run("hooks", func(t *testing.T) { compareApprovalFlow(t, true) })
}

func compareApprovalFlow(t *testing.T, hooks bool) {
	upstream, packaged := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	host, username := os.Getenv("NB_DATABASE_TEST_PG_HOST"), os.Getenv("NB_DATABASE_TEST_PG_USERNAME")
	if upstream == "" || packaged == "" || host == "" || username == "" {
		t.Skip("requires the original and native extended distributions and a private PostgreSQL Unix socket")
	}
	requirePairedPlugin(t, upstream, packaged, "@nocobase/app-plugin-approvals")
	if !filepath.IsAbs(host) {
		t.Fatal("PostgreSQL host must be an absolute Unix socket directory")
	}
	if info, err := os.Stat(filepath.Join(host, ".s.PGSQL.5432")); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatal("private PostgreSQL Unix socket unavailable")
	}
	connection := func(database string) *sql.DB {
		t.Helper()
		dsn := url.URL{Scheme: "postgresql", User: url.User(username), Path: "/" + database, RawQuery: url.Values{
			"host": {host}, "port": {"5432"}, "sslmode": {"disable"},
		}.Encode()}
		db, err := sql.Open("pgx", dsn.String())
		if err != nil {
			t.Fatal("could not configure PostgreSQL test connection")
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	admin := connection("postgres")
	createDatabase := func() string {
		t.Helper()
		name := "nb_approval_" + strings.ToLower(rand.Text())
		if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+name+" TEMPLATE template0"); err != nil {
			t.Fatal("could not create disposable PostgreSQL database")
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := admin.ExecContext(ctx, "DROP DATABASE "+name); err != nil {
				t.Error("could not drop disposable PostgreSQL database")
			}
		})
		return name
	}
	originalDB, nativeDB := createDatabase(), createDatabase()
	fixture := t.TempDir()
	dir := filepath.Join(fixture, approvalParityKey)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"approval.json":    `{"name":"Travel request","title":"{{purpose}}","summary":["days"]}`,
		"model.json":       `{"fields":[{"name":"purpose","type":"string"},{"name":"days","type":"integer"},{"name":"decision","type":"string"}]}`,
		"flow.json":        `{"start":{"allUsers":true},"nodes":[{"key":"review","type":"approve","name":"Travel review","assignee":{"type":"env"}}]}`,
		"permissions.json": `{"fields":{"purpose":{"start":"req","resubmit":"req","review":"read"},"days":{"start":"req","resubmit":"req","review":"read"},"decision":{"start":"read","resubmit":"read","review":"req"}}}`,
	}
	if hooks {
		if err := os.Mkdir(filepath.Join(dir, "hooks"), 0700); err != nil {
			t.Fatal(err)
		}
		files["model.json"] = `{"fields":[{"name":"purpose","type":"string"},{"name":"days","type":"integer"},{"name":"decision","type":"string"},{"name":"hours","type":"integer"},{"name":"internalCost","type":"integer"}]}`
		files["permissions.json"] = `{"fields":{"purpose":{"start":"req","resubmit":"req","review":"read","confirm":"read"},"days":{"start":"req","resubmit":"req","review":"read","confirm":"read"},"decision":{"start":"read","resubmit":"read","review":"req","confirm":"read"},"hours":{"start":"read","resubmit":"read","review":"read","confirm":"read"},"internalCost":{"start":"hide","resubmit":"hide","review":"read","confirm":"hide"}}}`
		files["flow.json"] = `{"start":{"allUsers":true},"settings":{"onApplicant":"autoApprove"},"nodes":[{"key":"review","type":"approve","name":"Travel review","assignee":{"type":"env"},"actions":{"return":["applicant"]}},{"key":"confirm","type":"approve","name":"Applicant confirmation","assignee":{"type":"applicant"}}]}`
		for event, body := range map[string]string{
			"beforeStart": `async run(ctx) {
  const days = ctx.values.days ?? 0;
  if (days > 11) return ctx.reject([{field:'days',message:'Trip too long'}, {message:'Ask finance'}, {field:'expenses.amount',row:0,message:'Check expense'}]);
  if (days && (ctx.document.run !== 1 || ctx.resubmit || ctx.initialValues.days != null)) throw Error('Unexpected start context');
  if (days === 3 && (ctx.previous.days !== 2 || ctx.changes.days?.to !== 3)) throw Error('Missing draft change');
  if (days === 6) await ctx.fn(['travel','submit'].join('.') as 'travel.submit', {hours:48});
  if (days === 8) for (let i=0; i<49; i++) await ctx.fn('travel.hours', {days});
  if (days === 9) while (true) {}
  const hours = days ? await ctx.fn('travel.hours', {days}) : 0;
  return {set:{hours:round(hours),internalCost:days * 100}};
}`,
			"afterStart": `async run(ctx) {
  if (ctx.values.hours != null && ctx.changes.hours?.computed && ctx.initialValues.hours === ctx.values.hours &&
      await ctx.fn('travel.submit', {hours:ctx.values.days === 5 ? 0 : ctx.values.hours}) !== ctx.document.applicant.id) throw Error('Wrong submitter');
  const ledger = ctx.db.repository(['travel', 'Ledger'].join(''));
  const saved = await ledger.updateMany({filter:{id:'1'}, values:{hours:{increment:1}}});
  if (saved.updatedCount !== 1) throw Error('Unexpected direct update');
  if (ctx.values.days === 10) {
    try { await ctx.db.repository(['approvalFlow','Documents'].join('')).deleteMany({filter:{id:'1'}}); } catch {}
  }
  if (ctx.values.days === 11) await ctx.enqueue(['travel','submit'].join('.') as 'travel.notify',{hours:24});
  await ctx.enqueue('travel.notify',{hours:ctx.values.days === 1 ? 0 : 24},{optional:true});
  await ctx.enqueue('travel.hours',{days:ctx.values.days ?? 0});
  if (ctx.values.days === 4) throw Error('Abort after registering work');
  if (ctx.values.days === 7) {
    try { await ctx.fn(['travel','missing'].join('.') as 'travel.hours', {days:7}); } catch {}
  }
  if (ctx.values.days === 3 && ctx.document.refKey !== 'travel:submitted:101') throw Error('Stale reference');
}`,
			"node.review.afterEnter": `async run(ctx) {
  if (ctx.document.refKey !== 'travel:submitted:101' || ctx.document.status !== 'running' || ctx.round !== 1 ||
      ctx.node.key !== 'review' || ctx.node.type !== 'approve' || ctx.node.policy?.name !== 'any' ||
      ctx.node.verdict?.kind !== 'continue' || ctx.node.verdict.activate?.length !== 0 || ctx.assignees.length !== 1 ||
      ctx.assignees[0].vacant || !('id' in ctx.actor) || ctx.actor.id !== ctx.document.applicant.id ||
      ctx.assignees[0].id === ctx.actor.id) throw Error('Unexpected entry context');
  await ctx.setRefKey('travel:review:101');
  if (String(ctx.document.refKey) !== 'travel:review:101') throw Error('Reference update not visible');
}`,
			"node.review.beforeAct": `run(ctx) {
  if (ctx.task.id === '0') return;
  if (ctx.document.status !== 'running' || ctx.document.refKey !== 'travel:review:101' ||
      ctx.round !== 1 || ctx.auto !== false || !ctx.completes || ctx.node.policy?.name !== 'any' ||
      ctx.task.kind !== 'main' || ctx.task.order !== undefined || ctx.task.addedBy !== undefined ||
      !('id' in ctx.actor) || ctx.task.user?.id !== ctx.actor.id || ctx.assignees.length !== 1 ||
      ctx.assignees[0].id !== ctx.actor.id || ctx.assignees[0].vacant ||
      ctx.progress.total !== 1 || ctx.progress.approved !== 0 || ctx.progress.pending !== 1)
    throw Error('Unexpected pre-decision context');
  const [operation, hook] = JSON.parse(ctx.idempotencyKey);
  const binding = JSON.parse(operation);
  const revision = binding[8];
  if (hook !== 'node-review-beforeAct' || !Number.isInteger(revision) || revision < 1 ||
      operation !== JSON.stringify([ctx.document.id,1,ctx.event,'review','review',1,ctx.task.id,ctx.action,revision]))
    throw Error('Unexpected decision identity');
  if (ctx.action === 'return') {
    if (ctx.target?.node !== 'applicant' || ctx.comment !== ' Needs changes ' || ctx.node.verdict?.kind !== 'continue')
      throw Error('Unexpected projected return');
    return {set:{hours:30}};
  }
  if (ctx.action !== 'approve' || ctx.node.verdict?.kind !== 'pass' || ctx.target !== undefined)
    throw Error('Unexpected projected approval');
  if (ctx.values.decision !== 'Within budget') {
    if (ctx.comment !== null) throw Error('Expected a null comment');
    return ctx.reject({field:'decision',message:'Check the budget'});
  }
  if (ctx.comment !== ' Budget confirmed ' || ctx.previous.hours !== 24 || ctx.initialValues.hours !== 24 ||
      ctx.changes.decision?.to !== 'Within budget') throw Error('Unexpected approval edits');
  return {set:{hours:40 + revision,internalCost:450}};
}`,
			"node.review.afterAct": `async run(ctx) {
  if (await ctx.fn('travel.committed', {}) !== 3) throw Error('Commit callback or delivery count');
  const [operation, hook] = JSON.parse(ctx.idempotencyKey);
  const revision = JSON.parse(operation)[7];
  if (hook !== 'node-review-afterAct' || operation !== JSON.stringify([ctx.document.id,1,ctx.event,'review',1,ctx.task.id,'approve',revision]) ||
      ctx.document.status !== 'running' || ctx.document.refKey !== 'travel:review:101' || ctx.round !== 1 ||
      ctx.action !== 'approve' || ctx.comment !== ' Budget confirmed ' || ctx.target !== undefined ||
      ctx.auto !== false || !ctx.completes || ctx.node.verdict?.kind !== 'pass' ||
      ctx.progress.total !== 1 || ctx.progress.pending !== 0 || ctx.progress.approved !== 1 ||
      !('id' in ctx.actor) || ctx.task.user?.id !== ctx.actor.id || ctx.values.hours !== 40 + revision ||
      !ctx.changes.hours?.computed || ctx.initialValues.hours !== 24) throw Error('Unexpected settled decision context');
  await ctx.setRefKey('travel:acted:101');
}`,
			"node.review.afterLeave": `async run(ctx) {
  const [act] = ctx.actions;
  if (ctx.document.status !== 'running' || ctx.document.refKey !== 'travel:acted:101' || ctx.round !== 1 ||
      ctx.outcome !== 'approved' || ctx.target !== undefined || ctx.actions.length !== 1 ||
      act.action !== 'approve' || act.status !== 'done' || act.auto !== false || act.at !== ctx.now ||
      act.comment !== ' Budget confirmed ' || act.user?.id !== ctx.assignees[0]?.id)
    throw Error('Unexpected exit context');
  await ctx.setRefKey('travel:left:101');
}`,
			"node.confirm.afterAct": `async run(ctx) {
  const [operation, hook] = JSON.parse(ctx.idempotencyKey);
  if (ctx.document.refKey !== 'travel:left:101' || ctx.document.status !== 'running' || ctx.round !== 1 ||
      ctx.action !== 'autoApprove' || ctx.auto !== 'applicant' || !('system' in ctx.actor) || !ctx.actor.system ||
      ctx.task.user?.id !== ctx.document.applicant.id || ctx.task.kind !== 'main' ||
      ctx.assignees.length !== 1 || ctx.assignees[0].id !== ctx.document.applicant.id || ctx.assignees[0].vacant ||
      ctx.progress.total !== 1 || ctx.progress.approved !== 1 || ctx.progress.pending !== 0 ||
      !ctx.completes || ctx.node.verdict?.kind !== 'pass' || ctx.target !== undefined || ctx.comment !== null ||
      hook !== 'node-confirm-afterAct' || operation !== JSON.stringify([ctx.document.id,1,ctx.event,'confirm',1,ctx.task.id,'autoApprove',ctx.values.hours! - 40]))
    throw Error('Unexpected automatic decision context');
  await ctx.setRefKey('travel:auto:101');
}`,
			"afterEnd": `when:{outcome:['approved']}, async run(ctx) {
  if (ctx.document.refKey === 'travel:auto:101' && ctx.document.status === 'approved' && ctx.comment === null &&
      ctx.changes.decision?.to === 'Within budget') await ctx.setRefKey('travel:approved:101');
}`,
		} {
			files["hooks/"+event+".ts"] = `import {defineHook, round} from '@nocobase/app-plugin-approvals/hooks';
import type {Values} from '../approval-env';
export default defineHook<Values, '` + event + `'>({id:'` + strings.ReplaceAll(event, ".", "-") + `', title:'Travel', description:'Travel authorization', kind:'custom', ` + body + `});`
		}
	}
	if !hooks {
		if err := os.Mkdir(filepath.Join(dir, "hooks"), 0700); err != nil {
			t.Fatal(err)
		}
		files["hooks/afterStart.ts"] = `import {defineHook} from '@nocobase/app-plugin-approvals/hooks';
import type {Values} from '../approval-env';
export default defineHook<Values, 'afterStart'>({id:'afterStart', title:'Travel', description:'Travel authorization', kind:'custom', async run(ctx) {
  const purpose = ctx.values.purpose;
  if (purpose !== 'enqueue' && purpose !== 'external' && purpose !== 'outbox') return;
  await ctx.setRefKey('trip:pending');
  // Resolve these capabilities at runtime so the package passes static checks without an adapter.
  if (purpose === 'enqueue') {
    await ctx[['en','queue'].join('') as 'enqueue']('travel.notify' as never, {hours:24} as never);
    return;
  }
  const remote = ctx[['d','b'].join('') as 'db'].connection('travel');
  if (purpose === 'external') await remote.repository('travelLedger').count({});
  else await remote.outbox('travelLedger').createOne({values:{hours:24}});
}});`
	}
	for file, data := range files {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if hooks {
		for key, function := range map[string]string{"trip-unknown": "travel.missing", "trip-write": "travel.submit"} {
			invalid := filepath.Join(fixture, key)
			if err := os.CopyFS(invalid, os.DirFS(dir)); err != nil {
				t.Fatal(err)
			}
			const source = "const hours = days ? await ctx.fn('travel.hours', {days})"
			body := strings.Replace(files["hooks/beforeStart.ts"], source, "const hours = days ? await ctx.fn('"+function+"', {hours:days})", 1)
			if body == files["hooks/beforeStart.ts"] {
				t.Fatal("missing literal function call for invalid flow")
			}
			if err := os.WriteFile(filepath.Join(invalid, "hooks/beforeStart.ts"), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !hooks {
		for _, rule := range []string{"beforeFirstAction", "never", "beforeEnd"} {
			dir := filepath.Join(fixture, "travel-"+strings.ToLower(rule))
			if err := os.MkdirAll(filepath.Join(dir, "locales"), 0700); err != nil {
				t.Fatal(err)
			}
			for name, contents := range map[string]string{
				"approval.json": `{"name":"Travel review ` + rule + `","title":"{{purpose}}"}`,
				"model.json":    `{"fields":[{"name":"purpose","type":"string","ui":{"widget":"text"}}]}`,
				"flow.json": `{"start":{"allUsers":true},"settings":{"withdraw":"` + rule + `"},"nodes":[
					{"key":"team","type":"approve","mode":"all","name":"node.team","assignee":{"type":"env"}},
					{"key":"audit","type":"approve","mode":"seq","name":"Audit","assignee":{"type":"env"},"actions":{"return":["previous"]}},
					{"key":"final","type":"approve","mode":"any","name":"Finance","assignee":{"type":"env"},"actions":{"return":["visited"]}}]}`,
				"permissions.json":   `{"fields":{"purpose":{"start":"req","resubmit":"req","team":"read","audit":"read","final":"read"}}}`,
				"locales/en-US.json": `{"node.team":"Travel team"}`,
			} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0600); err != nil {
					t.Fatal(err)
				}
			}
		}
		copyDir := filepath.Join(fixture, "travel-copies")
		if err := os.Mkdir(copyDir, 0700); err != nil {
			t.Fatal(err)
		}
		for name, contents := range map[string]string{
			"approval.json":    `{"name":"Travel copies","title":"{{purpose}}"}`,
			"model.json":       `{"fields":[{"name":"purpose","type":"string","ui":{"widget":"text"}}]}`,
			"flow.json":        `{"start":{"allUsers":true},"nodes":[{"key":"copy","type":"cc","name":"Travel copy","to":[{"type":"applicant"}]},{"key":"archive","type":"cc","name":"Archive copy","to":[{"type":"applicant"}]},{"key":"review","type":"approve","name":"Travel review","assignee":{"type":"env"}}]}`,
			"permissions.json": `{"fields":{"purpose":{"start":"req","resubmit":"req","copy":"read","archive":"read","review":"read"}}}`,
		} {
			if err := os.WriteFile(filepath.Join(copyDir, name), []byte(contents), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	password, secret := rand.Text(), rand.Text()+rand.Text()
	var want, got map[string]record
	originalOK := t.Run("original", func(t *testing.T) {
		if hooks {
			upstream = originalTravelProvider(t, upstream)
		}
		app := originalApprovalExample(t, upstream, fixture, password, secret, record{
			"dialect": "postgres", "database": originalDB, "username": username, "host": host, "port": 5432, "ssl": false,
		})
		want = exerciseApprovalMutations(t, app, password, connection(originalDB), hooks)
	})
	nativeOK := t.Run("native", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, ".env"), []byte("APPROVALS_DIR="+fixture+"\nAPPROVALS_IMPORT=true\nAPPROVALS_IMPORT_ONLY=new\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if hooks {
			packaged = packageProviderFixture(t, packaged, travelPluginName, travelPlugin)
			t.Setenv("PATH", t.TempDir())
		}
		cfg, err := config.Load(config.Options{Root: root, CodeDir: packaged, BaseEnv: map[string]string{
			"DB_DIALECT": "postgres", "DB_DATABASE": nativeDB, "DB_USERNAME": username, "DB_HOST": host, "DB_PORT": "5432", "DB_SSL": "false",
			"AUTH_SECRET": secret, "INITIAL_ADMIN_USERNAME": "parityroot", "INITIAL_ADMIN_PASSWORD": password,
		}})
		if err != nil {
			t.Fatal("could not load native test config")
		}
		var extensions []provider.Provider
		if hooks {
			extensions = append(extensions, provider.Provider{Name: "travel-ledger", Register: func(_ context.Context, scope *provider.Scope) error {
				return provider.Instance[approvals.HookServices](scope, application.ApprovalHookServices, travelPolicy{})
			}})
		}
		db := connection(nativeDB)
		run := func(exercise func(*application.Application)) {
			t.Helper()
			app, err := application.Start(t.Context(), cfg, extensions...)
			if err != nil {
				t.Fatal("could not start native test application")
			}
			defer func() {
				if err := app.Close(); err != nil {
					t.Error("could not close native test application")
				}
			}()
			exercise(app)
		}
		run(func(app *application.Application) {
			server := httptest.NewServer(app)
			defer server.Close()
			got = exerciseApprovalMutations(t, newTestApp(t, server.URL), password, db, hooks)
		})
		if hooks {
			exerciseApprovalRecovery(t, db, run)
		}
	})
	if originalOK && nativeOK {
		for step, expected := range want {
			if !reflect.DeepEqual(expected, got[step]) {
				t.Errorf("%s differs: original %v, Go %v", step, expected, got[step])
			}
		}
	}
}

// Import uses the same definition directory at each server's startup. All
// environment-specific assignments and activation use the public admin routes.
func originalApprovalExample(t *testing.T, dist, fixture, password, secret string, database record) testApp {
	t.Helper()
	root := t.TempDir()
	file := filepath.Join(root, "config.json")
	data, err := json.Marshal(record{
		"database":  record{"default": "main", "connections": record{"main": database}},
		"approvals": record{"dir": fixture, "import": record{"enabled": true, "only": "new"}},
	})
	if err != nil {
		t.Fatal("could not encode original server config")
	}
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal("could not write original server config")
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().(*net.TCPAddr)
	listener.Close()
	app := newTestApp(t, "http://"+address.String())
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	t.Cleanup(cancel)
	command := func(script string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, "node", append([]string{filepath.Join(dist, script)}, args...)...)
		cmd.Dir = root
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"), "NODE_ENV=production", "APP_SERVER_HOST=127.0.0.1", "APP_SERVER_PORT=" + strconv.Itoa(address.Port),
			"APP_CONFIG_FILE=" + file, "APP_STORAGE_DIR=" + filepath.Join(root, "storage"),
			"AUTH_SECRET=" + secret, "INITIAL_ADMIN_USERNAME=parityroot", "INITIAL_ADMIN_PASSWORD=" + password,
			"APPROVALS_DIR=" + fixture, "APPROVALS_IMPORT=true", "APPROVALS_IMPORT_ONLY=new",
		}
		return cmd
	}
	if err := command("cli/index.js", "db", "apply", "--json").Run(); err != nil {
		t.Fatal("original db apply", err)
	}
	logs, err := os.Create(filepath.Join(root, "startup.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		logs.Close()
		if t.Failed() {
			content, _ := os.ReadFile(logs.Name())
			for _, line := range strings.Split(string(content), "\n") {
				var entry struct {
					Level    int
					Logger   string
					Err      struct{ Type, Code, Stack string }
					Problems []struct{ Code, File string }
				}
				if json.Unmarshal([]byte(line), &entry) == nil && entry.Level >= 50 {
					t.Logf("%s %s %s %v", entry.Logger, entry.Err.Type, entry.Err.Code, entry.Problems)
					for _, frame := range strings.Split(entry.Err.Stack, "\n") {
						if strings.HasPrefix(frame, "    at ") {
							t.Log(frame)
						}
					}
				}
			}
		}
	})
	cmd := command("server/standalone.js")
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	for {
		if response, err := app.client.Get(app.url + "/main/api/healthz"); err == nil {
			response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return app
			}
		}
		select {
		case <-done:
			t.Fatal("original approval server failed to start")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func exerciseApprovalRecovery(t *testing.T, db *sql.DB, run func(func(*application.Application))) {
	t.Helper()
	result, err := db.ExecContext(t.Context(), `INSERT INTO approval_flow_effect_runs
		(transition_id,lifecycle,record_id,effect,stay_bound,status,attempts,max_attempts,payload,created_at,updated_at,claimed_at)
		SELECT src.transition_id,src.lifecycle,src.record_id,x.effect,false,x.status,x.attempts,2,src.payload,now(),now(),x.claimed
		FROM approval_flow_effect_runs src CROSS JOIN (VALUES
			('travel:delivery','queued',0,NULL::timestamptz),
			('travel:delivery','running',1,now()-interval '6 minutes'),
			('travel:delivery','running',1,now()),
			('other:delivery','queued',0,NULL::timestamptz)
		) x(effect,status,attempts,claimed)
		WHERE src.effect='travel:delivery' AND src.payload::jsonb->>'name'='travel.hours'`)
	if err != nil {
		t.Fatal(err)
	}
	if count, err := result.RowsAffected(); err != nil || count != 4 {
		t.Fatal("could not seed pending, abandoned, leased and unrelated effects")
	}
	run(func(_ *application.Application) {
		deadline := time.Now().Add(5 * time.Second)
		for {
			var first, recovered, leased, unrelated int
			if err := db.QueryRowContext(t.Context(), `SELECT
				count(*) FILTER(WHERE effect='travel:delivery' AND status='succeeded' AND attempts=1),
				count(*) FILTER(WHERE effect='travel:delivery' AND status='succeeded' AND attempts=2),
				count(*) FILTER(WHERE effect='travel:delivery' AND status='running' AND attempts=1),
				count(*) FILTER(WHERE effect='other:delivery' AND status='queued' AND attempts=0)
				FROM approval_flow_effect_runs WHERE payload::jsonb->>'name'='travel.hours'`).Scan(&first, &recovered, &leased, &unrelated); err != nil {
				t.Fatal(err)
			}
			if first == 2 && recovered == 1 && leased == 1 && unrelated == 1 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("after restart first=%d recovered=%d leased=%d unrelated=%d", first, recovered, leased, unrelated)
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
}
func exerciseApprovalMutations(t *testing.T, admin testApp, password string, db *sql.DB, hooks bool) map[string]record {
	login := func(client testApp, username string) string {
		t.Helper()
		response := client.post(t, "auth/sign-in/username", record{"username": username, "password": password}, "", http.StatusOK)
		return mutationString(t, mutationObject(t, response, "user"), "id")
	}
	adminID := login(admin, "parityroot")
	snapshot := map[string]record{}
	capture := func(step string, data record, fields ...string) {
		t.Helper()
		selected := record{}
		for _, field := range fields {
			value, ok := data[field]
			if !ok {
				t.Fatalf("%s response is missing %s", step, field)
			}
			selected[field] = value
		}
		snapshot[step] = selected
	}
	assert := func(step string, actual, expected any) {
		t.Helper()
		if !reflect.DeepEqual(actual, expected) {
			t.Fatalf("%s got %v, want %v", step, actual, expected)
		}
	}
	if hooks {
		if _, err := db.ExecContext(t.Context(), `CREATE TABLE travel_ledger(id bigserial PRIMARY KEY, hours integer NOT NULL DEFAULT 0);
			INSERT INTO travel_ledger(hours) VALUES (0),(71);
			INSERT INTO __nocobase_collection_metadata(name,document,revision,created_at,updated_at) VALUES ('travelLedger','{"version":1,"name":"travelLedger","fields":{"id":{"type":"bigInt"},"hours":{"type":"integer"}}}',1,now(),now())`); err != nil {
			t.Fatal(err)
		}
	}
	checkHours := func(step string, hours int) {
		t.Helper()
		var first, other int
		if err := db.QueryRowContext(t.Context(), `SELECT (SELECT hours FROM travel_ledger WHERE id=1),(SELECT hours FROM travel_ledger WHERE id=2)`).Scan(&first, &other); err != nil {
			t.Fatal(err)
		}
		assert(step+" ledger", [2]int{first, other}, [2]int{hours, 71})
	}
	newPerson := func(username, name string) (testApp, string) {
		t.Helper()
		key := strconv.FormatInt(time.Now().UnixMilli(), 10) + "." + uuid.NewString()
		created := admin.post(t, "users", record{
			"username": username, "name": name, "email": username + "@example.test", "password": password,
		}, key, http.StatusCreated)
		user := mutationObject(t, created, "data")
		capture(username, user, "name", "username", "email")
		client := newTestApp(t, admin.url)
		login(client, username)
		return client, mutationString(t, user, "id")
	}
	creator, creatorID := newPerson("travelcreator", "Travel Creator")
	reviewer, reviewerID := newPerson("travelreviewer", "Travel Reviewer")

	call := func(client testApp, step, method, path string, input record, status int) record {
		t.Helper()
		payload, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		if input == nil {
			payload = nil
		}
		request, err := http.NewRequestWithContext(t.Context(), method, client.url+"/main/api/approvalFlows/"+path, bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Origin", client.url)
		if input != nil {
			request.Header.Set("Content-Type", "application/json")
		}
		response, err := client.client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if status == http.StatusOK && (strings.HasPrefix(path, "people?") || strings.HasPrefix(path, "documents?") || strings.HasPrefix(path, "tasks?") || path == "tasks" || path == "tasks/counts" || strings.HasPrefix(path, "tasks/groups") || method == http.MethodGet && (strings.Contains(path, "/events") || strings.Contains(path, "/startForm") || strings.Contains(path, "/fields") || strings.Contains(path, "/initiators") || strings.Contains(path, "/deliveries") || strings.HasSuffix(path, "/settings") || strings.HasSuffix(path, "/overview") || strings.Contains(path, "/versions/") || strings.Contains(path, "/versions?") || strings.HasSuffix(path, "/versions")) || path == "functions" || path == "roles" || path == "noticeTemplates") && response.Header.Get("Cache-Control") != "private, no-store" {
			t.Fatalf("%s: approval response missing private no-store", step)
		}
		var output record
		if err := json.NewDecoder(response.Body).Decode(&output); err != nil {
			t.Fatalf("%s: HTTP %d response is not JSON: %v", step, response.StatusCode, err)
		}
		if response.StatusCode != status {
			problem, _ := output["error"].(record)
			t.Fatalf("%s: HTTP %d, want %d (%v: %v, details %v)", step, response.StatusCode, status, problem["reason"], problem["message"], problem["details"])
		}
		return output
	}
	data := func(client testApp, step, method, path string, input record, status int) record {
		t.Helper()
		return mutationObject(t, call(client, step, method, path, input, status), "data")
	}
	fail := func(client testApp, step, method, path string, input record, status int, reason string) {
		t.Helper()
		problem := mutationObject(t, call(client, step, method, path, input, status), "error")
		assert(step+" reason", problem["reason"], reason)
		capture(step, problem, "code", "status", "reason", "domain", "message")
	}
	one := func(step string, value any) record {
		t.Helper()
		list, ok := value.([]any)
		if !ok || len(list) != 1 {
			t.Fatalf("%s expected one result, got %v", step, value)
		}
		item, ok := list[0].(record)
		if !ok {
			t.Fatalf("%s expected an object, got %v", step, list[0])
		}
		return item
	}

	catalog := call(admin, "list functions", http.MethodGet, "functions", nil, http.StatusOK)
	expected := 0
	if hooks {
		expected = 4
		var invalid int
		if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM approval_flows WHERE "key" IN ('trip-unknown','trip-write')`).Scan(&invalid); err != nil {
			t.Fatal(err)
		}
		assert("invalid hook definitions not imported", invalid, 0)
	}
	assert("function count", mutationObject(t, catalog, "meta")["total"], float64(expected))
	capture("function schemas", catalog, "data", "meta")
	if _, err := db.ExecContext(t.Context(), `INSERT INTO approval_flow_notice_templates(event,channel_type,locale,title,body,revision) VALUES ('todo','in-app','en-US','Review','',1),('todo','in-app','zh-CN',NULL,'待审核',1),('extension','in-app','en-US','Private',NULL,1)`); err != nil {
		t.Fatal(err)
	}
	roles := call(admin, "approval roles", http.MethodGet, "roles", nil, 200)
	capture("approval role options", roles, "data")
	templates := call(admin, "approval templates", http.MethodGet, "noticeTemplates", nil, 200)
	assert("filtered notification overrides", templates["data"], record{"todo": record{"in-app": record{"en-US": record{"title": "Review"}, "zh-CN": record{"body": "待审核"}}}})
	capture("approval template options", templates, "data")
	scoped := newTestApp(t, admin.url)
	issue := func(resource string) string {
		t.Helper()
		reader := mutationObject(t, mutationRequest(t, admin, "issue approval reader", http.MethodPost, "apiKeys", record{"name": "Reader " + resource, "expiresInDays": 10, "permissions": record{"grants": []any{record{"resource": record{"type": "resource", "id": resource}, "actions": []any{record{"action": "view"}}}}}}, operationKey(), "", 201), "data")
		return mutationString(t, reader, "secret")
	}
	key, other := issue("approvalFlows.flows"), issue("approvalFlows.documents")
	for _, item := range []struct {
		path string
		want record
	}{{"functions", catalog}, {"roles", roles}, {"noticeTemplates", templates}} {
		path := "approvalFlows/" + item.path
		fail(creator, "restricted "+item.path, http.MethodGet, item.path, nil, 403, "PERMISSION_DENIED")
		mutationRequest(t, scoped, "anonymous "+item.path, http.MethodGet, path, nil, "", "", 401)
		got := mutationRequest(t, scoped, "scoped "+item.path, http.MethodGet, path, nil, "", key, 200)
		if !reflect.DeepEqual(got["data"], item.want["data"]) {
			t.Fatalf("scoped %s data differs", item.path)
		}
		for _, client := range []testApp{scoped, admin} {
			denied := mutationObject(t, mutationRequest(t, client, "unrelated credential "+item.path, http.MethodGet, path, nil, "", other, 403), "error")
			capture("unrelated credential "+item.path, denied, "code", "status", "reason", "domain", "message")
		}
	}
	const picker = "people?q=%20travelcreator%20&pageSize=1"
	fail(reviewer, "picker before assignment", http.MethodGet, picker, nil, 403, "PERMISSION_DENIED")
	fail(admin, "disabled picker requires extension", http.MethodGet, "people?disabled=true", nil, 403, "FEATURE_UNAVAILABLE")
	for _, q := range []string{"pageSize=0", "pageSize=101", "q=%20", "disabled=1", "approvalKey=Bad"} {
		bad := mutationObject(t, call(admin, "picker invalid "+q, http.MethodGet, "people?"+q, nil, 400), "error")
		capture("picker invalid "+q, bad, "code", "status", "reason", "domain", "message")
	}
	picked := one("detailed picker", call(admin, "detailed picker", http.MethodGet, picker, nil, 200)["data"])
	assert("picked creator", picked["id"], creatorID)
	assert("masked address", picked["email"], "t***@example.test")
	assert("no member role", picked["roles"], []any{})
	capture("detailed picker", picked, "nickname", "username", "email", "roles")
	limited := mutationObject(t, mutationRequest(t, admin, "view key cannot borrow administrator", http.MethodGet, "approvalFlows/"+picker, nil, "", key, 403), "error")
	capture("limited picker", limited, "code", "status", "reason", "domain", "message")
	listApprovals := func(client testApp, step, query, credential string, status int) record {
		t.Helper()
		return mutationRequest(t, client, step, http.MethodGet, "approvalFlows"+query, nil, "", credential, status)
	}
	for _, q := range []string{"", "?startable=true"} {
		listApprovals(scoped, "anonymous flow catalog", q, "", 401)
	}
	for _, c := range []testApp{admin, scoped} {
		problem := mutationObject(t, listApprovals(c, "unrelated key catalog", "", other, 403), "error")
		capture("unrelated key catalog", problem, "code", "status", "domain", "message", "reason")
	}
	listApprovals(creator, "personal actors cannot manage", "?startable=false", "", 403)
	for _, q := range []string{"?startable=1", "?category=%20", "?q=" + strings.Repeat("z", 101)} {
		issue := mutationObject(t, listApprovals(admin, "invalid list filter", q, "", 400), "error")
		capture("invalid catalog "+q, issue, "reason", "status", "message", "fieldViolations")
	}
	const selfCatalog = "?startable=true"
	assert("disabled flow not startable", listApprovals(creator, "before enabling", selfCatalog, "", 200)["data"], []any{})
	settingsPath := approvalParityKey + "/settings"
	startEnable := record{"revision": 0, "enabled": true}
	fail(admin, "activation required", http.MethodPatch, settingsPath, startEnable, 400, "NO_CURRENT_VERSION")
	fail(admin, "unknown live approval", http.MethodPatch, "unknown-flow/settings", startEnable, 404, "APPROVAL_FLOW_NOT_FOUND")
	fail(creator, "insufficient settings access", http.MethodPatch, settingsPath, startEnable, 403, "PERMISSION_DENIED")
	for _, client := range []testApp{admin, scoped} {
		errBody := mutationObject(t, mutationRequest(t, client, "personal settings only", http.MethodPatch, "approvalFlows/"+settingsPath, startEnable, "", key, 403), "error")
		capture("scoped settings denied", errBody, "reason", "domain", "message", "status")
	}
	for i, bad := range []record{{"revision": -1, "enabled": true}, {"enabled": true}, {"revision": 0, "enabled": "yes"}, {"revision": 0, "enabled": false, "currentVersionId": ""}, {"revision": 0, "enabled": true, "extra": true}} {
		step := "invalid patch " + strconv.Itoa(i)
		issue := mutationObject(t, call(admin, step, http.MethodPatch, settingsPath, bad, 400), "error")
		capture(step, issue, "status", "reason", "fieldViolations", "message")
	}
	largePatch := mutationObject(t, call(admin, "oversized settings", http.MethodPatch, settingsPath, record{"revision": 0, "enabled": true, "currentVersionId": strings.Repeat("1", 256*1024)}, 413), "error")
	capture("settings body limit", largePatch, "status", "reason", "message")
	startPath := approvalParityKey + "/startForm"
	mutationRequest(t, scoped, "anonymous start form", http.MethodGet, "approvalFlows/"+startPath, nil, "", "", 401)
	fail(creator, "not yet enabled", http.MethodGet, startPath, nil, 400, "APPROVAL_DISABLED")
	fail(creator, "missing start definition", http.MethodGet, "unknown-approval/startForm", nil, 400, "APPROVAL_DISABLED")
	for _, query := range []string{"draftId=0", "draftId=9223372036854775808", "requestId=short", "locale=en_US"} {
		issue := mutationObject(t, call(creator, "invalid start "+query, http.MethodGet, startPath+"?"+query, nil, 400), "error")
		capture("invalid start "+query, issue, "reason", "status", "message", "fieldViolations")
	}
	versionPath := approvalParityKey + "/versions/1"
	readDetail := func(step string) record {
		t.Helper()
		detail := data(admin, step, http.MethodGet, versionPath, nil, 200)
		files := mutationObject(t, detail, "files")
		if files["approval.json"] == nil || files["flow.json"] == nil || files["hooks/afterStart.ts"] == nil || files["env.json"] != nil {
			t.Fatal("incorrect public version files")
		}
		capture(step, detail, "state", "revision", "frozen", "missing", "dataAccess", "latestTest", "inFlight", "current")
		return detail
	}
	initialDetail := readDetail("unconfigured version")
	assert("missing reviewer", initialDetail["missing"], []any{record{"nodeKey": "review", "field": "users"}})
	if hooks {
		assert("dynamic hook data access", initialDetail["dataAccess"], []any{record{"connection": "main", "collection": "*", "dynamic": true, "operations": []any{"update", "delete"}}})
	}
	fail(creator, "version needs view", http.MethodGet, versionPath, nil, 403, "PERMISSION_DENIED")
	fail(admin, "missing version", http.MethodGet, approvalParityKey+"/versions/99", nil, 404, "VERSION_NOT_FOUND")
	fail(admin, "missing flow version", http.MethodGet, "unknown-flow/versions/1", nil, 404, "APPROVAL_FLOW_NOT_FOUND")
	for _, bad := range []string{"0", "1.5", "no"} {
		issue := mutationObject(t, call(admin, "invalid version "+bad, http.MethodGet, approvalParityKey+"/versions/"+bad, nil, 400), "error")
		capture("invalid version "+bad, issue, "status", "reason", "message", "fieldViolations")
	}
	mutationRequest(t, scoped, "anonymous version", http.MethodGet, "approvalFlows/"+versionPath, nil, "", "", 401)
	mutationRequest(t, admin, "unrelated key version", http.MethodGet, "approvalFlows/"+versionPath, nil, "", other, 403)
	limitedDetail := mutationObject(t, mutationRequest(t, scoped, "scoped version", http.MethodGet, "approvalFlows/"+versionPath, nil, "", key, 200), "data")
	if !reflect.DeepEqual(limitedDetail, initialDetail) {
		t.Fatal("version key and account differ")
	}
	configured := data(admin, "configure reviewer", http.MethodPatch, versionPath+"/env", record{
		"revision": 0, "nodes": record{"review": record{"users": []string{reviewerID}}},
	}, http.StatusOK)
	assert("configuration revision", configured["revision"], float64(1))
	capture("configure reviewer", configured, "revision")
	active := data(admin, "enable version", http.MethodPost, versionPath+"/enable", record{
		"revision": configured["revision"],
	}, http.StatusOK)
	assert("active version state", active["state"], "ready")
	assert("active version current", active["current"], true)
	capture("enable version", active, "state", "current", "revision", "no", "source", "frozen")
	activeID := mutationString(t, active, "id")
	mutationRequest(t, scoped, "anonymous flow removal", http.MethodDelete, "approvalFlows/"+approvalParityKey, nil, "", "", 401)
	fail(creator, "flow requires delete", http.MethodDelete, approvalParityKey, nil, 403, "PERMISSION_DENIED")
	mutationRequest(t, admin, "flow reader cannot remove", http.MethodDelete, "approvalFlows/"+approvalParityKey, nil, "", key, 403)
	fail(admin, "unknown approval removal", http.MethodDelete, "unknown-approval", nil, 404, "APPROVAL_FLOW_NOT_FOUND")
	fail(admin, "current version cannot be removed", http.MethodDelete, versionPath, nil, 400, "VERSION_IS_CURRENT")
	fail(admin, "missing version removal", http.MethodDelete, approvalParityKey+"/versions/72", nil, 404, "VERSION_NOT_FOUND")
	for _, suffix := range []string{"0", "two"} {
		item := mutationObject(t, call(admin, "invalid version removal "+suffix, http.MethodDelete, approvalParityKey+"/versions/"+suffix, nil, 400), "error")
		capture("invalid delete "+suffix, item, "status", "reason", "fieldViolations")
	}
	enabledDetail := readDetail("active version detail")
	assert("active id", enabledDetail["id"], activeID)
	assert("no missing reviewer", enabledDetail["missing"], []any{})
	assignedNodes := mutationObject(t, mutationObject(t, enabledDetail, "env"), "nodes")
	assignedReviewer := one("configured reviewer", mutationObject(t, assignedNodes, "review")["users"])
	assert("assigned reference", assignedReviewer["id"], reviewerID)
	assert("assigned name", assignedReviewer["nickname"], "Travel Reviewer")
	settings := data(admin, "read enabled settings", http.MethodGet, approvalParityKey+"/settings", nil, http.StatusOK)
	assert("flow enabled", settings["enabled"], true)
	capture("read enabled settings", settings, "key", "mode", "agent", "enabled", "revision")
	initialRevision := settings["revision"].(float64)
	patchSettings := func(step string, enabled bool, revision float64) record {
		t.Helper()
		return data(admin, step, http.MethodPatch, settingsPath, record{"enabled": enabled, "revision": revision, "currentVersionId": activeID}, 200)
	}
	assert("same settings preserve revision and actor", patchSettings("already enabled", true, initialRevision), settings)
	fail(admin, "different current version", http.MethodPatch, settingsPath, record{"enabled": false, "currentVersionId": "9999999", "revision": initialRevision}, 409, "SETTINGS_CHANGED")
	responses := make(chan int, 2)
	readyToWrite := make(chan struct{})
	for range 2 {
		go func() {
			<-readyToWrite
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPatch, admin.url+"/main/api/approvalFlows/"+settingsPath, strings.NewReader(`{"enabled":false,"revision":`+strconv.Itoa(int(initialRevision))+`}`))
			if err != nil {
				responses <- 0
				return
			}
			req.Header.Set("Origin", admin.url)
			req.Header.Set("Content-Type", "application/json")
			resp, err := admin.client.Do(req)
			if err != nil {
				responses <- 0
				return
			}
			resp.Body.Close()
			responses <- resp.StatusCode
		}()
	}
	close(readyToWrite)
	a, b := <-responses, <-responses
	if !(a == 200 && b == 409 || a == 409 && b == 200) {
		t.Fatalf("concurrent settings changes: %d, %d", a, b)
	}
	disabledSettings := data(admin, "read disabled settings", http.MethodGet, settingsPath, nil, 200)
	assert("disabled once", disabledSettings["revision"], initialRevision+1)
	assert("disabled state", disabledSettings["enabled"], false)
	assert("settings author", mutationObject(t, disabledSettings, "updatedBy")["id"], adminID)
	fail(admin, "stale identical settings", http.MethodPatch, settingsPath, record{"revision": initialRevision, "enabled": false}, 409, "SETTINGS_CHANGED")
	assert("disabled card hidden", listApprovals(creator, "hidden after change", selfCatalog, "", 200)["data"], []any{})
	restoredSettings := patchSettings("re-enable validated version", true, initialRevision+1)
	assert("new revision", restoredSettings["revision"], initialRevision+2)
	assert("committed settings", data(admin, "read committed settings", http.MethodGet, settingsPath, nil, 200), restoredSettings)
	capture("restored settings", restoredSettings, "enabled", "revision", "mode", "agent")
	cards := listApprovals(creator, "start cards", selfCatalog, "", 200)
	capture("start cards", cards, "meta", "data")
	card := one("start card", cards["data"])
	if card["key"] != approvalParityKey || card["currentVersion"] != nil || card["initiators"] != nil || card["settingsRevision"] != nil {
		t.Fatal("unexpected management data in start cards")
	}
	assert("personal key start cards", listApprovals(scoped, "start cards with unrelated key", selfCatalog, other, 200), cards)
	assert("personal cards ignore management filters", listApprovals(creator, "start cards ignore search", selfCatalog+"&q=missing&category=absent", "", 200), cards)
	for _, q := range []string{"?q=%20Travel%20REQUEST%20", "?q=VEL-REQ", "?startable=false&q=travel-request"} {
		flows := listApprovals(admin, "management catalog", q, "", 200)
		entry := one("matching flow", flows["data"])
		assert("current management version", mutationObject(t, entry, "currentVersion")["id"], activeID)
		capture("catalog entry "+q, entry, "key", "name", "category", "icon", "initiators", "enabled", "missingPeople", "inFlight")
		limited := listApprovals(scoped, "catalog with view key", q, key, 200)
		if !reflect.DeepEqual(flows, limited) {
			t.Fatal("view credential catalog differs")
		}
	}
	assert("management category filter", listApprovals(admin, "category filter", "?category=absent", "", 200)["data"], []any{})
	managementRead := func(step string, n float64) {
		t.Helper()
		overview := data(admin, step+" overview", http.MethodGet, approvalParityKey+"/overview", nil, 200)
		capture(step+" overview", overview, "name", "enabled", "settingsRevision", "missingPeople", "inFlight", "uiBroken")
		version := mutationObject(t, overview, "currentVersion")
		assert(step+" live version", version["id"], activeID)
		assert(step+" active runs", version["inFlight"], n)
		capture(step+" current", version, "no", "revision", "frozen", "state", "current", "referenced", "inFlight", "viaAgent", "publishTest")
		page := call(admin, step+" version list", http.MethodGet, approvalParityKey+"/versions?pageSize=1", nil, 200)
		latest := one(step+" version list", page["data"])
		assert(step+" newest version", latest["id"], activeID)
		if !reflect.DeepEqual(version, latest) {
			t.Fatalf("%s overview and version list disagree", step)
		}
		capture(step+" version list", page, "meta")
		for _, field := range []string{"files", "env", "needsPeople", "authorId"} {
			if _, ok := latest[field]; ok {
				t.Fatalf("version exposes %s", field)
			}
		}
	}
	managementRead("enabled", 0)
	fieldsPath, audiencePath := approvalParityKey+"/fields", approvalParityKey+"/initiators"
	fieldsPage := call(admin, "current form fields", http.MethodGet, fieldsPath, nil, 200)
	capture("current form fields", fieldsPage, "data", "meta")
	wantFields := []string{"purpose", "days", "decision"}
	if hooks {
		wantFields = append(wantFields, "hours", "internalCost")
	}
	items, ok := fieldsPage["data"].([]any)
	if !ok || len(items) != len(wantFields) {
		t.Fatal("incomplete field list")
	}
	for i, name := range wantFields {
		assert("ordered approval field", items[i].(record)["name"], name)
	}
	assert("explicit form version", call(admin, "fields by number", http.MethodGet, fieldsPath+"?version=1", nil, 200)["data"], fieldsPage["data"])
	activePeople := call(admin, "default initiators", http.MethodGet, audiencePath, nil, 200)
	capture("default initiators", activePeople, "meta")
	if len(activePeople["data"].([]any)) < 3 {
		t.Fatal("missing active people")
	}
	assert("specified initiators", call(admin, "initiators by number", http.MethodGet, audiencePath+"?from=1", nil, 200)["data"], activePeople["data"])
	pageTwo := call(admin, "second initiator", http.MethodGet, audiencePath+"?from=current&page=2&pageSize=1", nil, 200)
	assert("initiator pagination", one("second initiator", pageTwo["data"]), activePeople["data"].([]any)[1])
	capture("second initiator", pageTwo, "meta")
	fail(admin, "no such field version", http.MethodGet, fieldsPath+"?version=99", nil, 404, "VERSION_NOT_FOUND")
	fail(admin, "no such audience version", http.MethodGet, audiencePath+"?from=99", nil, 404, "VERSION_NOT_FOUND")
	pathDelivery := approvalParityKey + "/deliveries"
	history := call(admin, "initial delivery", http.MethodGet, pathDelivery+"?pageSize=1", nil, 200)
	firstDelivery := one("initial delivery", history["data"])
	assert("startup reference", firstDelivery["reference"], nil)
	assert("startup version", firstDelivery["versionNo"], float64(1))
	capture("first delivery", firstDelivery, "channel", "outcome", "reference", "versionNo")
	capture("initial delivery", history, "meta")
	if _, err := db.ExecContext(t.Context(), `INSERT INTO approval_flow_deliveries (key,channel,reference,outcome,version_no,created_at) VALUES ($1,'zip','travel.zip','matchingCandidate',77,now()),($1,'startup',NULL,'unchangedDelivery',NULL,now())`, approvalParityKey); err != nil {
		t.Fatal(err)
	}
	for i, outcome := range []string{"unchangedDelivery", "matchingCandidate", "created"} {
		step := "history " + outcome
		page := call(admin, step, http.MethodGet, pathDelivery+"?page="+strconv.Itoa(i+1)+"&pageSize=1", nil, 200)
		row := one(step, page["data"])
		assert(step+" outcome", row["outcome"], outcome)
		capture(step, row, "channel", "reference", "outcome", "versionNo")
		capture(step+" page", page, "meta")
		if len(row) != 6 || row["id"] == nil || row["createdAt"] == nil {
			t.Fatalf("%s unexpected delivery projection", step)
		}
	}

	for _, op := range []string{"settings", "overview", "versions", "deliveries", "fields", "initiators"} {
		path := approvalParityKey + "/" + op
		fail(creator, "forbidden "+op, http.MethodGet, path, nil, 403, "PERMISSION_DENIED")
		fail(admin, "unknown "+op, http.MethodGet, "missing-example/"+op, nil, 404, "APPROVAL_FLOW_NOT_FOUND")
		mutationRequest(t, scoped, "anonymous "+op, http.MethodGet, "approvalFlows/"+path, nil, "", "", 401)
		own := call(admin, "read "+op, http.MethodGet, path, nil, 200)
		limited := mutationRequest(t, scoped, "view key "+op, http.MethodGet, "approvalFlows/"+path, nil, "", key, 200)
		if !reflect.DeepEqual(own["data"], limited["data"]) {
			t.Fatalf("key differs for %s", op)
		}
		mutationRequest(t, admin, "unrelated key "+op, http.MethodGet, "approvalFlows/"+path, nil, "", other, 403)
	}
	for _, bad := range []string{"INVALID/settings", fieldsPath + "?version=0", audiencePath + "?from=bad", audiencePath + "?pageSize=101", approvalParityKey + "/deliveries?pageSize=101", approvalParityKey + "/versions?page=0", approvalParityKey + "/versions?pageSize=101"} {
		problem := mutationObject(t, call(admin, "invalid "+bad, http.MethodGet, bad, nil, 400), "error")
		capture("invalid "+bad, problem, "status", "reason", "message", "fieldViolations")
	}
	emptyPage := call(admin, "past last version", http.MethodGet, approvalParityKey+"/versions?page=2&pageSize=100", nil, 200)
	assert("empty page", emptyPage["data"], []any{})
	capture("past last version", emptyPage, "meta")

	form := data(creator, "creator start form", http.MethodGet, approvalParityKey+"/startForm", nil, http.StatusOK)
	assert("creator viewer", form["viewerId"], creatorID)
	assert("creator form version", form["versionId"], activeID)
	assert("drafts allowed", form["draftAllowed"], true)
	capture("creator start form", form, "name", "versionNo", "revision", "draftAllowed")
	capture("visible start fields", form, "fields", "ui", "icon", "category")
	for _, item := range form["fields"].([]any) {
		if item.(record)["name"] == "internalCost" {
			t.Fatal("hidden start field")
		}
	}
	selfForm := mutationObject(t, mutationRequest(t, scoped, "start form as key owner", http.MethodGet, "approvalFlows/"+startPath, nil, "", other, 200), "data")
	assert("key owner on start form", selfForm["viewerId"], adminID)
	assert("visible start fields for owner", selfForm["fields"], form["fields"])
	assert("nonexistent draft is not an authority", data(creator, "unrelated draft id", http.MethodGet, startPath+"?draftId=9223372036854775807", nil, 200), form)
	checkRows := func(step string, documents, runs, tasks, events int) {
		t.Helper()
		var actual [4]int
		if err := db.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM approval_flow_documents), (SELECT count(*) FROM approval_flow_runs), (SELECT count(*) FROM approval_flow_tasks), (SELECT count(*) FROM approval_flow_events)`).Scan(&actual[0], &actual[1], &actual[2], &actual[3]); err != nil {
			t.Fatal(err)
		}
		assert(step, actual, [4]int{documents, runs, tasks, events})
	}
	rejected := func(client testApp, step, path string, input record, event string) record {
		t.Helper()
		problem := mutationObject(t, call(client, step, http.MethodPost, path, input, 400), "error")
		assert(step+" reason", problem["reason"], "HOOK_REJECTED")
		assert(step+" event", problem["metadata"], record{"event": event})
		capture(step, problem, "code", "status", "reason", "domain", "message", "fieldViolations", "metadata")
		return problem
	}
	var refused record
	if hooks {
		refused = rejected(creator, "refuse new trip", approvalParityKey+"/documents", record{
			"requestId": "travel-draft-request", "versionId": activeID, "revision": form["revision"], "submit": true, "values": record{"purpose": "Conference", "days": 12},
		}, "beforeStart")
		checkRows("refused trip rolled back", 0, 0, 0, 0)
	}
	startValues := record{"purpose": "Customer visit", "days": float64(2)}
	draft := data(creator, "save draft", http.MethodPost, approvalParityKey+"/documents", record{
		"requestId": "travel-draft-request", "versionId": activeID, "revision": form["revision"], "submit": false, "values": startValues,
	}, http.StatusCreated)
	assert("draft status", draft["status"], "draft")
	assert("draft can submit", mutationObject(t, draft, "actions")["submit"], true)
	capture("save draft", draft, "status", "title", "values")
	documentID := mutationString(t, draft, "id")
	documentPath := "documents/" + documentID
	docsPath := "documents?approvalKey=" + approvalParityKey
	listDocs := func(client testApp, label, suffix string) record {
		t.Helper()
		return call(client, label, http.MethodGet, docsPath+suffix, nil, 200)
	}
	mutationRequest(t, scoped, "anonymous documents", http.MethodGet, "approvalFlows/"+docsPath, nil, "", "", 401)
	fail(reviewer, "document list needs permission", http.MethodGet, docsPath, nil, 403, "PERMISSION_DENIED")
	mutationRequest(t, admin, "flow grant cannot list documents", http.MethodGet, "approvalFlows/"+docsPath, nil, "", key, 403)
	for _, suffix := range []string{"&pageSize=101", "&page=0", "&versionNo=-1", "&sort=oldest", "&mine=1", "&refKey=", "&includePluginDrafts=0", "&q=%20"} {
		item := mutationObject(t, call(admin, "invalid list "+suffix, http.MethodGet, docsPath+suffix, nil, 400), "error")
		capture("invalid documents "+suffix, item, "status", "reason", "fieldViolations", "message")
	}
	myDrafts := listDocs(creator, "my saved drafts", "&mine=true&status=draft")
	savedDraft := one("saved draft", myDrafts["data"])
	assert("draft id", savedDraft["id"], documentID)
	assert("draft days", mutationObject(t, savedDraft, "summary")["days"], float64(2))
	capture("personal saved draft", savedDraft, "name", "icon", "title", "status", "summary", "summaryTitles", "summaryDisplay", "versionNo", "currentNodeName", "startedAt", "endedAt")
	assert("personal draft metadata", myDrafts["meta"], record{"total": float64(1), "page": float64(1), "pageSize": float64(20)})
	assert("draft has no published version", listDocs(creator, "version excludes drafts", "&mine=true&versionNo=1")["data"], []any{})
	assert("reviewer draft isolation", listDocs(reviewer, "foreign draft list", "&mine=true")["data"], []any{})
	assert("admin listing excludes drafts", listDocs(admin, "no submitted documents", "")["data"], []any{})
	assert("draft title lookup", listDocs(creator, "draft search", "&mine=true&q=Customer%20visit")["data"], myDrafts["data"])
	eventsPath := documentPath + "/events"
	mutationRequest(t, scoped, "anonymous timeline", http.MethodGet, "approvalFlows/"+eventsPath, nil, "", "", 401)
	fail(reviewer, "private draft timeline", http.MethodGet, eventsPath, nil, 403, "NOT_PARTICIPANT")
	fail(reviewer, "concealed missing timeline", http.MethodGet, "documents/999999999/events", nil, 403, "NOT_PARTICIPANT")
	fail(admin, "missing timeline", http.MethodGet, "documents/999999999/events", nil, 404, "DOCUMENT_NOT_FOUND")
	assert("draft has no events", call(creator, "draft timeline", http.MethodGet, eventsPath, nil, 200)["data"], []any{})
	mutationRequest(t, admin, "flow key cannot inspect document events", http.MethodGet, "approvalFlows/"+eventsPath, nil, "", key, 403)
	for _, suffix := range []string{"?pageSize=0", "?pageSize=101", "?pageToken=" + strings.Repeat("x", 201), "?locale=wrong_locale"} {
		step := "invalid timeline " + suffix
		issue := mutationObject(t, call(creator, step, http.MethodGet, eventsPath+suffix, nil, 400), "error")
		capture(step, issue, "status", "reason", "fieldViolations")
	}
	resumePath := startPath + "?requestId=travel-draft-request&draftId=" + documentID
	resumed := data(creator, "resume own draft", http.MethodGet, resumePath, nil, 200)
	assert("return created document", resumed["createdDocumentId"], documentID)
	foreign := data(reviewer, "foreign draft does not disclose receipt", http.MethodGet, resumePath, nil, 200)
	assert("foreign draft viewer", foreign["viewerId"], reviewerID)
	if _, found := foreign["createdDocumentId"]; found {
		t.Fatal("foreign start receipt disclosed")
	}
	checkRows("form reads never create another document", 1, 0, 0, 0)
	summary := func(client testApp, step string) record {
		t.Helper()
		counts := data(client, step+" badges", http.MethodGet, "tasks/counts", nil, 200)
		capture(step+" badges", counts, "pending", "toRevise", "ccUnread")
		groups := data(client, step+" groups", http.MethodGet, "tasks/groups?locale=en-US", nil, 200)
		capture(step+" groups", groups, "pending", "done", "mine", "cc")
		return groups
	}
	for _, path := range []string{"tasks/counts", "tasks/groups"} {
		mutationRequest(t, scoped, "anonymous "+path, http.MethodGet, "approvalFlows/"+path, nil, "", "", 401)
		self := mutationObject(t, mutationRequest(t, scoped, "scoped "+path, http.MethodGet, "approvalFlows/"+path, nil, "", key, 200), "data")
		assert("credential reads only own "+path, self, data(admin, "self "+path, http.MethodGet, path, nil, 200))
	}
	invalidLocale := mutationObject(t, call(reviewer, "invalid language", http.MethodGet, "tasks/groups?locale=en_US", nil, 400), "error")
	capture("invalid display locale", invalidLocale, "reason", "status", "message")
	draftGroups := summary(creator, "own draft")
	assert("own draft excluded from waiting", one("own draft", draftGroups["mine"])["drafts"], float64(1))
	changeDraft := func(statement string, args ...any) {
		t.Helper()
		res, err := db.ExecContext(t.Context(), statement, args...)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			t.Fatal("missing current draft fixture")
		}
	}
	changeDraft(`UPDATE approval_flow_documents SET ext=$1 WHERE id=$2`, `{"pluginStart":{"source":"travel","skipEnabled":true}}`, documentID)
	changeDraft(`UPDATE approval_flow_settings SET enabled=false WHERE key=$1`, approvalParityKey)
	fail(creator, "disabled without draft", http.MethodGet, startPath, nil, 400, "APPROVAL_DISABLED")
	fail(reviewer, "foreign draft cannot skip disabled", http.MethodGet, resumePath, nil, 400, "APPROVAL_DISABLED")
	assert("plugin draft with skipEnabled", data(creator, "open assigned draft", http.MethodGet, resumePath, nil, 200)["versionId"], activeID)
	changeDraft(`UPDATE approval_flow_settings SET enabled=true WHERE key=$1`, approvalParityKey)
	changeDraft(`UPDATE approval_flow_documents SET ext=NULL WHERE id=$1`, documentID)
	changeDraft(`UPDATE approval_flow_documents SET plugin_source='travel' WHERE id=$1`, documentID)
	assigned := summary(creator, "assigned draft")
	assert("assigned draft waiting", one("assigned draft", assigned["mine"])["alert"], float64(1))
	assignedDraft := one("assigned draft list", listDocs(creator, "drafts awaiting applicant", "&mine=true&status=returned&includePluginDrafts=true")["data"])
	assert("plugin draft marker", assignedDraft["pluginDraft"], true)
	assert("regular drafts exclude plugin", listDocs(creator, "manual drafts", "&mine=true&status=draft&includePluginDrafts=false")["data"], []any{})
	changeDraft(`UPDATE approval_flows SET current_version_id=NULL WHERE key=$1`, approvalParityKey)
	encodeSelection := func(v any) string {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	selectionFlow := record{"start": record{"initiators": []any{record{"type": "env"}, record{"type": "users", "params": record{"userIds": []string{creatorID, reviewerID}}}, record{"type": "role", "params": record{"roles": []string{"root"}}}}}, "nodes": []any{}}
	selectionFiles := record{"flow.json": encodeSelection(selectionFlow), "model.json": `{"fields":[{"name":"fee","type":"decimal","title":"Travel fee","required":true}]}`}
	selectionEnv := record{"start": record{"users": []string{reviewerID}}}
	changeDraft(`INSERT INTO approval_flow_versions(key,no,hash,files,source,env,env_hash,state,needs_people,created_at,updated_at) VALUES($1,87,$2,$3,'import',$4,$5,'pendingActivation',false,now(),now())`, approvalParityKey, strings.Repeat("1", 64), encodeSelection(selectionFiles), encodeSelection(selectionEnv), strings.Repeat("2", 64))
	newest := call(admin, "newest field fallback", http.MethodGet, fieldsPath, nil, 200)
	capture("newest field fallback", newest, "data", "meta")
	assert("candidate field name", one("newest field fallback", newest["data"])["name"], "fee")
	emptyAudience := call(admin, "no current audience", http.MethodGet, audiencePath, nil, 200)
	assert("no current initiators", emptyAudience["data"], []any{})
	capture("no current audience", emptyAudience, "meta")
	selectedPeople := func(step string, expected ...string) {
		t.Helper()
		page := call(admin, step, http.MethodGet, audiencePath+"?from=87", nil, 200)
		capture(step, page, "meta")
		rows := page["data"].([]any)
		if len(rows) != len(expected) {
			t.Fatalf("%s: expected %d active initiators, got %d", step, len(expected), len(rows))
		}
		var previous string
		for _, item := range rows {
			user := item.(record)
			id := mutationString(t, user, "id")
			if len(id) < len(previous) || len(id) == len(previous) && id <= previous {
				t.Fatalf("%s: initiators not distinct and ordered", step)
			}
			previous = id
			found := false
			for _, id := range expected {
				if user["id"] == id {
					found = true
					break
				}
			}
			if !found || len(user) != 2 || user["nickname"] == nil {
				t.Fatalf("%s: unexpected initiator", step)
			}
		}
	}
	selectedPeople("distinct initiators", adminID, creatorID, reviewerID)
	changeDraft(`UPDATE "user" SET disabled_at=now() WHERE id=$1`, reviewerID)
	selectedPeople("exclude disabled initiators", adminID, creatorID)
	changeDraft(`UPDATE "user" SET disabled_at=NULL WHERE id=$1`, reviewerID)
	selectionFlow["start"] = record{"initiators": []any{record{"type": "role", "params": record{"roles": []string{"root"}}}}}
	selectionFiles["flow.json"] = encodeSelection(selectionFlow)
	changeDraft(`UPDATE approval_flow_versions SET files=$1 WHERE key=$2 AND no=87`, encodeSelection(selectionFiles), approvalParityKey)
	selectedPeople("role only", adminID)
	selectionFlow["start"] = record{"initiators": []any{record{"type": "env"}}}
	selectionFiles["flow.json"] = encodeSelection(selectionFlow)
	changeDraft(`UPDATE approval_flow_versions SET files=$1 WHERE key=$2 AND no=87`, encodeSelection(selectionFiles), approvalParityKey)
	selectedPeople("environment only", reviewerID)
	candidatePath := approvalParityKey + "/versions/87"
	changeDraft(`INSERT INTO approval_flow_versions(key,no,hash,files,source,env,env_hash,state,needs_people,created_at,parent_id) SELECT key,88,hash,files,source,env,env_hash,state,false,now(),id FROM approval_flow_versions WHERE key=$1 AND no=87`, approvalParityKey)
	fail(creator, "candidate requires delete", http.MethodDelete, candidatePath, nil, 403, "PERMISSION_DENIED")
	mutationRequest(t, admin, "restricted key cannot remove candidate", http.MethodDelete, "approvalFlows/"+candidatePath, nil, "", key, 403)
	mutationRequest(t, admin, "remove parent version", http.MethodDelete, "approvalFlows/"+candidatePath, nil, "", "", 204)
	var parent sql.NullInt64
	if err := db.QueryRowContext(t.Context(), `SELECT parent_id FROM approval_flow_versions WHERE key=$1 AND no=88`, approvalParityKey).Scan(&parent); err != nil || parent.Valid {
		t.Fatal("child version still refers to deleted parent")
	}
	fail(admin, "deleted version no longer exists", http.MethodDelete, candidatePath, nil, 404, "VERSION_NOT_FOUND")
	mutationRequest(t, admin, "remove child version", http.MethodDelete, "approvalFlows/"+approvalParityKey+"/versions/88", nil, "", "", 204)
	fail(admin, "missing current overview", http.MethodGet, approvalParityKey+"/overview", nil, 409, "APPROVAL_BUSY")
	assert("no current cards", listApprovals(creator, "cards without current version", selfCatalog, "", 200)["data"], []any{})
	missingCurrent := mutationObject(t, listApprovals(admin, "catalog without current version", "", "", 409), "error")
	capture("catalog without current version", missingCurrent, "reason", "message", "status")
	inactive := summary(creator, "unavailable draft")
	assert("missing version hides draft", one("unavailable draft", inactive["mine"])["count"], float64(0))
	assert("no ready version hides draft row", listDocs(creator, "unavailable draft row", "&mine=true")["data"], []any{})
	changeDraft(`UPDATE approval_flows SET current_version_id=$1 WHERE key=$2`, activeID, approvalParityKey)
	changeDraft(`UPDATE approval_flow_documents SET plugin_source=NULL WHERE id=$1`, documentID)
	fail(reviewer, "reviewer cannot open another user's draft", http.MethodGet, documentPath, nil, http.StatusForbidden, "NOT_PARTICIPANT")
	submit := record{"requestId": "travel-submit-request", "versionId": activeID, "revision": form["revision"]}
	if !hooks {
		lifecycleRows := func() [3]int {
			t.Helper()
			var counts [3]int
			if err := db.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM approval_flow_transitions),
				(SELECT count(*) FROM approval_flow_effect_runs), (SELECT count(*) FROM approval_flow_requests)`).Scan(&counts[0], &counts[1], &counts[2]); err != nil {
				t.Fatal(err)
			}
			return counts
		}
		before := lifecycleRows()
		for _, tc := range []struct{ capability, message string }{
			{"enqueue", "Function delivery requires a registered adapter."},
			{"external", "External connections require a registered hook adapter."},
			{"outbox", "External connections require a registered hook adapter."},
		} {
			step := "unavailable " + tc.capability
			failed := record{"requestId": submit["requestId"], "versionId": activeID, "revision": form["revision"], "values": record{"purpose": tc.capability}}
			fail(creator, step, http.MethodPost, documentPath+"/submit", failed, http.StatusForbidden, "FEATURE_UNAVAILABLE")
			assert(step+" error status", snapshot[step]["status"], "PERMISSION_DENIED")
			assert(step+" error message", snapshot[step]["message"], tc.message)
			checkRows(step+" rolled back approval records", 1, 0, 0, 0)
			assert(step+" rolled back lifecycle records", lifecycleRows(), before)
			unchanged := data(creator, step+" draft", http.MethodGet, documentPath, nil, http.StatusOK)
			assert(step+" status", unchanged["status"], "draft")
			assert(step+" values", unchanged["values"], draft["values"])
			assert(step+" reference", unchanged["refKey"], draft["refKey"])
		}
	}
	if hooks {
		preview := data(creator, "refuse preview", http.MethodPost, documentPath+"/precheck", record{"event": "start", "values": record{"days": 12}}, 200)
		assert("preview rejection", preview, record{"ok": false, "fieldViolations": refused["fieldViolations"], "set": record{}})
		capture("refuse preview", preview, "ok", "fieldViolations", "set")
		submit["values"] = record{"days": 3}
		preview = data(creator, "preview draft", http.MethodPost, documentPath+"/precheck", record{"event": "start", "values": submit["values"]}, 200)
		assert("preview omits private cost", preview, record{"ok": true, "fieldViolations": []any{}, "set": record{"hours": float64(24)}})
		checkRows("preview rolled back", 1, 0, 0, 0)
		assert("unchanged draft", data(creator, "read draft after preview", http.MethodGet, documentPath, nil, 200)["values"], draft["values"])
		for _, tc := range []struct {
			step, event, kind string
			days              int
		}{
			{"reject invalid queued arguments", "afterStart", "function", 1},
			{"reject queued sync function", "afterStart", "function", 11},
			{"rollback deferred work", "afterStart", "error", 4},
			{"reject invalid function arguments", "afterStart", "function", 5},
			{"deny dynamic write before start", "beforeStart", "function", 6},
			{"caught dynamic failure rolls back", "afterStart", "function", 7},
			{"shared capability limit", "afterStart", "error", 8},
			{"hook timeout", "beforeStart", "timeout", 9},
			{"caught reserved repository access", "afterStart", "data", 10},
		} {
			failed := record{"requestId": submit["requestId"], "versionId": activeID, "revision": form["revision"], "values": record{"days": tc.days}}
			problem := mutationObject(t, call(creator, tc.step, http.MethodPost, documentPath+"/submit", failed, http.StatusBadRequest), "error")
			assert(tc.step+" reason", problem["reason"], "HOOK_FAILED")
			metadata := record{"event": tc.event, "kind": tc.kind}
			if tc.kind == "data" {
				metadata["collection"], metadata["operation"] = "approvalFlowDocuments", "deleteMany"
				metadata["reason"] = "approvalFlowDocuments: This collection is reserved for internal use."
			}
			assert(tc.step+" metadata", problem["metadata"], metadata)
			capture(tc.step, problem, "code", "status", "reason", "domain", "message", "metadata")
			checkRows(tc.step, 1, 0, 0, 0)
			checkHours(tc.step, 0)
			var pending int
			if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM approval_flow_effect_runs WHERE effect='travel:delivery'`).Scan(&pending); err != nil {
				t.Fatal(err)
			}
			assert(tc.step+" rolled back outbox", pending, 0)
			unchanged := data(creator, tc.step+" draft", http.MethodGet, documentPath, nil, http.StatusOK)
			assert(tc.step+" status", unchanged["status"], "draft")
			assert(tc.step+" values", unchanged["values"], draft["values"])
			assert(tc.step+" reference", unchanged["refKey"], draft["refKey"])
		}
	}
	running := data(creator, "submit draft", http.MethodPost, documentPath+"/submit", submit, http.StatusOK)
	if hooks {
		checkHours("submitted", 25)
		assert("reference set through afterStart and afterEnter", running["refKey"], "travel:review:101")
		assert("saved initial calculation", mutationObject(t, running, "initialValues")["hours"], float64(24))
	}
	assert("submitted status", running["status"], "running")
	assert("submitted document identity", running["id"], documentID)
	capture("submit draft", running, "approvalKey", "status", "title", "values", "initialValues", "summary")
	run := mutationObject(t, running, "run")
	assert("run awaiting review", run["currentNodeKey"], "review")
	capture("running run", run, "status", "seq", "revision", "currentNodeKey")
	repeatSubmit := data(creator, "replay draft submission", http.MethodPost, documentPath+"/submit", submit, http.StatusOK)
	assert("submission replay keeps the original run", mutationObject(t, repeatSubmit, "run")["id"], run["id"])
	if hooks {
		checkHours("submission replay", 25)
		deadline := time.Now().Add(5 * time.Second)
		for {
			var total, succeeded, optional, failed int
			if err := db.QueryRowContext(t.Context(), `SELECT count(*),count(*) FILTER(WHERE status='succeeded' AND attempts=CASE payload::jsonb->>'name' WHEN 'travel.notify' THEN 2 WHEN 'travel.hours' THEN 1 END AND payload::jsonb->'actor'->>'id'=$1),
				count(*) FILTER(WHERE payload::jsonb->>'optional'='true' AND payload::jsonb->>'name'='travel.notify'),count(*) FILTER(WHERE status='failed')
				FROM approval_flow_effect_runs WHERE effect='travel:delivery'`, creatorID).Scan(&total, &succeeded, &optional, &failed); err != nil {
				t.Fatal(err)
			}
			assert("queued functions after replay", total, 2)
			assert("one optional function", optional, 1)
			if succeeded == 2 {
				break
			}
			if failed > 0 || time.Now().After(deadline) {
				t.Fatalf("queued functions succeeded=%d failed=%d", succeeded, failed)
			}
			time.Sleep(20 * time.Millisecond)
		}
		var audit, actor string
		var count int
		if err := db.QueryRowContext(t.Context(), `SELECT count(*), min(actor_id), min(data::text) FROM approval_flow_events WHERE action='hook_write'`).Scan(&count, &actor, &audit); err != nil {
			t.Fatal(err)
		}
		assert("only one direct write audit after replay", count, 1)
		assert("hook write actor", actor, creatorID)
		var details record
		if err := json.Unmarshal([]byte(audit), &details); err != nil {
			t.Fatal(err)
		}
		assert("direct write details", details, record{"collection": "travelLedger", "operation": "updateMany", "affectedRows": float64(1), "event": "afterStart"})
	}
	changedSubmit := record{"requestId": submit["requestId"], "versionId": activeID, "revision": form["revision"], "values": record{"days": 4}}
	conflictingSubmit := mutationObject(t, call(creator, "reuse submission with different values", http.MethodPost, documentPath+"/submit", changedSubmit, http.StatusConflict), "error")
	assert("submission replay binds the submitted values", conflictingSubmit["reason"], "REQUEST_ID_REUSED")

	basic := one("task picker", call(reviewer, "task picker", http.MethodGet, picker, nil, 200)["data"])
	if basic["id"] != creatorID || basic["email"] != nil || basic["roles"] != nil {
		t.Fatal("open task picker leaked detailed fields or selected wrong person")
	}
	capture("task picker", basic, "nickname", "username")
	summary(reviewer, "review pending")
	summary(creator, "submitted draft")
	managementRead("running", 1)
	pendingPath := "tasks?box=pending&approvalKey=" + approvalParityKey
	pending := call(reviewer, "reviewer inbox", http.MethodGet, pendingPath, nil, http.StatusOK)
	taskItem := one("reviewer inbox", pending["data"])
	task := mutationObject(t, taskItem, "task")
	assert("review task document", mutationObject(t, taskItem, "document")["id"], documentID)
	assert("pending task status", task["status"], "pending")
	assert("assigned reviewer", mutationObject(t, task, "assignee")["id"], reviewerID)
	capture("reviewer inbox", task, "kind", "status", "nodeKey", "nodeName")
	if _, exists := task["allowed"]; exists {
		t.Fatal("inbox task unexpectedly exposes detail actions")
	}
	taskID := mutationString(t, task, "id")
	mutationRequest(t, scoped, "anonymous task page", http.MethodGet, "approvalFlows/tasks", nil, "", "", 401)
	for _, query := range []string{"?box=wrong", "?page=100001", "?pageSize=101", "?read=1", "?result=done", "?pageToken=bad", "?q=%20"} {
		item := mutationObject(t, call(reviewer, "invalid inbox "+query, http.MethodGet, "tasks"+query, nil, 400), "error")
		capture("bad inbox "+query, item, "reason", "status", "message", "fieldViolations")
	}
	assert("default pending", call(reviewer, "default pending box", http.MethodGet, "tasks", nil, 200)["data"], pending["data"])
	assert("applicant has no review task", call(creator, "applicant task isolation", http.MethodGet, pendingPath, nil, 200)["data"], []any{})
	assert("limited key cannot see review", mutationRequest(t, scoped, "tasks for limited key", http.MethodGet, "approvalFlows/"+pendingPath, nil, "", other, 200)["data"], []any{})
	for _, term := range []string{"%23" + documentID, "%20Customer%20visit%20"} {
		page := call(reviewer, "task search "+term, http.MethodGet, pendingPath+"&page=1&pageSize=1&pageToken=bad&q="+term, nil, 200)
		assert("task search matches", page["data"], pending["data"])
		assert("numbered page wins", page["meta"], record{"page": float64(1), "pageSize": float64(1), "total": float64(1)})
	}
	assert("no title hit", call(reviewer, "unmatched task", http.MethodGet, pendingPath+"&q=unrelated", nil, 200)["data"], []any{})
	if _, ok := taskItem["batch"]; ok {
		t.Fatal("batch offered despite required decision")
	}
	inboxDoc := mutationObject(t, taskItem, "document")
	capture("pending summary", inboxDoc, "title", "summary", "summaryDisplay", "summaryTitles", "currentNodeName", "status", "versionNo", "icon", "name")
	assert("summary only", inboxDoc["summary"], record{"days": mutationObject(t, running, "values")["days"]})
	activeDocs := listDocs(admin, "active documents", "&status=running&sort=waiting&versionNo=1")
	managed := one("active documents", activeDocs["data"])
	assert("submitted identity", managed["id"], documentID)
	assert("assigned reviewer", one("assignees", managed["assignees"])["id"], reviewerID)
	assert("current assignment", managed["unassigned"], false)
	if managed["lastActionAt"] == nil || managed["waitingSince"] == nil {
		t.Fatal("no management activity timestamps")
	}
	capture("document management", managed, "status", "title", "name", "summary", "summaryTitles", "summaryDisplay", "versionNo", "currentNodeKey", "currentNodeName", "unassigned")
	assert("active counts", mutationObject(t, activeDocs, "meta")["counts"], record{"all": float64(1), "running": float64(1), "returned": float64(0), "finished": float64(0)})
	for _, filter := range []string{"&q=Travel%20Creator", "&q=%23" + documentID, "&q=Customer%20visit", "&status=approved,running", "&sort=ended"} {
		assert("document filter "+filter, listDocs(admin, "find document "+filter, filter)["data"], activeDocs["data"])
	}
	assert("no next page", listDocs(admin, "no second page", "&page=2&pageSize=1")["data"], []any{})
	assert("key grant for management", mutationRequest(t, scoped, "key lists documents", http.MethodGet, "approvalFlows/"+docsPath, nil, "", other, 200)["data"], activeDocs["data"])
	mySubmitted := one("submitted by me", listDocs(creator, "applicant listing", "&mine=true&sort=waiting")["data"])
	assert("applicant summary", mySubmitted["summary"], inboxDoc["summary"])
	for _, k := range []string{"assignees", "waitingSince", "lastActionAt", "unassigned"} {
		if _, ok := mySubmitted[k]; ok {
			t.Fatalf("applicant can see %s", k)
		}
	}
	assert("task does not confer mine", listDocs(reviewer, "not applicant", "&mine=true")["data"], []any{})
	assert("unrelated reference", listDocs(reviewer, "unrelated record", "&refKey=not-related")["data"], []any{})
	review := data(reviewer, "reviewer opens document", http.MethodGet, documentPath, nil, http.StatusOK)
	reviewTask := one("reviewer's document tasks", review["myTasks"])
	assert("review task identity", reviewTask["id"], taskID)
	capture("reviewer document task", reviewTask, "allowed", "needsComment", "returnTargets")
	capture("reviewer opens document", review, "status", "title", "values", "initialValues")
	reviewRun := mutationObject(t, review, "run")
	assert("review run identity", reviewRun["id"], run["id"])
	approvePath := "tasks/" + taskID + "/approve"
	decisionComment := "Budget confirmed"
	if hooks {
		decisionComment = " Budget confirmed "
	}
	decision := record{
		"requestId": "travel-review-request", "revision": reviewRun["revision"],
		"comment": decisionComment, "values": record{"decision": "Within budget"},
	}
	fail(creator, "creator cannot decide reviewer task", http.MethodPost, approvePath, decision, http.StatusForbidden, "NOT_ASSIGNEE")
	if hooks {
		assert("reviewer sees calculated cost", mutationObject(t, review, "values")["internalCost"], float64(300))
		preview := record{"event": "act", "action": "approve", "values": record{"decision": "Over budget"}}
		fail(creator, "other user cannot precheck", http.MethodPost, documentPath+"/precheck", preview, 403, "NOT_ASSIGNEE")
		blocked := data(reviewer, "auto select sole pending task", http.MethodPost, documentPath+"/precheck", preview, 200)
		preview["taskId"], preview["revision"] = taskID, reviewRun["revision"].(float64)+1
		fail(reviewer, "precheck stale task", http.MethodPost, documentPath+"/precheck", preview, 409, "DOCUMENT_CHANGED")
		preview["revision"] = reviewRun["revision"]
		assert("explicit task", data(reviewer, "precheck selected task", http.MethodPost, documentPath+"/precheck", preview, 200), blocked)
		refusal := rejected(reviewer, "refuse review", approvePath, record{"requestId": decision["requestId"], "values": preview["values"], "revision": reviewRun["revision"]}, "node.review.beforeAct")
		assert("same review guard", blocked, record{"ok": false, "fieldViolations": refusal["fieldViolations"], "set": record{}})
		unchanged := data(reviewer, "read after refusal", http.MethodGet, documentPath, nil, 200)
		assert("review rollback", unchanged["values"], review["values"])
		assert("task still pending", unchanged["myTasks"], review["myTasks"])
		returned := data(reviewer, "preview default return target", http.MethodPost, documentPath+"/precheck", record{
			"event": "act", "action": "return", "taskId": taskID, "comment": " Needs changes ", "revision": reviewRun["revision"],
		}, http.StatusOK)
		assert("return context proposes a value", returned, record{"ok": true, "fieldViolations": []any{}, "set": record{"hours": float64(30)}})
		accepted := data(reviewer, "preview accepted decision", http.MethodPost, documentPath+"/precheck", record{
			"event": "act", "action": "approve", "taskId": taskID, "comment": decisionComment, "values": decision["values"], "revision": reviewRun["revision"],
		}, http.StatusOK)
		assert("approval context proposes visible values", accepted, record{"ok": true, "fieldViolations": []any{}, "set": record{"hours": reviewRun["revision"].(float64) + 41, "internalCost": float64(450)}})
		unchanged = data(reviewer, "read after successful previews", http.MethodGet, documentPath, nil, http.StatusOK)
		assert("preview leaves reviewed data untouched", unchanged["values"], review["values"])
		assert("preview leaves revision untouched", mutationObject(t, unchanged, "run")["revision"], reviewRun["revision"])
	}
	outcome := data(reviewer, "approve travel request", http.MethodPost, approvePath, decision, http.StatusOK)
	approved := mutationObject(t, outcome, "document")
	assert("approved document status", approved["status"], "approved")
	assert("persisted reviewer decision", mutationObject(t, approved, "values")["decision"], "Within budget")
	if hooks {
		assert("after-act calculation persisted", mutationObject(t, approved, "values")["hours"], reviewRun["revision"].(float64)+41)
		assert("reviewer sees persisted internal cost", mutationObject(t, approved, "values")["internalCost"], float64(450))
	}
	capture("approve travel request", approved, "status", "title", "values", "initialValues", "myTasks")
	acted := mutationObject(t, outcome, "task")
	assert("decision task identity", acted["id"], taskID)
	assert("no next reviewer task", outcome["next"], nil)
	capture("acted task", acted, "status", "comment", "nodeKey")
	replayed := data(reviewer, "replay decision with changed input", http.MethodPost, approvePath, record{
		"requestId": decision["requestId"], "revision": reviewRun["revision"], "comment": "Ignored replay comment", "values": record{"decision": "Ignored replay decision"},
	}, http.StatusOK)
	assert("replay returned the settled task comment", mutationObject(t, replayed, "task")["comment"], decisionComment)
	assert("replay did not edit the document", mutationObject(t, replayed, "document")["values"], approved["values"])

	final := data(creator, "read completed document", http.MethodGet, documentPath, nil, http.StatusOK)
	assert("completed document status", final["status"], "approved")
	if hooks {
		assert("persisted afterEnd reference", final["refKey"], "travel:approved:101")
		if _, visible := mutationObject(t, final, "values")["internalCost"]; visible {
			t.Fatal("creator can see the hook's hidden internal cost")
		}
	}
	assert("creator reads persisted reviewer decision", mutationObject(t, final, "values")["decision"], "Within budget")
	capture("read completed document", final, "status", "title", "summary", "values", "initialValues", "actions")
	finalRun := mutationObject(t, final, "run")
	assert("completed run identity", finalRun["id"], run["id"])
	assert("completed run status", finalRun["status"], "approved")
	assert("completed run has no current node", finalRun["currentNodeKey"], nil)
	if finalRun["endedAt"] == nil {
		t.Fatal("approved run has no end time")
	}
	capture("completed run", finalRun, "status", "seq", "revision", "currentNodeKey")
	finished := listDocs(admin, "completed only", "&sort=ended&status=approved")
	ended := one("completed only", finished["data"])
	assert("released assignments", ended["assignees"], []any{})
	assert("finished document", ended["id"], documentID)
	emptyLive := listDocs(admin, "no active rows", "&status=running")
	assert("no active documents", emptyLive["data"], []any{})
	assert("unfiltered counts", mutationObject(t, emptyLive, "meta")["counts"], record{"all": float64(1), "running": float64(0), "returned": float64(0), "finished": float64(1)})
	if hooks {
		ref := "&refKey=" + url.QueryEscape("travel:approved:101")
		related := one("historic participant", listDocs(reviewer, "historic participant", ref+"&q=Travel%20Creator")["data"])
		assert("historic reference", related["id"], documentID)
		assert("historic field scope", related["summary"], inboxDoc["summary"])
		if _, ok := related["assignees"]; ok {
			t.Fatal("historic participant sees manager activity")
		}
		assert("mine still restricts reference", listDocs(reviewer, "related not mine", ref+"&mine=true")["data"], []any{})
		assert("old ref no longer matches", listDocs(creator, "retired business reference", "&refKey=travel%3Areview%3A101")["data"], []any{})
		assert("restricted key has no participant scope", mutationRequest(t, scoped, "unrelated reference key", http.MethodGet, "approvalFlows/"+docsPath+ref, nil, "", key, 200)["data"], []any{})
	}
	assert("completed task removed from pending inbox", call(reviewer, "empty reviewer inbox", http.MethodGet, pendingPath, nil, http.StatusOK)["data"], []any{})
	fail(reviewer, "picker after completion", http.MethodGet, picker, nil, 403, "PERMISSION_DENIED")
	summary(reviewer, "review completed")
	managementRead("completed", 0)
	fail(admin, "used version wins over current", http.MethodDelete, versionPath, nil, 400, "HAS_DOCUMENTS")
	fail(admin, "submitted flow cannot be removed", http.MethodDelete, approvalParityKey, nil, 400, "HAS_DOCUMENTS")
	assert("submitted document retained", data(creator, "read after refused removal", http.MethodGet, documentPath, nil, 200)["status"], "approved")
	const discard = "unused-travel"
	changeDraft(`INSERT INTO approval_flows(key,created_at,updated_at) VALUES($1,now(),now())`, discard)
	changeDraft(`INSERT INTO approval_flow_versions(key,no,hash,files,source,env,env_hash,state,needs_people,created_at) SELECT $1,1,hash,files,source,env,env_hash,state,false,now() FROM approval_flow_versions WHERE key=$2 AND no=1`, discard, approvalParityKey)
	changeDraft(`UPDATE approval_flows SET current_version_id=(SELECT id FROM approval_flow_versions WHERE key=$1) WHERE key=$1`, discard)
	changeDraft(`INSERT INTO approval_flow_settings(key,updated_at) VALUES($1,now())`, discard)
	changeDraft(`INSERT INTO approval_flow_deliveries(key,channel,outcome,version_no,created_at) VALUES($1,'startup','created',1,now())`, discard)
	if _, err := db.ExecContext(t.Context(), `INSERT INTO approval_flow_documents(approval_key,applicant_id,status,lifecycle,title,data,created_at,updated_at) SELECT $1,$2,'draft','{}','Trip','{}',now(),now() FROM generate_series(1,201)`, discard, creatorID); err != nil {
		t.Fatal(err)
	}
	changeDraft(`INSERT INTO approval_flow_attachments(id,document_id,uploaded_by_id,disk,key,filename,ext,mime_type,size,source_collection,created_at,updated_at) SELECT $1,id,$2,'local','discarded-ref','ref.txt','txt','text/plain',1,'travelFiles',now(),now() FROM approval_flow_documents WHERE approval_key=$3 ORDER BY id DESC LIMIT 1`, uuid.NewString(), creatorID, discard)
	verifyRemoval := func(step string, expected [6]int) {
		t.Helper()
		var found [6]int
		if err := db.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM approval_flows WHERE key=$1),(SELECT count(*) FROM approval_flow_versions WHERE key=$1),(SELECT count(*) FROM approval_flow_settings WHERE key=$1),(SELECT count(*) FROM approval_flow_deliveries WHERE key=$1),(SELECT count(*) FROM approval_flow_documents WHERE approval_key=$1),(SELECT count(*) FROM approval_flow_attachments WHERE key='discarded-ref')`, discard).Scan(&found[0], &found[1], &found[2], &found[3], &found[4], &found[5]); err != nil {
			t.Fatal(err)
		}
		assert(step, found, expected)
	}
	if _, err := db.ExecContext(t.Context(), `CREATE TABLE travel_delete_guard (key text REFERENCES approval_flows(key));INSERT INTO travel_delete_guard VALUES('unused-travel')`); err != nil {
		t.Fatal(err)
	}
	mutationRequest(t, admin, "late delete constraint", http.MethodDelete, "approvalFlows/"+discard, nil, "", "", 500)
	verifyRemoval("failed removal rolls back both draft batches", [6]int{1, 1, 1, 1, 201, 1})
	changeDraft(`DELETE FROM travel_delete_guard WHERE key=$1`, discard)
	mutationRequest(t, admin, "remove draft-only approval", http.MethodDelete, "approvalFlows/"+discard, nil, "", "", 204)
	verifyRemoval("drafts, attachments, versions, settings and deliveries removed", [6]int{})
	fail(admin, "flow removal is observable", http.MethodDelete, discard, nil, 404, "APPROVAL_FLOW_NOT_FOUND")
	done := call(reviewer, "reviewer history", http.MethodGet, "tasks?box=done&approvalKey="+approvalParityKey, nil, http.StatusOK)
	completedTask := mutationObject(t, one("reviewer history", done["data"]), "task")
	assert("completed task identity", completedTask["id"], taskID)
	assert("completed task status", completedTask["status"], "approved")
	assert("completed task comment", completedTask["comment"], decisionComment)
	capture("reviewer history", completedTask, "status", "comment", "nodeKey", "nodeName")
	commented := data(creator, "comment on completed document", http.MethodPost, documentPath+"/comment", record{
		"requestId": "travel-completed-comment", "comment": "Travel booked",
	}, http.StatusOK)
	assert("comment leaves the document approved", commented["status"], "approved")
	assert("timeline comment leaves run revision intact", mutationObject(t, commented, "run")["revision"], finalRun["revision"])
	capture("comment on completed document", commented, "status", "values")
	commentReplay := data(creator, "replay timeline comment", http.MethodPost, documentPath+"/comment", record{
		"requestId": "travel-completed-comment", "comment": "Ignored timeline replay",
	}, http.StatusOK)
	assert("timeline replay preserves revision", mutationObject(t, commentReplay, "run")["revision"], finalRun["revision"])
	timeline, ok := call(creator, "read completed timeline", http.MethodGet, documentPath+"/events", nil, http.StatusOK)["data"].([]any)
	if !ok {
		t.Fatal("expected a list of approval timeline events")
	}
	var commentEvent record
	approvals, automatic, comments := 0, 0, 0
	for _, entry := range timeline {
		if event, ok := entry.(record); ok {
			switch event["action"] {
			case "comment":
				comments++
				commentEvent = event
			case "approve":
				approvals++
			case "auto_approve":
				automatic++
			}
		}
	}
	assert("replay did not duplicate approval", approvals, 1)
	if hooks {
		assert("applicant was auto-approved once", automatic, 1)
	}
	assert("replay did not duplicate comment", comments, 1)
	assert("comment event run", commentEvent["runId"], finalRun["id"])
	assert("comment event actor", mutationObject(t, commentEvent, "actor")["id"], creatorID)
	assert("persisted timeline comment", mutationObject(t, commentEvent, "data")["comment"], "Travel booked")
	capture("persisted timeline comment", commentEvent, "action", "data", "nodeKey", "runSeq", "taskId")
	for _, bad := range []string{"not-a-cursor", "eyJpZCI6MX0", "eyJpZCI6Ii0xIn0"} {
		fail(creator, "invalid cursor "+bad, http.MethodGet, eventsPath+"?pageToken="+bad, nil, 400, "INVALID_ARGUMENT")
	}
	checkTimeline := func(client testApp, step, path string, all []any) {
		t.Helper()
		cursor := ""
		for i, want := range all {
			page := call(client, step, http.MethodGet, path+"?pageSize=1&pageToken="+url.QueryEscape(cursor), nil, 200)
			oneEvent := one(step, page["data"])
			if !reflect.DeepEqual(oneEvent, want) {
				t.Fatalf("%s: event %d differs across pages", step, i)
			}
			cursor, _ = mutationObject(t, page, "meta")["nextPageToken"].(string)
			if (cursor == "") != (i+1 == len(all)) {
				t.Fatalf("%s: unexpected page boundary at %d", step, i)
			}
		}
	}
	checkTimeline(creator, "creator event pages", eventsPath, timeline)
	for _, item := range timeline {
		e := item.(record)
		details := mutationObject(t, e, "data")
		if _, found := details["templateRef"]; found {
			t.Fatal("private event template")
		}
		for _, field := range []string{"changes", "initialValues"} {
			if values, ok := details[field].(record); ok {
				if _, leaked := values["internalCost"]; leaked {
					t.Fatal("event leaked private cost")
				}
			}
		}
		switch e["action"] {
		case "hook_write", "hook_outbox":
			t.Fatal("manager event visible to applicant")
		case "approve":
			for _, k := range []string{"actor", "signer", "originalAssignee"} {
				assert("decision "+k, mutationObject(t, e, k)["id"], reviewerID)
			}
			capture("decision event", e, "action", "nodeName", "nodeKey", "runSeq", "viaAgent")
		case "submit":
			initial := mutationObject(t, details, "initialValues")
			if hooks {
				assert("submitted draft edit", initial["days"], float64(3))
				assert("submitted calculation", initial["hours"], float64(24))
			} else {
				assert("original days", initial["days"], float64(2))
			}
		}
	}
	reviewEvents := call(reviewer, "reviewer history events", http.MethodGet, eventsPath, nil, 200)["data"].([]any)
	assert("reviewer timeline length", len(reviewEvents), len(timeline))
	readOnlyEvents := mutationRequest(t, scoped, "view-only document events", http.MethodGet, "approvalFlows/"+eventsPath, nil, "", other, 200)["data"].([]any)
	assert("read grant excludes manager-only events", len(readOnlyEvents), len(timeline))
	managerEvents := call(admin, "manager history events", http.MethodGet, eventsPath, nil, 200)["data"].([]any)
	if hooks {
		foundWrite := false
		for _, raw := range managerEvents {
			if raw.(record)["action"] == "hook_write" {
				foundWrite = true
			}
		}
		if !foundWrite {
			t.Fatal("manager cannot see hook write")
		}
	}
	if hooks {
		return snapshot
	}

	trip := data(creator, "submit second trip", http.MethodPost, approvalParityKey+"/documents", record{
		"requestId": "travel-rounds-start", "versionId": activeID, "revision": form["revision"], "submit": true, "values": startValues,
	}, http.StatusCreated)
	path := "documents/" + mutationString(t, trip, "id")
	var previous record
	for round, action := range []string{"return", "return", "reject"} {
		label := action + " round " + strconv.Itoa(round+1)
		view := data(reviewer, label+" open", http.MethodGet, path, nil, 200)
		source := mutationObject(t, view, "run")
		assert(label+" sequence", source["seq"], float64(round+1))
		assert(label+" days", mutationObject(t, view, "values")["days"], float64(round+2))
		item := one(label, view["myTasks"])
		endpoint := "tasks/" + mutationString(t, item, "id") + "/" + action
		input := record{"revision": source["revision"], "requestId": "travel-round-" + strconv.Itoa(round+1)}
		if action == "return" {
			invalid := mutationObject(t, call(reviewer, label+" missing fields", http.MethodPost, endpoint, input, 400), "error")
			assert(label+" return schema", invalid["reason"], "INVALID_INPUT")
			capture(label+" missing fields", invalid, "status", "message", "fieldViolations")
			input["target"], input["comment"] = "applicant", "  "
		}
		problem := mutationObject(t, call(reviewer, label+" missing comment", http.MethodPost, endpoint, input, 400), "error")
		assert(label+" required", problem["reason"], "COMMENT_REQUIRED")
		capture(label+" comment", problem, "status", "message", "metadata", "fieldViolations")
		input["comment"] = "Please revise the itinerary"
		if round == 0 {
			input["target"] = "unavailable"
			problem = mutationObject(t, call(reviewer, "unavailable return target", http.MethodPost, endpoint, input, 400), "error")
			assert("invalid return target", problem["reason"], "INVALID_RETURN_TARGET")
			capture("invalid return target", problem, "status", "message", "metadata")
			input["target"] = "applicant"
		}
		settled := data(reviewer, label, http.MethodPost, endpoint, input, 200)
		capture(label+" task", mutationObject(t, settled, "task"), "status", "comment", "nodeKey")
		fresh := data(creator, label+" read", http.MethodGet, path, nil, 200)
		capture(label, fresh, "status", "values", "initialValues", "actions")
		resolved := mutationObject(t, fresh, "run")
		assert(label+" source", resolved["id"], source["id"])
		capture(label+" run", resolved, "status", "seq", "revision", "currentNodeKey")
		if action == "reject" {
			assert("rejected trip", fresh["status"], "rejected")
			fail(creator, "rejected trip cannot be resubmitted", http.MethodPost, path+"/resubmit", record{"requestId": "travel-after-rejection"}, 400, "INVALID_DOCUMENT_STATE")
			break
		}
		assert(label+" status", fresh["status"], "returned")
		assert(label+" cause", fresh["revisionCause"], "return")
		summary(creator, label+" needs changes")
		resubmit := record{"requestId": "travel-resubmit-" + strconv.Itoa(round+1), "runId": resolved["id"], "revision": resolved["revision"], "values": record{"days": round + 3}}
		fail(reviewer, label+" other user", http.MethodPost, path+"/resubmit", resubmit, 403, "NOT_INITIATOR")
		partial := mutationObject(t, call(creator, label+" missing revision", http.MethodPost, path+"/resubmit", record{"requestId": resubmit["requestId"], "runId": resolved["id"]}, 400), "error")
		assert(label+" paired revision required", partial["reason"], "INVALID_INPUT")
		capture(label+" missing revision", partial, "status", "message", "fieldViolations")
		stale := record{"requestId": resubmit["requestId"], "runId": resolved["id"], "revision": resolved["revision"].(float64) + 1}
		fail(creator, label+" stale revision", http.MethodPost, path+"/resubmit", stale, 409, "DOCUMENT_CHANGED")
		if previous != nil {
			fail(creator, "second return needs binding", http.MethodPost, path+"/resubmit", record{"requestId": resubmit["requestId"]}, 409, "DOCUMENT_CHANGED")
			prior := data(creator, "first replay after second return", http.MethodPost, path+"/resubmit", previous, 200)
			assert("late replay keeps current run", mutationObject(t, prior, "run")["id"], resolved["id"])
			assert("late replay keeps returned status", prior["status"], "returned")
		}
		next := data(creator, label+" resubmit", http.MethodPost, path+"/resubmit", resubmit, 200)
		assert(label+" resubmitted", next["status"], "running")
		capture(label+" resubmit", next, "status", "values", "initialValues", "actions")
		retry := data(creator, label+" replay", http.MethodPost, path+"/resubmit", resubmit, 200)
		assert(label+" replay identity", mutationObject(t, retry, "run")["id"], mutationObject(t, next, "run")["id"])
		fail(creator, label+" changed replay", http.MethodPost, path+"/resubmit", stale, 409, "REQUEST_ID_REUSED")
		previous = resubmit
	}
	historyEvents := call(reviewer, "all approval rounds", http.MethodGet, path+"/events?pageSize=100", nil, 200)["data"].([]any)
	var submittedDays []any
	for _, raw := range historyEvents {
		e := raw.(record)
		if e["action"] == "submit" || e["action"] == "resubmit" {
			submittedDays = append(submittedDays, mutationObject(t, mutationObject(t, e, "data"), "initialValues")["days"])
			assert("round sequence", e["runSeq"], float64(len(submittedDays)))
		}
	}
	assert("round snapshots", submittedDays, []any{float64(2), float64(3), float64(4)})
	secondDoc := one("second trip", listDocs(creator, "latest rejected trip", "&mine=true&pageSize=1")["data"])
	assert("only latest resubmission", secondDoc["id"], trip["id"])
	assert("latest submitted days", mutationObject(t, secondDoc, "summary")["days"], float64(4))
	prevDoc := listDocs(admin, "older trip", "&page=2&pageSize=1&sort=ended")
	assert("one row per document", mutationObject(t, prevDoc, "meta")["total"], float64(2))
	assert("first trip is older", one("older trip", prevDoc["data"])["id"], documentID)
	assert("no pending task after rejection", call(reviewer, "empty after rejection", http.MethodGet, pendingPath, nil, 200)["data"], []any{})
	inboxPath := "tasks?box=done&approvalKey=" + approvalParityKey
	inboxPage := func(label, suffix string) record {
		t.Helper()
		return call(reviewer, label, http.MethodGet, inboxPath+suffix, nil, 200)
	}
	histRows := inboxPage("all historical tasks", "&page=1")["data"].([]any)
	assert("four history rows", len(histRows), 4)
	for i, state := range []string{"rejected", "returned", "returned", "approved"} {
		row := histRows[i].(record)
		assert("historical action", mutationObject(t, row, "task")["status"], state)
		doc := mutationObject(t, row, "document")
		assert("historical run status", doc["status"], state)
		if i < 3 {
			assert("current document values", mutationObject(t, doc, "summary")["days"], float64(4))
		}
	}
	returnedPage := inboxPage("returned page", "&result=returned&pageSize=1")
	token := mutationString(t, mutationObject(t, returnedPage, "meta"), "nextPageToken")
	assert("newest return", returnedPage["data"], histRows[1:2])
	lastReturn := inboxPage("last return", "&result=returned&pageSize=1&pageToken="+url.QueryEscape(token))
	assert("earlier return", lastReturn["data"], histRows[2:3])
	assert("end cursor", lastReturn["meta"], record{})
	assert("approved only", inboxPage("approved only", "&result=approved")["data"], histRows[3:])
	assert("rejected only", inboxPage("rejected only", "&result=rejected")["data"], histRows[:1])

	copyVersion := data(admin, "configure copy reviewer", http.MethodPatch, "travel-copies/versions/1/env", record{
		"revision": 0, "nodes": record{"review": record{"users": []string{reviewerID}}},
	}, http.StatusOK)
	copyVersion = data(admin, "enable copy flow", http.MethodPost, "travel-copies/versions/1/enable", record{"revision": copyVersion["revision"]}, http.StatusOK)
	copyForm := data(creator, "open copy flow", http.MethodGet, "travel-copies/startForm", nil, http.StatusOK)
	copied := data(creator, "submit copied trip", http.MethodPost, "travel-copies/documents", record{
		"requestId": "travel-copy-start", "versionId": copyVersion["id"], "revision": copyForm["revision"], "submit": true, "values": record{"purpose": "Copy itinerary"},
	}, http.StatusCreated)
	copyDocID := mutationString(t, copied, "id")
	copyPath := "documents/" + copyDocID
	copyRun := mutationObject(t, copied, "run")
	copyRunID := mutationString(t, copyRun, "id")
	copies := copied["myCopies"].([]any)
	assert("two distinct copies", len(copies), 2)
	copyID := mutationString(t, copies[0].(record), "taskId")
	archiveID := mutationString(t, copies[1].(record), "taskId")
	copyTask := "tasks/" + copyID + "/markRead"
	archiveTask := "tasks/" + archiveID + "/markRead"
	copyReview := data(reviewer, "open copied trip as reviewer", http.MethodGet, copyPath, nil, http.StatusOK)
	assert("reviewer has no copies", copyReview["myCopies"], []any{})
	reviewTaskID := mutationString(t, one("copy review task", copyReview["myTasks"]), "id")
	copyBox := func(label, read string) []any {
		t.Helper()
		return call(creator, label, http.MethodGet, "tasks?box=cc&approvalKey=travel-copies&read="+read, nil, 200)["data"].([]any)
	}
	assert("both copies unread", len(copyBox("unread tasks", "false")), 2)
	assert("no read copies", copyBox("read tasks", "true"), []any{})
	copyInbox := one("copy reviewer", call(reviewer, "copy pending", http.MethodGet, "tasks?approvalKey=travel-copies", nil, 200)["data"])
	assert("available batch actions", mutationObject(t, copyInbox, "batch")["actions"], []any{"approve", "reject", "return"})

	checkCopy := func(step, status string, reads, unreads, receipts int) {
		t.Helper()
		var storedStatus, archiveStatus string
		var acted bool
		var readEvents, unreadEvents, totalEvents, count int
		if err := db.QueryRowContext(t.Context(), `SELECT status, acted_at IS NOT NULL,
			(SELECT status FROM approval_flow_tasks WHERE id=$2),
			(SELECT count(*) FROM approval_flow_events WHERE task_id=$1 AND action='read' AND run_id=$3 AND actor_id=$4 AND node_key='copy' AND NOT automated AND data::jsonb='{}'),
			(SELECT count(*) FROM approval_flow_events WHERE task_id=$1 AND action='unread' AND run_id=$3 AND actor_id=$4 AND node_key='copy' AND NOT automated AND data::jsonb='{}'),
			(SELECT count(*) FROM approval_flow_events WHERE run_id=$3 AND action IN ('read','unread')),
			(SELECT count(*) FROM approval_flow_requests WHERE run_id=$3 AND operation='markRead')
			FROM approval_flow_tasks WHERE id=$1 AND kind='cc' AND run_id=$3 AND assignee_id=$4`, copyID, archiveID, copyRunID, creatorID).
			Scan(&storedStatus, &acted, &archiveStatus, &readEvents, &unreadEvents, &totalEvents, &count); err != nil {
			t.Fatal("could not read persisted copy state")
		}
		assert(step+" copy status", storedStatus, status)
		assert(step+" copy acted timestamp", acted, status == "read")
		assert(step+" archive status", archiveStatus, "unread")
		assert(step+" event and receipt counts", [4]int{readEvents, unreadEvents, totalEvents, count}, [4]int{reads, unreads, reads + unreads, receipts})
		unreadCount := float64(1)
		if status == "unread" {
			unreadCount++
		}
		counts := data(creator, step+" copy counts", http.MethodGet, "tasks/counts", nil, http.StatusOK)
		assert(step+" unread count", counts["ccUnread"], unreadCount)
		groups := data(creator, step+" copies", http.MethodGet, "tasks/groups", nil, 200)
		capture(step+" copy groups", groups, "cc")
	}
	var normalizedCopyView func(any) any
	normalizedCopyView = func(value any) any {
		switch view := value.(type) {
		case record:
			normalized := make(record, len(view))
			for field, item := range view {
				switch field {
				case "id", "taskId", "createdAt", "startedAt", "endedAt", "actedAt", "workStartedAt":
					if text, ok := item.(string); ok && text != "" {
						item = "<generated>"
					}
				}
				normalized[field] = normalizedCopyView(item)
			}
			return normalized
		case []any:
			normalized := make([]any, len(view))
			for i, item := range view {
				normalized[i] = normalizedCopyView(item)
			}
			return normalized
		default:
			return value
		}
	}
	mark := func(step string, input record, status string, run record, documentStatus string) {
		t.Helper()
		response := call(creator, step, http.MethodPost, copyTask, input, http.StatusOK)
		result := mutationObject(t, response, "data")
		assert(step+" response envelope keys", len(response), 1)
		assert(step+" result keys", len(result), 3)
		_, hasNext := result["next"]
		assert(step+" has next", hasNext, true)
		assert(step+" next", result["next"], nil)
		current := data(creator, step+" reload document", http.MethodGet, copyPath, nil, http.StatusOK)
		assert(step+" document matches reload", reflect.DeepEqual(result["document"], current), true)
		assert(step+" document status", current["status"], documentStatus)
		currentRun := mutationObject(t, current, "run")
		for _, field := range []string{"id", "seq", "revision", "status", "currentNodeKey", "startedAt", "endedAt"} {
			assert(step+" run "+field, currentRun[field], run[field])
		}
		myCopies := current["myCopies"].([]any)
		assert(step+" copy count", len(myCopies), 2)
		for index, want := range []struct{ id, status string }{{copyID, status}, {archiveID, "unread"}} {
			entry := myCopies[index].(record)
			assert(step+" copy id", entry["taskId"], want.id)
			assert(step+" copy state", entry["status"], want.status)
			assert(step+" copy round", entry["runSeq"], float64(1))
		}
		task := mutationObject(t, result, "task")
		assert(step+" task id", task["id"], copyID)
		assert(step+" task assignee", mutationObject(t, task, "assignee")["id"], creatorID)
		assert(step+" task state", task["status"], status)
		assert(step+" task created timestamp", task["createdAt"], myCopies[0].(record)["createdAt"])
		var actedAt sql.NullTime
		if err := db.QueryRowContext(t.Context(), `SELECT acted_at FROM approval_flow_tasks WHERE id=$1`, copyID).Scan(&actedAt); err != nil {
			t.Fatal("could not read copy action timestamp")
		}
		var expectedActedAt any
		if actedAt.Valid {
			expectedActedAt = actedAt.Time.UTC().Format("2006-01-02T15:04:05.000Z")
		}
		assert(step+" task timestamp", task["actedAt"], expectedActedAt)
		snapshot[step+" task"] = normalizedCopyView(task).(record)
		snapshot[step+" document field count"] = record{"count": len(current)}
		for field, value := range normalizedCopyView(current).(record) {
			snapshot[step+" document "+field] = record{field: value}
		}
	}

	data(creator, "open unread copied trip", http.MethodGet, copyPath, nil, http.StatusOK)
	checkCopy("opening leaves both copies unread", "unread", 0, 0, 0)
	read := record{"requestId": "travel-copy-read"}
	fail(reviewer, "non-recipient cannot mark copy", http.MethodPost, copyTask, read, http.StatusForbidden, "NOT_ASSIGNEE")
	fail(reviewer, "review task is not a copy", http.MethodPost, "tasks/"+reviewTaskID+"/markRead", read, http.StatusBadRequest, "ACTION_NOT_ALLOWED")
	fail(creator, "unassigned review task is not a copy", http.MethodPost, "tasks/"+reviewTaskID+"/markRead", read, http.StatusBadRequest, "ACTION_NOT_ALLOWED")
	missingTaskID := "9223372036854775807"
	missingTask := mutationObject(t, call(creator, "missing copy task", http.MethodPost, "tasks/"+missingTaskID+"/markRead", read, http.StatusNotFound), "error")
	assert("missing copy task reason", missingTask["reason"], "TASK_NOT_FOUND")
	assert("missing copy task metadata", missingTask["metadata"], record{"taskId": missingTaskID})
	capture("missing copy task", missingTask, "code", "status", "reason", "domain", "message", "metadata")
	checkCopy("refusals leave both copies unread", "unread", 0, 0, 0)
	mark("omitted read marks copy read", read, "read", copyRun, "running")
	checkCopy("first read", "read", 1, 0, 1)
	assert("read copy identity", mutationObject(t, one("read only", copyBox("read only", "true")), "copy")["taskId"], copyID)
	assert("unread copy identity", mutationObject(t, one("unread only", copyBox("unread only", "false")), "copy")["taskId"], archiveID)
	explicitRead := record{"requestId": read["requestId"], "read": true}
	mark("explicit true replays omitted read", explicitRead, "read", copyRun, "running")
	fail(reviewer, "non-recipient cannot replay copy receipt", http.MethodPost, copyTask, explicitRead, http.StatusForbidden, "NOT_ASSIGNEE")
	fail(creator, "copy receipt cannot target different task", http.MethodPost, archiveTask, explicitRead, http.StatusConflict, "REQUEST_ID_REUSED")
	fail(creator, "copy receipt cannot change its read flag", http.MethodPost, copyTask, record{"requestId": read["requestId"], "read": false}, http.StatusConflict, "REQUEST_ID_REUSED")
	mark("already read saves a fresh receipt", record{"requestId": "travel-copy-still-read", "read": true}, "read", copyRun, "running")
	checkCopy("read replay and no-op", "read", 1, 0, 2)
	data(reviewer, "complete copied trip", http.MethodPost, "tasks/"+reviewTaskID+"/approve", record{
		"requestId": "travel-copy-approve", "revision": copyRun["revision"],
	}, http.StatusOK)
	completed := data(creator, "open finalized copied trip", http.MethodGet, copyPath, nil, http.StatusOK)
	assert("copied trip finalized", completed["status"], "approved")
	completedRun := mutationObject(t, completed, "run")
	unread := record{"requestId": "travel-copy-unread", "read": false}
	mark("finalized copy can be marked unread", unread, "unread", completedRun, "approved")
	mark("unread retry is harmless", unread, "unread", completedRun, "approved")
	mark("old read retry returns current unread state", read, "unread", completedRun, "approved")
	checkCopy("final unread and late replay", "unread", 1, 1, 3)
	assert("closed document has two unread copies", len(copyBox("closed unread", "false")), 2)
	fail(creator, "approval request id cannot mark a copy", http.MethodPost, copyTask, record{"requestId": "travel-copy-approve"}, http.StatusConflict, "REQUEST_ID_REUSED")
	for requestID, readFlag := range map[string]bool{"travel-copy-read": true, "travel-copy-still-read": true, "travel-copy-unread": false} {
		var persisted []byte
		if err := db.QueryRowContext(t.Context(), `SELECT response FROM approval_flow_requests WHERE run_id=$1 AND request_id=$2 AND operation='markRead'`, copyRunID, requestID).Scan(&persisted); err != nil {
			t.Fatal("could not read persisted copy receipt")
		}
		var receipt record
		if err := json.Unmarshal(persisted, &receipt); err != nil {
			t.Fatal("could not decode persisted copy receipt")
		}
		assert("copy receipt binds task, actor and read flag", reflect.DeepEqual(receipt, record{"taskId": copyID, "actorId": creatorID, "read": readFlag}), true)
	}
	// Replay the receipt shape stored by servers before the read flag was introduced.
	if _, err := db.ExecContext(t.Context(), `UPDATE approval_flow_requests SET response=json_build_object('taskId',$1::text) WHERE run_id=$2 AND request_id=$3`, copyID, copyRunID, read["requestId"]); err != nil {
		t.Fatal("could not prepare a legacy copy receipt")
	}
	mark("legacy read receipt replays without changing unread copy", explicitRead, "unread", completedRun, "approved")
	fail(creator, "legacy read receipt cannot mark unread", http.MethodPost, copyTask, record{"requestId": read["requestId"], "read": false}, http.StatusConflict, "REQUEST_ID_REUSED")
	checkCopy("legacy replay leaves copy and archive unread", "unread", 1, 1, 3)

	second, secondID := admin, adminID
	for _, rule := range []string{"never", "beforeEnd", "beforeFirstAction"} {
		key := "travel-" + strings.ToLower(rule)
		both := record{"users": []string{reviewerID, secondID}}
		version := data(admin, rule+" assign", http.MethodPatch, key+"/versions/1/env", record{
			"revision": 0, "nodes": record{"team": both, "audit": both, "final": both},
		}, 200)
		version = data(admin, rule+" enable", http.MethodPost, key+"/versions/1/enable", record{"revision": version["revision"]}, 200)
		form := data(creator, rule+" form", http.MethodGet, key+"/startForm", nil, 200)
		start := record{"requestId": key + "-start", "versionId": version["id"], "revision": form["revision"], "submit": true, "values": record{"purpose": rule}}
		if rule == "beforeFirstAction" {
			if _, err := db.ExecContext(t.Context(), `UPDATE "user" SET disabled_at=now() WHERE id IN ($1,$2)`, reviewerID, secondID); err != nil {
				t.Fatal(err)
			}
			problem := mutationObject(t, call(creator, "empty review team", http.MethodPost, key+"/documents", start, 400), "error")
			assert("no active reviewer", problem["reason"], "NO_ASSIGNEE")
			assert("localized empty team", problem["metadata"], record{"nodeKey": "team", "nodeName": "node.team", "stepName": "Travel team"})
			capture("no active reviewer", problem, "status", "reason", "message", "metadata")
			var created int
			if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM approval_flow_documents WHERE approval_key=$1`, key).Scan(&created); err != nil {
				t.Fatal(err)
			}
			assert("empty team leaves no document", created, 0)
			if _, err := db.ExecContext(t.Context(), `UPDATE "user" SET disabled_at=NULL WHERE id IN ($1,$2)`, reviewerID, secondID); err != nil {
				t.Fatal(err)
			}
		}
		doc := data(creator, rule+" submit", http.MethodPost, key+"/documents", start, 201)
		path := "documents/" + mutationString(t, doc, "id")
		inspect := func(label string, blocked bool) record {
			t.Helper()
			view := data(creator, rule+label, http.MethodGet, path, nil, 200)
			want := record{"allowed": !blocked}
			if blocked {
				want["reason"] = rule
			}
			assert(rule+label, mutationObject(t, view, "actions")["withdraw"], want)
			capture(rule+label, view, "status", "actions")
			return mutationObject(t, view, "run")
		}
		inspect(" initial policy", rule == "never")
		act := func(client testApp, label, node, target, next string) {
			t.Helper()
			view := data(client, rule+label+" task", http.MethodGet, path, nil, 200)
			task := one(label, view["myTasks"])
			assert(label+" active node", task["nodeKey"], node)
			input := record{"revision": mutationObject(t, view, "run")["revision"], "requestId": key + "-" + label}
			action := "approve"
			if target != "" {
				action = "return"
				input["target"], input["comment"] = target, "Check again"
			}
			result := data(client, rule+label, http.MethodPost, "tasks/"+mutationString(t, task, "id")+"/"+action, input, 200)
			capture(rule+label+" acted", mutationObject(t, result, "task"), "status", "nodeKey", "comment")
			fresh := data(creator, rule+label+" result", http.MethodGet, path, nil, 200)
			current := mutationObject(t, fresh, "run")
			capture(rule+label+" run", current, "seq", "revision", "currentNodeKey", "status")
			if next == "" {
				assert(label+" completed", fresh["status"], "approved")
			} else {
				assert(label+" next node", current["currentNodeKey"], next)
			}
		}
		withdraw := record{"requestId": key + "-withdraw"}
		if rule != "never" {
			act(reviewer, "first", "team", "", "team")
		}
		current := inspect(" before withdrawal", rule != "beforeEnd")
		if rule == "beforeEnd" {
			for _, label := range []string{"withdraw", "repeat withdrawal"} {
				returned := data(creator, label, http.MethodPost, path+"/withdraw", withdraw, 200)
				assert(label+" status", returned["status"], "returned")
				assert(label+" cause", returned["revisionCause"], "withdraw")
				capture(label, returned, "status", "actions", "revisionCause")
			}
			continue
		}
		problem := mutationObject(t, call(creator, rule+" denied", http.MethodPost, path+"/withdraw", withdraw, 400), "error")
		assert(rule+" denial", problem["reason"], "WITHDRAW_NOT_ALLOWED")
		assert(rule+" blocker", problem["metadata"], record{"rule": rule})
		capture(rule+" denied", problem, "reason", "message", "metadata", "status")
		assert(rule+" denial did not consume revision", inspect(" after denial", true)["revision"], current["revision"])
		if rule == "never" {
			continue
		}
		act(second, "unanimous", "team", "", "audit")
		act(reviewer, "previous", "audit", "team", "team")
		act(second, "repeat-one", "team", "", "team")
		act(reviewer, "repeat-two", "team", "", "audit")
		act(reviewer, "sequence-one", "audit", "", "audit")
		act(second, "sequence-two", "audit", "", "final")
		act(second, "visited", "final", "team", "team")
		act(reviewer, "third-one", "team", "", "team")
		act(second, "third-two", "team", "", "audit")
		act(reviewer, "last-one", "audit", "", "audit")
		act(second, "last-two", "audit", "", "final")
		act(reviewer, "any", "final", "", "")
		var pending int
		if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM approval_flow_tasks WHERE run_id=$1 AND status IN ('pending','waiting')`, current["id"]).Scan(&pending); err != nil {
			t.Fatal(err)
		}
		assert("final decision cancelled remaining seats", pending, 0)
	}
	return snapshot
}
