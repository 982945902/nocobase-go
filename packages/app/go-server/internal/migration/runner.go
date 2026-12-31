package migration

import (
	"context"
	"fmt"
	"strings"
	"time"
)

func (r *Runner) Latest(ctx context.Context) (RunResult, error) {
	return r.runMigrations(ctx, r.migrations)
}

func (r *Runner) UpTo(ctx context.Context, name string) (RunResult, error) {
	if strings.TrimSpace(name) == "" {
		return RunResult{}, fmt.Errorf("migration target name must be non-empty")
	}
	for i, task := range r.migrations {
		if task.Name == name {
			return r.runMigrations(ctx, r.migrations[:i+1])
		}
	}
	return RunResult{}, fmt.Errorf("migration target %q was not found", name)
}

func (r *Runner) runMigrations(ctx context.Context, tasks []Migration) (RunResult, error) {
	result := RunResult{Executed: []string{}, Skipped: []string{}, Warnings: []Warning{}}
	l := r.migrationLedger
	err := r.withLease(ctx, l, func(lock lease) error {
		var history []HistoryRecord
		err := lock.step(ctx, func(conn Conn) (err error) {
			history, err = l.prepare(ctx, conn)
			if err != nil {
				return err
			}
			var upgrades []Warning
			result.Warnings, upgrades, err = r.validateMigrations(history, 0)
			if err != nil {
				return err
			}
			return l.updateChecksums(ctx, conn, upgrades)
		})
		if err != nil {
			return err
		}
		applied := make(map[string]struct{}, len(history))
		for _, record := range history {
			applied[record.Name] = struct{}{}
		}
		result.Batch = latestBatch(history)
		batch := result.Batch + 1
		for _, task := range tasks {
			if _, exists := applied[task.Name]; exists {
				result.Skipped = append(result.Skipped, task.Name)
			}
		}
		for _, task := range tasks {
			if _, exists := applied[task.Name]; exists {
				continue
			}
			if r.options.MigrationFilter != nil && !r.options.MigrationFilter(task.Source) {
				continue
			}
			shouldRun := true
			var started time.Time
			err := lock.task(ctx, task.NonTransactional, func(conn Conn) error {
				if task.ShouldRun != nil {
					var err error
					shouldRun, err = task.ShouldRun(ctx, conn)
					if err != nil || !shouldRun {
						return err
					}
				}
				started = time.Now()
				return task.Up(ctx, conn)
			}, func(conn Conn) error {
				if !shouldRun {
					return nil
				}
				return l.record(ctx, conn, task.Source, batch, nil, started)
			})
			if err != nil {
				return fmt.Errorf("apply migration %q: %w", task.Name, err)
			}
			if !shouldRun {
				result.Skipped = append(result.Skipped, task.Name)
				continue
			}
			result.Batch = batch
			result.Executed = append(result.Executed, task.Name)
		}
		return nil
	})
	return result, err
}

func (r *Runner) Seed(ctx context.Context, options SeedOptions) (SeedResult, error) {
	result := SeedResult{Executed: []string{}, Skipped: []string{}, SkippedSamples: []string{}, Warnings: []Warning{}}
	l := r.seedLedger
	err := r.withLease(ctx, l, func(lock lease) error {
		var history []HistoryRecord
		err := lock.step(ctx, func(conn Conn) (err error) {
			history, err = l.prepare(ctx, conn)
			if err != nil || options.SamplesOnly {
				return err
			}
			mismatches, upgrades := checksumChanges(r.seedSources, history)
			result.Warnings = mismatches
			if r.options.OnChecksumMismatch == Error && len(mismatches) > 0 {
				return mismatchError("seed", mismatches[0])
			}
			return l.updateChecksums(ctx, conn, upgrades)
		})
		if err != nil {
			return err
		}
		recorded := make(map[string]*HistoryRecord, len(history))
		for i := range history {
			recorded[history[i].Name] = &history[i]
		}
		for _, task := range r.seeds {
			if options.SamplesOnly && !task.Sample {
				continue
			}
			previous := recorded[task.Name]
			if previous != nil && previous.Status == executed {
				result.Skipped = append(result.Skipped, task.Name)
				continue
			}
			if options.Filter != nil && !options.Filter(task.Source) {
				continue
			}
			if task.Sample && !options.SamplesOnly && !options.SamplesEnabled {
				result.SkippedSamples = append(result.SkippedSamples, task.Name)
				continue
			}
			var started time.Time
			err := lock.task(ctx, task.NonTransactional, func(conn Conn) error {
				started = time.Now()
				return task.Run(ctx, conn)
			}, func(conn Conn) error {
				return l.record(ctx, conn, task.Source, 0, previous, started)
			})
			if err != nil {
				return fmt.Errorf("apply seed %q: %w", task.Name, err)
			}
			result.Executed = append(result.Executed, task.Name)
		}
		return nil
	})
	return result, err
}

