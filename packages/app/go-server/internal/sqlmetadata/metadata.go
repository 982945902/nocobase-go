// Package sqlmetadata reads physical database catalogs without querying application rows.
package sqlmetadata

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

var ErrTableNotFound = errors.New("physical table not found")

// TableRef uses the same names and kind values as the physical collection API.
type TableRef struct {
	Schema    string `json:"schema"`
	TableName string `json:"tableName"`
	Kind      string `json:"kind"`
	Comment   string `json:"comment,omitempty"`
}

type Table struct {
	TableRef
	Strict               *bool             `json:"strict,omitempty"`
	HasInheritedChildren *bool             `json:"hasInheritedChildren,omitempty"`
	ViewDefinition       string            `json:"viewDefinition,omitempty"`
	Columns              []Column          `json:"columns"`
	PrimaryKey           *KeyConstraint    `json:"primaryKey,omitempty"`
	UniqueConstraints    []KeyConstraint   `json:"uniqueConstraints"`
	Indexes              []Index           `json:"indexes"`
	ForeignKeys          []ForeignKey      `json:"foreignKeys"`
	CheckConstraints     []CheckConstraint `json:"checkConstraints"`
	Inspection           Inspection        `json:"inspection"`
}

type Column struct {
	ColumnName                 string           `json:"columnName"`
	OrdinalPosition            int              `json:"ordinalPosition"`
	DataType                   string           `json:"dataType"`
	NativeType                 string           `json:"nativeType"`
	NativeTypeSchema           string           `json:"nativeTypeSchema,omitempty"`
	Nullable                   bool             `json:"nullable"`
	Default                    *ColumnDefault   `json:"default,omitempty"`
	AutoIncrement              bool             `json:"autoIncrement"`
	Unsigned                   bool             `json:"unsigned,omitempty"`
	Length                     *int             `json:"length,omitempty"`
	LengthUnit                 string           `json:"lengthUnit,omitempty"`
	MaxByteLength              *int             `json:"maxByteLength,omitempty"`
	CharacterSet               string           `json:"characterSet,omitempty"`
	Collation                  string           `json:"collation,omitempty"`
	CollationSchema            string           `json:"collationSchema,omitempty"`
	Affinity                   string           `json:"affinity,omitempty"`
	IntegerBits                *int             `json:"integerBits,omitempty"`
	BinaryPrecision            *int             `json:"binaryPrecision,omitempty"`
	Precision                  *int             `json:"precision,omitempty"`
	Scale                      *int             `json:"scale,omitempty"`
	FractionalSecondsPrecision *int             `json:"fractionalSecondsPrecision,omitempty"`
	Comment                    string           `json:"comment,omitempty"`
	Generated                  *GeneratedColumn `json:"generated,omitempty"`
}

type ColumnDefault struct {
	Expression string `json:"expression"`
	Value      any    `json:"value,omitempty"`
}

type GeneratedColumn struct {
	Expression string `json:"expression,omitempty"`
	Stored     *bool  `json:"stored,omitempty"`
}

type KeyConstraint struct {
	Name              string   `json:"name,omitempty"`
	Columns           []string `json:"columns"`
	Deferrable        *bool    `json:"deferrable,omitempty"`
	InitiallyDeferred *bool    `json:"initiallyDeferred,omitempty"`
	Valid             *bool    `json:"valid,omitempty"`
}

type Index struct {
	Name                            string          `json:"name"`
	Keys                            []IndexKey      `json:"keys"`
	IncludeColumns                  []string        `json:"includeColumns,omitempty"`
	Unique                          bool            `json:"unique"`
	Valid                           *bool           `json:"valid,omitempty"`
	BacksConstraint                 *ConstraintRef  `json:"backsConstraint,omitempty"`
	BacksConstraints                []ConstraintRef `json:"backsConstraints,omitempty"`
	Method                          string          `json:"method,omitempty"`
	Partial                         bool            `json:"partial,omitempty"`
	Predicate                       string          `json:"predicate,omitempty"`
	PredicateSatisfiedByNonNullKeys *bool           `json:"predicateSatisfiedByNonNullKeys,omitempty"`
}

type IndexKey struct {
	ColumnName     string `json:"columnName,omitempty"`
	Expression     string `json:"expression,omitempty"`
	Order          string `json:"order,omitempty"`
	Nulls          string `json:"nulls,omitempty"`
	ColumnEquality *bool  `json:"columnEquality,omitempty"`
}

