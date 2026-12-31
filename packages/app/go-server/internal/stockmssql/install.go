// Package stockmssql provisions the SQL Server schema of the Default template.
package stockmssql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"sync"
	"time"

	"nocobase.local/server/internal/stockdb/snapshot"
)

//go:embed assets
var assets embed.FS

//go:embed assets/catalog.sql
var catalogSQL string

var baseline = sync.OnceValues(func() (snapshot.Snapshot, error) {
	raw, err := assets.ReadFile("assets/baseline.json")
	if errors.Is(err, fs.ErrNotExist) {
		return snapshot.Snapshot{}, errors.New("stock SQL Server baseline requires generation from an official Default template fixture")
	}
	if err != nil {
		return snapshot.Snapshot{}, err
	}
	var data snapshot.Snapshot
	if err := json.Unmarshal(raw, &data); err != nil {
		return data, fmt.Errorf("decode stock SQL Server baseline: %w", err)
	}
	return data, validateSnapshot(data)
})

// MigrationCatalog returns the migrations represented by the embedded schema.
func MigrationCatalog() ([]snapshot.Migration, error) {
	data, err := baseline()
	if err != nil {
		return nil, err
	}
	return slices.Clone(data.Migrations), nil
}

// Install provisions the empty dbo schema. A complete existing baseline is
// retained and returns false, nil. Seed tasks run separately.
func Install(ctx context.Context, db *sql.DB) (bool, error) {
	data, err := baseline()
	if err != nil {
		return false, err
	}
	return installBaseline(ctx, db, data)
}

func installBaseline(ctx context.Context, db *sql.DB, data snapshot.Snapshot) (bool, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return false, fmt.Errorf("open stock SQL Server installation session: %w", err)
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, fmt.Errorf("begin stock SQL Server installation: %w", err)
	}
	defer tx.Rollback()
	if err := checkSchema(ctx, tx); err != nil {
		return false, err
	}
	var status int
	if err := tx.QueryRowContext(ctx, `DECLARE @result int;
EXEC @result = sys.sp_getapplock @Resource = N'nocobase.stock.install.dbo', @LockMode = 'Exclusive', @LockOwner = 'Transaction', @LockTimeout = 30000;
SELECT @result;`).Scan(&status); err != nil {
		return false, fmt.Errorf("lock stock SQL Server installation: %w", err)
	}
	if status < 0 {
		return false, fmt.Errorf("lock stock SQL Server installation: sp_getapplock returned %d", status)
	}
	var empty bool
	if err := tx.QueryRowContext(ctx, `SELECT CONVERT(bit, CASE WHEN EXISTS (
SELECT 1 FROM sys.objects WHERE schema_id = SCHEMA_ID(N'dbo') AND is_ms_shipped = 0
UNION ALL SELECT 1 FROM sys.types WHERE schema_id = SCHEMA_ID(N'dbo') AND is_user_defined = 1
) THEN 0 ELSE 1 END)`).Scan(&empty); err != nil {
		return false, fmt.Errorf("inspect SQL Server dbo schema: %w", err)
	}
	if empty {
		var discardSession bool
		defer func() {
			if discardSession {
				_ = tx.Rollback()
				_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			}
		}()
		if err := provision(ctx, tx, data, &discardSession); err != nil {
			return false, fmt.Errorf("install stock SQL Server database: %w", err)
		}
	} else if err := validateExisting(ctx, tx, data); err != nil {
		return false, fmt.Errorf("existing SQL Server database does not contain the stock baseline: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit stock SQL Server installation: %w", err)
	}
	return empty, nil
}

func checkSchema(ctx context.Context, tx *sql.Tx) error {
	var schema string
	var visible bool
	if err := tx.QueryRowContext(ctx, `SELECT SCHEMA_NAME(), CONVERT(bit, COALESCE(HAS_PERMS_BY_NAME(N'dbo', N'SCHEMA', N'VIEW DEFINITION'), 0))`).Scan(&schema, &visible); err != nil {
		return fmt.Errorf("resolve stock SQL Server schema: %w", err)
	}
	if schema != "dbo" {
		return fmt.Errorf("stock SQL Server installation requires default schema dbo, got %q", schema)
	}
	if !visible {
		return errors.New("stock SQL Server installation requires VIEW DEFINITION on schema dbo")
	}
	return nil
}

