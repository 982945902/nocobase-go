package tsroutes

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/jobs"
	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/scheduler"
	"nocobase.local/server/internal/stockpg"
)

func TestPackagedServiceProviderExample(t *testing.T) {
	entry := "../../../../examples/app-plugin-service-provider-example/server/index.ts"
	bundle := filepath.Join(t.TempDir(), "plugin.js")
	if err := Package(entry, bundle); err != nil {
		t.Fatal(err)
	}
	var starts []string
	for _, source := range []string{entry, bundle} {
		plugin, err := Prepare(context.Background(), Options{Entry: source, Compiler: moe.Compiler{}})
		if err != nil {
			t.Fatal(err)
		}
		if plugin.Owner() != "@nocobase/app-plugin-service-provider-example" || !plugin.Stateful() || len(plugin.Routes()) != 0 {
			t.Fatalf("unexpected service declaration for %s", source)
		}
		api := startServiceRoutes(t, plugin)
		operation := string(plugin.OpenAPI().Paths["/api/serviceProviderExample/status"]["get"])
		if !declaresPublicAccess(json.RawMessage(operation)) || !strings.Contains(operation, `"operationId":"serviceProviderExampleGetStatus"`) {
			t.Fatalf("unexpected public service operation: %s", operation)
		}
		probe := func() string {
			response := httptest.NewRecorder()
			api.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/serviceProviderExample/status", nil))
			var result struct {
				Data struct {
					Service   string `json:"service"`
					Status    string `json:"status"`
					StartedAt string `json:"startedAt"`
				} `json:"data"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || response.Code != http.StatusOK || result.Data.Service != plugin.Owner() || result.Data.Status != "ready" {
				t.Fatalf("unexpected service response: %d %s", response.Code, response.Body)
			}
			if _, err := time.Parse(time.RFC3339Nano, result.Data.StartedAt); err != nil {
				t.Fatalf("invalid start timestamp: %v", err)
			}
			return result.Data.StartedAt
		}
		started := probe()
		time.Sleep(2 * time.Millisecond)
		if second := probe(); second != started {
			t.Fatalf("service start timestamp changed from %s to %s", started, second)
		}
		starts = append(starts, started)
	}
	if starts[0] == starts[1] {
		t.Fatalf("both application scopes reported the same start: %s", starts[0])
	}
}

func TestProviderLogsCaughtErrors(t *testing.T) {
	entry := writeRouteFixture(t, `
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { ServiceProvider } from '@nocobase/service-provider';
class Provider extends ServiceProvider {
  name = 'notice';
  async ready() {
    await Promise.reject(new Error('topic closed')).catch(err => console.error('Cannot publish', err, { token: 'private-value' }));
  }
}
export default defineServerPlugin({ packageName: '@test/logging', baseDir: import.meta.dirname, serviceProviders: [Provider] });`)
	var buf strings.Builder
	plugin, err := Prepare(t.Context(), Options{Entry: entry, Compiler: moe.Compiler{}, Logger: slog.New(slog.NewTextHandler(&buf, nil))})
	if err != nil {
		t.Fatal(err)
	}
	startServiceRoutes(t, plugin)
	if text := buf.String(); !strings.Contains(text, "level=ERROR") || !strings.Contains(text, "Cannot publish topic closed") || strings.Contains(text, "private-value") {
		t.Fatal("missing provider diagnostic or leaked object data")
	}
}

func TestServiceProvidersShareScopeWithTheirRouteFactories(t *testing.T) {
	entry := writeRouteFixture(t, `
import { Hono } from 'hono';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineApiRoutes, describeRoute } from '@nocobase/app-server/router';
import { ServiceProvider, createServiceToken } from '@nocobase/service-provider';
const seed = createServiceToken('seed');
const counter = createServiceToken('counter');
class Consumer extends ServiceProvider {
  name = 'consumer';
  register() {
    this.app.container.singleton(counter, r => ({ ...r.resolve(seed), count: 0 }));
  }
  async boot() {
    (await Promise.resolve(this.app.container.resolve(counter))).count++;
  }
  async start() { this.app.container.resolve(counter).count *= 2; }
  async ready() { this.app.container.resolve(counter).count += 3; }
}
class Seed extends ServiceProvider {
  name = 'seed';
  register() {
    this.app.container.instance(seed, { app: this.app.appName, base: this.app.publicBasePath });
  }
}
export default defineServerPlugin({ packageName: '@test/scope', baseDir: import.meta.dirname,
  serviceProviders: [Consumer, Seed],
  routes: [defineApiRoutes(app => {
    const service = app.container.resolve(counter);
    if (service.count !== 1) throw new Error('route factory must run after boot and before start');
    const router = new Hono();
    router.get('/scope', describeRoute({ security: [] }), ctx => {
      service.count++;
      return ctx.json(service);
    });
    return router;
  })],
});`)
	makeApp := func(name string) (*Prepared, *http.ServeMux) {
		plugin, err := Prepare(context.Background(), Options{Entry: entry, AppName: name, PublicBasePath: "/" + name, Compiler: moe.Compiler{}})
		if err != nil {
			t.Fatal(err)
		}
		return plugin, startServiceRoutes(t, plugin)
	}
	firstPlugin, first := makeApp("first")
	_, second := makeApp("second")
	probe := func(api *http.ServeMux, want string) {
		t.Helper()
		response := httptest.NewRecorder()
		api.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/scope", nil))
		if response.Code != http.StatusOK || response.Body.String() != want {
			t.Fatalf("unexpected scoped service response: %d %s", response.Code, response.Body)
		}
	}
	probe(first, `{"app":"first","base":"/first","count":6}`)
	probe(second, `{"app":"second","base":"/second","count":6}`)
	probe(first, `{"app":"first","base":"/first","count":7}`)
	if err := firstPlugin.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	probe(second, `{"app":"second","base":"/second","count":7}`)
	response := httptest.NewRecorder()
	first.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/scope", nil))
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("closed service route returned %d %s", response.Code, response.Body)
	}
}

func TestServiceProviderStartupFailureShutsDownInReverseOrder(t *testing.T) {
	for _, phase := range []string{"register", "boot", "start", "ready"} {
		t.Run(phase, func(t *testing.T) {
			entry := writeRouteFixture(t, `
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { ServiceProvider } from '@nocobase/service-provider';
let closed = false;
class First extends ServiceProvider {
  name = 'first';
  async shutdown() {
    if (closed) throw new Error('first shut down after second');
    throw new Error('shutdown order is wrong');
  }
}
class Second extends ServiceProvider {
  name = 'second';
  `+phase+`() { throw new Error('startup failed'); }
  async shutdown() { closed = true; }
}
export default defineServerPlugin({ packageName: '@test/failure', baseDir: import.meta.dirname,
  serviceProviders: [First, Second],
});`)
			ctx := context.Background()
			plugin, err := Prepare(ctx, Options{Entry: entry, Compiler: moe.Compiler{}})
			if err != nil {
				t.Fatal(err)
			}
			if err = plugin.Boot(ctx); err == nil {
				if err = plugin.Start(ctx); err == nil {
					err = plugin.Ready(ctx)
				}
			}
			if err == nil || !strings.Contains(err.Error(), "startup failed") || !strings.Contains(err.Error(), "first shut down after second") {
				t.Fatalf("startup should report both startup and reverse-order shutdown errors: %v", err)
			}
			if err := plugin.Shutdown(ctx); err != nil {
				t.Fatalf("provider cleanup did not release the instance: %v", err)
			}
		})
	}
}

func TestServiceRouteValidationFailureShutsDownProviders(t *testing.T) {
	entry := writeRouteFixture(t, `
import { Hono } from 'hono';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineApiRoutes, describeRoute } from '@nocobase/app-server/router';
import { ServiceProvider } from '@nocobase/service-provider';
class Provider extends ServiceProvider {
  name = 'provider';
  async shutdown() { throw new Error('provider cleanup ran'); }
}
export default defineServerPlugin({ packageName: '@test/route-failure', baseDir: import.meta.dirname,
  serviceProviders: [Provider],
  routes: [defineApiRoutes(() => {
    const router = new Hono();
    router.get('/unapproved', describeRoute({ security: null }), ctx => ctx.text('unapproved'));
    return router;
  })],
});`)
	ctx := context.Background()
	plugin, err := Prepare(ctx, Options{Entry: entry, Compiler: moe.Compiler{}})
	if err != nil {
		t.Fatal(err)
	}
	err = plugin.Boot(ctx)
	if err == nil || !strings.Contains(err.Error(), "requires an explicit empty OpenAPI security array") || !strings.Contains(err.Error(), "provider cleanup ran") {
		t.Fatalf("route validation should trigger provider cleanup: %v", err)
	}
	if len(plugin.Routes()) != 0 {
		t.Fatal("routes from a failed boot were exposed")
	}
}

func TestProviderCancellationAndRecovery(t *testing.T) {
	entry := writeRouteFixture(t, `
import { Hono } from 'hono';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineApiRoutes, describeRoute } from '@nocobase/app-server/router';
import { ServiceProvider } from '@nocobase/service-provider';
let attempts = 0;
let ready = false;
class Provider extends ServiceProvider {
  name = 'provider';
  boot() { console.info('boot'); }
  ready() { ready = true; }
}
export default defineServerPlugin({ packageName: '@test/recovery', baseDir: import.meta.dirname,
  serviceProviders: [Provider], routes: [defineApiRoutes(() => {
    const router = new Hono();
    router.get('/state', describeRoute({ security: [] }), ctx => ctx.json({ ready, attempts }));
    router.get('/cancel', describeRoute({ security: [] }), ctx => {
      attempts++;
      console.info('wait for cancellation');
      return ctx.json({ attempts });
    });
    router.get('/poison', describeRoute({ security: [] }), ctx => {
      console.info('started poisoned request');
      for (;;) {}
    });
    return router;
  })],
});`)
	var boots, sideEffects atomic.Int32
	entered, rebuilding, release := make(chan struct{}, 2), make(chan struct{}), make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	log := providerTestLog{Handler: slog.NewTextHandler(io.Discard, nil), handle: func(ctx context.Context, msg string) {
		switch msg {
		case "boot":
			if boots.Add(1) == 2 {
				close(rebuilding)
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
		case "wait for cancellation":
			entered <- struct{}{}
			<-ctx.Done()
		case "started poisoned request":
			sideEffects.Add(1)
		}
	}}
	plugin, err := Prepare(t.Context(), Options{Entry: entry, Compiler: moe.Compiler{}, Logger: slog.New(log)})
	if err != nil {
		t.Fatal(err)
	}
	api := startServiceRoutes(t, plugin)
	request := func(ctx context.Context, route string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		api.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/"+route, nil).WithContext(ctx))
		return response
	}
	ctx, cancel := context.WithCancel(t.Context())
	canceled := make(chan *httptest.ResponseRecorder, 1)
	go func() { canceled <- request(ctx, "cancel") }()
	select {
	case <-entered:
		cancel()
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("request did not enter host call")
	}
	if response := <-canceled; response.Body.Len() != 0 {
		t.Fatalf("canceled request wrote a response: %d %s", response.Code, response.Body)
	}
	deadline, cancelDeadline := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancelDeadline()
	if response := request(deadline, "cancel"); response.Code != http.StatusGatewayTimeout {
		t.Fatalf("request deadline returned %d %s", response.Code, response.Body)
	}
	if response := request(t.Context(), "state"); response.Body.String() != `{"ready":true,"attempts":2}` || boots.Load() != 1 {
		t.Fatalf("caller cancellation replaced the provider: %d %s; boots=%d", response.Code, response.Body, boots.Load())
	}
	if response := request(t.Context(), "poison"); response.Code != http.StatusInternalServerError {
		t.Fatalf("hard VM limit returned %d %s", response.Code, response.Body)
	}
	select {
	case <-rebuilding:
	case <-time.After(2 * time.Second):
		t.Fatal("poisoned provider was not rebuilt")
	}
	waiting, cancelWaiting := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancelWaiting()
	if response := request(waiting, "state"); response.Code != http.StatusGatewayTimeout {
		t.Fatalf("request waiting for replacement returned %d %s", response.Code, response.Body)
	}
	const callers = 8
	responses := make(chan *httptest.ResponseRecorder, callers)
	for range callers {
		go func() { responses <- request(t.Context(), "state") }()
	}
	close(release)
	for range callers {
		if response := <-responses; response.Code != http.StatusOK || response.Body.String() != `{"ready":true,"attempts":0}` {
			t.Fatalf("replacement returned %d %s", response.Code, response.Body)
		}
	}
	if boots.Load() != 2 || sideEffects.Load() != 1 {
		t.Fatalf("boots=%d; poisoned request executions=%d", boots.Load(), sideEffects.Load())
	}
}

func providerPostgres(t *testing.T) (*sql.DB, string) {
	t.Helper()
	host := os.Getenv("NOCOBASE_SCHEDULER_PG_SOCKET")
	if host == "" {
		t.Skip("NOCOBASE_SCHEDULER_PG_SOCKET is not set")
	}
	ctx := t.Context()
	cfg := config.Database{Dialect: "postgres", Database: "postgres", Host: host, Port: 5432, Username: "nbparity"}
	storage := t.TempDir()
	adminManager, err := database.NewManager(cfg, storage)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminManager.Close() })
	admin, err := adminManager.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	name := "provider_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.ExecContext(ctx, `CREATE DATABASE `+name+` TEMPLATE template0`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(cleanup, `DROP DATABASE `+name); err != nil {
			t.Error(err)
		}
	})
	cfg.Database = name
	manager, err := database.NewManager(cfg, storage)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	db, err := manager.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	return db, storage
}

func TestPostgresProviderRecoversScheduledWork(t *testing.T) {
	ctx := t.Context()
	db, storage := providerPostgres(t)
	if _, err := stockpg.Install(ctx, db); err != nil {
		t.Fatal(err)
	}
	var appConfig config.Config
	appConfig.App.Name = "provider-recovery-test"
	appConfig.Paths.Storage = storage
	nativeJobs, err := jobs.NewService(appConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := nativeJobs.Shutdown(); err != nil {
			t.Error(err)
		}
	})
	service, err := scheduler.New(db, config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(service.Close)

	entry := writeRouteFixture(t, `
import { Hono } from 'hono';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineApiRoutes, describeRoute } from '@nocobase/app-server/router';
import { jobExecutorServiceToken } from '@nocobase/app-server/jobs';
import { Job } from '@nocobase/jobs';
import { ServiceProvider } from '@nocobase/service-provider';
const scope = '@test/schedule-recovery';
class StartupJob extends Job {
  static jobName = 'startup';
  async execute() { console.info('startup job'); }
}
class Provider extends ServiceProvider {
  name = 'provider';
  async start() {
    const jobs = this.app.container.resolve(jobExecutorServiceToken);
    this.executor = jobs.getJobExecutor(scope);
    this.executor.registerJob(StartupJob);
    await this.executor.setup();
    await this.executor.addJob(new StartupJob({}));
    this.schedule = jobs.getScheduleExecutor(scope);
    await this.schedule.addJob({ name: 'tick', options: { every: 100 }, execute: async () => console.info('tick') });
    await this.schedule.setup();
  }
  async shutdown() {
    await this.executor?.shutdown();
    await this.schedule?.shutdown();
  }
}
export default defineServerPlugin({ packageName: '@test/schedule-recovery', baseDir: import.meta.dirname,
  serviceProviders: [Provider], routes: [defineApiRoutes(() => {
    const router = new Hono();
    router.get('/state', describeRoute({ security: [] }), ctx => ctx.json({ ok: true }));
    router.get('/poison', describeRoute({ security: [] }), () => { for (;;) {} });
    return router;
  })],
});`)
	ticks := make(chan struct{}, 1)
	startupFinished := make(chan struct{})
	var startupJobs atomic.Int32
	log := providerTestLog{Handler: slog.NewTextHandler(io.Discard, nil), handle: func(_ context.Context, msg string) {
		if msg == "startup job" && startupJobs.Add(1) == 1 {
			close(startupFinished)
		}
		if msg == "tick" {
			select {
			case ticks <- struct{}{}:
			default:
			}
		}
	}}
	plugin, err := Prepare(ctx, Options{Entry: entry, Compiler: moe.Compiler{}, Scheduler: service, Jobs: nativeJobs, Logger: slog.New(log)})
	if err != nil {
		t.Fatal(err)
	}
	api := startServiceRoutes(t, plugin)
	if err := service.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitTick := func() {
		t.Helper()
		select {
		case <-ticks:
		case <-time.After(3 * time.Second):
			t.Fatal("scheduled callback did not run")
		}
	}
	waitTick()
	select {
	case <-startupFinished:
	case <-time.After(3 * time.Second):
		t.Fatal("initial startup job did not run")
	}
	const scope = "@test/schedule-recovery"
	oldExecutor, err := nativeJobs.GetJobExecutor(scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.PutRule(ctx, scheduler.Job{Scope: scope, Name: "tick", Internal: true, Every: 250 * time.Millisecond, PersistOnly: true}, false); err != nil {
		t.Fatal(err)
	}
	request := func(route string, status int) {
		t.Helper()
		response := httptest.NewRecorder()
		api.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/"+route, nil))
		if response.Code != status {
			t.Fatalf("%s returned %d %s", route, response.Code, response.Body)
		}
	}
	request("poison", http.StatusInternalServerError)
	request("state", http.StatusOK)
	newExecutor, err := nativeJobs.GetJobExecutor(scope)
	if err != nil || oldExecutor == newExecutor {
		t.Fatalf("native executor did not reopen: %v", err)
	}
	select {
	case <-ticks:
	default:
	}
	waitTick()
	rules, err := service.ListRules(ctx, scope)
	if err != nil || len(rules) != 1 || rules[0].Every != 250*time.Millisecond {
		t.Fatalf("replacement changed the durable schedule: %+v, %v", rules, err)
	}
	if startupJobs.Load() != 1 {
		t.Fatalf("replacement executed a startup job again: %d total", startupJobs.Load())
	}
}

type providerTestLog struct {
	slog.Handler
	handle func(context.Context, string)
}

func (l providerTestLog) Handle(ctx context.Context, record slog.Record) error {
	l.handle(ctx, record.Message)
	return nil
}

func startServiceRoutes(t *testing.T, plugin *Prepared) *http.ServeMux {
	t.Helper()
	ctx := context.Background()
	t.Cleanup(func() {
		if err := plugin.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	if err := plugin.Boot(ctx); err != nil {
		t.Fatal(err)
	}
	api := http.NewServeMux()
	if err := plugin.Register(api, nil); err != nil {
		t.Fatal(err)
	}
	if err := plugin.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := plugin.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	return api
}