type ConstraintRef struct {
	Kind string `json:"kind"`
	Name string `json:"name,omitempty"`
}

type CollectionIdentity struct {
	Schema    string `json:"schema"`
	TableName string `json:"tableName"`
}

type ForeignKey struct {
	Name                 string             `json:"name,omitempty"`
	Columns              []string           `json:"columns"`
	ReferencedCollection CollectionIdentity `json:"referencedCollection"`
	ReferencedColumns    []string           `json:"referencedColumns"`
	OnDelete             string             `json:"onDelete,omitempty"`
	OnUpdate             string             `json:"onUpdate,omitempty"`
	Deferrable           *bool              `json:"deferrable,omitempty"`
	InitiallyDeferred    *bool              `json:"initiallyDeferred,omitempty"`
}

type CheckConstraint struct {
	Name       string `json:"name,omitempty"`
	Expression string `json:"expression"`
}

type Inspection struct {
	Aspects  map[string]string `json:"aspects"`
	Warnings []Warning         `json:"warnings"`
}

type Warning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Aspect  string `json:"aspect"`
}

type catalog struct {
	list, lookup, columns, keys, indexes, foreignKeys, checks string
	columnsRead                                               func(context.Context, Querier, *Table) error
	indexesRead                                               func(context.Context, Querier, *Table) error
	foreignKeysRead                                           func(context.Context, Querier, *Table) error
	checksRead                                                func(context.Context, Querier, *Table) error
	finishIndex                                               func(*Index)
}

func dialectCatalog(dialect string) (catalog, error) {
	switch strings.ToLower(strings.TrimSpace(dialect)) {
	case "sqlite", "sqlite3":
		return sqliteCatalog, nil
	case "postgres", "postgresql", "pg", "pgx":
		return postgresCatalog, nil
	case "mysql", "mysql2", "mariadb":
		return mysqlCatalog, nil
	case "mssql", "sqlserver":
		return mssqlCatalog, nil
	case "oracle", "oracledb":
		return oracleCatalog, nil
	default:
		return catalog{}, fmt.Errorf("unsupported metadata dialect %q", dialect)
	}
}

// ListTables lists physical relations in a schema. An empty schema uses the
// connection default, or the visible search path in PostgreSQL.
func ListTables(ctx context.Context, db Querier, dialect, schema string) ([]TableRef, error) {
	cat, err := dialectCatalog(dialect)
	if err != nil {
		return nil, err
	}
	tables := []TableRef{}
	err = scanRows(ctx, db, cat.list, []any{schema}, func(rows *sql.Rows) error {
		var table TableRef
		var comment sql.NullString
		if err := rows.Scan(&table.Schema, &table.TableName, &table.Kind, &comment); err != nil {
			return err
		}
		table.Comment = comment.String
		tables = append(tables, table)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list %s tables: %w", dialect, err)
	}
	return tables, nil
}

// Inspect reads a relation and its ordered column, key and index metadata.
// An empty schema follows the connection's default relation lookup rules.
func Inspect(ctx context.Context, db Querier, dialect, schema, table string) (Table, error) {
	cat, err := dialectCatalog(dialect)
	if err != nil {
		return Table{}, err
	}
	if pool, ok := db.(*sql.DB); ok {
		conn, err := pool.Conn(ctx)
		if err != nil {
			return Table{}, err
		}
		defer conn.Close()
		db = conn
	}
	result := Table{
		Columns: []Column{}, UniqueConstraints: []KeyConstraint{}, Indexes: []Index{},
		ForeignKeys: []ForeignKey{}, CheckConstraints: []CheckConstraint{},
		Inspection: Inspection{Aspects: map[string]string{
			"columns": "complete", "primaryKey": "complete", "uniqueConstraints": "complete",
			"indexes": "complete", "foreignKeys": "complete", "checkConstraints": "complete",
			"comments": "complete", "viewDefinition": "complete",
		}, Warnings: []Warning{}},
	}
	var definition, comment sql.NullString
	err = db.QueryRowContext(ctx, cat.lookup, schema, table).Scan(
		&result.Schema, &result.TableName, &result.Kind, &comment,
		&definition, &result.Strict, &result.HasInheritedChildren,
	)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrTableNotFound
	}
	if err != nil {
		return Table{}, fmt.Errorf("inspect %s relation %q.%q: %w", dialect, schema, table, err)
	}
	result.ViewDefinition = definition.String
	result.Comment = comment.String
	if err := cat.readDetails(ctx, db, &result); err != nil {
		return Table{}, fmt.Errorf("inspect %s relation %q.%q: %w", dialect, result.Schema, result.TableName, err)
	}
	return result, nil
}

