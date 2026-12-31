package serverplugins

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/foundation"
	"nocobase.local/server/internal/jobs"
	"nocobase.local/server/internal/tsroutes"
)

func TestHeartbeatLifecycle(t *testing.T) {
	const owner = "@nocobase/app-plugin-service-provider-example"
	src, err := filepath.Abs("../../../../examples/app-plugin-service-provider-example")
	if err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	dir := t.TempDir()
	dest := filepath.Join(workspace, "node_modules", owner)
	if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(src, dest); err != nil {
		t.Fatal(err)
	}
	for file, body := range map[string]string{foundation.CatalogFilename: `{"plugins":[{"packageName":"` + owner + `","server":true}]}`, "openapi.json": `{"paths":{}}`} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := Package(t.Context(), workspace, dir); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Join(dir, "absent"))
	runtime := Runtime{Dir: dir, AppName: "demo", Base: "/suite/demo", Principal: func(*http.Request) (string, error) { t.Fatal("public probe attempted to authenticate"); return "", nil }}
	mux := http.NewServeMux()
	if err := runtime.Register(t.Context(), mux, http.NewServeMux()); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := runtime.Shutdown(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	if err := runtime.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	check := func(want string) time.Time {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/serviceProviderExample/status", nil))
		var value struct {
			Data struct {
				Status, Service string
				StartedAt       time.Time
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &value); err != nil || w.Code != 200 || value.Data.Service != owner || value.Data.Status != want || value.Data.StartedAt.IsZero() {
			t.Fatalf("%s: %d %s (%v)", want, w.Code, w.Body, err)
		}
		return value.Data.StartedAt
	}
	started := check("running")
	if err := runtime.Ready(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !check("ready").Equal(started) {
		t.Fatal("service restarted between lifecycle phases")
	}
	if !check("ready").Equal(started) {
		t.Fatal("service recreated on request")
	}
}

func TestJobExecutorsFollowStartupPhases(t *testing.T) {
	const routeScope, bootScope, nativeScope = "@test/app-plugin-routes", "@test/app-plugin-boot", "@test/native"
	dir := t.TempDir()
	catalog := fmt.Sprintf(`{"plugins":[{"packageName":%q,"server":true},{"packageName":%q,"server":true}]}`, routeScope, bootScope)
	if err := os.WriteFile(filepath.Join(dir, foundation.CatalogFilename), []byte(catalog), 0600); err != nil {
		t.Fatal(err)
	}
	dependencies, err := filepath.Abs("../../../../examples/app-plugin-routes-example/node_modules")
	if err != nil {
		t.Fatal(err)
	}
	sources := t.TempDir()
	if err := os.Symlink(dependencies, filepath.Join(sources, "node_modules")); err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []struct{ scope, hook, routes string }{
		{routeScope, "", `routes: [defineApiRoutes(async app => {
  resolve(app);
  if (app.appName === 'fail') throw new Error('route construction failed');
  return new Hono();
})],`},
		{bootScope, "boot() { resolve(this.app); }", ""},
	} {
		code := fmt.Sprintf(`
import { Hono } from 'hono';
import { jobExecutorServiceToken } from '@nocobase/app-server/jobs';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineApiRoutes } from '@nocobase/app-server/router';
import { ServiceProvider } from '@nocobase/service-provider';
const scope = %q;
let executor;
function resolve(app) { executor = app.container.resolve(jobExecutorServiceToken).getJobExecutor(scope); }
class Provider extends ServiceProvider {
  name = scope;
  %s
  async start() { await executor.setup(); }
  shutdown() { console.info('stopped ' + scope); }
}
export default defineServerPlugin({ packageName: scope, baseDir: import.meta.dirname, serviceProviders: [Provider], %s });`, fixture.scope, fixture.hook, fixture.routes)
		entry := filepath.Join(sources, filepath.Base(fixture.scope)+".ts")
		if err := os.WriteFile(entry, []byte(code), 0600); err != nil {
			t.Fatal(err)
		}
		bundle := filepath.Join(dir, "runtime", "plugins", fixture.scope, "routes.js")
		if err := os.MkdirAll(filepath.Dir(bundle), 0700); err != nil {
			t.Fatal(err)
		}
		if err := tsroutes.Package(entry, bundle); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", filepath.Join(dir, "absent"))
	for _, appName := range []string{"healthy", "fail"} {
		t.Run(appName, func(t *testing.T) {
			ctx := t.Context()
			queues, err := jobs.NewService(config.Config{App: config.App{Name: appName}, Paths: config.Paths{Storage: t.TempDir()}})
			if err != nil {
				t.Fatal(err)
			}
			defer queues.Shutdown()
			var logs strings.Builder
			runtime := Runtime{Dir: dir, AppName: appName, Jobs: queues, Logger: slog.New(slog.NewTextHandler(&logs, nil))}
			defer runtime.Shutdown(ctx)
			var native *jobs.Executor
			err = runtime.RegisterWithNativeRoutes(ctx, http.NewServeMux(), http.NewServeMux(), func() error {
				var err error
				native, err = queues.GetJobExecutor(nativeScope)
				return err
			})
			if appName == "fail" {
				if err == nil || !strings.Contains(err.Error(), "route construction failed") {
					t.Fatalf("register failing routes: %v", err)
				}
				for _, scope := range []string{bootScope, routeScope} {
					if !strings.Contains(logs.String(), "stopped "+scope) {
						t.Fatalf("provider %s did not shut down", scope)
					}
				}
				if descriptions := queues.DescribeQueues(); len(descriptions) != 0 {
					t.Fatalf("failed startup left active queues: %v", descriptions)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := native.Setup(); err != nil {
				t.Fatal(err)
			}
			if err := runtime.Start(ctx); err != nil {
				t.Fatal(err)
			}
			var scopes []string
			for _, queue := range queues.DescribeQueues() {
				scopes = append(scopes, queue.Scope)
			}
			if want := []string{bootScope, nativeScope, routeScope}; !slices.Equal(scopes, want) {
				t.Fatalf("queue scopes = %v, want %v", scopes, want)
			}
		})
	}
}
