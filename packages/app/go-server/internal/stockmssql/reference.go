package stockmssql

import (
	"context"
	"database/sql"
	"fmt"

	"nocobase.local/server/internal/stockdb/snapshot"
)

// ExtractReference records an idle, isolated Default template database after
// an official db apply --no-collections and before running any seed tasks.
// The caller supplies the deployment version and verifies the migration report.
func ExtractReference(ctx context.Context, tx *sql.Tx, version string) (snapshot.Snapshot, error) {
	data := snapshot.Snapshot{Version: snapshot.Version, AppVersion: version}
	if err := checkSchema(ctx, tx); err != nil {
		return data, err
	}
	var unsupported string
	if err := tx.QueryRowContext(ctx, unsupportedCatalogSQL).Scan(&unsupported); err != nil && err != sql.ErrNoRows {
		return data, fmt.Errorf("inspect reference SQL Server catalog: %w", err)
	}
	if unsupported != "" {
		return data, fmt.Errorf("unsupported reference SQL Server catalog feature on %q", unsupported)
	}
	var err error
	data.Schema, err = queryRows(ctx, tx, catalogSQL, func(rows *sql.Rows) (snapshot.Object, error) {
		var object snapshot.Object
		err := rows.Scan(&object.Type, &object.Name, &object.Table, &object.SQL)
		return object, err
	})
	if err != nil {
		return data, fmt.Errorf("read reference SQL Server schema: %w", err)
	}
	data.Migrations, err = readMigrations(ctx, tx)
	if err != nil {
		return data, err
	}
	data.Collections, err = queryRows(ctx, tx, `SELECT [name], [document], [revision] FROM [dbo].[__nocobase_collection_metadata] ORDER BY [name] COLLATE Latin1_General_100_BIN2`, func(rows *sql.Rows) (snapshot.Collection, error) {
		var collection snapshot.Collection
		err := rows.Scan(&collection.Name, &collection.Document, &collection.Revision)
		return collection, err
	})
	if err != nil {
		return data, fmt.Errorf("read reference SQL Server collection metadata: %w", err)
	}
	if err := tx.QueryRowContext(ctx, configRevisionSQL).Scan(&data.ConfigRevision); err != nil {
		return data, fmt.Errorf("read reference SQL Server configuration revision: %w", err)
	}
	if err := validateSnapshot(data); err != nil {
		return data, err
	}
	return data, nil
}

func readMigrations(ctx context.Context, tx *sql.Tx) ([]snapshot.Migration, error) {
	migrations, err := queryRows(ctx, tx, `SELECT [id], [package_name], [name], [batch], [checksum] FROM [dbo].[__nocobase_migrations] ORDER BY [id]`, func(rows *sql.Rows) (snapshot.Migration, error) {
		var migration snapshot.Migration
		err := rows.Scan(&migration.ID, &migration.Package, &migration.Name, &migration.Batch, &migration.Checksum)
		return migration, err
	})
	if err != nil {
		return nil, fmt.Errorf("read SQL Server migration ledger: %w", err)
	}
	return migrations, nil
}

func queryRows[T any](ctx context.Context, tx *sql.Tx, query string, scan func(*sql.Rows) (T, error)) ([]T, error) {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []T
	for rows.Next() {
		value, err := scan(rows)
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

// The stock script records ordinary rowstore tables and their dependent
// objects. Fail extraction if a reference requires features outside that set.
const unsupportedCatalogSQL = `
SELECT TOP (1) name FROM (
    SELECT o.name FROM sys.objects o
    WHERE o.schema_id = SCHEMA_ID(N'dbo') AND o.is_ms_shipped = 0 AND o.type NOT IN ('U','PK','UQ','D','F','C')
    UNION ALL
    SELECT t.name FROM sys.tables t
    WHERE t.schema_id = SCHEMA_ID(N'dbo') AND t.is_ms_shipped = 0 AND
          (t.temporal_type <> 0 OR t.is_memory_optimized = 1 OR t.is_filetable = 1 OR t.is_node = 1 OR t.is_edge = 1)
    UNION ALL
    SELECT t.name FROM sys.tables t JOIN sys.columns c ON c.object_id = t.object_id
    WHERE t.schema_id = SCHEMA_ID(N'dbo') AND t.is_ms_shipped = 0 AND
          (c.is_computed = 1 OR c.is_filestream = 1 OR c.is_sparse = 1 OR c.is_hidden = 1 OR
           c.is_masked = 1 OR c.encryption_type IS NOT NULL OR c.rule_object_id <> 0 OR
           c.xml_collection_id <> 0 OR c.generated_always_type <> 0 OR c.user_type_id <> c.system_type_id OR
           (c.default_object_id <> 0 AND NOT EXISTS (SELECT 1 FROM sys.default_constraints d WHERE d.object_id = c.default_object_id)))
    UNION ALL
    SELECT t.name FROM sys.tables t JOIN sys.indexes i ON i.object_id = t.object_id
    WHERE t.schema_id = SCHEMA_ID(N'dbo') AND t.is_ms_shipped = 0 AND
          (i.type NOT IN (0,1,2) OR i.is_disabled = 1 OR i.is_hypothetical = 1 OR
           (i.has_filter = 1 AND i.filter_definition IS NULL) OR
           EXISTS (SELECT 1 FROM sys.partition_schemes p WHERE p.data_space_id = i.data_space_id))
    UNION ALL
    SELECT t.name FROM sys.tables t JOIN sys.foreign_keys f ON f.parent_object_id = t.object_id
    WHERE t.schema_id = SCHEMA_ID(N'dbo') AND t.is_ms_shipped = 0 AND
          (f.is_disabled = 1 OR f.is_not_trusted = 1 OR OBJECT_SCHEMA_NAME(f.referenced_object_id) <> N'dbo')
    UNION ALL
    SELECT t.name FROM sys.tables t JOIN sys.check_constraints c ON c.parent_object_id = t.object_id
    WHERE t.schema_id = SCHEMA_ID(N'dbo') AND t.is_ms_shipped = 0 AND (c.is_disabled = 1 OR c.is_not_trusted = 1)
    UNION ALL
    SELECT t.name FROM sys.tables t JOIN sys.key_constraints k ON k.parent_object_id = t.object_id
    WHERE t.schema_id = SCHEMA_ID(N'dbo') AND t.is_ms_shipped = 0 AND k.type = 'UQ' AND k.is_system_named = 1
    UNION ALL
    SELECT t.name FROM sys.tables t JOIN sys.extended_properties p ON p.class = 1 AND p.major_id = t.object_id
    WHERE t.schema_id = SCHEMA_ID(N'dbo') AND t.is_ms_shipped = 0
) unsupported ORDER BY name;`
