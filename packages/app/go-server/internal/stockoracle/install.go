// Package stockoracle provisions the Default template schema for Oracle.
package stockoracle

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	goora "github.com/sijms/go-ora/v2"

	"nocobase.local/server/internal/stockdb/snapshot"
)

//go:embed reference
var reference embed.FS

//go:embed reference/objects.sql
var inventorySQL string

type baselineData struct {
	snapshot.Snapshot
	Statements []string `json:"statements"`
}

var baseline = sync.OnceValues(func() (baselineData, error) {
	var data baselineData
	raw, err := reference.ReadFile("reference/baseline.json")
	if err != nil {
		return data, fmt.Errorf("read captured stock Oracle baseline: %w", err)
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return data, fmt.Errorf("decode stock Oracle baseline: %w", err)
	}
	if data.Version != snapshot.Version || data.AppVersion == "" || len(data.Statements) == 0 || len(data.Schema) == 0 || len(data.Migrations) == 0 || len(data.Collections) == 0 {
		return data, errors.New("invalid stock Oracle baseline")
	}
	return data, nil
})

// MigrationCatalog returns the original migration metadata for the stock schema.
func MigrationCatalog() ([]snapshot.Migration, error) {
	data, err := baseline()
	return slices.Clone(data.Migrations), err
}

// Install provisions an empty Oracle application schema. It returns false, nil
// when the complete stock baseline is already present. Seed tasks run separately.
// The application account requires EXECUTE on SYS.DBMS_LOCK to serialize DDL.
func Install(ctx context.Context, db *sql.DB) (bool, error) {
	return InstallProfile(ctx, db, snapshot.Profile{})
}

// InstallProfile provisions the selected stock Oracle application schema.
func InstallProfile(ctx context.Context, db *sql.DB, profile snapshot.Profile) (installed bool, err error) {
	data, err := baseline()
	if err != nil {
		return false, err
	}
	data = selectProfile(data, profile)
	conn, err := db.Conn(ctx)
	if err != nil {
		return false, fmt.Errorf("open stock Oracle installation session: %w", err)
	}
	defer conn.Close()

	var owner, schema, maintained string
	if err := conn.QueryRowContext(ctx, `SELECT SYS_CONTEXT('USERENV', 'SESSION_USER'), SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA'), oracle_maintained FROM user_users`).Scan(&owner, &schema, &maintained); err != nil {
		return false, fmt.Errorf("resolve stock Oracle application schema: %w", err)
	}
	if owner != schema || maintained != "N" {
		return false, errors.New("stock Oracle installation requires the application user's own schema")
	}
	// Oracle commits around DDL. A session lock remains held across those
	// commits and is scoped by PDB and account.
	var lockID int64
	if err := conn.QueryRowContext(ctx, `SELECT DBMS_UTILITY.GET_HASH_VALUE('nocobase:stockoracle:' || SYS_CONTEXT('USERENV', 'CON_ID') || ':' || USER, 0, 1073741824) FROM dual`).Scan(&lockID); err != nil {
		return false, fmt.Errorf("resolve stock Oracle installation lock: %w", err)
	}
	if err := oracleLock(ctx, conn, `BEGIN :status := SYS.DBMS_LOCK.REQUEST(id => :id, lockmode => SYS.DBMS_LOCK.X_MODE, timeout => 30, release_on_commit => FALSE); END;`, lockID); err != nil {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		return false, fmt.Errorf("acquire stock Oracle installation lock (requires EXECUTE on SYS.DBMS_LOCK): %w", err)
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if releaseErr := oracleLock(releaseCtx, conn, `BEGIN :status := SYS.DBMS_LOCK.RELEASE(id => :id); END;`, lockID); releaseErr != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			err = errors.Join(err, fmt.Errorf("release stock Oracle installation lock: %w", releaseErr))
		}
	}()

	objects, err := readObjects(ctx, conn)
	if err != nil {
		return false, fmt.Errorf("inspect Oracle schema %q: %w", schema, err)
	}
	if len(objects) > 0 {
		if err := validateExisting(ctx, conn, data, objects); err != nil {
			return false, fmt.Errorf("Oracle schema %q is non-empty and lacks the complete stock baseline: %w", schema, err)
		}
		return false, nil
	}
	if err := install(ctx, conn, data); err != nil {
		return false, err
	}
	return true, nil
}

