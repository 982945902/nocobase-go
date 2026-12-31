package appcli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"

	"nocobase.local/server/internal/application"
	"nocobase.local/server/internal/backup"
	"nocobase.local/server/internal/collectioncli"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/demomode"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/serverplugins"
	"nocobase.local/server/internal/stockdb/snapshot"
	"nocobase.local/server/internal/stockpg"
	"nocobase.local/server/internal/stockseeds"
)

type forceRequired string

func (f forceRequired) Error() string {
	return string(f) + " requires --force. Use --dry-run to see the plan."
}

type developmentOnly struct{}

func (developmentOnly) Error() string {
	return "Sample data is loaded only in a source checkout, never into a deployment."
}

func isDeployment(root string) (bool, error) {
	for _, dir := range []string{filepath.Join(root, "dist"), root} {
		data, err := os.ReadFile(filepath.Join(dir, "package.json"))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		var manifest struct {
			NocoBase struct {
				BuildTarget json.RawMessage `json:"buildTarget"`
			} `json:"nocobase"`
		}
		if err := json.Unmarshal(data, &manifest); err != nil {
			return false, fmt.Errorf("read application package.json: %w", err)
		}
		return manifest.NocoBase.BuildTarget != nil, nil
	}
	return false, nil
}

func (o options) execute(ctx context.Context, root string) (result commandResult, err error) {
	result = commandResult{Results: []taskResult{}, DryRun: o.dryRun}
	deployment, err := isDeployment(root)
	if err != nil {
		return result, err
	}
	if deployment && o.command == "sample" {
		return result, developmentOnly{}
	}
	o.collections = o.collections && !deployment
	cfg, err := config.Load(config.Options{Root: root})
	if err != nil {
		return result, err
	}
	names, err := o.selectTasks(cfg, deployment)
	if err != nil {
		return result, err
	}
	result.Results = planTasks(cfg, names, o.kinds())
	rollsBack := o.command == "rollback" || o.command == "redo"
	if !slices.ContainsFunc(result.Results, func(task taskResult) bool { return task.Status == "not-run" }) {
		if o.dryRun {
			action := o.command
			if rollsBack {
				action = "rollback"
			}
			result.buildPlan(action)
		}
		return result, nil
	}
	readOnly := o.dryRun || (rollsBack || o.command == "repair" || o.command == "reset") && !o.force
	if !readOnly {
		enter := backup.EnterRunningApplication
		if o.command == "reset" {
			enter = backup.EnterStoppedApplication
		}
		release, err := enter(ctx, cfg.Paths.Storage)
		if err != nil {
			return result, err
		}
		defer func() { err = errors.Join(err, release()) }()
	}
	var guard database.SQLGuard
	if cfg.HasPlugin("demo-mode") {
		demo, err := demomode.New(cfg)
		if err != nil {
			return result, err
		}
		if demo.Enabled() {
			guard = demo.CheckSQL
		}
	}
	manager, err := database.NewGuardedManager(cfg.Database, cfg.Paths.Storage, guard)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, manager.Close()) }()
	databases := taskDatabases{cfg: cfg, manager: manager, command: o.command, opened: make(map[string]taskDatabase)}
	if len(names) > 1 && o.command != "reset" && o.command != "unlock" {
		for _, name := range names {
			if name == cfg.Database.Name || cfg.Database.Connections[name]["schemaManagement"] == "external" {
				continue
			}
			if _, err := databases.open(ctx, name); err != nil {
				return result, err
			}
		}
	}
	switch {
	case rollsBack:
		err = databases.rollbackPhase(ctx, &result, o, names)
	case o.command == "repair":
		err = databases.repair(ctx, &result, o)
	case o.command == "reset":
		err = databases.reset(ctx, &result, o)
	case o.command == "apply":
		err = databases.applyPhase(ctx, &result, o.dryRun)
		if err == nil && o.dryRun {
			result.buildPlan("apply")
		}
	case o.command == "unlock":
		err = databases.runPhase(ctx, &result, "unlock", false, func(task *taskResult, db taskDatabase) error {
			unlocked, err := db.runner.Unlock(ctx, task.Kind == "seeds", o.force)
			task.Lock, task.Released, task.LockReason = unlocked.Lock, new(unlocked.Released), unlocked.Reason
			return err
		})
	default:
		err = databases.runPhase(ctx, &result, o.command, false, func(task *taskResult, db taskDatabase) error {
			return db.seed(ctx, task, migration.SeedOptions{SamplesEnabled: cfg.App.SampleData, SamplesOnly: o.command == "sample"})
		})
	}
	if o.command == "sample" && err == nil {
		cfg.App.SampleData = false
		app, startErr := application.Start(ctx, cfg)
		if startErr != nil {
			return result, startErr
		}
		defer func() { err = errors.Join(err, app.Close()) }()
		run, runErr := app.RunSampleData(ctx)
		if runErr != nil {
			return result, runErr
		}
		result.SampleData = &sampleResult{Executed: run.Executed, Failed: make([]sampleFailure, len(run.Failed))}
		for i, failure := range run.Failed {
			result.SampleData.Failed[i] = sampleFailure{Name: failure.Name, Error: failure.Error.Error()}
		}
	}
	if o.collections && !o.dryRun {
		for _, task := range result.Results {
			if task.Kind == "migrations" && task.Status == "completed" && !task.DryRun && (task.Fresh || len(taskNames(task.Executed))+len(taskNames(task.RolledBack)) > 0) {
				result.Collections = append(result.Collections, collectioncli.Refresh(ctx, cfg, databases.opened[task.Connection].pool, task.Connection))
				break
			}
		}
	}
	return result, err
}

