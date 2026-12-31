// Package stockmysql provisions the MariaDB and MySQL schemas of the Default template.
package stockmysql

import (
	"context"
	"crypto/sha256"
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

	"nocobase.local/server/internal/stockdb/snapshot"
)

//go:embed baseline.json
var baselineJSON []byte

//go:embed mysql-schema.json
var mysqlSchemaJSON []byte

var mysqlSchema = sync.OnceValues(func() ([]snapshot.Object, error) {
	var schema []snapshot.Object
	if err := json.Unmarshal(mysqlSchemaJSON, &schema); err != nil {
		return nil, fmt.Errorf("decode stock MySQL schema: %w", err)
	}
	if len(schema) == 0 {
		return nil, errors.New("invalid stock MySQL schema")
	}
	return schema, nil
})

var baseline = sync.OnceValues(func() (snapshot.Snapshot, error) {
	var data snapshot.Snapshot
	if err := json.Unmarshal(baselineJSON, &data); err != nil {
		return data, fmt.Errorf("decode stock MySQL/MariaDB baseline: %w", err)
	}
	if data.Version != snapshot.Version || data.AppVersion == "" || len(data.Schema) == 0 || len(data.Migrations) == 0 || len(data.Collections) == 0 {
		return data, errors.New("invalid stock MySQL/MariaDB baseline")
	}
	return data, nil
})

// MigrationCatalog returns the migrations represented by the embedded schema.
func MigrationCatalog() ([]snapshot.Migration, error) {
	data, err := baseline()
	return slices.Clone(data.Migrations), err
}

// Install provisions the selected empty database. It returns false, nil if the
// stock baseline is already present and rejects other non-empty databases.
// Seed tasks run separately.
func Install(ctx context.Context, db *sql.DB) (installed bool, err error) {
	return InstallProfile(ctx, db, snapshot.Profile{})
}

func InstallProfile(ctx context.Context, db *sql.DB, profile snapshot.Profile) (installed bool, err error) {
	data, err := baseline()
	if err != nil {
		return false, err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return false, fmt.Errorf("open stock MySQL/MariaDB installation session: %w", err)
	}
	defer conn.Close()

	var database sql.NullString
	var version string
	if err := conn.QueryRowContext(ctx, `SELECT DATABASE(), VERSION()`).Scan(&database, &version); err != nil {
		return false, fmt.Errorf("resolve stock database and server version: %w", err)
	}
	if !strings.Contains(strings.ToLower(version), "mariadb") {
		data.Schema, err = mysqlSchema()
		if err != nil {
			return false, err
		}
	}
	data = profile.Select(data)
	if !database.Valid {
		return false, errors.New("connection has no selected MySQL or MariaDB database")
	}
	name := strings.ToLower(database.String)
	switch name {
	case "mysql", "information_schema", "performance_schema", "sys":
		return false, fmt.Errorf("cannot install the stock MySQL/MariaDB baseline in system database %q", database.String)
	}
	// MySQL limits named locks to 64 characters. Case variants serialize even
	// when the server treats them as distinct database names.
	lock := fmt.Sprintf("%x", sha256.Sum256([]byte("nocobase:stockmysql:"+name)))
	var acquired sql.NullBool
	if err := conn.QueryRowContext(ctx, `SELECT GET_LOCK(?, 30)`, lock).Scan(&acquired); err != nil {
		return false, fmt.Errorf("lock stock MySQL/MariaDB installation: %w", err)
	}
	if !acquired.Valid || !acquired.Bool {
		return false, errors.New("could not acquire stock MySQL/MariaDB installation lock")
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, releaseErr := conn.ExecContext(releaseCtx, `DO RELEASE_LOCK(?)`, lock); releaseErr != nil {
			// Never return a session that might still hold the lock to the pool.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			err = errors.Join(err, fmt.Errorf("release stock MySQL/MariaDB installation lock: %w", releaseErr))
		}
	}()

	objects, err := readObjects(ctx, conn)
	if err != nil {
		return false, fmt.Errorf("inspect database %q: %w", database.String, err)
	}
	if len(objects) != 0 {
		if err := validateExisting(ctx, conn, data, objects); err != nil {
			return false, fmt.Errorf("database %q is non-empty and does not contain the complete stock baseline: %w", database.String, err)
		}
		return false, nil
	}
	if err := install(ctx, conn, data); err != nil {
		return false, err
	}
	return true, nil
}

type schemaObject struct{ kind, name, table string }

