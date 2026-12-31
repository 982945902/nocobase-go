package tsroutes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/queue"
	"nocobase.local/server/internal/script"
)

func TestOriginalQueuePlugin(t *testing.T) {
	const source = "../../../../examples/app-plugin-queue-example/server/index.ts"
	const base = "/api/queueExample/"
	bundle := filepath.Join(t.TempDir(), "queue-example.js")
	if err := Package(source, bundle); err != nil {
		t.Fatal(err)
	}
	storage := t.TempDir()
	ctx := context.Background()
	start := func(entry string) (*queue.Service, *Prepared, *http.ServeMux) {
		t.Helper()
		service, err := queue.NewService(map[string]any{
			"default": "memory",
			"backends": map[string]any{
				"memory":     map[string]any{"adapter": "inMemory"},
				"background": map[string]any{"adapter": "inMemory", "namespace": "background"},
			},
		}, queue.Defaults{AppName: "main", StoragePath: storage})
		if err != nil {
			t.Fatal(err)
		}
		plugin, err := Prepare(ctx, Options{Entry: entry, Compiler: moe.Compiler{}, Queue: service,
			Config: map[string]any{"queueExample": map[string]any{"queue": "background"}},
			Authenticate: func(r *http.Request) error {
				if r.Header.Get("Authorization") != "Bearer example" {
					return apierror.NewHTTP(http.StatusUnauthorized, "Sign-in required.")
				}
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cleanupCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			if err := service.Shutdown(cleanupCtx); err != nil {
				t.Error(err)
			}
			if err := plugin.Shutdown(cleanupCtx); err != nil {
				t.Error(err)
			}
		})
		if err := plugin.Boot(ctx); err != nil {
			t.Fatal(err)
		}
		if err := service.Setup(ctx); err != nil {
			t.Fatal(err)
		}
		if err := plugin.Start(ctx); err != nil {
			t.Fatal(err)
		}
		if err := plugin.Ready(ctx); err != nil {
			t.Fatal(err)
		}
		api := http.NewServeMux()
		if err := plugin.Register(api, nil); err != nil {
			t.Fatal(err)
		}
		api.HandleFunc("GET /api/later-plugin", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
		return service, plugin, api
	}
	request := func(api *http.ServeMux, method, path, body string, authorized bool, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		if authorized {
			r.Header.Set("Authorization", "Bearer example")
		}
		w := httptest.NewRecorder()
		api.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, w.Code, want, w.Body)
		}
		return w.Body.String()
	}
	type delivery struct {
		Handler, Channel string
	}
	status := func(api *http.ServeMux) []delivery {
		t.Helper()
		var result struct {
			Data struct {
				ConfigKey  string
				Deliveries []delivery
			}
		}
		if err := json.Unmarshal([]byte(request(api, "GET", base+"status", "", true, 200)), &result); err != nil {
			t.Fatal(err)
		}
		if result.Data.ConfigKey != "background" {
			t.Fatalf("unexpected queue backend selection: %q", result.Data.ConfigKey)
		}
		return result.Data.Deliveries
	}
	awaitDeliveries := func(api *http.ServeMux, count int) []delivery {
		t.Helper()
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if deliveries := status(api); len(deliveries) >= count {
				return deliveries
			}
		}
		t.Fatalf("expected %d deliveries, got %+v", count, status(api))
		return nil
	}

	service, plugin, api := start(source)
	operation := string(plugin.OpenAPI().Paths[base+"greet"]["post"])
	if !strings.Contains(operation, `"requestBody"`) || !strings.Contains(operation, `#/components/responses/BadRequest`) {
		t.Fatalf("greeting validation missing from OpenAPI: %s", operation)
	}
	if selections := service.Describe().Selections; len(selections) != 1 || selections[0].Backend != "background" {
		t.Fatalf("the real queue did not select the configured backend: %+v", selections)
	}
	request(api, "POST", base+"greet", `{"delay":"soon"}`, false, 401)
	request(api, "POST", base+"digests", "", false, 401)
	request(api, "GET", base+"status", "", false, 401)
	request(api, "GET", "/api/later-plugin", "", false, 204)
	if body := request(api, "POST", base+"greet", `{"delay":"soon"}`, true, 400); !strings.Contains(body, `"reason":"INVALID_INPUT"`) || !strings.Contains(body, `"field":"delay"`) {
		t.Fatalf("expected a delay violation, got %s", body)
	}
	request(api, "POST", base+"greet", `{"delay":600001}`, true, 400)
	request(api, "POST", base+"greet", `{"delay":5,"extra":true}`, true, 400)
	request(api, "POST", base+"greet", `{`, true, 400)
	request(api, "POST", base+"greet", "", true, 202)
	greetings := awaitDeliveries(api, 2)
	if len(greetings) != 2 || greetings[0].Handler == greetings[1].Handler || greetings[0].Channel != "greeting" || greetings[1].Channel != "greeting" {
		t.Fatalf("unexpected greeting deliveries: %+v", greetings)
	}
	started := time.Now()
	request(api, "POST", base+"greet", `{"delay":200}`, true, 202)
	if time.Since(started) < 150*time.Millisecond && len(status(api)) != 2 {
		t.Fatal("delayed greeting was received immediately")
	}
	awaitDeliveries(api, 4)
	if time.Since(started) < 180*time.Millisecond {
		t.Fatal("queue did not honor the greeting delay")
	}
	first := request(api, "POST", base+"digests", "", true, 202)
	if second := request(api, "POST", base+"digests", "", true, 202); first != second || !strings.Contains(first, "-morning") || !strings.Contains(first, "-evening") {
		t.Fatalf("unexpected digest receipts: %s and %s", first, second)
	}
 	digests := awaitDeliveries(api, 6)
 	if len(digests) != 6 {
 		t.Fatalf("duplicate deliveries: %+v", digests)
 	}
 	for _, job := range digests[:2] {
		if job != (delivery{"audit", "digest"}) {
			t.Fatalf("unexpected handler for digest: %+v", job)
		}
	}

	// Stop the plugin while the queue remains available. A native publication
	// after provider shutdown must stay pending until the packaged plugin boots.
	closeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := plugin.Shutdown(closeCtx); err != nil {
		t.Fatal(err)
	}
	producer, err := service.Producer("queue-example", "background")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := producer.Publish(closeCtx, "greeting", map[string]any{"message": "pending"}); err != nil {
		t.Fatal(err)
	}
	if err := service.Shutdown(closeCtx); err != nil {
		t.Fatal(err)
	}
	_, _, reopened := start(bundle)
	if deliveries := awaitDeliveries(reopened, 2); len(deliveries) != 2 || deliveries[0].Handler == deliveries[1].Handler {
		t.Fatalf("unexpected deliveries after restart: %+v", deliveries)
	}
 	request(reopened, "POST", base+"digests", "", true, 202)
}