func (r *Runner) Rollback(ctx context.Context, dryRun bool) (RollbackResult, error) {
	return r.RollbackWithExternal(ctx, dryRun, nil, nil)
}

// RollbackWithExternal admits sources whose forward path is managed by a
// separate PostgreSQL installer. Its lock coordinates with that installer.
// A known external source without a captured down blocks the entire batch.
func (r *Runner) RollbackWithExternal(ctx context.Context, dryRun bool, external []Migration, installerLock *[2]int32) (RollbackResult, error) {
	result := RollbackResult{DryRun: dryRun, RolledBack: []string{}, Records: []HistoryRecord{}, Warnings: []Warning{}}
	l := r.migrationLedger
	local := r.migrationSources
	byName := make(map[string]Migration, len(r.migrations)+len(external))
	for _, task := range r.migrations {
		byName[task.Name] = task
	}
	if len(external) > 0 {
		if !l.postgres || installerLock == nil {
			return result, fmt.Errorf("external migration rollback requires PostgreSQL and the installer lock")
		}
		check := *r
		check.migrationSources = make(map[string]Source, len(r.migrationSources)+len(external))
		for name, source := range r.migrationSources {
			check.migrationSources[name] = source
		}
		for _, task := range external {
			if err := register("migration", &task.Source, check.migrationSources); err != nil {
				return result, err
			}
			byName[task.Name] = task
		}
		r = &check
	}
	plan := func(history []HistoryRecord) error {
		result.Batch = latestBatch(history)
		if result.Batch == 0 {
			return nil
		}
		var problems []string
		for i := len(history) - 1; i >= 0; i-- {
			record := history[i]
			if record.Batch != result.Batch {
				continue
			}
			result.Records = append(result.Records, record)
			task, found := byName[record.Name]
			if _, managed := local[record.Name]; found && !managed {
				if task.PackageName != record.PackageName {
					problems = append(problems, missingMessage(record))
					continue
				}
				if task.Checksum != record.Checksum {
					problems = append(problems, mismatchError("migration", Warning{
						PackageName: record.PackageName, Name: record.Name, RecordedChecksum: record.Checksum, SourceChecksum: task.Checksum,
					}).Error())
					continue
				}
			}
			switch {
			case !found:
				problems = append(problems, missingMessage(record))
			case task.Irreversible:
				problems = append(problems, fmt.Sprintf("migration %q is irreversible (package %q)", record.Name, record.PackageName))
			case task.Down == nil:
				problems = append(problems, fmt.Sprintf("migration %q has no supported PostgreSQL down (package %q)", record.Name, record.PackageName))
			}
		}
		if len(problems) > 0 {
			return fmt.Errorf("cannot roll back migration batch %d:\n%s", result.Batch, strings.Join(problems, "\n"))
		}
		var err error
		result.Warnings, _, err = r.validateMigrations(history, result.Batch)
		return err
	}
	if dryRun {
		history, err := r.History(ctx)
		if err != nil {
			return result, err
		}
		if err := plan(history); err != nil {
			return result, err
		}
		for _, record := range result.Records {
			result.RolledBack = append(result.RolledBack, record.Name)
		}
		return result, nil
	}
	execute := func(lock lease) error {
		err := lock.step(ctx, func(conn Conn) error {
			history, err := l.prepare(ctx, conn)
			if err != nil {
				return err
			}
			if err := plan(history); err != nil {
				return err
			}
			_, upgrades := checksumChanges(r.migrationSources, result.Records)
			return l.updateChecksums(ctx, conn, upgrades)
		})
		if err != nil {
			return err
		}
		for _, record := range result.Records {
			task := byName[record.Name]
			err := lock.task(ctx, task.NonTransactional, func(conn Conn) error {
				return task.Down(ctx, conn)
			}, func(conn Conn) error {
				return l.remove(ctx, conn, record)
			})
			if err != nil {
				return fmt.Errorf("roll back migration %q: %w", record.Name, err)
			}
			result.RolledBack = append(result.RolledBack, record.Name)
		}
		return nil
	}
	err := r.withLease(ctx, l, func(lock lease) error {
		if len(external) == 0 {
			return execute(lock)
		}
		return lock.guardedSession(ctx, installerLock, execute)
	})
	return result, err
}

