// Package stockpg provisions the PostgreSQL schema of the Default template.
package stockpg

import (
	"context"
	"database/sql"
	"database/sql/driver"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/stockdb/snapshot"
)

//go:embed baseline.json
var baselineJSON []byte

var baseline = sync.OnceValues(func() (snapshot.Snapshot, error) {
	var data snapshot.Snapshot
	if err := json.Unmarshal(baselineJSON, &data); err != nil {
		return data, fmt.Errorf("decode stock PostgreSQL baseline: %w", err)
	}
	if data.Version != snapshot.Version || data.AppVersion == "" || len(data.Schema) == 0 || len(data.Migrations) == 0 || len(data.Collections) == 0 {
		return data, errors.New("invalid stock PostgreSQL baseline")
	}
	return data, nil
})

// MigrationCatalog returns the migrations represented by the embedded schema.
func MigrationCatalog() ([]snapshot.Migration, error) {
	data, err := baseline()
	return slices.Clone(data.Migrations), err
}

// OwnsTable checks the physical name so alternate collection names cannot bypass the stock schema boundary.
func OwnsTable(table string) (bool, error) {
	data, err := baseline()
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(data.Schema, func(object snapshot.Object) bool {
		return object.Type == "table" && object.Name == table
	}), nil
}

// Install provisions an empty schema or upgrades a recognized release under the installer lock.
// It returns false, nil when the stock baseline is already present.
// Seed tasks run separately.
func Install(ctx context.Context, db *sql.DB) (bool, error) {
	return InstallProfile(ctx, db, snapshot.Profile{})
}

func InstallProfile(ctx context.Context, db *sql.DB, profile snapshot.Profile) (bool, error) {
	data, err := baseline()
	if err != nil {
		return false, err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	var installed bool
	err = migration.WithPostgresGuard(ctx, conn, MigrationLockKey(), 30*time.Second, func() error {
		var err error
		installed, err = installProfile(ctx, conn, profile.Select(data))
		return err
	})
	return installed, err
}

func installProfile(ctx context.Context, conn *sql.Conn, data snapshot.Snapshot) (bool, error) {
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, fmt.Errorf("begin stock PostgreSQL installation: %w", err)
	}
	defer tx.Rollback()

	var schema sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT pg_catalog.current_schema()`).Scan(&schema); err != nil {
		return false, fmt.Errorf("resolve stock PostgreSQL schema: %w", err)
	}
	if !schema.Valid {
		return false, errors.New("PostgreSQL connection has no current schema in its search path")
	}
	if strings.HasPrefix(schema.String, "pg_") || schema.String == "information_schema" {
		return false, fmt.Errorf("cannot install the stock PostgreSQL baseline in system schema %q", schema.String)
	}
	// Restrict lookup to the target schema and place temporary relations last.
	if _, err := tx.ExecContext(ctx, `SELECT pg_catalog.set_config('search_path', pg_catalog.quote_ident($1) || ', pg_temp', true)`, schema.String); err != nil {
		return false, fmt.Errorf("set stock PostgreSQL search path: %w", err)
	}
	objects, err := readObjects(ctx, tx, schema.String)
	if err != nil {
		return false, fmt.Errorf("inspect PostgreSQL schema %q: %w", schema.String, err)
	}
	installed := len(objects) == 0
	if installed {
		if err := install(ctx, tx, data); err != nil {
			return false, fmt.Errorf("install stock PostgreSQL database: %w", err)
		}
	} else {
		installed, err = upgrade(ctx, conn, tx, schema.String, data, objects)
		if err != nil {
			return false, fmt.Errorf("existing PostgreSQL database does not contain the stock baseline: %w", err)
		}
		return installed, nil
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit stock PostgreSQL installation: %w", err)
	}
	return installed, nil
}

func withSchema(ctx context.Context, conn *sql.Conn, schema string, run func() error) (err error) {
	var previous string
	if err := conn.QueryRowContext(ctx, `SHOW search_path`).Scan(&previous); err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, reset := conn.ExecContext(cleanup, `SELECT pg_catalog.set_config('search_path',$1,false)`, previous); reset != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			err = errors.Join(err, reset)
		}
	}()
	if _, err := conn.ExecContext(ctx, `SELECT pg_catalog.set_config('search_path',pg_catalog.quote_ident($1) || ', pg_temp',false)`, schema); err != nil {
		return err
	}
	return run()
}

type schemaObject struct{ kind, name, table string }

func readObjects(ctx context.Context, tx *sql.Tx, schema string) (map[schemaObject]bool, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT CASE c.relkind WHEN 'r' THEN 'table' WHEN 'S' THEN 'sequence' WHEN 'i' THEN 'index' ELSE 'relation' END,
		       c.relname::text, coalesce(t.relname::text, '')
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		LEFT JOIN pg_index i ON i.indexrelid = c.oid AND i.indisvalid
		LEFT JOIN pg_class t ON t.oid = i.indrelid
		WHERE n.nspname = $1
		UNION ALL
		SELECT 'constraint', con.conname::text, c.relname::text
		FROM pg_constraint con JOIN pg_class c ON c.oid = con.conrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND con.convalidated
		UNION ALL
		SELECT 'sequence ownership', s.relname::text, t.relname::text
		FROM pg_depend d JOIN pg_class s ON s.oid = d.objid AND s.relkind = 'S'
		JOIN pg_namespace n ON n.oid = s.relnamespace
		JOIN pg_class t ON t.oid = d.refobjid
		WHERE n.nspname = $1 AND d.classid = 'pg_class'::regclass
		  AND d.refclassid = 'pg_class'::regclass AND d.deptype = 'a' AND d.refobjsubid > 0
		UNION ALL
		SELECT 'routine', p.proname::text, '' FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = $1
		UNION ALL
		SELECT 'type', t.typname::text, '' FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace WHERE n.nspname = $1`, schema)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	objects := make(map[schemaObject]bool)
	for rows.Next() {
		var object schemaObject
		if err := rows.Scan(&object.kind, &object.name, &object.table); err != nil {
			return nil, err
		}
		objects[object] = true
	}
	return objects, rows.Err()
}

