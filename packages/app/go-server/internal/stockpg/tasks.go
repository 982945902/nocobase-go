package stockpg

import (
	"context"
	_ "embed"
	"fmt"
	"sync"
	"time"

	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/stockdb"
	"nocobase.local/server/internal/stockdb/snapshot"
	"nocobase.local/server/internal/tsdatabase"
)

//go:embed tasks.json
var stockTasksJSON []byte

var stockTasks = sync.OnceValues(func() (map[string]migration.Migration, error) {
	data, err := baseline()
	if err != nil {
		return nil, err
	}
	captured, err := tsdatabase.LoadStockMigrations(stockTasksJSON)
	if err != nil {
		return nil, fmt.Errorf("decode stock PostgreSQL migration actions: %w", err)
	}
	byName := make(map[string]migration.Migration, len(captured))
	for _, task := range captured {
		if _, duplicate := byName[task.Name]; duplicate {
			return nil, fmt.Errorf("duplicate captured stock PostgreSQL migration %q", task.Name)
		}
		if task.Down == nil && !task.Irreversible {
			switch task.Name {
			case peopleIndexes:
				task.Up, task.Down = changePeopleIndexes(true), changePeopleIndexes(false)
			case twoFactorMigration:
				task.Up, task.Down = installTwoFactor(data), removeTwoFactor
			case "202610310001_ag_retire_pending_runner_agents":
				task.Up = retirePendingRunners
				// The published down neither restores deleted agents nor reactivates disabled ones.
				task.Down = func(context.Context, migration.Conn) error { return nil }
			case rulesToStore:
				task.Up = copyKeyRules
				// The published down keeps the store values, which may have been edited since the upgrade.
				task.Down = func(context.Context, migration.Conn) error { return nil }
			default:
				if grant, ok := stockdb.PostgresGrantActions(task.Name); ok {
					if err := bindGrantMigration(&task, grant, data); err != nil {
						return nil, err
					}
				}
			}
		}
		if task.Up == nil || task.Down == nil && !task.Irreversible {
			return nil, fmt.Errorf("missing stock PostgreSQL migration action for %q", task.Name)
		}
		byName[task.Name] = task
	}
	for _, entry := range data.Migrations {
		task, ok := byName[entry.Name]
		if !ok || task.PackageName != entry.Package || task.Checksum != entry.Checksum {
			return nil, fmt.Errorf("captured stock PostgreSQL migration %q does not match the catalog", entry.Name)
		}
	}
	if len(byName) != len(data.Migrations) {
		return nil, fmt.Errorf("captured stock PostgreSQL migrations contain unknown sources")
	}
	return byName, nil
})

func bindGrantMigration(task *migration.Migration, grant stockdb.GrantActions, data snapshot.Snapshot) error {
	task.Up, task.Down = grant.Up, grant.Down
	if grant.Collection == "" {
		return nil
	}
	var metadata snapshot.Collection
	for _, c := range data.Collections {
		if c.Name == grant.Collection {
			metadata = c
			break
		}
	}
	var ddl []string
	for _, obj := range data.Schema {
		if obj.Type == "table" && obj.Name == grant.Table || obj.Table == grant.Table {
			ddl = append(ddl, obj.SQL)
		}
	}
	if metadata.Name == "" || len(ddl) == 0 {
		return fmt.Errorf("missing journal schema for %s", task.Name)
	}
	task.Up = func(ctx context.Context, conn migration.Conn) error {
		var exists bool
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM __nocobase_collection_metadata WHERE name=$1)`, grant.Collection).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			for _, statement := range ddl {
				if _, err := conn.ExecContext(ctx, statement); err != nil {
					return err
				}
			}
			if _, err := conn.ExecContext(ctx, `INSERT INTO __nocobase_collection_metadata(name, document, revision, created_at, updated_at) VALUES ($1,$2,$3,$4,$4)`, metadata.Name, metadata.Document, metadata.Revision, time.Now().UTC()); err != nil {
				return err
			}
		}
		return grant.Up(ctx, conn)
	}
	task.Down = func(ctx context.Context, conn migration.Conn) error {
		if err := grant.Down(ctx, conn); err != nil {
			return err
		}
		var remaining bool
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+grant.Table+`)`).Scan(&remaining); err != nil {
			return err
		}
		if remaining {
			return fmt.Errorf("authorization journal %s still contains other changes", grant.Collection)
		}
		if _, err := conn.ExecContext(ctx, `DROP TABLE `+grant.Table); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, `DELETE FROM __nocobase_collection_metadata WHERE name=$1`, grant.Collection)
		return err
	}
	return nil
}

// RollbackCatalog returns the known stock sources for the selected profile.
// A nil Down indicates a source whose native rollback is unavailable.
func RollbackCatalog(profile snapshot.Profile) ([]migration.Migration, error) {
	data, err := baseline()
	if err != nil {
		return nil, err
	}
	captured, err := stockTasks()
	if err != nil {
		return nil, err
	}
	catalog := profile.Migrations(data.Migrations)
	result := make([]migration.Migration, 0, len(catalog))
	for _, entry := range catalog {
		result = append(result, captured[entry.Name])
	}
	return result, nil
}

func MigrationLockKey() [2]int32 { return [2]int32{1301294914, 1346850390} }
