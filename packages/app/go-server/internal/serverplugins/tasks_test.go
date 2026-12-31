package serverplugins

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nocobase.local/server/internal/foundation"
	"nocobase.local/server/internal/tsrepository"
	"nocobase.local/server/internal/tsroutes"
)

func TestTasksMissingDatabaseBundle(t *testing.T) {
	for _, fixture := range []struct {
		name       string
		repository bool
		required   bool
	}{
		{name: "app-plugin-database-example", required: true},
		{name: "app-plugin-repository-example", repository: true, required: true},
		{name: "app-plugin-routes-example"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			dir := t.TempDir()
			name := "@nocobase/" + fixture.name
			entry := filepath.Join("..", "..", "..", "..", "examples", fixture.name, "server", "index.ts")
			pluginDir := filepath.Join(dir, "runtime", "plugins", name)
			if err := os.MkdirAll(pluginDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if fixture.repository {
				if _, _, err := tsrepository.PackagePlugin(entry, filepath.Join(pluginDir, "repository.js")); err != nil {
					t.Fatal(err)
				}
			} else if err := tsroutes.Package(entry, filepath.Join(pluginDir, "routes.js")); err != nil {
				t.Fatal(err)
			}
			catalog, err := json.Marshal(map[string]any{
				"plugins": []map[string]any{{"packageName": name, "server": true}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, foundation.CatalogFilename), catalog, 0o644); err != nil {
				t.Fatal(err)
			}

			t.Setenv("PATH", filepath.Join(dir, "absent"))
			tasks, err := Tasks(dir, nil)
			if fixture.required {
				if !errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), filepath.Join(name, "database.js")) {
					t.Fatalf("Tasks() error = %v, want missing database.js for %s", err, name)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if len(tasks.Packages)+len(tasks.Migrations)+len(tasks.Seeds) != 0 {
				t.Fatalf("Tasks() registered work without a database bundle: %+v", tasks)
			}
		})
	}
}
