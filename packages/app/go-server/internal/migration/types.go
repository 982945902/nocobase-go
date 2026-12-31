// Package migration runs registered migrations and seeds against NocoBase task ledgers.
package migration

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"

	"nocobase.local/server/internal/database"
)

const (
	MigrationTable     = "__nocobase_migrations"
	MigrationLockTable = "__nocobase_migration_lock"
	SeedTable          = "__nocobase_seeds"
	SeedLockTable      = "__nocobase_seed_lock"
)

// Conn exposes only statements on the current task connection.
// Callbacks must use this connection for all task reads and writes.
type Conn interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type Action func(context.Context, Conn) error

// Source identifies a task in the original ledger. Checksum is the canonical
// source checksum and LegacyChecksum is its verified pre-manifest artifact hash.
// Name includes the target suffix when the original source is parameterized.
type Source struct {
	PackageName    string
	Name           string
	Checksum       string
	LegacyChecksum string
}

type Migration struct {
	Source
	Up           Action
	Down         Action
	Irreversible bool
	ShouldRun    func(context.Context, Conn) (bool, error)
	// NonTransactional runs the task in autocommit mode on PostgreSQL.
	NonTransactional bool
}

type Seed struct {
	Source
	Run    Action
	Sample bool
	// NonTransactional runs the task in autocommit mode on PostgreSQL.
	NonTransactional bool
}

type Policy string

const (
	Warn  Policy = "warn"
	Error Policy = "error"
)

type Options struct {
	Migrations []Migration
	Seeds      []Seed
	// Packages also lists participating migration packages with no current sources.
	Packages []string
	// MigrationFilter selects pending work without hiding sources from validation.
	MigrationFilter    func(Source) bool
	OnChecksumMismatch Policy
	OnMissingSource    Policy
	LockTimeout        time.Duration
	MigrationTable     string
	MigrationLockTable string
	SeedTable          string
	SeedLockTable      string
}

type SeedOptions struct {
	SamplesEnabled bool
	SamplesOnly    bool
	Filter         func(Source) bool
}

type RepairOptions struct {
	Seeds  bool
	DryRun bool
}

type HistoryRecord struct {
	ID          int64  `json:"id"`
	PackageName string `json:"packageName"`
	Name        string `json:"name"`
	Batch       int    `json:"batch,omitempty"`
	Checksum    string `json:"checksum"`
	// ExecutedAt retains the driver's value, including SQLite epoch milliseconds or text.
	ExecutedAt any    `json:"executedAt"`
	DurationMs *int64 `json:"durationMs"`
	Status     string `json:"status,omitempty"`
}

type Warning struct {
	Kind             string `json:"kind"`
	PackageName      string `json:"packageName"`
	Name             string `json:"name"`
	RecordedChecksum string `json:"recordedChecksum,omitempty"`
	SourceChecksum   string `json:"sourceChecksum,omitempty"`
}

type RunResult struct {
	Batch    int       `json:"batch"`
	Executed []string  `json:"executed"`
	Skipped  []string  `json:"skipped"`
	Warnings []Warning `json:"warnings"`
}

type SeedResult struct {
	Executed       []string  `json:"executed"`
	Skipped        []string  `json:"skipped"`
	SkippedSamples []string  `json:"skippedSamples"`
	Warnings       []Warning `json:"warnings"`
}

type RollbackResult struct {
	Batch      int             `json:"batch"`
	RolledBack []string        `json:"rolledBack"`
	Records    []HistoryRecord `json:"records"`
	Warnings   []Warning       `json:"warnings"`
	DryRun     bool            `json:"dryRun"`
}

type RepairResult struct {
	Repaired []Warning `json:"repaired"`
	DryRun   bool      `json:"dryRun"`
}

type Runner struct {
	db               *sql.DB
	options          Options
	migrations       []Migration
	seeds            []Seed
	packages         map[string]struct{}
	migrationSources map[string]Source
	seedSources      map[string]Source
	newest           map[string]string
	migrationLedger  ledger
	seedLedger       ledger
}