func (r *Runner) Repair(ctx context.Context, options RepairOptions) (RepairResult, error) {
	result := RepairResult{DryRun: options.DryRun, Repaired: []Warning{}}
	l := r.ledger(options.Seeds)
	sources := r.migrationSources
	if options.Seeds {
		sources = r.seedSources
	}
	if options.DryRun {
		history, err := l.read(ctx, r.db)
		if err == nil {
			result.Repaired, _ = checksumChanges(sources, history)
		}
		return result, err
	}
	err := r.withLease(ctx, l, func(lock lease) error {
		return lock.step(ctx, func(conn Conn) error {
			history, err := l.prepare(ctx, conn)
			if err != nil {
				return err
			}
			result.Repaired, _ = checksumChanges(sources, history)
			return l.updateChecksums(ctx, conn, result.Repaired)
		})
	})
	return result, err
}

func (l ledger) prepare(ctx context.Context, conn Conn) ([]HistoryRecord, error) {
	if err := l.ensure(ctx, conn); err != nil {
		return nil, err
	}
	return l.read(ctx, conn)
}

func (r *Runner) ledger(seeds bool) ledger {
	if seeds {
		return r.seedLedger
	}
	return r.migrationLedger
}

func (r *Runner) validateMigrations(history []HistoryRecord, rollbackBatch int) ([]Warning, []Warning, error) {
	warnings := []Warning{}
	byName := make(map[string]int, len(history))
	for _, record := range history {
		byName[record.Name] = record.Batch
		if _, found := r.migrationSources[record.Name]; found {
			continue
		}
		if rollbackBatch == 0 {
			if _, participating := r.packages[record.PackageName]; !participating {
				continue
			}
			if newest := r.newest[record.PackageName]; newest != "" && version(record.Name) > version(newest) {
				return nil, nil, fmt.Errorf("%s The database is newer than the code (newest source %q)", missingMessage(record), newest)
			}
			if r.options.OnMissingSource == Error {
				return nil, nil, fmt.Errorf("%s", missingMessage(record))
			}
		}
		warnings = append(warnings, Warning{Kind: missingSource, PackageName: record.PackageName, Name: record.Name})
	}
	mismatches, upgrades := checksumChanges(r.migrationSources, history)
	for _, mismatch := range mismatches {
		if r.options.OnChecksumMismatch == Error && (rollbackBatch == 0 || byName[mismatch.Name] == rollbackBatch) {
			return nil, nil, mismatchError("migration", mismatch)
		}
	}
	return append(warnings, mismatches...), upgrades, nil
}

func latestBatch(history []HistoryRecord) int {
	batch := 0
	for _, record := range history {
		batch = max(batch, record.Batch)
	}
	return batch
}

func missingMessage(record HistoryRecord) string {
	return fmt.Sprintf("executed migration %q is missing from migration sources (package %q).", record.Name, record.PackageName)
}