func (cat catalog) readDetails(ctx context.Context, conn Querier, table *Table) error {
	args := []any{table.Schema, table.TableName}
	if cat.columnsRead != nil {
		if err := cat.columnsRead(ctx, conn, table); err != nil {
			return fmt.Errorf("columns: %w", err)
		}
	} else if err := readColumns(ctx, conn, cat.columns, args, table); err != nil {
		return fmt.Errorf("columns: %w", err)
	}
	if cat.keys != "" {
		if err := readKeys(ctx, conn, cat.keys, args, table); err != nil {
			return fmt.Errorf("key constraints: %w", err)
		}
	}
	if cat.indexesRead != nil {
		if err := cat.indexesRead(ctx, conn, table); err != nil {
			return fmt.Errorf("indexes: %w", err)
		}
	} else if err := readIndexes(ctx, conn, cat.indexes, args, table); err != nil {
		return fmt.Errorf("indexes: %w", err)
	}
	if cat.finishIndex != nil {
		for pos := range table.Indexes {
			cat.finishIndex(&table.Indexes[pos])
		}
	}
	if cat.foreignKeysRead != nil {
		if err := cat.foreignKeysRead(ctx, conn, table); err != nil {
			return fmt.Errorf("foreign keys: %w", err)
		}
	} else if err := readForeignKeys(ctx, conn, cat.foreignKeys, args, table); err != nil {
		return fmt.Errorf("foreign keys: %w", err)
	}
	if cat.checksRead != nil {
		if err := cat.checksRead(ctx, conn, table); err != nil {
			return fmt.Errorf("check constraints: %w", err)
		}
	} else if cat.checks != "" {
		if err := readChecks(ctx, conn, cat.checks, table); err != nil {
			return fmt.Errorf("check constraints: %w", err)
		}
	}
	if (table.Kind == "view" || table.Kind == "materializedView") && table.ViewDefinition == "" {
		table.partial("viewDefinition", "VIEW_DEFINITION_UNAVAILABLE", "The database catalog did not expose the view definition.")
	}
	return nil
}

func (table *Table) partial(aspect, code, message string) {
	table.Inspection.Aspects[aspect] = "partial"
	table.Inspection.Warnings = append(table.Inspection.Warnings, Warning{Code: code, Message: message, Aspect: aspect})
}