func (r *commandResult) runPhase(dryRun bool, run func(*taskResult) error) error {
	for i := range r.Results {
		task := &r.Results[i]
		if task.Status == "skipped" {
			continue
		}
		task.Status, task.DryRun = "completed", dryRun
		if err := run(task); err != nil {
			task.Status, task.Error = "failed", err.Error()
			for j := i + 1; j < len(r.Results); j++ {
				if r.Results[j].Status == "not-run" {
					r.Results[j].Reason = "previous-task-failed"
				}
			}
			return err
		}
	}
	return nil
}

func (t *taskResult) skip(reason string) {
	t.Status, t.Reason, t.DryRun = "skipped", reason, false
}

type taskDatabase struct {
	pool *sql.DB
	tasks
}

type taskDatabases struct {
	cfg     config.Config
	manager *database.Manager
	command string
	opened  map[string]taskDatabase
}

func (d taskDatabases) open(ctx context.Context, name string) (taskDatabase, error) {
	if current, ok := d.opened[name]; ok {
		return current, nil
	}
	db, err := d.manager.Open(ctx, name)
	if err != nil {
		return taskDatabase{}, err
	}
	primary := name == d.cfg.Database.Name
	if !primary || requiresOwnedSchema(d.command) {
		if _, err := database.OwnedPostgresSchema(ctx, db); err != nil {
			return taskDatabase{}, err
		}
	}
	var sources tasks
	if d.command == "unlock" {
		sources.runner, err = migration.New(db, migration.Options{OnMissingSource: migration.Error})
	} else if primary {
		sources, err = loadTasks(d.cfg, db)
	} else {
		var opts migration.Options
		opts, err = serverplugins.NamedTasks(d.cfg, name, db)
		if err == nil {
			sources.migrations, sources.seeds = opts.Migrations, opts.Seeds
			sources.runner, err = migration.New(db, opts)
		}
	}
	if err != nil {
		return taskDatabase{}, err
	}
	current := taskDatabase{pool: db, tasks: sources}
	d.opened[name] = current
	return current, nil
}