func TestQueuePluginShutdownDuringCanceledDelivery(t *testing.T) {
	entry := writeRouteFixture(t, `
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { queueServiceToken } from '@nocobase/app-server/queue';
import { ServiceProvider } from '@nocobase/service-provider';
class Worker extends ServiceProvider {
  name = 'worker';
  boot() {
    const queue = this.app.container.resolve(queueServiceToken);
    this.unregister = queue.consumer('work').consume(async (channel, message) => {
      try {
        await queue.producer('observer').publish('entered', message);
      } finally {
        while (true) {}
      }
    });
  }
  async shutdown() { await this.unregister(); }
}
export default defineServerPlugin({ packageName: '@test/queue-cancellation', baseDir: import.meta.dirname,
  serviceProviders: [Worker],
});`)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	service, err := queue.NewService(nil, queue.Defaults{AppName: "cancel", StoragePath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := service.Shutdown(cleanup); err != nil {
			t.Error(err)
		}
	})
	plugin, err := Prepare(ctx, Options{Entry: entry, Compiler: moe.Compiler{}, Queue: service})
	if err != nil {
		t.Fatal(err)
	}
	if err := plugin.Boot(ctx); err != nil {
		t.Fatal(err)
	}
	observer, err := service.Consumer("observer")
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{}, 1)
	if _, err := observer.Consume(func(context.Context, string, any) error {
 		select {
 		case entered <- struct{}{}:
 		default:
 		}
 		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := service.Setup(ctx); err != nil {
		t.Fatal(err)
	}
	producer, err := service.Producer("work")
	if err != nil {
		t.Fatal(err)
	}
	manager, err := service.Manager("work")
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := producer.Publish(ctx, "test", "started")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("the original plugin callback did not enter the VM")
	}
	closed := make(chan error, 1)
	go func() { closed <- plugin.Shutdown(ctx) }()
	if !manager.CancelJob(receipt.JobID, nil) {
		t.Fatal("running job was no longer available to cancel")
	}
	select {
	case err := <-closed:
		if !errors.Is(err, script.ErrClosed) {
			t.Fatalf("expected the interrupted VM to close, got %v", err)
		}
	case <-ctx.Done():
		t.Fatal("plugin shutdown did not join the canceled delivery")
	}
}
