package migration

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
)

// Change identifies an exact persisted checksum that a reviewed repair may replace.
type Change struct {
	Kind             string `json:"kind"`
	Package          string `json:"package"`
	Name             string `json:"name"`
	RecordedChecksum string `json:"recordedChecksum"`
	SourceChecksum   string `json:"sourceChecksum"`
}

type Preview struct {
	Connection       string   `json:"connection"`
	Pending          int      `json:"pending"`
	AutomaticRepairs int      `json:"automaticRepairs,omitempty"`
	Changes          []Change `json:"changes"`
}

// Preview reads a consistent history snapshot and counts registered pending tasks.
// Conditional tasks are counted before their execution-time predicates run.
func (r *Runner) Preview(ctx context.Context, stock []Source) (Preview, error) {
	l := r.migrationLedger
	if l.oracle {
		migrations, seeds, err := r.readOraclePlanHistories(ctx)
		if err != nil {
			return Preview{}, err
		}
		return r.plan(stock, migrations, seeds)
	}
	options := sql.TxOptions{ReadOnly: true}
	switch {
	case l.postgres || l.mysql:
		options.Isolation = sql.LevelRepeatableRead
	case l.mssql:
		// SERIALIZABLE gives a stable preview without enabling snapshot isolation on the database.
		options = sql.TxOptions{Isolation: sql.LevelSerializable}
	}
	tx, err := r.db.BeginTx(ctx, &options)
	if err != nil {
		return Preview{}, err
	}
	defer tx.Rollback()
	migrations, seeds, err := r.readPlanHistories(ctx, tx)
	if err != nil {
		return Preview{}, err
	}
	result, err := r.plan(stock, migrations, seeds)
	if err != nil {
		return result, err
	}
	return result, tx.Commit()
}

func (r *Runner) readPlanHistories(ctx context.Context, conn Conn) ([]HistoryRecord, []HistoryRecord, error) {
	m, err := r.migrationLedger.read(ctx, conn)
	if err != nil {
		return nil, nil, err
	}
	s, err := r.seedLedger.read(ctx, conn)
	return m, s, err
}

func (r *Runner) plan(stock []Source, migrations, seeds []HistoryRecord) (Preview, error) {
	migrationSources := maps.Clone(r.migrationSources)
	for _, source := range stock {
		if existing, ok := migrationSources[source.Name]; ok && (existing.PackageName != source.PackageName || existing.Checksum != source.Checksum) {
			return Preview{}, fmt.Errorf("conflicting migration source %q", source.Name)
		}
		migrationSources[source.Name] = source
	}
	check := *r
	check.migrationSources = migrationSources
	check.options.OnChecksumMismatch = Warn
	if _, _, err := check.validateMigrations(migrations, 0); err != nil {
		return Preview{}, err
	}
	result := Preview{Changes: []Change{}}
	m, automatic := checksumChanges(migrationSources, migrations)
	// Stock install validates recorded artifact checksums verbatim. It does not auto-upgrade them.
	for _, item := range automatic {
		if _, extension := r.migrationSources[item.Name]; !extension {
			m = append(m, item)
		} else {
			result.AutomaticRepairs++
		}
	}
	s, autoSeeds := checksumChanges(r.seedSources, seeds)
	result.AutomaticRepairs += len(autoSeeds)
	for _, item := range m {
		result.Changes = append(result.Changes, changeOf("migration", item))
	}
	for _, item := range s {
		result.Changes = append(result.Changes, changeOf("seed", item))
	}
	slices.SortFunc(result.Changes, func(a, b Change) int {
		if a.Kind != b.Kind {
			if a.Kind < b.Kind {
				return -1
			}
			return 1
		}
		if a.Package != b.Package {
			if a.Package < b.Package {
				return -1
			}
			return 1
		}
		if a.Name < b.Name {
			return -1
		}
		if a.Name > b.Name {
			return 1
		}
		return 0
	})
	applied := make(map[string]bool, len(migrations))
	for _, row := range migrations {
		applied[row.Name] = true
	}
	for _, task := range stock {
		if !applied[task.Name] {
			result.Pending++
		}
	}
	for _, task := range r.migrations {
		if !applied[task.Name] && (r.options.MigrationFilter == nil || r.options.MigrationFilter(task.Source)) {
			result.Pending++
		}
	}
	seeded := make(map[string]bool, len(seeds))
	for _, row := range seeds {
		if row.Status == executed {
			seeded[row.Name] = true
		}
	}
	for _, task := range r.seeds {
		if !task.Sample && !seeded[task.Name] {
			result.Pending++
		}
	}
	return result, nil
}
func changeOf(kind string, w Warning) Change {
	return Change{Kind: kind, Package: w.PackageName, Name: w.Name, RecordedChecksum: w.RecordedChecksum, SourceChecksum: w.SourceChecksum}
}

// RepairApproved rechecks the plan under both task leases and writes only when
// it exactly matches the reviewed changes. Both ledger updates commit together.
func (r *Runner) RepairApproved(ctx context.Context, stock []Source, approved []Change) error {
	if len(approved) == 0 {
		return fmt.Errorf("no checksum changes were approved")
	}
	return r.withLease(ctx, r.migrationLedger, func(m lease) error {
		return r.withLease(ctx, r.seedLedger, func(s lease) error {
			return m.step(ctx, func(conn Conn) error {
				state, err := s.readLockRow(ctx, conn, s.postgres || s.mysql || s.oracle || s.mssql)
				if err != nil {
					return err
				}
				if state == nil || state.LockedBy != s.owner {
					return fmt.Errorf("seed task lease was lost during checksum repair")
				}
				migrations, seeds, err := r.readPlanHistories(ctx, conn)
				if err != nil {
					return err
				}
				result, err := r.plan(stock, migrations, seeds)
				if err != nil {
					return err
				}
				if !slices.Equal(approved, result.Changes) {
					return fmt.Errorf("checksum repair plan changed after approval")
				}
				var migrationUpdates, seedUpdates []Warning
				for _, change := range approved {
					update := Warning{PackageName: change.Package, Name: change.Name, RecordedChecksum: change.RecordedChecksum, SourceChecksum: change.SourceChecksum}
					if change.Kind == "seed" {
						seedUpdates = append(seedUpdates, update)
					} else {
						migrationUpdates = append(migrationUpdates, update)
					}
				}
				// Legacy schema upgrades run before checksum writes. Re-lock the lease
				// rows on dialects where DDL can commit implicitly.
				for _, item := range []struct {
					ledger  ledger
					updates []Warning
				}{
					{r.migrationLedger, migrationUpdates}, {r.seedLedger, seedUpdates},
				} {
					if len(item.updates) > 0 {
						if err = item.ledger.ensure(ctx, conn); err != nil {
							return err
						}
					}
				}
				if m.implicitDDL() {
					if err = m.touch(ctx, conn); err != nil {
						return err
					}
					if err = s.touch(ctx, conn); err != nil {
						return err
					}
				}
				if err = r.migrationLedger.updateChecksums(ctx, conn, migrationUpdates); err != nil {
					return err
				}
				return r.seedLedger.updateChecksums(ctx, conn, seedUpdates)
			})
		})
	})
}
