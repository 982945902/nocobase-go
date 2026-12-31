package tsroutes

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/concurrency"
	"nocobase.local/server/internal/moe"
)

func TestPostgresConcurrencyProviders(t *testing.T) {
	ctx := t.Context()
	db, _ := providerPostgres(t)
	binding := &ConcurrencyBinding{Backends: concurrency.NativeImplementations(db, concurrency.Options{})}
	backends := map[string]any{
		"local":       map[string]any{"adapter": "mutex"},
		"duplicate":   map[string]any{"adapter": "mutex"},
		"pg":          map[string]any{"adapter": "postgres"},
		"unavailable": map[string]any{"adapter": "other", "connection": map[string]any{"password": "never-pass"}},
	}
	settings := map[string]any{"default": "local", "backends": backends}
	opts := Options{Compiler: moe.Compiler{}, AppName: "fixture", Concurrency: binding, LockAdapters: []string{"postgres"}, Config: ConcurrencyConfig(nil, settings)}
	if b, err := json.Marshal(opts.Config); err != nil || strings.Contains(string(b), "never-pass") {
		t.Fatal("database connection in script configuration")
	}
	opts.Entry = filepath.Join(t.TempDir(), "provider.js")
	if err := Package("../../../../plugins/app-plugin-concurrency/server/index.ts", opts.Entry); err != nil {
		t.Fatal(err)
	}
	provider, err := Prepare(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	startServiceRoutes(t, provider)
	const source = `import stock, { concurrencyServiceToken, encodeResourceKey, validateConcurrencyConfig, ConcurrencyServiceProvider } from '@nocobase/app-plugin-concurrency/server';
 import { defineServerPlugin } from '@nocobase/app-server/plugins';
 import { createServiceToken, ServiceProvider } from '@nocobase/service-provider';
 export const testToken=createServiceToken('fixture');
 class Consumer extends ServiceProvider {
   name='locks';
   register(){this.app.container.instance(testToken,this)}
   async check(op, key) {
     const service=this.app.container.resolve(concurrencyServiceToken);
     if(op==='describe')return service.describe();
     if(op==='key')return encodeResourceKey('同:一',key);
     if(op==='sdk'){
       const errors=[];
       validateConcurrencyConfig({default:'bad',backends:{a:{adapter:'mutex'}}},{error:path=>errors.push(path)});
       return errors.length===1 && stock.serviceProviders.includes(ConcurrencyServiceProvider);
     }
     const m=await service.getManager(key);
     if(op==='identity')return m===await service.getManager() && m===await service.getManager(key);
     if(op==='remember'){this.original=m;return true}
     if(op==='remembered')return this.original===m && m!==await service.getManager();
     if(op==='invalid')return m.createLock('stock',{ttl:4,extra:true});
     if(op==='abortQueued'||op==='abortBefore'||op==='signal'){
       const lock=await m.createLock('stock');
       const c=new AbortController();
       if(op==='abortBefore')c.abort();
       const pending=lock.lock({signal:c.signal});
       if(op==='abortQueued'){await Promise.resolve();c.abort()}
       try {const lease=await pending; await lease.release();return op==='signal'}
       catch(e){return op!=='signal' && e.name==='ConcurrentAbortError'}
     }
     if(op==='hold'||op==='throw'||op==='interrupt'){
       const lock=await m.createLock('stock');
       await lock.lock();
       if(op==='throw')throw new Error('task failed');
       if(op==='interrupt')while(true){}
       console.info('holding');
       return 'held';
     }
     const e=await m.createSynchronous('stock');
     if(op==='callback')return e.run(()=>{throw new Error('callback failed')});
     if(op==='abort')return e.run(()=>true,{signal:{aborted:true}});
     return (await e.tryRun(()=>true,op==='timeout'?10:0)).acquired;
   }
 }
 export default defineServerPlugin({packageName:'@test/app-plugin-locks',baseDir:import.meta.dirname,serviceProviders:[Consumer]});`
	opts.Entry = writeRouteFixtureWithModules(t, "../../../../templates/app-template-default/node_modules", source)
	opts.Config = nil
	opts.LockAdapters = nil
	holding, release := make(chan struct{}, 1), make(chan struct{})
	opts.Logger = slog.New(providerTestLog{Handler: slog.NewTextHandler(io.Discard, nil), handle: func(ctx context.Context, msg string) {
		if msg == "holding" {
			holding <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	}})
	consumer := func() *Prepared {
		p, err := Prepare(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		startServiceRoutes(t, p)
		return p
	}
	first, second := consumer(), consumer()
	check := func(want, op string, key ...string) {
		t.Helper()
		args := []any{op}
		if len(key) > 0 {
			args = append(args, key[0])
		}
		raw, e := second.CallService(ctx, nil, "testToken", "check", args...)
		if e != nil || string(raw) != want {
			t.Fatalf("%s %v got %s, %v", op, key, raw, e)
		}
	}
	reject := func(op, key string) {
		t.Helper()
		if _, e := second.CallService(ctx, nil, "testToken", "check", op, key); e == nil {
			t.Fatal("unexpected success", op, key)
		}
	}
	check("true", "sdk")
	for _, key := range []string{"a:b", "汉字/ 空格", "?𠮷\n\""} {
		check(strconv.Quote(concurrency.EncodeResourceKey("同:一", key)), "key", key)
	}
	check("true", "identity", "local")
	reject("invalid", "local")
	reject("try", "duplicate")
	reject("try", "unavailable")
	reject("try", "default")
	for _, key := range []string{"local", "pg"} {
		done := make(chan error, 1)
		go func() { _, e := first.CallService(ctx, nil, "testToken", "check", "hold", key); done <- e }()
		select {
		case <-holding:
		case e := <-done:
			t.Fatal("did not obtain lock", e)
		case <-time.After(3 * time.Second):
			t.Fatal("lock wait expired")
		}
		check("false", "try", key)
		check("false", "timeout", key)
		if key == "local" {
			check("true", "try", "pg")
		} else {
			check("true", "try", "local")
			var rows int
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM __nocobase_concurrency_leases`).Scan(&rows); err != nil || rows != 1 {
				t.Fatal("expected one active database lease", rows, err)
			}
		}
		check("true", "abortQueued", key)
		release <- struct{}{}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		check("true", "try", key)
		check("true", "abortBefore", key)
		check("true", "signal", key)
		for _, op := range []string{"throw", "callback", "abort", "interrupt"} {
			reject(op, key)
			check("true", "try", key)
		}
	}
	check("true", "remember", "local")
	settings["default"] = "pg"
	pg := backends["pg"].(map[string]any)
	pg["connection"] = map[string]any{}
	if _, err := provider.CallService(ctx, nil, "concurrencyServiceToken", "selectDefault", settings); err == nil {
		t.Fatal("allowed a separate PostgreSQL connection")
	}
	delete(pg, "connection")
	if _, err := provider.CallService(ctx, nil, "concurrencyServiceToken", "selectDefault", settings); err != nil {
		t.Fatal(err)
	}
	raw, err := first.CallService(ctx, nil, "testToken", "check", "describe")
	var d concurrency.Description
	if err != nil || json.Unmarshal(raw, &d) != nil || d.Default != "pg" || d.Sharing != "shared" {
		t.Fatal("live default selection failed", err)
	}
	check("true", "identity", "pg")
	check("true", "remembered", "local")
	check("true", "try")
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM __nocobase_concurrency_leases`).Scan(&count); err != nil || count != 0 {
		t.Fatal("leaked database leases", count, err)
	}
}
