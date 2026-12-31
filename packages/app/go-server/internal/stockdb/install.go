// Package stockdb provisions the SQLite schema of the Default template.
package stockdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"nocobase.local/server/internal/stockdb/snapshot"
)

//go:embed baseline.json
var baselineJSON []byte

var baseline = sync.OnceValues(func() (snapshot.Snapshot, error) {
	var data snapshot.Snapshot
	if err := json.Unmarshal(baselineJSON, &data); err != nil {
		return data, fmt.Errorf("decode stock SQLite baseline: %w", err)
	}
	if data.Version != snapshot.Version || data.AppVersion == "" || len(data.Schema) == 0 || len(data.Migrations) == 0 || len(data.Collections) == 0 {
		return data, errors.New("invalid stock SQLite baseline")
	}
	return data, nil
})

// MigrationCatalog returns the migrations represented by the embedded schema.
func MigrationCatalog() ([]snapshot.Migration, error) {
	data, err := baseline()
	return slices.Clone(data.Migrations), err
}

// Install provisions an empty SQLite main database or upgrades a supported
// historical Default template database. It reports whether the database changed.
// Seed tasks run separately.
// Configure a SQLite busy timeout if several processes can start together.
func Install(ctx context.Context, db *sql.DB) (installed bool, err error) {
	return InstallProfile(ctx, db, snapshot.Profile{})
}

func InstallProfile(ctx context.Context, db *sql.DB, profile snapshot.Profile) (installed bool, err error) {
	data, err := baseline()
	if err != nil {
		return false, err
	}
	data = profile.Select(data)
	conn, err := db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()

	// Reserve the writer before examining the schema. This keeps independent
	// processes from both observing an empty database and applying the baseline.
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return false, fmt.Errorf("begin stock SQLite installation: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			if _, rollbackErr := conn.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`); rollbackErr != nil {
				// A connection with an uncertain transaction state cannot go back in the pool.
				_ = conn.Raw(func(any) error { return driver.ErrBadConn })
				err = errors.Join(err, fmt.Errorf("roll back stock SQLite installation: %w", rollbackErr))
			}
		}
	}()

	objects, err := schemaObjects(ctx, conn)
	if err != nil {
		return false, fmt.Errorf("inspect SQLite schema: %w", err)
	}
	changed := len(objects) == 0
	if changed {
		if err := install(ctx, conn, data); err != nil {
			return false, fmt.Errorf("install stock SQLite database: %w", err)
		}
	} else {
		changed, err = upgrade(ctx, conn, data, objects)
		if err != nil {
			return false, fmt.Errorf("existing SQLite database does not match a supported stock baseline: %w", err)
		}
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return false, fmt.Errorf("commit stock SQLite installation: %w", err)
	}
	committed = true
	return changed, nil
}

type schemaObject struct{ kind, name string }

func schemaObjects(ctx context.Context, conn *sql.Conn) (map[schemaObject]string, error) {
	rows, err := conn.QueryContext(ctx, `SELECT type, name, tbl_name FROM main.sqlite_schema WHERE substr(name, 1, 7) <> 'sqlite_'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	objects := make(map[schemaObject]string)
	for rows.Next() {
		var object schemaObject
		var table string
		if err := rows.Scan(&object.kind, &object.name, &table); err != nil {
			return nil, err
		}
		objects[object] = table
	}
	return objects, rows.Err()
}

func validateSchema(ctx context.Context, conn *sql.Conn, data snapshot.Snapshot, objects map[schemaObject]string) error {
	for _, object := range data.Schema {
		if objects[schemaObject{object.Type, object.Name}] != object.Table {
			return fmt.Errorf("missing %s %q on %q", object.Type, object.Name, object.Table)
		}
	}
	rows, err := conn.QueryContext(ctx, `SELECT name FROM main.__nocobase_collection_metadata`)
	if err != nil {
		return err
	}
	defer rows.Close()
	collections := make(map[string]bool, len(data.Collections))
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		collections[name] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, collection := range data.Collections {
		if !collections[collection.Name] {
			return fmt.Errorf("missing collection metadata for %q", collection.Name)
		}
	}
	var exists bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM main.config_meta WHERE id = 'store')`).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return errors.New("missing configuration store metadata")
	}
	return nil
}

func install(ctx context.Context, conn *sql.Conn, data snapshot.Snapshot) error {
	for _, object := range data.Schema {
		if _, err := conn.ExecContext(ctx, object.SQL); err != nil {
			return fmt.Errorf("create %s %q: %w", object.Type, object.Name, err)
		}
	}
	now := time.Now().UTC()
	if err := insertMigrations(ctx, conn, data.Migrations, now.UnixMilli()); err != nil {
		return err
	}
	if err := insertCollections(ctx, conn, data.Collections, now.UnixMilli()); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO main.config_meta (id, revision, updated_at) VALUES ('store', ?, ?)`,
		data.ConfigRevision, now.Format("2006-01-02T15:04:05.000Z")); err != nil {
		return fmt.Errorf("record configuration store metadata: %w", err)
	}
	var table, parent string
	err := conn.QueryRowContext(ctx, `SELECT "table", parent FROM pragma_foreign_key_check`).Scan(&table, &parent)
	if err == nil {
		return fmt.Errorf("foreign key check failed for %q referencing %q", table, parent)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("check stock SQLite foreign keys: %w", err)
	}
	return nil
}

func insertMigrations(ctx context.Context, conn *sql.Conn, migrations []snapshot.Migration, timestamp int64) error {
	stmt, err := conn.PrepareContext(ctx, `INSERT INTO main.__nocobase_migrations
		(id, package_name, name, batch, checksum, executed_at) VALUES (?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, migration := range migrations {
		if _, err := stmt.ExecContext(ctx, migration.ID, migration.Package, migration.Name, migration.Batch, migration.Checksum, timestamp); err != nil {
			return fmt.Errorf("record migration %q: %w", migration.Name, err)
		}
	}
	return nil
}

func insertCollections(ctx context.Context, conn *sql.Conn, collections []snapshot.Collection, timestamp int64) error {
	stmt, err := conn.PrepareContext(ctx, `INSERT INTO main.__nocobase_collection_metadata
		(name, document, revision, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, collection := range collections {
		if _, err := stmt.ExecContext(ctx, collection.Name, collection.Document, collection.Revision, timestamp, timestamp); err != nil {
			return fmt.Errorf("record collection %q: %w", collection.Name, err)
		}
	}
	return nil
}