// New validates registrations and prepares a runner without writing to db.
func New(db *sql.DB, options Options) (*Runner, error) {
	if db == nil {
		return nil, fmt.Errorf("migration runner requires a database")
	}
	for _, policy := range []Policy{options.OnChecksumMismatch, options.OnMissingSource} {
		if policy != "" && policy != Warn && policy != Error {
			return nil, fmt.Errorf("invalid migration history policy %q", policy)
		}
	}
	if options.LockTimeout < 0 {
		return nil, fmt.Errorf("lock timeout must be non-negative")
	}
	if options.LockTimeout == 0 {
		options.LockTimeout = 30 * time.Second
	}
	for _, item := range []struct {
		value    *string
		fallback string
	}{
		{&options.MigrationTable, MigrationTable}, {&options.MigrationLockTable, MigrationLockTable},
		{&options.SeedTable, SeedTable}, {&options.SeedLockTable, SeedLockTable},
	} {
		if *item.value == "" {
			*item.value = item.fallback
		}
		if strings.TrimSpace(*item.value) == "" || strings.ContainsRune(*item.value, 0) {
			return nil, fmt.Errorf("invalid migration table name %q", *item.value)
		}
	}
	postgres := database.IsPostgres(db)
	mysql := database.IsMySQL(db)
	oracle := database.IsOracle(db)
	mssql := database.IsMSSQL(db)
	tables := []string{options.MigrationTable, options.MigrationLockTable, options.SeedTable, options.SeedLockTable}
	for i, name := range tables {
		if postgres && len(name) > 63 {
			return nil, fmt.Errorf("PostgreSQL migration table name exceeds 63 bytes: %q", name)
		}
		if mysql && utf8.RuneCountInString(name) > 64 {
			return nil, fmt.Errorf("MySQL migration table name exceeds 64 characters: %q", name)
		}
		if oracle && (len(name) > 128 || strings.ContainsRune(name, '"')) {
			return nil, fmt.Errorf("invalid Oracle migration table name %q", name)
		}
		if mssql && utf8.RuneCountInString(name) > 128 {
			return nil, fmt.Errorf("SQL Server migration table name exceeds 128 characters: %q", name)
		}
		for _, other := range tables[:i] {
			if strings.EqualFold(name, other) {
				return nil, fmt.Errorf("duplicate migration table name %q", name)
			}
		}
	}
	r := &Runner{
		db: db, options: options,
		migrations: append([]Migration(nil), options.Migrations...),
		seeds:      append([]Seed(nil), options.Seeds...),
		packages:   make(map[string]struct{}), migrationSources: make(map[string]Source),
		seedSources: make(map[string]Source), newest: make(map[string]string),
		migrationLedger: ledger{table: options.MigrationTable, lock: options.MigrationLockTable, postgres: postgres, mysql: mysql, oracle: oracle, mssql: mssql},
		seedLedger:      ledger{table: options.SeedTable, lock: options.SeedLockTable, seed: true, postgres: postgres, mysql: mysql, oracle: oracle, mssql: mssql},
	}
	for _, name := range options.Packages {
		if strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("participating migration package name must be non-empty")
		}
		r.packages[name] = struct{}{}
	}
	for i := range r.migrations {
		task := &r.migrations[i]
		if err := register("migration", &task.Source, r.migrationSources); err != nil {
			return nil, err
		}
		if task.Up == nil || (task.Down == nil) != task.Irreversible {
			return nil, fmt.Errorf("migration %q requires Up and either Down or Irreversible", task.Name)
		}
		r.packages[task.PackageName] = struct{}{}
		previous := r.newest[task.PackageName]
		if previous == "" || version(task.Name) > version(previous) {
			r.newest[task.PackageName] = task.Name
		}
	}
	for i := range r.seeds {
		task := &r.seeds[i]
		if err := register("seed", &task.Source, r.seedSources); err != nil {
			return nil, err
		}
		if task.Run == nil {
			return nil, fmt.Errorf("seed %q requires Run", task.Name)
		}
	}
	order := collate.New(language.English)
	sort.Slice(r.migrations, func(i, j int) bool { return taskLess(order, r.migrations[i].Name, r.migrations[j].Name) })
	sort.Slice(r.seeds, func(i, j int) bool { return taskLess(order, r.seeds[i].Name, r.seeds[j].Name) })
	r.options.Migrations, r.options.Seeds, r.options.Packages = nil, nil, nil
	return r, nil
}

func taskLess(order *collate.Collator, left, right string) bool {
	comparison := order.CompareString(left, right)
	return comparison < 0 || comparison == 0 && left < right
}

func register(kind string, task *Source, sources map[string]Source) error {
	if task.PackageName == "" {
		task.PackageName = "app"
	}
	if strings.TrimSpace(task.Name) == "" || strings.TrimSpace(task.PackageName) == "" || strings.TrimSpace(task.Checksum) == "" {
		return fmt.Errorf("%s %q requires a non-empty name, package name and checksum", kind, task.Name)
	}
	if _, exists := sources[task.Name]; exists {
		return fmt.Errorf("duplicate %s name %q", kind, task.Name)
	}
	sources[task.Name] = *task
	return nil
}

func version(name string) string {
	prefix, _, _ := strings.Cut(name, "_")
	return prefix
}