func (d taskDatabases) runPhase(ctx context.Context, result *commandResult, command string, dryRun bool, run func(*taskResult, taskDatabase) error) error {
	return result.runPhase(dryRun, func(task *taskResult) error {
		db, err := d.open(ctx, task.Connection)
		if err != nil {
			return err
		}
		if task.Connection != d.cfg.Database.Name && command != "unlock" &&
			(task.Kind == "seeds" && len(db.seeds) == 0 || task.Kind == "migrations" && len(db.migrations) == 0 && command == "repair") {
			task.skip("missing-directory")
			return nil
		}
		return run(task, db)
	})
}

func (d taskDatabases) applyPhase(ctx context.Context, result *commandResult, dryRun bool) error {
	samples := d.cfg.App.SampleData
	return d.runPhase(ctx, result, "apply", dryRun, func(task *taskResult, db taskDatabase) error {
		switch {
		case task.Connection != d.cfg.Database.Name && task.Kind == "migrations" && len(db.migrations) == 0:
			history, err := db.runner.History(ctx)
			if err != nil {
				return err
			}
			if len(history) == 0 {
				task.skip("missing-directory")
				return nil
			}
			return fmt.Errorf("database connection %q has recorded migrations but no supported migration sources", task.Connection)
		case dryRun:
			return db.preview(ctx, task, samples)
		case task.Kind == "migrations":
			return db.apply(ctx, db.pool, task)
		default:
			return db.seed(ctx, task, migration.SeedOptions{SamplesEnabled: samples})
		}
	})
}

func (d taskDatabases) rollbackPhase(ctx context.Context, result *commandResult, o options, names []string) error {
	rollback := func(dryRun bool) error {
		return d.runPhase(ctx, result, "rollback", dryRun, func(task *taskResult, db taskDatabase) error {
			if err := db.rollback(ctx, task, dryRun); err != nil {
				return err
			}
			if task.Connection != d.cfg.Database.Name && len(db.migrations) == 0 && *task.Batch == 0 {
				*task = taskResult{Connection: task.Connection, Kind: task.Kind}
				task.skip("missing-directory")
			}
			return nil
		})
	}
	if err := rollback(true); err != nil {
		return err
	}
	again := make(map[string][]string)
	for _, task := range result.Results {
		if rolledBack := taskNames(task.RolledBack); len(rolledBack) > 0 {
			again[task.Connection] = rolledBack
		}
	}
	if o.dryRun || !o.force && len(again) > 0 {
		result.buildPlan("rollback")
	}
	if len(again) == 0 {
		return nil
	}
	preview := o.dryRun || !o.force
	if !preview {
		for i, prior := range result.Results {
			if prior.Status != "skipped" {
				result.Results[i] = taskResult{Connection: prior.Connection, Kind: prior.Kind, Status: "not-run"}
			}
		}
		if err := rollback(false); err != nil {
			return err
		}
		if !slices.ContainsFunc(result.Results, func(task taskResult) bool { return len(taskNames(task.RolledBack)) != 0 }) {
			return nil
		}
	}
	if o.command == "redo" {
		apply := options{command: "apply"}
		repeat := commandResult{Results: planTasks(d.cfg, names, apply.kinds())}
		err := d.applyPhase(ctx, &repeat, preview)
		if preview && err == nil {
			repeat.buildPlan("apply")
			for i := range *repeat.Plan {
				step := &(*repeat.Plan)[i]
				if step.Action == "apply" && step.Kind == "migrations" {
					// The current history still holds the migrations that redo will remove.
					step.Tasks = append(slices.Clone(step.Tasks), again[step.Connection]...)
					sortTaskNames(step.Tasks)
				}
			}
			*result.Plan = append(*result.Plan, (*repeat.Plan)...)
		}
		result.Results = append(result.Results, repeat.Results...)
		if err != nil {
			return err
		}
	}
	if !o.dryRun && !o.force {
		if o.command == "redo" {
			return forceRequired("Redo")
		}
		return forceRequired("Rollback")
	}
	return nil
}