// The captured Department DDL consists of table creation, table alterations
// (including constraints), and index creation on those tables.
var tableDDL = regexp.MustCompile(`(?i)^(?:create table|alter table|create (?:unique )?index "[^"]+" on) "([^"]+)"`)

func selectProfile(data baselineData, profile snapshot.Profile) baselineData {
	if !profile.Organization {
		return data
	}
	selected := profile.Select(data.Snapshot)
	tables := make(map[string]bool)
	for _, object := range data.Schema {
		if object.Type == "table" {
			tables[object.Name] = true
		}
	}
	for _, object := range selected.Schema {
		if object.Type == "table" {
			delete(tables, object.Name)
		}
	}
	data.Snapshot = selected
	data.Statements = slices.DeleteFunc(slices.Clone(data.Statements), func(statement string) bool {
		match := tableDDL.FindStringSubmatch(statement)
		return match != nil && tables[match[1]]
	})
	return data
}

func oracleLock(ctx context.Context, conn *sql.Conn, statement string, id int64) error {
	var status int64
	if _, err := conn.ExecContext(ctx, statement, sql.Named("status", sql.Out{Dest: &status}), sql.Named("id", id)); err != nil {
		return err
	}
	if status != 0 {
		return fmt.Errorf("DBMS_LOCK status %d", status)
	}
	return nil
}

type schemaObject struct{ kind, name, table string }

