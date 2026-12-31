package serverplugins

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"nocobase.local/server/internal/queue"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/foundation"
	"nocobase.local/server/internal/migration"
)

func TestDatabaseAndSkillsPlugins(t *testing.T) {
	workspace, dir := t.TempDir(), t.TempDir()
	var plugins []map[string]any
	for _, kind := range []string{"skills", "database", "queue"} {
		folder := "app-plugin-" + kind + "-example"
		name := "@nocobase/" + folder
		src, err := filepath.Abs(filepath.Join("../../../../examples", folder))
		if err != nil {
			t.Fatal(err)
		}
		dest := filepath.Join(workspace, "node_modules", name)
		if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(src, dest); err != nil {
			t.Fatal(err)
		}
		plugins = append(plugins, map[string]any{"packageName": name, "server": true})
	}
	manifest, err := json.Marshal(map[string]any{"plugins": plugins})
	if err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string][]byte{foundation.CatalogFilename: manifest, "openapi.json": []byte(`{"paths":{},"components":{"schemas":{"Counter":{"maximum":9223372036854775807}}}}`)} {
		if err := os.WriteFile(filepath.Join(dir, path), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	if err := Package(ctx, workspace, dir); err != nil {
		t.Fatal(err)
	}
	document, err := os.ReadFile(filepath.Join(dir, "openapi.json"))
	if err != nil || !strings.Contains(string(document), `"maximum":9223372036854775807`) {
		t.Fatal("plugin staging lost the existing counter limit", err)
	}
	t.Setenv("PATH", filepath.Join(dir, "absent"))
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "plugin.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for range 2 {
		tasks, err := Tasks(dir, db)
		if err != nil {
			t.Fatal(err)
		}
		runner, err := migration.New(db, tasks)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := runner.Latest(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := runner.Seed(ctx, migration.SeedOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM app_plugin_database_example_messages WHERE message = ?`, "Welcome from @nocobase/app-plugin-database-example").Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
	active := false
	q, err := queue.NewService(map[string]any{"default": "main", "backends": map[string]any{
		"main": map[string]any{"adapter": "inMemory"}, "secondary": map[string]any{"adapter": "inMemory", "namespace": "secondary"},
	}}, queue.Defaults{AppName: "demo", StoragePath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	runtime := Runtime{Dir: dir, AppName: "demo", Queue: q, QueueBackend: "secondary", Principal: func(*http.Request) (string, error) {
		if !active {
			return "", apierror.New(apierror.Options{Status: apierror.Unauthenticated})
		}
		return "demo:fixture", nil
	}}
	mux := http.NewServeMux()
	if err := runtime.Register(ctx, mux, http.NewServeMux()); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := runtime.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	}()
	defer func() {
		if err := q.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	}()
	if err := q.Setup(ctx); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	denied := httptest.NewRecorder()
	mux.ServeHTTP(denied, httptest.NewRequest("GET", "/api/queueExample/status", nil))
	if denied.Code != http.StatusUnauthorized {
		t.Fatal(denied.Code)
	}
	active = true
	backend := httptest.NewRecorder()
	mux.ServeHTTP(backend, httptest.NewRequest("GET", "/api/queueExample/status", nil))
	var selection struct{ Data struct{ ConfigKey string } }
	if err := json.Unmarshal(backend.Body.Bytes(), &selection); err != nil || selection.Data.ConfigKey != "secondary" {
		t.Fatal(selection, err)
	}
	publish := httptest.NewRequest("POST", "/api/queueExample/greet", strings.NewReader(`{}`))
	publish.Header.Set("Content-Type", "application/json")
	accepted := httptest.NewRecorder()
	mux.ServeHTTP(accepted, publish)
	if accepted.Code != 202 {
		t.Fatal(accepted.Code, accepted.Body.String())
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		status := httptest.NewRecorder()
		mux.ServeHTTP(status, httptest.NewRequest("GET", "/api/queueExample/status", nil))
		var res struct {
			Data struct{ Deliveries []struct{ Handler string } }
		}
		if err := json.Unmarshal(status.Body.Bytes(), &res); err != nil || status.Code != 200 {
			t.Fatal(status.Body.String(), err)
		}
		if len(res.Data.Deliveries) == 2 {
			seen := map[string]bool{}
			for _, d := range res.Data.Deliveries {
				seen[d.Handler] = true
			}
			if !seen["audit"] || !seen["greeting"] {
				t.Fatal(res)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("queue did not dispatch greeting to both consumers", res)
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, want := range []int{401, 200, 401} {
		active = want == 200
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/skillsExample/notice", nil))
		if w.Code != want {
			t.Fatalf("expected %d, got %d", want, w.Code)
		}
		if active {
			var result struct{ Data struct{ Title, Tone string } }
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.Data.Title != "Plugin Skills are working" || result.Data.Tone != "success" {
				t.Fatal(result, err)
			}
		}
	}
}
