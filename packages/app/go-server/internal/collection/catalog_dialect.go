package collection

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"nocobase.local/server/internal/sqlmetadata"
	"nocobase.local/server/internal/sqlsyntax"
)

func txOptions(dialect sqlsyntax.Dialect, write bool) *sql.TxOptions {
	return &sql.TxOptions{ReadOnly: !write && dialect != sqlsyntax.SQLServer && dialect != sqlsyntax.Oracle}
}

func defaultSchema(ctx context.Context, tx *sql.Tx, dialect sqlsyntax.Dialect) (string, error) {
	var q string
	switch dialect {
	case sqlsyntax.SQLite:
		return "main", nil
	case sqlsyntax.PostgreSQL:
		q = "SELECT current_schema()"
	case sqlsyntax.MySQL:
		q = "SELECT database()"
	case sqlsyntax.SQLServer:
		q = "SELECT schema_name()"
	case sqlsyntax.Oracle:
		q = "SELECT sys_context('USERENV','CURRENT_SCHEMA') FROM dual"
	}
	var schema sql.NullString
	if err := tx.QueryRowContext(ctx, q).Scan(&schema); err != nil {
		return "", err
	}
	if !schema.Valid || schema.String == "" {
		return "", fmt.Errorf("%s connection has no default schema", dialect)
	}
	return schema.String, nil
}

func hasMetadata(ctx context.Context, tx *sql.Tx, dialect sqlsyntax.Dialect, schema, name string) (bool, error) {
	if dialect == sqlsyntax.SQLite {
		schemaTable, err := dialect.Identifier(schema, "sqlite_schema")
		if err != nil {
			return false, err
		}
		q, args := dialect.Compile(join("", raw("SELECT count(*) FROM "), schemaTable, raw(" WHERE type='table' AND name="), bound(name)))
		var count int
		err = tx.QueryRowContext(ctx, q, args...).Scan(&count)
		return count != 0, err
	}
	tables, err := sqlmetadata.ListTables(ctx, tx, dialect.String(), schema)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(tables, func(t sqlmetadata.TableRef) bool { return t.TableName == name && t.Kind == "table" }), nil
}

func (c *Collection) introspect(ctx context.Context, tx *sql.Tx, schema string, doc document) error {
	if c.dialect == sqlsyntax.SQLite {
		return c.introspectSQLite(ctx, tx, schema, doc)
	}
	table, err := sqlmetadata.Inspect(ctx, tx, c.dialect.String(), schema, c.Table)
	if err != nil {
		return err
	}
	return c.applyInspection(&table, doc)
}

func (c *Collection) applyInspection(table *sqlmetadata.Table, doc document) error {
	c.ReadOnly = table.Kind != "table" && !(c.dialect == sqlsyntax.Oracle && table.Kind == "partitionedTable")
	c.Fields = make(map[string]Field, len(table.Columns))
	c.Relations = make(map[string]Relation, len(doc.Relations))
	underscored := doc.Naming.Underscored == nil || *doc.Naming.Underscored
	overrides := make(map[string]string, len(doc.Fields))
	for name := range doc.Fields {
		column := physical(name, underscored)
		if _, exists := overrides[column]; exists {
			return fmt.Errorf("duplicate physical column for field %q", name)
		}
		overrides[column] = name
	}
	fieldsByColumn := make(map[string]string, len(table.Columns))
	for _, column := range table.Columns {
		if _, err := c.dialect.Identifier(column.ColumnName); err != nil {
			return err
		}
		name := overrides[column.ColumnName]
		if name == "" {
			name = column.ColumnName
			if underscored {
				name = camel(name)
			}
		}
		if _, exists := c.Fields[name]; exists {
			return fmt.Errorf("duplicate field %q", name)
		}
		meta, declared := doc.Fields[name]
		if declared {
			c.DeclaredFields = append(c.DeclaredFields, name)
		}
		kind := meta.Type
		if kind == "" {
			kind = column.DataType
			if kind == "native" || kind == "" {
				kind = inferredType(column.NativeType)
			}
			if column.AutoIncrement {
				kind = "increments"
			}
		}
		f := Field{Name: name, Column: column.ColumnName, Type: kind, DeclaredType: column.NativeType, Title: meta.Title, Description: meta.Description, EnumValues: meta.Values, Nullable: column.Nullable, generated: column.Generated != nil, autoIncrement: column.AutoIncrement || kind == "increments"}
		f.Managed = f.generated || f.autoIncrement || f.Name == c.OptimisticLock
		if column.Default != nil {
			f.Default = &column.Default.Expression
		}
		if kind == "char" && column.Length != nil {
			f.CharLength = *column.Length
		}
		c.Fields[name], fieldsByColumn[f.Column] = f, name
	}
	for name := range doc.Fields {
		if _, ok := c.Fields[name]; !ok {
			return fmt.Errorf("metadata field %q has no physical column", name)
		}
	}
	logicalKey := func(columns []string) []string {
		key := make([]string, len(columns))
		for i, column := range columns {
			name, exists := fieldsByColumn[column]
			if !exists {
				return nil
			}
			key[i] = name
		}
		return key
	}
	addUnique := func(columns []string) {
		key := logicalKey(columns)
		if len(key) != 0 && !slices.ContainsFunc(c.Unique, func(existing []string) bool { return slices.Equal(existing, key) }) {
			c.Unique = append(c.Unique, key)
		}
	}
	if table.PrimaryKey != nil {
		c.PrimaryKey = logicalKey(table.PrimaryKey.Columns)
		addUnique(table.PrimaryKey.Columns)
	}
	for _, key := range table.UniqueConstraints {
		if key.Valid == nil || *key.Valid {
			addUnique(key.Columns)
		}
	}
	for _, index := range table.Indexes {
		if !index.Unique || index.Partial || index.Valid != nil && !*index.Valid {
			continue
		}
		columns := make([]string, len(index.Keys))
		for i, part := range index.Keys {
			if part.ColumnEquality == nil || *part.ColumnEquality {
				columns[i] = part.ColumnName
			}
		}
		addUnique(columns)
	}
	return c.prepareInput(doc)
}

func (c *Collection) boolean(field Field, value bool) any {
	if c.dialect != sqlsyntax.Oracle || strings.EqualFold(field.DeclaredType, "boolean") {
		return value
	}
	if value {
		return 1
	}
	return 0
}