const configRevisionSQL = `SELECT [revision] FROM [dbo].[config_meta] WHERE [id] = N'store'`

type objectKey struct{ kind, table, name string }

func validateSnapshot(data snapshot.Snapshot) error {
	if data.Version != snapshot.Version || data.AppVersion == "" || len(data.Schema) == 0 || len(data.Migrations) == 0 || len(data.Collections) == 0 || data.ConfigRevision != 0 {
		return errors.New("invalid stock SQL Server baseline")
	}
	objects := make(map[objectKey]bool, len(data.Schema))
	for _, object := range data.Schema {
		key := objectKey{object.Type, object.Table, object.Name}
		if object.Type == "" || object.Table == "" || object.Name == "" || object.SQL == "" || objects[key] {
			return fmt.Errorf("invalid stock SQL Server schema object %q on %q", object.Name, object.Table)
		}
		objects[key] = true
	}
	for _, name := range []string{"__nocobase_migrations", "__nocobase_migration_lock", "__nocobase_collection_metadata", "config_meta"} {
		if !objects[objectKey{"table", name, name}] {
			return fmt.Errorf("missing stock SQL Server table %q", name)
		}
	}
	var previousID int64
	names := make(map[string]bool, len(data.Migrations))
	for _, migration := range data.Migrations {
		checksum, err := hex.DecodeString(migration.Checksum)
		if migration.ID <= previousID || migration.Batch != 1 || migration.Name == "" || migration.Package == "" || names[migration.Name] || err != nil || len(checksum) != 32 {
			return fmt.Errorf("invalid stock SQL Server first-apply history for %q", migration.Name)
		}
		names[migration.Name] = true
		previousID = migration.ID
	}
	collections := make(map[string]bool, len(data.Collections))
	for _, collection := range data.Collections {
		var doc struct{ Name string }
		if collection.Name == "" || collection.Revision < 1 || collections[collection.Name] || json.Unmarshal([]byte(collection.Document), &doc) != nil || doc.Name != collection.Name {
			return fmt.Errorf("invalid stock SQL Server metadata for %q", collection.Name)
		}
		collections[collection.Name] = true
	}
	return nil
}

func validateExisting(ctx context.Context, tx *sql.Tx, data snapshot.Snapshot) error {
	const objectSQL = `
SELECT N'table', t.name, t.name FROM sys.tables t WHERE t.schema_id = SCHEMA_ID(N'dbo') AND t.is_ms_shipped = 0
UNION ALL
SELECT N'constraint', t.name, CASE WHEN k.is_system_named = 1 AND k.type = 'PK' THEN N'PRIMARY KEY' ELSE k.name END
FROM sys.key_constraints k JOIN sys.tables t ON t.object_id = k.parent_object_id WHERE t.schema_id = SCHEMA_ID(N'dbo')
UNION ALL
SELECT N'index', t.name, i.name FROM sys.indexes i JOIN sys.tables t ON t.object_id = i.object_id
WHERE t.schema_id = SCHEMA_ID(N'dbo') AND i.index_id > 0 AND i.is_primary_key = 0 AND i.is_unique_constraint = 0
UNION ALL
SELECT N'foreign key', t.name, f.name FROM sys.foreign_keys f JOIN sys.tables t ON t.object_id = f.parent_object_id WHERE t.schema_id = SCHEMA_ID(N'dbo')
UNION ALL
SELECT N'check', t.name, c.name FROM sys.check_constraints c JOIN sys.tables t ON t.object_id = c.parent_object_id WHERE t.schema_id = SCHEMA_ID(N'dbo')`
	keys, err := queryRows(ctx, tx, objectSQL, func(rows *sql.Rows) (objectKey, error) {
		var key objectKey
		err := rows.Scan(&key.kind, &key.table, &key.name)
		return key, err
	})
	if err != nil {
		return fmt.Errorf("read SQL Server stock objects: %w", err)
	}
	objects := make(map[objectKey]bool, len(keys))
	for _, key := range keys {
		objects[key] = true
	}
	for _, object := range data.Schema {
		if !objects[objectKey{object.Type, object.Table, object.Name}] {
			return fmt.Errorf("missing %s %q on %q", object.Type, object.Name, object.Table)
		}
	}
	migrations, err := readMigrations(ctx, tx)
	if err != nil {
		return err
	}
	byName := make(map[string]snapshot.Migration, len(migrations))
	for _, migration := range migrations {
		byName[migration.Name] = migration
	}
	for _, expected := range data.Migrations {
		actual, ok := byName[expected.Name]
		if !ok {
			return fmt.Errorf("missing migration %q", expected.Name)
		}
		if actual.Package != expected.Package || actual.Checksum != expected.Checksum {
			return fmt.Errorf("migration %q has a different package or checksum", expected.Name)
		}
	}
	names, err := queryRows(ctx, tx, `SELECT [name] FROM [dbo].[__nocobase_collection_metadata]`, func(rows *sql.Rows) (string, error) {
		var name string
		err := rows.Scan(&name)
		return name, err
	})
	if err != nil {
		return fmt.Errorf("read SQL Server stock collection names: %w", err)
	}
	collections := make(map[string]bool, len(names))
	for _, name := range names {
		collections[name] = true
	}
	for _, collection := range data.Collections {
		if !collections[collection.Name] {
			return fmt.Errorf("missing collection metadata for %q", collection.Name)
		}
	}
	var revision int64
	if err := tx.QueryRowContext(ctx, configRevisionSQL).Scan(&revision); err != nil {
		return fmt.Errorf("read SQL Server configuration revision: %w", err)
	}
	return nil
}