func (d taskDatabases) repair(ctx context.Context, result *commandResult, o options) error {
	previews := make(map[string]migration.Preview)
	var changed []string
	if err := d.runPhase(ctx, result, "repair", true, func(task *taskResult, db taskDatabase) error {
		preview, ok := previews[task.Connection]
		if !ok {
			var err error
			preview, err = db.runner.Preview(ctx, db.stock)
			if err != nil {
				return err
			}
			previews[task.Connection] = preview
			if len(preview.Changes) > 0 {
				changed = append(changed, task.Connection)
			}
		}
		repaired := []checksumChange{}
		for _, change := range preview.Changes {
			if task.Kind == change.Kind+"s" {
				repaired = append(repaired, checksumChange{
					PackageName: change.Package, Name: change.Name,
					RecordedChecksum: change.RecordedChecksum, SourceChecksum: change.SourceChecksum,
				})
			}
		}
		task.Repaired = &repaired
		return nil
	}); err != nil {
		return err
	}
	if o.dryRun || !o.force && len(changed) > 0 {
		result.buildPlan("repair")
	}
	if o.dryRun || len(changed) == 0 {
		return nil
	}
	if !o.force {
		return forceRequired("Checksum repair")
	}
	for _, name := range changed {
		db := d.opened[name]
		if err := db.runner.RepairApproved(ctx, db.stock, previews[name].Changes); err != nil {
			return err
		}
	}
	for i := range result.Results {
		result.Results[i].DryRun = false
	}
	return nil
}

type tasks struct {
	runner     *migration.Runner
	stock      []migration.Source
	stockTasks []migration.Migration
	profile    snapshot.Profile
	migrations []migration.Migration
	seeds      []migration.Seed
}

func loadTasks(cfg config.Config, db *sql.DB) (tasks, error) {
	profile := snapshot.Profile{Organization: cfg.HasPlugin("organization")}
	catalog, err := stockpg.RollbackCatalog(profile)
	if err != nil {
		return tasks{}, err
	}
	stock := make([]migration.Source, 0, len(catalog))
	for _, m := range catalog {
		stock = append(stock, m.Source)
	}
	custom, err := serverplugins.Tasks(cfg.Paths.Code, db)
	if err != nil {
		return tasks{}, err
	}
	migrations := append(serverplugins.NativeMigrations(cfg), custom.Migrations...)
	seeds := append(stockseeds.Seeds(cfg), custom.Seeds...)
	runner, err := migration.New(db, migration.Options{
		Migrations: migrations, Seeds: seeds, Packages: custom.Packages,
		OnChecksumMismatch: migration.Error, OnMissingSource: migration.Error,
	})
	return tasks{runner: runner, stock: stock, stockTasks: catalog, profile: profile, migrations: migrations, seeds: seeds}, err
}

func (t tasks) preview(ctx context.Context, task *taskResult, samples bool) error {
	if task.Kind == "migrations" {
		preview, err := t.runner.Preview(ctx, t.stock)
		if err != nil {
			return err
		}
		for _, change := range preview.Changes {
			if change.Kind == "migration" {
				task.Warnings = append(task.Warnings, driftWarning(change))
			}
		}
		history, err := t.runner.History(ctx)
		if err != nil {
			return err
		}
		pending, _ := t.pendingTasks(task.Kind, namesInHistory(history, false), samples)
		task.Pending = &pending
		return nil
	}
	repair, err := t.runner.Repair(ctx, migration.RepairOptions{Seeds: true, DryRun: true})
	if err != nil {
		return err
	}
	task.Warnings = repair.Repaired
	history, err := t.runner.SeedHistory(ctx)
	if err != nil {
		return err
	}
	pending, skipped := t.pendingTasks(task.Kind, namesInHistory(history, true), samples)
	task.Pending, task.SkippedSamples = &pending, &skipped
	return nil
}