func readObjects(ctx context.Context, conn *sql.Conn) (map[schemaObject]bool, error) {
	rows, err := conn.QueryContext(ctx, inventorySQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	objects := make(map[schemaObject]bool)
	for rows.Next() {
		var object schemaObject
		var table sql.NullString
		var status string
		if err := rows.Scan(&object.kind, &object.name, &table, &status); err != nil {
			return nil, err
		}
		object.table = table.String
		objects[object] = status == "VALID"
	}
	return objects, rows.Err()
}

func validateObjects(schema []snapshot.Object, objects map[schemaObject]bool) error {
	for _, object := range schema {
		if !objects[schemaObject{object.Type, object.Name, object.Table}] {
			return fmt.Errorf("missing or invalid %s %q", object.Type, object.Name)
		}
	}
	return nil
}

func validateExisting(ctx context.Context, conn *sql.Conn, data baselineData, objects map[schemaObject]bool) error {
	if err := validateObjects(data.Schema, objects); err != nil {
		return err
	}
	migrations, err := readMigrations(ctx, conn)
	if err != nil {
		return err
	}
	for _, expected := range data.Migrations {
		actual, ok := migrations[expected.Name]
		if !ok || actual.Package != expected.Package || actual.Checksum != expected.Checksum {
			return fmt.Errorf("missing or changed migration %q", expected.Name)
		}
	}
	collections, err := readCollections(ctx, conn)
	if err != nil {
		return err
	}
	for _, expected := range data.Collections {
		if !collections[expected.Name] {
			return fmt.Errorf("missing collection metadata for %q", expected.Name)
		}
	}
	var revision int64
	if err := conn.QueryRowContext(ctx, `SELECT "revision" FROM "config_meta" WHERE "id" = 'store'`).Scan(&revision); err != nil {
		return fmt.Errorf("read configuration store metadata: %w", err)
	}
	return nil
}

func readMigrations(ctx context.Context, conn *sql.Conn) (map[string]snapshot.Migration, error) {
	rows, err := conn.QueryContext(ctx, `SELECT "name", "package_name", "checksum" FROM "__nocobase_migrations"`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	migrations := make(map[string]snapshot.Migration)
	for rows.Next() {
		var migration snapshot.Migration
		if err := rows.Scan(&migration.Name, &migration.Package, &migration.Checksum); err != nil {
			return nil, err
		}
		migrations[migration.Name] = migration
	}
	return migrations, rows.Err()
}

func readCollections(ctx context.Context, conn *sql.Conn) (map[string]bool, error) {
	rows, err := conn.QueryContext(ctx, `SELECT "name" FROM "__nocobase_collection_metadata"`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	collections := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		collections[name] = true
	}
	return collections, rows.Err()
}

func install(ctx context.Context, conn *sql.Conn, data baselineData) (err error) {
	// Even unsuccessful PL/SQL statements may have committed some DDL.
	// Cleanup runs under the same lock, starting from a schema checked empty.
	defer func() {
		if err == nil {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		err = errors.Join(err, cleanSchema(cleanupCtx, conn, data.Schema))
	}()
	for index, statement := range data.Statements {
		if err := ctx.Err(); err != nil {
			return err
		}
		ddlCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		_, ddlErr := conn.ExecContext(ddlCtx, statement)
		cancel()
		if ddlErr != nil {
			return fmt.Errorf("apply stock Oracle DDL statement %d: %w", index+1, ddlErr)
		}
	}
	objects, err := readObjects(ctx, conn)
	if err != nil {
		return fmt.Errorf("inspect installed stock Oracle schema: %w", err)
	}
	if err := validateObjects(data.Schema, objects); err != nil {
		return err
	}
	if len(objects) != len(data.Schema) {
		return fmt.Errorf("installed Oracle schema has %d objects, expected %d", len(objects), len(data.Schema))
	}
	// Explicitly restoring ledger IDs bypasses the captured Knex trigger's
	// sequence allocation. Restart before the metadata transaction because
	// Oracle implicitly commits DDL.
	var maxMigrationID int64
	for _, migration := range data.Migrations {
		maxMigrationID = max(maxMigrationID, migration.ID)
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf(`ALTER SEQUENCE "__nocobase_migrations_seq" RESTART START WITH %d`, maxMigrationID+1)); err != nil {
		return fmt.Errorf("restart stock Oracle migration sequence: %w", err)
	}
	return writeMetadata(ctx, conn, data)
}

func cleanSchema(ctx context.Context, conn *sql.Conn, schema []snapshot.Object) error {
	objects, err := readObjects(ctx, conn)
	if err != nil {
		return fmt.Errorf("inspect partial stock Oracle schema: %w", err)
	}
	for _, kind := range []string{"view", "trigger", "table", "sequence"} {
		for _, object := range schema {
			_, exists := objects[schemaObject{object.Type, object.Name, object.Table}]
			if object.Type != kind || !exists {
				continue
			}
			name := `"` + strings.ReplaceAll(object.Name, `"`, `""`) + `"`
			statement := "DROP " + kind + " " + name
			if kind == "table" {
				statement += " CASCADE CONSTRAINTS PURGE"
			}
			if _, dropErr := conn.ExecContext(ctx, statement); dropErr != nil {
				err = errors.Join(err, fmt.Errorf("clean up stock Oracle %s %s: %w", kind, name, dropErr))
			}
		}
	}
	return err
}

func writeMetadata(ctx context.Context, conn *sql.Conn, data baselineData) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin stock Oracle metadata installation: %w", err)
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	migrations, err := tx.PrepareContext(ctx, `INSERT INTO "__nocobase_migrations" ("id", "package_name", "name", "batch", "checksum", "executed_at") VALUES (:1, :2, :3, :4, :5, :6)`)
	if err != nil {
		return err
	}
	defer migrations.Close()
	for _, migration := range data.Migrations {
		if _, err := migrations.ExecContext(ctx, migration.ID, migration.Package, migration.Name, migration.Batch, migration.Checksum, now); err != nil {
			return fmt.Errorf("record Oracle migration %q: %w", migration.Name, err)
		}
	}
	collections, err := tx.PrepareContext(ctx, `INSERT INTO "__nocobase_collection_metadata" ("name", "document", "revision", "created_at", "updated_at") VALUES (:1, :2, :3, :4, :5)`)
	if err != nil {
		return err
	}
	defer collections.Close()
	for _, collection := range data.Collections {
		document := goora.Clob{String: collection.Document, Valid: true}
		if _, err := collections.ExecContext(ctx, collection.Name, document, collection.Revision, now, now); err != nil {
			return fmt.Errorf("record Oracle collection %q: %w", collection.Name, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO "config_meta" ("id", "revision", "updated_at") VALUES ('store', :1, :2)`, data.ConfigRevision, now); err != nil {
		return fmt.Errorf("record Oracle configuration store metadata: %w", err)
	}
	return tx.Commit()
}
