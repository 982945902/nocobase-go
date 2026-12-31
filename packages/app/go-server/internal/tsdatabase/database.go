// Package tsdatabase packages native SQL actions from NocoBase TypeScript database tasks.
package tsdatabase

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"modernc.org/sqlite"

	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/script"
)

const planExport = "databasePlan"

// Package compiles a source plugin's database declarations into a standalone TypeScript plan.
// Node and the upstream database tooling are required only at packaging time.
// Set NOCOBASE_TS_DATABASE_POSTGRES_DSN to a build server with CREATE DATABASE
// privileges to capture PostgreSQL instead of the default SQLite plan.
func Package(ctx context.Context, pluginRoot, output string, kinds ...string) error {
	return packagePlan(ctx, pluginRoot, output, "", kinds)
}

func PackageNamed(ctx context.Context, root, output string, sources any) error {
	if os.Getenv(postgresCaptureDSN) == "" {
		return fmt.Errorf("named database packaging requires %s", postgresCaptureDSN)
	}
	data, err := json.Marshal(sources)
	if err != nil {
		return err
	}
	return packagePlan(ctx, root, output, string(data), nil)
}

func packagePlan(ctx context.Context, pluginRoot, output, named string, kinds []string) error {
	pluginRoot, err := filepath.Abs(pluginRoot)
	if err != nil {
		return err
	}
	_, file, _, _ := runtime.Caller(0)
	dir := filepath.Dir(file)
	if !filepath.IsAbs(dir) {
		location, err := exec.CommandContext(ctx, "go", "list", "-find", "-f", "{{.Dir}}", filepath.ToSlash(dir)).Output()
		if err != nil {
			return fmt.Errorf("locate plugin database packager for %q: %w", dir, err)
		}
		dir = string(bytes.TrimSpace(location))
	}
	args := append([]string{"--import", "tsx", filepath.Join(dir, "capture.mts"), pluginRoot}, kinds...)
	if named != "" {
		args = append(args, "--named", named)
	}
	cmd := exec.CommandContext(ctx, "node", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	source, err := Capture(ctx, cmd)
	if err != nil {
		return fmt.Errorf("package plugin database %s: %w\n%s", pluginRoot, err, stderr.Bytes())
	}
	var metadata struct {
		PackageName string
		Migrations  []struct{ Name, Conditional string }
	}
	var conditions map[string]string
	if named != "" {
		var capture struct {
			Plan       json.RawMessage
			Conditions map[string]string
		}
		if err := json.Unmarshal(source, &capture); err != nil || len(capture.Plan) == 0 {
			return fmt.Errorf("invalid named PostgreSQL task capture")
		}
		source, conditions = capture.Plan, capture.Conditions
	} else {
		if err := json.Unmarshal(source, &metadata); err != nil {
			return fmt.Errorf("decode captured database plan: %w", err)
		}
		conditions = make(map[string]string)
		for _, item := range metadata.Migrations {
			if item.Conditional != "" {
				conditions[item.Name] = "./database/migrations/" + item.Conditional
			}
		}
	}
	source = append(append([]byte("export function databasePlan() { return "), source...), "; }\n"...)
	var bundle []byte
	switch {
	case metadata.PackageName == salesPackage:
		bundle, err = bundleSalesTasks(pluginRoot, kinds)
	case workflowPrefix(metadata.PackageName) != "":
		bundle, err = bundleWorkflowTasks(pluginRoot, kinds)
	}
	if err != nil {
		return err
	}
	source = append(source, bundle...)
	if len(conditions) != 0 {
		predicates, err := bundleConditions(pluginRoot, conditions)
		if err != nil {
			return err
		}
		source = append(source, predicates...)
	}
	return os.WriteFile(output, source, 0o644)
}

type runtimeDate string

func (layout runtimeDate) Value() (driver.Value, error) {
	return time.Now().Format(string(layout)), nil
}

type statement struct {
	SQL        string `json:"sql"`
	Args       []any  `json:"parameters"`
	RequireRow bool   `json:"requireRow"`
}

func (s *statement) UnmarshalJSON(data []byte) error {
	type rawStatement statement
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode((*rawStatement)(s)); err != nil {
		return err
	}
	for i, arg := range s.Args {
		switch value := arg.(type) {
		case json.Number:
			if integer, err := value.Int64(); err == nil {
				s.Args[i] = integer
				continue
			}
			number, err := value.Float64()
			if err != nil {
				return err
			}
			s.Args[i] = number
		case map[string]any:
			if len(value) != 1 {
				return fmt.Errorf("invalid plugin database time binding")
			}
			switch value["now"] {
			case "datetime":
				s.Args[i] = runtimeDate("2006-01-02T15:04:05.000")
			case "date":
				s.Args[i] = runtimeDate(time.DateOnly)
			case "time":
				s.Args[i] = runtimeDate("15:04:05.000")
			default:
				return fmt.Errorf("invalid plugin database time binding")
			}
		case nil, string, bool:
		default:
			return fmt.Errorf("unsupported plugin database binding %T", arg)
		}
	}
	return nil
}

type step struct {
	Unless *statement  `json:"unless"`
	Exec   []statement `json:"exec"`
}

type task struct {
	PackageName      string            `json:"packageName,omitempty"`
	Name             string            `json:"name"`
	Checksum         string            `json:"checksum"`
	LegacyChecksum   string            `json:"legacyChecksum"`
	Up               []step            `json:"up"`
	Down             []step            `json:"down"`
	Irreversible     bool              `json:"irreversible"`
	Conditional      string            `json:"conditional"`
	Collection       string            `json:"collection"`
	NonTransactional bool              `json:"nonTransactional"`
	Sample           bool              `json:"sample"`
	Runtime          string            `json:"runtime"`
	Callback         string            `json:"callback"`
	WorkflowUp       map[string][]step `json:"workflowUp"`
	WorkflowDown     map[string][]step `json:"workflowDown"`
}

type plan struct {
	Version     int    `json:"version"`
	Dialect     string `json:"dialect"`
	PackageName string `json:"packageName"`
	Migrations  []task `json:"migrations"`
	Seeds       []task `json:"seeds"`
}

// LoadStockMigrations decodes the PostgreSQL actions that run on the caller's connection.
func LoadStockMigrations(data []byte) ([]migration.Migration, error) {
	var plans []plan
	if err := json.Unmarshal(data, &plans); err != nil {
		return nil, err
	}
	var migrations []migration.Migration
	for _, p := range plans {
		if p.Version != 1 || p.Dialect != "postgres" || p.PackageName == "" || len(p.Seeds) != 0 {
			return nil, fmt.Errorf("invalid stock PostgreSQL task plan for %q", p.PackageName)
		}
		for _, item := range p.Migrations {
			if item.Runtime == "stock-autocommit" {
				live, err := autocommitMigration(p.PackageName, item)
				if err != nil {
					return nil, err
				}
				migrations = append(migrations, live)
				continue
			}
			if item.Runtime == "stock" {
				live, err := stockMigration(p.PackageName, item)
				if err != nil {
					return nil, err
				}
				migrations = append(migrations, live)
				continue
			}
			if item.Runtime != "" || item.Conditional != "" || item.NonTransactional ||
				(item.Up == nil) != (item.Down == nil) || item.Irreversible && item.Down != nil {
				return nil, fmt.Errorf("invalid stock PostgreSQL migration %q", item.Name)
			}
			migrations = append(migrations, migration.Migration{
				Source: item.source(p.PackageName), Up: action(item.Up), Down: action(item.Down), Irreversible: item.Irreversible,
			})
		}
	}
	return migrations, nil
}

// Load registers a packaged plan with the Go migration and seed runner.
func Load(path string, db *sql.DB, compiler script.Compiler) (migration.Options, error) {
	var options migration.Options
	if db == nil || compiler == nil {
		return options, fmt.Errorf("plugin database plan requires a database and TypeScript compiler")
	}
	dialect := "sqlite"
	if database.IsPostgres(db) {
		dialect = "postgres"
	} else if _, ok := db.Driver().(*sqlite.Driver); !ok {
		return options, fmt.Errorf("unsupported plugin database driver %T", db.Driver())
	}
	source, err := os.ReadFile(path)
	if err != nil {
		return options, err
	}
	program, err := compiler.Compile(path, string(source), planExport)
	if err != nil {
		return options, fmt.Errorf("compile plugin database plan %s: %w", path, err)
	}
	data, err := program.Call(context.Background(), json.RawMessage(`null`))
	if err != nil {
		return options, fmt.Errorf("evaluate plugin database plan %s: %w", path, err)
	}
	var p plan
	if err := json.Unmarshal(data, &p); err != nil {
		return options, fmt.Errorf("read plugin database plan %s: %w", path, err)
	}
	if p.Dialect != dialect {
		return options, fmt.Errorf("plugin database plan %s targets %q, need %q", path, p.Dialect, dialect)
	}
	if p.Version != 1 || p.PackageName == "" {
		return options, fmt.Errorf("unsupported plugin database plan %s", path)
	}
	var factory script.HostInstantiator
	loadRuntime := func() error {
		if factory != nil {
			return nil
		}
		program, err := compiler.Compile(path, string(source), taskExport)
		if err != nil {
			return fmt.Errorf("compile plugin database tasks %s: %w", path, err)
		}
		var supported bool
		factory, supported = program.(script.HostInstantiator)
		if !supported {
			return fmt.Errorf("plugin database tasks %s require a host-enabled compiler", path)
		}
		return nil
	}
	options.Packages = append(options.Packages, p.PackageName)
	prefix := workflowPrefix(p.PackageName)
	var conditions script.HostInstantiator
	for _, item := range p.Migrations {
		up, down := action(item.Up), action(item.Down)
		var shouldRun func(context.Context, migration.Conn) (bool, error)
		if item.Conditional != "" {
			if dialect != "postgres" {
				return migration.Options{}, fmt.Errorf("conditional migration %s requires PostgreSQL", item.Name)
			}
			if conditions == nil {
				program, err := compiler.Compile(path, string(source), conditionExport)
				if err != nil {
					return migration.Options{}, err
				}
				var ok bool
				conditions, ok = program.(script.HostInstantiator)
				if !ok {
					return migration.Options{}, fmt.Errorf("migration conditions require a host-enabled compiler")
				}
			}
			shouldRun = func(ctx context.Context, conn migration.Conn) (bool, error) {
				return runCondition(ctx, conn, conditions, item.Name, "")
			}
		}
		if item.Runtime == "index" && shouldRun != nil && item.Irreversible && up == nil && down == nil && item.Collection != "" {
			up = func(ctx context.Context, conn migration.Conn) error {
				_, err := runCondition(ctx, conn, conditions, item.Name, item.Collection)
				return err
			}
		} else if item.Runtime == "workflow" && prefix != "" && dialect == "postgres" && up == nil && down == nil && item.WorkflowUp != nil {
			if err := loadRuntime(); err != nil {
				return migration.Options{}, err
			}
			up = workflowAction(factory, prefix, item.Name, "up", item.WorkflowUp)
			if item.WorkflowDown != nil {
				down = workflowAction(factory, prefix, item.Name, "down", item.WorkflowDown)
			}
		} else if item.Runtime != "" {
			if p.PackageName != salesPackage || dialect != "postgres" || item.Name != salesMigration || item.Runtime != "down" || down == nil {
				return migration.Options{}, fmt.Errorf("unsupported migration runtime for %s/%s", p.PackageName, item.Name)
			}
			if err := loadRuntime(); err != nil {
				return migration.Options{}, err
			}
			down = liveAction(factory, item.Runtime, down)
		}
		options.Migrations = append(options.Migrations, migration.Migration{
			Source: item.source(p.PackageName), Up: up, Down: down, Irreversible: item.Irreversible,
			ShouldRun: shouldRun, NonTransactional: item.NonTransactional,
		})
	}
	for _, item := range p.Seeds {
		run := action(item.Up)
		if item.Runtime == "workflow" && prefix != "" && dialect == "postgres" && run == nil {
			if err := loadRuntime(); err != nil {
				return migration.Options{}, err
			}
			run = workflowAction(factory, prefix, item.Name, "run", nil)
		} else if item.Runtime != "" {
			if p.PackageName != salesPackage || dialect != "postgres" || item.Name != salesSeed || item.Runtime != "seed" || run != nil {
				return migration.Options{}, fmt.Errorf("unsupported seed runtime for %s/%s", p.PackageName, item.Name)
			}
			if err := loadRuntime(); err != nil {
				return migration.Options{}, err
			}
			run = liveAction(factory, item.Runtime, nil)
		}
		options.Seeds = append(options.Seeds, migration.Seed{
			Source: item.source(p.PackageName), Run: run, Sample: item.Sample, NonTransactional: item.NonTransactional,
		})
	}
	return options, nil
}

func (t task) source(packageName string) migration.Source {
	if t.PackageName != "" {
		packageName = t.PackageName
	}
	return migration.Source{PackageName: packageName, Name: t.Name, Checksum: t.Checksum, LegacyChecksum: t.LegacyChecksum}
}

func action(steps []step) migration.Action {
	if steps == nil {
		return nil
	}
	return func(ctx context.Context, conn migration.Conn) error {
		for _, step := range steps {
			if step.Unless != nil {
				rows, err := conn.QueryContext(ctx, step.Unless.SQL, step.Unless.Args...)
				if err != nil {
					return err
				}
				found := rows.Next()
				if err := rows.Close(); err != nil {
					return err
				}
				if err := rows.Err(); err != nil {
					return err
				}
				if found {
					continue
				}
			}
			for _, statement := range step.Exec {
				result, err := conn.ExecContext(ctx, statement.SQL, statement.Args...)
				if err != nil {
					return fmt.Errorf("execute plugin database statement %q: %w", statement.SQL, err)
				}
				if statement.RequireRow {
					count, err := result.RowsAffected()
					if err != nil {
						return err
					}
					if count != 1 {
						return fmt.Errorf("plugin database statement affected %d rows, expected one", count)
					}
				}
			}
		}
		return nil
	}
}