// Querier allows metadata reads through a pool or a caller-owned connection or transaction.
type Querier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func scanRows(ctx context.Context, conn Querier, query string, args []any, scan func(*sql.Rows) error) error {
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Collection loads return rows prefixed with the table name. Full inspection
// reads the same metadata for one known table.
type tableTarget struct {
	single *Table
	byName map[string]*Table
}

func (target tableTarget) scan(rows *sql.Rows, dest ...any) (*Table, error) {
	if target.single != nil {
		return target.single, rows.Scan(dest...)
	}
	var name string
	if err := rows.Scan(append([]any{&name}, dest...)...); err != nil {
		return nil, err
	}
	return target.byName[name], nil
}

func readKeys(ctx context.Context, conn Querier, query string, args []any, table *Table) error {
	return readTableKeys(ctx, conn, query, args, tableTarget{single: table})
}

func readTableKeys(ctx context.Context, conn Querier, query string, args []any, target tableTarget) error {
	return scanRows(ctx, conn, query, args, func(rows *sql.Rows) error {
		var key KeyConstraint
		var kind, column string
		table, err := target.scan(rows, &kind, &key.Name, &column, &key.Deferrable, &key.InitiallyDeferred, &key.Valid)
		if err != nil || table == nil {
			return err
		}
		if kind == "primaryKey" {
			if table.PrimaryKey == nil {
				table.PrimaryKey = &key
			}
			table.PrimaryKey.Columns = append(table.PrimaryKey.Columns, column)
		} else {
			last := len(table.UniqueConstraints) - 1
			if last < 0 || table.UniqueConstraints[last].Name != key.Name {
				table.UniqueConstraints = append(table.UniqueConstraints, key)
				last++
			}
			table.UniqueConstraints[last].Columns = append(table.UniqueConstraints[last].Columns, column)
		}
		return nil
	})
}

func readIndexes(ctx context.Context, conn Querier, query string, args []any, table *Table) error {
	return readTableIndexes(ctx, conn, query, args, tableTarget{single: table})
}

func readTableIndexes(ctx context.Context, conn Querier, query string, args []any, target tableTarget) error {
	return scanRows(ctx, conn, query, args, func(rows *sql.Rows) error {
		var index Index
		var key IndexKey
		var method, predicate, column, expression, order, nulls, backingKind, backingName sql.NullString
		var included bool
		table, err := target.scan(rows, &index.Name, &index.Unique, &index.Valid, &method, &index.Partial, &predicate,
			&column, &expression, &order, &nulls, &key.ColumnEquality, &included, &backingKind, &backingName)
		if err != nil || table == nil {
			return err
		}
		index.Method, index.Predicate = method.String, predicate.String
		key.ColumnName, key.Expression, key.Order, key.Nulls = column.String, expression.String, order.String, nulls.String
		if key.Expression != "" {
			key.ColumnName = ""
		}
		backing := ConstraintRef{Kind: backingKind.String, Name: backingName.String}
		last := len(table.Indexes) - 1
		if last < 0 || table.Indexes[last].Name != index.Name {
			index.Keys = []IndexKey{}
			table.Indexes = append(table.Indexes, index)
			last++
		}
		indexResult := &table.Indexes[last]
		if included {
			indexResult.IncludeColumns = append(indexResult.IncludeColumns, key.ColumnName)
		} else if key.ColumnName != "" || key.Expression != "" {
			indexResult.Keys = append(indexResult.Keys, key)
		} else if target.single != nil {
			table.partial("indexes", "INDEX_KEY_UNAVAILABLE", fmt.Sprintf("The database catalog did not expose a key for index %q.", index.Name))
		}
		if backing.Kind != "" && !slices.Contains(indexResult.BacksConstraints, backing) {
			indexResult.BacksConstraints = append(indexResult.BacksConstraints, backing)
			indexResult.BacksConstraint = &indexResult.BacksConstraints[0]
		}
		return nil
	})
}

func readForeignKeys(ctx context.Context, conn Querier, query string, args []any, table *Table) error {
	return scanRows(ctx, conn, query, args, func(rows *sql.Rows) error {
		var fk ForeignKey
		var column string
		var referenced, refSchema, refTable, update, deleteAction sql.NullString
		if err := rows.Scan(&fk.Name, &column, &refSchema, &refTable,
			&referenced, &update, &deleteAction, &fk.Deferrable, &fk.InitiallyDeferred); err != nil {
			return err
		}
		fk.ReferencedCollection = CollectionIdentity{Schema: refSchema.String, TableName: refTable.String}
		last := len(table.ForeignKeys) - 1
		if last < 0 || table.ForeignKeys[last].Name != fk.Name {
			fk.OnUpdate, fk.OnDelete = referentialAction(update.String), referentialAction(deleteAction.String)
			fk.ReferencedColumns = []string{}
			table.ForeignKeys = append(table.ForeignKeys, fk)
			last++
		}
		entry := &table.ForeignKeys[last]
		entry.Columns = append(entry.Columns, column)
		if referenced.Valid {
			entry.ReferencedColumns = append(entry.ReferencedColumns, referenced.String)
		} else {
			table.partial("foreignKeys", "REFERENCED_COLUMN_UNAVAILABLE", fmt.Sprintf("The database catalog did not expose a referenced column for foreign key %q.", fk.Name))
		}
		return nil
	})
}

func readChecks(ctx context.Context, conn Querier, query string, table *Table) error {
	return scanRows(ctx, conn, query, []any{table.Schema, table.TableName}, func(rows *sql.Rows) error {
		var check CheckConstraint
		if err := rows.Scan(&check.Name, &check.Expression); err != nil {
			return err
		}
		table.CheckConstraints = append(table.CheckConstraints, check)
		return nil
	})
}

func referentialAction(action string) string {
	switch strings.ToUpper(strings.ReplaceAll(action, "_", " ")) {
	case "A", "NO ACTION":
		return "noAction"
	case "R", "RESTRICT":
		return "restrict"
	case "C", "CASCADE":
		return "cascade"
	case "N", "SET NULL":
		return "setNull"
	case "D", "SET DEFAULT":
		return "setDefault"
	default:
		return ""
	}
}
