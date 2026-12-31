package serverplugins

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"

	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/tsdatabase"
	"nocobase.local/server/internal/tsroutes"
)

func Tasks(dir string, db *sql.DB) (migration.Options, error) {
	var result migration.Options
	names, err := extensions(dir)
	if err != nil {
		return result, err
	}
	for _, name := range names {
		if stockDatabaseTasks(name) {
			continue
		}
		pluginDir := filepath.Join(dir, "runtime", "plugins", name)
		path := filepath.Join(pluginDir, "database.js")
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			required, inspectErr := requiresDatabase(pluginDir, name)
			if inspectErr != nil {
				return migration.Options{}, fmt.Errorf("inspect packaged plugin %s: %w", name, inspectErr)
			}
			if required {
				return migration.Options{}, fmt.Errorf("plugin %s requires a packaged database plan: %w", name, err)
			}
			continue
		} else if err != nil {
			return result, err
		}
		tasks, err := tsdatabase.Load(path, db, moe.Compiler{})
		if err != nil {
			return result, err
		}
		if len(tasks.Packages) != 1 || tasks.Packages[0] != name {
			return result, fmt.Errorf("mismatched database plan for %s", name)
		}
		result.Packages = append(result.Packages, name)
		result.Migrations = append(result.Migrations, tasks.Migrations...)
		result.Seeds = append(result.Seeds, tasks.Seeds...)
	}
	return result, nil
}

func requiresDatabase(dir, name string) (bool, error) {
	ctx := context.Background()
	compiler := moe.Compiler{}
	routes := filepath.Join(dir, "routes.js")
	if _, err := os.Stat(routes); err == nil {
		prepared, err := tsroutes.Prepare(ctx, tsroutes.Options{
			Entry:    routes,
			Compiler: compiler,
			Authenticate: func(*http.Request) error {
				return errors.New("requests cannot execute during database inspection")
			},
		})
		if err != nil {
			return false, err
		}
		if prepared.Owner() != name {
			return false, fmt.Errorf("routes.js declared owner %s", prepared.Owner())
		}
		return len(prepared.DatabaseTasks()) > 0, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}

	entry := filepath.Join(dir, "repository.js")
	source, err := os.ReadFile(entry)
	if err != nil {
		return false, err
	}
	// A nil request selects the packaged repository plugin's declaration manifest.
	program, err := compiler.Compile(entry, string(source), "repositoryExposures")
	if err != nil {
		return false, err
	}
	data, err := program.Call(ctx, json.RawMessage(`null`))
	if err != nil {
		return false, err
	}
	var manifest struct {
		Owner       string
		HasDatabase *bool
		Error       string
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return false, err
	}
	if manifest.Error != "" {
		return false, fmt.Errorf("repository.js rejected its declarations: %s", manifest.Error)
	}
	if manifest.Owner != name || manifest.HasDatabase == nil {
		return false, fmt.Errorf("repository.js did not declare a database requirement for %s", name)
	}
	return *manifest.HasDatabase, nil
}