func provision(ctx context.Context, tx *sql.Tx, data snapshot.Snapshot, discardSession *bool) error {
	// SQL Server requires these options when creating filtered indexes.
	if _, err := tx.ExecContext(ctx, `SET ANSI_NULLS, ANSI_PADDING, ANSI_WARNINGS, ARITHABORT, CONCAT_NULL_YIELDS_NULL, QUOTED_IDENTIFIER ON; SET NUMERIC_ROUNDABORT OFF;`); err != nil {
		return fmt.Errorf("configure SQL Server stock DDL session: %w", err)
	}
	for _, object := range data.Schema {
		if _, err := tx.ExecContext(ctx, object.SQL); err != nil {
			return fmt.Errorf("create %s %q on %q: %w", object.Type, object.Name, object.Table, err)
		}
	}
	now := time.Now().UTC()
	if err := insertMigrations(ctx, tx, data.Migrations, now, discardSession); err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO [dbo].[__nocobase_collection_metadata]
([name], [document], [revision], [created_at], [updated_at]) VALUES (@p1, @p2, @p3, @p4, @p4)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, collection := range data.Collections {
		if _, err := stmt.ExecContext(ctx, collection.Name, collection.Document, collection.Revision, now); err != nil {
			return fmt.Errorf("record collection %q: %w", collection.Name, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO [dbo].[config_meta] ([id], [revision], [updated_at]) VALUES (N'store', @p1, @p2)`, data.ConfigRevision, now); err != nil {
		return fmt.Errorf("record configuration store metadata: %w", err)
	}
	return nil
}

func insertMigrations(ctx context.Context, tx *sql.Tx, migrations []snapshot.Migration, now time.Time, discardSession *bool) error {
	// SQL Server advances the current identity value when an explicitly inserted
	// ID is greater than it, so later upstream migrations keep increasing IDs.
	*discardSession = true
	if _, err := tx.ExecContext(ctx, `SET IDENTITY_INSERT [dbo].[__nocobase_migrations] ON`); err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO [dbo].[__nocobase_migrations]
([id], [package_name], [name], [batch], [checksum], [executed_at]) VALUES (@p1, @p2, @p3, @p4, @p5, @p6)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, migration := range migrations {
		if _, err := stmt.ExecContext(ctx, migration.ID, migration.Package, migration.Name, migration.Batch, migration.Checksum, now); err != nil {
			return fmt.Errorf("record migration %q: %w", migration.Name, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `SET IDENTITY_INSERT [dbo].[__nocobase_migrations] OFF`); err != nil {
		return err
	}
	*discardSession = false
	return nil
}