func validateExisting(ctx context.Context, tx *sql.Tx, data snapshot.Snapshot, objects map[schemaObject]bool) error {
	var authChecked bool
	var suffix string
	for _, object := range data.Schema {
		if !objects[schemaObject{object.Type, object.Name, object.Table}] {
			if object.Table == "two_factor" || object.Table == "user" && strings.HasPrefix(object.Name, "usr_live_") {
				if !authChecked {
					var err error
					suffix, err = authSuffix(ctx, tx)
					if err != nil {
						return err
					}
					if err := validateFactorColumns(ctx, tx); err != nil {
						return err
					}
					authChecked = true
				}
				if objects[schemaObject{object.Type, object.Name + suffix, object.Table}] || object.Name == userIndex && objects[schemaObject{"index", userIndex + "_only" + suffix, "two_factor"}] {
					continue
				}
				if object.Table == "two_factor" && !objects[schemaObject{"index", secretIndex + suffix, "two_factor"}] && !objects[schemaObject{"index", userIndex + suffix, "two_factor"}] && !objects[schemaObject{"index", userIndex + "_only" + suffix, "two_factor"}] {
					continue
				}
			}
			if object.Table == "" {
				return fmt.Errorf("missing %s %q", object.Type, object.Name)
			}
			return fmt.Errorf("missing %s %q on %q", object.Type, object.Name, object.Table)
		}
	}
	collections, err := readCollections(ctx, tx, len(data.Collections))
	if err != nil {
		return err
	}
	for _, collection := range data.Collections {
		if !collections[collection.Name] {
			return fmt.Errorf("missing collection metadata for %q", collection.Name)
		}
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM config_meta WHERE id = 'store')`).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return errors.New("missing configuration store metadata")
	}
	return nil
}

func readMigrations(ctx context.Context, tx *sql.Tx, count int) (map[string]snapshot.Migration, error) {
	rows, err := tx.QueryContext(ctx, `SELECT name, package_name, checksum FROM __nocobase_migrations`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	migrations := make(map[string]snapshot.Migration, count)
	for rows.Next() {
		var migration snapshot.Migration
		if err := rows.Scan(&migration.Name, &migration.Package, &migration.Checksum); err != nil {
			return nil, err
		}
		migrations[migration.Name] = migration
	}
	return migrations, rows.Err()
}

func readCollections(ctx context.Context, tx migration.Conn, count int) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT name FROM __nocobase_collection_metadata`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	collections := make(map[string]bool, count)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		collections[name] = true
	}
	return collections, rows.Err()
}

func install(ctx context.Context, tx *sql.Tx, data snapshot.Snapshot) error {
	for _, object := range data.Schema {
		if _, err := tx.ExecContext(ctx, object.SQL); err != nil {
			return fmt.Errorf("create %s %q: %w", object.Type, object.Name, err)
		}
	}

	now := time.Now().UTC()
	if err := insertMigrations(ctx, tx, data.Migrations, now); err != nil {
		return err
	}
	if err := insertCollections(ctx, tx, data.Collections, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO config_meta (id, revision, updated_at) VALUES ('store', $1, $2)`, data.ConfigRevision, now); err != nil {
		return fmt.Errorf("record configuration store metadata: %w", err)
	}
	return nil
}

func insertMigrations(ctx context.Context, tx *sql.Tx, migrations []snapshot.Migration, timestamp time.Time) error {
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO __nocobase_migrations
		(id, package_name, name, batch, checksum, executed_at) VALUES ($1, $2, $3, $4, $5, $6)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	var lastID int64
	for _, migration := range migrations {
		if _, err := stmt.ExecContext(ctx, migration.ID, migration.Package, migration.Name, migration.Batch, migration.Checksum, timestamp); err != nil {
			return fmt.Errorf("record migration %q: %w", migration.Name, err)
		}
		lastID = max(lastID, migration.ID)
	}
	// Explicit ledger IDs do not advance the migration sequence. RESTART is
	// transactional and leaves its next value above the installed records.
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`ALTER SEQUENCE __nocobase_migrations_id_seq RESTART WITH %d`, lastID+1)); err != nil {
		return fmt.Errorf("advance migration sequence: %w", err)
	}
	return nil
}

func insertCollections(ctx context.Context, tx *sql.Tx, collections []snapshot.Collection, timestamp time.Time) error {
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO __nocobase_collection_metadata
		(name, document, revision, created_at, updated_at) VALUES ($1, $2, $3, $4, $4)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, collection := range collections {
		if _, err := stmt.ExecContext(ctx, collection.Name, collection.Document, collection.Revision, timestamp); err != nil {
			return fmt.Errorf("record collection %q: %w", collection.Name, err)
		}
	}
	return nil
}
