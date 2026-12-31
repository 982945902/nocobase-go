package serverplugins

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/tsdatabase"
)

var namedConnection = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

type taskDirectory struct {
	Directory   string   `json:"directory"`
	PackageName string   `json:"packageName"`
	Extensions  []string `json:"extensions,omitempty"`
}

type namedPlan struct {
	PackageName string                    `json:"packageName"`
	Migrations  []taskDirectory           `json:"migrations"`
	Seeds       []taskDirectory           `json:"seeds"`
	Settings    map[string]map[string]any `json:"settings,omitempty"`
}

func sourceBinding(settings map[string]any) (string, error) {
	selection := map[string]any{}
	for _, field := range []string{"directory", "sources", "extensions", "packageName"} {
		if value := settings[field]; value != nil {
			selection[field] = value
		}
	}
	if len(selection) == 0 {
		return "", nil
	}
	data, err := json.Marshal(selection)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// PackageNamedTasks consumes the upstream planner's build-only paths. Deployments
// retain only the executable plans and the identity of each source selection.
func PackageNamedTasks(ctx context.Context, root, code string) error {
	file := filepath.Join(code, "runtime", "database-sources.json")
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err = os.Remove(file); err != nil {
		return err
	}
	var plans map[string]namedPlan
	if err = json.Unmarshal(data, &plans); err != nil {
		return err
	}
	dir := filepath.Join(code, "runtime", "database")
	if err = os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	bindings := make(map[string]map[string]string, len(plans))
	for _, name := range slices.Sorted(maps.Keys(plans)) {
		plan := plans[name]
		if !namedConnection.MatchString(name) || plan.PackageName == "" || plan.Migrations == nil || plan.Seeds == nil {
			return fmt.Errorf("invalid named database plan for %q", name)
		}
		bindings[name] = make(map[string]string)
		for _, kind := range []string{"migrations", "seeds"} {
			binding, err := sourceBinding(plan.Settings[kind])
			if err != nil {
				return err
			}
			bindings[name][kind] = binding
		}
		plan.Settings = nil
		if err := tsdatabase.PackageNamed(ctx, root, filepath.Join(dir, name+".js"), plan); err != nil {
			return fmt.Errorf("database connection %q: %w", name, err)
		}
	}
	data, err = json.Marshal(bindings)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "bindings.json"), data, 0644)
}

func namedBinding(code, name string) (map[string]string, error) {
	if !namedConnection.MatchString(name) {
		return nil, fmt.Errorf("invalid database connection name %q", name)
	}
	dir := filepath.Join(code, "runtime", "database")
	data, err := os.ReadFile(filepath.Join(dir, "bindings.json"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var bindings map[string]map[string]string
	if err == nil {
		if err := json.Unmarshal(data, &bindings); err != nil {
			return nil, err
		}
	}
	binding, ok := bindings[name]
	info, err := os.Lstat(filepath.Join(dir, name+".js"))
	if !ok && errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !ok || len(binding) != 2 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("database connection %q has an incomplete packaged plan", name)
	}
	return binding, nil
}

func ValidateNamedSource(cfg config.Config, name, kind string) error {
	binding, err := namedBinding(cfg.Paths.Code, name)
	if err != nil {
		return err
	}
	raw := cfg.Database.Connections[name][kind]
	settings, ok := raw.(map[string]any)
	if raw != nil && !ok {
		return fmt.Errorf("invalid %s options for connection %q", kind, name)
	}
	selected, err := sourceBinding(settings)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Join(cfg.Paths.Database, name, kind)); !errors.Is(err, fs.ErrNotExist) {
		if err != nil {
			return err
		}
		return fmt.Errorf("custom %s sources for secondary database connection %q must be packaged before deployment", kind, name)
	}
	if expected, exists := binding[kind]; expected != selected || binding != nil && !exists {
		return fmt.Errorf("custom %s sources for secondary database connection %q do not match the packaged plan", kind, name)
	}
	return nil
}

func NamedTasks(cfg config.Config, name string, db *sql.DB) (migration.Options, error) {
	binding, err := namedBinding(cfg.Paths.Code, name)
	if err != nil {
		return migration.Options{}, err
	}
	var tasks migration.Options
	if binding != nil {
		tasks, err = tsdatabase.Load(filepath.Join(cfg.Paths.Code, "runtime", "database", name+".js"), db, moe.Compiler{})
		if err != nil {
			return migration.Options{}, err
		}
	}
	tasks.OnChecksumMismatch, tasks.OnMissingSource = migration.Error, migration.Error
	return tasks, nil
}

type automaticPlan struct {
	name          string
	runner        *migration.Runner
	migrate, seed bool
}

func AutomaticNamedTasks(ctx context.Context, cfg config.Config, manager *database.Manager) (func() error, error) {
	var plans []automaticPlan
	var selected []string
	for _, name := range slices.Sorted(maps.Keys(cfg.Database.Connections)) {
		definition := cfg.Database.Connections[name]
		if name == cfg.Database.Name || definition["schemaManagement"] == "external" {
			continue
		}
		var plan automaticPlan
		plan.name = name
		for _, kind := range []string{"migrations", "seeds"} {
			settings, _ := definition[kind].(map[string]any)
			if settings["autoRun"] != true {
				continue
			}
			if err := ValidateNamedSource(cfg, name, kind); err != nil {
				return nil, err
			}
			if kind == "migrations" {
				plan.migrate = true
			} else {
				plan.seed = true
			}
		}
		if !plan.migrate && !plan.seed {
			continue
		}
		if _, ok := database.ConfiguredSchema(definition); !ok || !database.IsPostgresDefinition(definition) || definition["schemaManagement"] != nil && definition["schemaManagement"] != "managed" {
			return nil, fmt.Errorf("automatic tasks for %q require a single managed PostgreSQL schema", name)
		}
		selected = append(selected, name)
		plans = append(plans, plan)
	}
	if len(plans) > 0 {
		if err := database.ValidatePostgresOwnership(cfg.Database.Connections, selected, true); err != nil {
			return nil, err
		}
	}
	for i := range plans {
		plan := &plans[i]
		pool, err := manager.Open(ctx, plan.name)
		if err != nil {
			return nil, err
		}
		if _, err := database.OwnedPostgresSchema(ctx, pool); err != nil {
			return nil, err
		}
		opts, err := NamedTasks(cfg, plan.name, pool)
		if err != nil {
			return nil, err
		}
		plan.runner, err = migration.New(pool, opts)
		if err != nil {
			return nil, err
		}
		if plan.migrate && len(opts.Migrations) == 0 {
			history, err := plan.runner.History(ctx)
			if err != nil {
				return nil, err
			}
			if len(history) > 0 {
				return nil, fmt.Errorf("database connection %q has recorded migrations but no migration sources", plan.name)
			}
			plan.migrate = false
		}
		plan.seed = plan.seed && len(opts.Seeds) > 0
	}
	return func() error {
		for _, plan := range plans {
			if plan.migrate {
				if _, err := plan.runner.Latest(ctx); err != nil {
					return fmt.Errorf("migrate %q: %w", plan.name, err)
				}
			}
			if plan.seed {
				if _, err := plan.runner.Seed(ctx, migration.SeedOptions{SamplesEnabled: cfg.App.SampleData}); err != nil {
					return fmt.Errorf("seed %q: %w", plan.name, err)
				}
			}
		}
		return nil
	}, nil
}