func (t tasks) pendingTasks(kind string, applied map[string]bool, samples bool) (pending, skipped []string) {
	pending = []string{}
	if kind == "migrations" {
		for _, source := range t.stock {
			if !applied[source.Name] {
				pending = append(pending, source.Name)
			}
		}
		stockCount := len(pending)
		for _, task := range t.migrations {
			if !applied[task.Name] {
				pending = append(pending, task.Name)
			}
		}
		sortTaskNames(pending[stockCount:])
		return pending, nil
	}
	skipped = []string{}
	for _, seed := range t.seeds {
		if applied[seed.Name] {
			continue
		}
		if seed.Sample && !samples {
			skipped = append(skipped, seed.Name)
			continue
		}
		pending = append(pending, seed.Name)
	}
	sortTaskNames(pending)
	sortTaskNames(skipped)
	return pending, skipped
}

func driftWarning(change migration.Change) migration.Warning {
	return migration.Warning{
		Kind: "checksum-mismatch", PackageName: change.Package, Name: change.Name,
		RecordedChecksum: change.RecordedChecksum, SourceChecksum: change.SourceChecksum,
	}
}

func (t tasks) apply(ctx context.Context, db *sql.DB, task *taskResult) error {
	before, err := t.runner.History(ctx)
	if err != nil {
		return err
	}
	var changed bool
	if len(t.stock) != 0 {
		changed, err = stockpg.InstallProfile(ctx, db, t.profile)
		if err != nil {
			return err
		}
	}
	executed := []string{}
	var batch int
	after := before
	if changed {
		after, err = t.runner.History(ctx)
		if err != nil {
			return err
		}
		applied := namesInHistory(before, false)
		stockNames := make(map[string]bool, len(t.stock))
		for _, source := range t.stock {
			stockNames[source.Name] = true
		}
		for _, record := range after {
			if stockNames[record.Name] && !applied[record.Name] {
				executed = append(executed, record.Name)
			}
		}
	}
	for _, record := range after {
		batch = max(batch, record.Batch)
	}
	task.Executed, task.Skipped, task.Batch = new(executed), new([]string{}), &batch
	if len(t.migrations) == 0 {
		return nil
	}
	run, err := t.runner.Latest(ctx)
	batch = max(batch, run.Batch)
	task.Executed, task.Skipped, task.Warnings = new(append(executed, run.Executed...)), new(run.Skipped), run.Warnings
	return err
}

func (t tasks) rollback(ctx context.Context, task *taskResult, dryRun bool) error {
	key := stockpg.MigrationLockKey()
	run, err := t.runner.RollbackWithExternal(ctx, dryRun, t.stockTasks, &key)
	task.Batch, task.RolledBack, task.Records, task.Warnings = &run.Batch, new(run.RolledBack), run.Records, run.Warnings
	return err
}

func (t tasks) seed(ctx context.Context, task *taskResult, options migration.SeedOptions) error {
	if options.SamplesOnly && !slices.ContainsFunc(t.seeds, func(seed migration.Seed) bool { return seed.Sample }) {
		task.Executed, task.Skipped = new([]string{}), new([]string{})
		return nil
	}
	run, err := t.runner.Seed(ctx, options)
	task.Executed, task.Skipped = new(run.Executed), new(run.Skipped)
	task.SkippedSamples, task.Warnings = new(run.SkippedSamples), run.Warnings
	return err
}

func namesInHistory(history []migration.HistoryRecord, seeds bool) map[string]bool {
	names := make(map[string]bool, len(history))
	for _, record := range history {
		if !seeds || record.Status == "executed" {
			names[record.Name] = true
		}
	}
	return names
}

func sortTaskNames(names []string) {
	order := collate.New(language.English)
	slices.SortFunc(names, func(left, right string) int {
		if comparison := order.CompareString(left, right); comparison != 0 {
			return comparison
		}
		return strings.Compare(left, right)
	})
}