func readObjects(ctx context.Context, conn *sql.Conn) (map[schemaObject]bool, error) {
	rows, err := conn.QueryContext(ctx, `
		SELECT IF(TABLE_TYPE = 'BASE TABLE', 'table', TABLE_TYPE), TABLE_NAME, ''
		FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE()
		UNION ALL
		SELECT DISTINCT 'index', INDEX_NAME, TABLE_NAME
		FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = DATABASE()`)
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

func validateExisting(ctx context.Context, conn *sql.Conn, data snapshot.Snapshot, objects map[schemaObject]bool) error {
	for _, object := range data.Schema {
		if !objects[schemaObject{object.Type, object.Name, object.Table}] {
			if object.Table != "" {
				return fmt.Errorf("missing %s %q on %q", object.Type, object.Name, object.Table)
			}
			return fmt.Errorf("missing %s %q", object.Type, object.Name)
		}
	}
	migrations, err := readMigrations(ctx, conn, len(data.Migrations))
	if err != nil {
		return err
	}
	for _, expected := range data.Migrations {
		actual, ok := migrations[expected.Name]
		if !ok {
			return fmt.Errorf("missing migration %q", expected.Name)
		}
		if actual.Package != expected.Package || actual.Checksum != expected.Checksum {
			return fmt.Errorf("migration %q has a different package or checksum", expected.Name)
		}
	}
	collections, err := readCollections(ctx, conn, len(data.Collections))
	if err != nil {
		return err
	}
	for _, expected := range data.Collections {
		if !collections[expected.Name] {
			return fmt.Errorf("missing collection metadata for %q", expected.Name)
		}
	}
	var exists bool
	if err := conn.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM `config_meta` WHERE `id` = 'store')").Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return errors.New("missing configuration store metadata")
	}
	return nil
}

func readMigrations(ctx context.Context, conn *sql.Conn, count int) (map[string]snapshot.Migration, error) {
	rows, err := conn.QueryContext(ctx, "SELECT `name`, `package_name`, `checksum` FROM `__nocobase_migrations`")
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

func readCollections(ctx context.Context, conn *sql.Conn, count int) (map[string]bool, error) {
	rows, err := conn.QueryContext(ctx, "SELECT `name` FROM `__nocobase_collection_metadata`")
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

func install(ctx context.Context, conn *sql.Conn, data snapshot.Snapshot) (err error) {
	// MySQL and MariaDB commit DDL implicitly. Track successful creates while
	// holding the session lock and remove them in reverse dependency order
	// if an ordinary DDL or DML error interrupts this attempt.
	var created []string
	defer func() {
		if err == nil || len(created) == 0 {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		for _, table := range slices.Backward(created) {
			if _, dropErr := conn.ExecContext(cleanupCtx, "DROP TABLE "+table); dropErr != nil {
				err = errors.Join(err, fmt.Errorf("clean up stock table %s: %w", table, dropErr))
				break
			}
		}
	}()
	for _, object := range data.Schema {
		if object.Type != "table" {
			continue // Indexes are part of CREATE TABLE and checked on reinstall.
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// Check cancellation between statements so a canceled Go context does
		// not close the session while the server executes CREATE TABLE.
		ddlCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		_, ddlErr := conn.ExecContext(ddlCtx, object.SQL)
		cancel()
		if ddlErr != nil {
			return fmt.Errorf("create stock table %q: %w", object.Name, ddlErr)
		}
		created = append(created, "`"+strings.ReplaceAll(object.Name, "`", "``")+"`")
	}
	return writeMetadata(ctx, conn, data)
}

func writeMetadata(ctx context.Context, conn *sql.Conn, data snapshot.Snapshot) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin stock MySQL/MariaDB metadata installation: %w", err)
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	migrations, err := tx.PrepareContext(ctx, "INSERT INTO `__nocobase_migrations` (`id`, `package_name`, `name`, `batch`, `checksum`, `executed_at`) VALUES (?, ?, ?, ?, ?, ?)")
	if err != nil {
		return err
	}
	defer migrations.Close()
	for _, migration := range data.Migrations {
		if _, err := migrations.ExecContext(ctx, migration.ID, migration.Package, migration.Name, migration.Batch, migration.Checksum, now); err != nil {
			return fmt.Errorf("record migration %q: %w", migration.Name, err)
		}
	}
	collections, err := tx.PrepareContext(ctx, "INSERT INTO `__nocobase_collection_metadata` (`name`, `document`, `revision`, `created_at`, `updated_at`) VALUES (?, ?, ?, ?, ?)")
	if err != nil {
		return err
	}
	defer collections.Close()
	for _, collection := range data.Collections {
		if _, err := collections.ExecContext(ctx, collection.Name, collection.Document, collection.Revision, now, now); err != nil {
			return fmt.Errorf("record collection %q: %w", collection.Name, err)
		}
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO `config_meta` (`id`, `revision`, `updated_at`) VALUES ('store', ?, ?)", data.ConfigRevision, now); err != nil {
		return fmt.Errorf("record configuration store metadata: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit stock MySQL/MariaDB metadata: %w", err)
	}
	return nil
}
