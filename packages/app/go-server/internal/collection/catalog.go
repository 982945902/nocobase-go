// Package collection maps managed NocoBase metadata to a SQL repository.
package collection

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"nocobase.local/server/internal/repoinput"
	"nocobase.local/server/internal/sqlmetadata"
	"nocobase.local/server/internal/sqlsyntax"
)

// Catalog is a snapshot of the managed collections and their physical schema.
// Reload it after migrations or metadata changes.
type Catalog struct{ collections map[string]*Collection }

type Collection struct {
	Name, Table        string
	Title, Description string
	Revision           int64
	ReadOnly           bool
	Fields             map[string]Field
	DeclaredFields     []string
	PrimaryKey         []string
	Unique             [][]string
	OptimisticLock     string
	Relations          map[string]Relation
	db                 *sql.DB
	dialect            sqlsyntax.Dialect
	table              clause
	input              repoinput.Collection
}

type Field struct {
	Name, Column, Type, DeclaredType string
	Title, Description               string
	Nullable, Managed                bool
	generated, autoIncrement         bool
	Default                          *string
	EnumValues                       []string
	CharLength                       int
	exactAggregate                   bool
}

type Relation struct {
	Name, Type, SourceKey, TargetKey, ForeignKey, OtherKey string
	Title, Description                                     string
	Target, Through                                        *Collection
}

func (c *Collection) WriteDefinition() map[string]any {
	fields := make([]map[string]any, 0, len(c.Fields)+len(c.Relations))
	for _, f := range c.Fields {
		item := map[string]any{"name": f.Name, "type": f.DeclaredType}
		if f.autoIncrement {
			item["autoIncrement"] = true
		}
		if f.generated {
			item["db"] = map[string]bool{"generated": true}
		}
		fields = append(fields, item)
	}
	for _, r := range c.Relations {
		item := map[string]any{"name": r.Name, "type": r.Type, "target": r.Target.Name, "foreignKey": r.ForeignKey, "otherKey": r.OtherKey}
		if r.Through != nil {
			item["through"] = r.Through.Name
		}
		fields = append(fields, item)
	}
	definition := map[string]any{"name": c.Name, "fields": fields}
	if len(c.PrimaryKey) != 0 {
		definition["constraints"] = []map[string]any{{"type": "primary", "fields": c.PrimaryKey}}
	}
	if c.OptimisticLock != "" {
		definition["optimisticLock"] = map[string]string{"field": c.OptimisticLock}
	}
	return definition
}

func (c *Catalog) Names() []string                        { return slices.Sorted(maps.Keys(c.collections)) }
func (c *Catalog) Lookup(name string) (*Collection, bool) { v, ok := c.collections[name]; return v, ok }

// Input returns the input validation schema, which is shared and must be treated as immutable.
func (c *Collection) Input() *repoinput.Collection { return &c.input }

// TableIdentifier returns the dialect-quoted, schema-qualified table name.
func (c *Collection) TableIdentifier() sqlsyntax.Fragment { return c.table }

type document struct {
	Version                  int
	Name, Title, Description string
	Naming                   struct {
		Underscored *bool
		TablePrefix string
	}
	OptimisticLock struct{ Field, Strategy string }
	Fields         map[string]struct {
		Type, Title, Description string
		Values                   []string
	}
	Relations map[string]struct{ Type, Target, Through, SourceKey, TargetKey, ForeignKey, OtherKey, Title, Description string }
}

type database interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// Load reads the original version-1 documents and SQLite schema in one snapshot.
// Only collections with a managed metadata document are exposed.
func Load(ctx context.Context, db *sql.DB) (*Catalog, error) {
	return LoadDialect(ctx, db, "sqlite", "main")
}

// LoadDialect loads managed metadata and physical tables in the configured SQL
// schema. An empty schema uses the connection's current schema or database.
func LoadDialect(ctx context.Context, db *sql.DB, dialectName, schema string) (*Catalog, error) {
	dialect, err := sqlsyntax.Parse(dialectName)
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, txOptions(dialect, false))
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	catalog := &Catalog{collections: make(map[string]*Collection)}
	if schema == "" {
		schema, err = defaultSchema(ctx, tx, dialect)
		if err != nil {
			return nil, err
		}
	}
	const metadata = "__nocobase_collection_metadata"
	exists, err := hasMetadata(ctx, tx, dialect, schema, metadata)
	if err != nil {
		return nil, err
	}
	if !exists {
		return catalog, tx.Commit()
	}
	metadataTable, err := dialect.Identifier(schema, metadata)
	if err != nil {
		return nil, err
	}
	nameColumn, _ := dialect.Identifier("name")
	documentColumn, _ := dialect.Identifier("document")
	revisionColumn, _ := dialect.Identifier("revision")
	metadataSQL, args := dialect.Compile(join("", raw("SELECT "), join(",", nameColumn, documentColumn, revisionColumn), raw(" FROM "), metadataTable, raw(" ORDER BY "), nameColumn))
	docs := make(map[string]document)
	err = each(ctx, tx, metadataSQL, args, func(row *sql.Rows) error {
		var name string
		var data []byte
		var revision int64
		if err := row.Scan(&name, &data, &revision); err != nil {
			return err
		}
		var doc document
		if err := json.Unmarshal(data, &doc); err != nil {
			return fmt.Errorf("invalid metadata for collection %q: %w", name, err)
		}
		if name == "" || doc.Name != name || doc.Version != 1 {
			return fmt.Errorf("invalid metadata identity or version for collection %q", name)
		}
		underscored := doc.Naming.Underscored == nil || *doc.Naming.Underscored
		table := doc.Naming.TablePrefix + physical(name, underscored)
		if strings.HasPrefix(strings.ToLower(table), "__nocobase_") || strings.HasPrefix(strings.ToLower(table), "sqlite_") {
			return fmt.Errorf("collection %q refers to a reserved table", name)
		}
		physicalTable, err := dialect.Identifier(schema, table)
		if err != nil {
			return err
		}
		docs[name] = doc
		catalog.collections[name] = &Collection{Name: name, Table: table, Title: doc.Title, Description: doc.Description, Revision: revision, OptimisticLock: doc.OptimisticLock.Field, db: db, dialect: dialect, table: physicalTable}
		return nil
	})
	if err != nil {
		return nil, err
	}
	names := catalog.Names()
	var oracleTables map[string]*sqlmetadata.Table
	if dialect == sqlsyntax.Oracle {
		tables := make([]string, 0, len(names))
		for _, name := range names {
			tables = append(tables, catalog.collections[name].Table)
		}
		oracleTables, err = sqlmetadata.InspectOracleCollectionTables(ctx, tx, schema, tables)
		if err != nil {
			return nil, err
		}
	}
	for _, name := range names {
		c := catalog.collections[name]
		if oracleTables != nil {
			if table := oracleTables[c.Table]; table != nil {
				err = c.applyInspection(table, docs[name])
			} else {
				err = fmt.Errorf("inspect oracle relation %q.%q: %w", schema, c.Table, sqlmetadata.ErrTableNotFound)
			}
		} else {
			err = c.introspect(ctx, tx, schema, docs[name])
		}
		if err != nil {
			return nil, fmt.Errorf("introspecting collection %q: %w", name, err)
		}
	}
	for _, name := range names {
		c := catalog.collections[name]
		for _, key := range slices.Sorted(maps.Keys(docs[name].Relations)) {
			meta := docs[name].Relations[key]
			r := Relation{Name: key, Type: meta.Type, SourceKey: meta.SourceKey, TargetKey: meta.TargetKey, ForeignKey: meta.ForeignKey, OtherKey: meta.OtherKey, Title: meta.Title, Description: meta.Description, Target: catalog.collections[meta.Target], Through: catalog.collections[meta.Through]}
			if r.Target == nil || !r.resolve(c) {
				return nil, fmt.Errorf("invalid metadata for collection %q relation %q", name, key)
			}
			if _, collision := c.Fields[key]; collision {
				return nil, fmt.Errorf("collection %q relation %q collides with a column", name, key)
			}
			c.Relations[key] = r
			input := &repoinput.Relation{Target: &r.Target.input, Many: r.many(), Required: r.Type == "belongsTo" && !c.Fields[r.ForeignKey].Nullable}
			if r.Through != nil {
				input.Through = &r.Through.input
				input.ThroughKeys = []string{r.ForeignKey, r.OtherKey}
			}
			c.input.Fields[key] = repoinput.Field{Relation: input}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return catalog, nil
}

func (c *Collection) introspectSQLite(ctx context.Context, tx *sql.Tx, schema string, doc document) error {
	var kind, ddl string
	schemaTable, err := c.dialect.Identifier(schema, "sqlite_schema")
	if err != nil {
		return err
	}
	q, args := c.dialect.Compile(join("", raw("SELECT type,sql FROM "), schemaTable, raw(" WHERE name="), bound(c.Table), raw(" COLLATE NOCASE AND type IN ('table','view')")))
	if err := tx.QueryRowContext(ctx, q, args...).Scan(&kind, &ddl); err != nil {
		return err
	}
	c.ReadOnly = kind == "view"
	c.Fields = make(map[string]Field)
	c.Relations = make(map[string]Relation)
	underscored := doc.Naming.Underscored == nil || *doc.Naming.Underscored
	overrides := make(map[string]string, len(doc.Fields))
	for name := range doc.Fields {
		column := strings.ToLower(physical(name, underscored))
		if _, exists := overrides[column]; exists {
			return fmt.Errorf("duplicate physical column for field %q", name)
		}
		overrides[column] = name
	}
	columns := make(map[string]string)
	primary := make(map[int]string)
	err = each(ctx, tx, `SELECT name,type,"notnull",dflt_value,pk,hidden FROM pragma_table_xinfo(?, ?) ORDER BY cid`, []any{c.Table, schema}, func(row *sql.Rows) error {
		var f Field
		var notNull, pk, hidden int
		if err := row.Scan(&f.Column, &f.DeclaredType, &notNull, &f.Default, &pk, &hidden); err != nil {
			return err
		}
		if hidden == 1 {
			return nil
		}
		if _, err := c.dialect.Identifier(f.Column); err != nil {
			return err
		}
		f.Name = overrides[strings.ToLower(f.Column)]
		if f.Name == "" {
			f.Name = f.Column
			if underscored {
				f.Name = camel(f.Column)
			}
		}
		if _, exists := c.Fields[f.Name]; exists {
			return fmt.Errorf("duplicate field %q", f.Name)
		}
		meta, declared := doc.Fields[f.Name]
		if declared {
			c.DeclaredFields = append(c.DeclaredFields, f.Name)
		}
		f.Type = meta.Type
		if f.Type == "" {
			f.Type = inferredType(f.DeclaredType)
		}
		f.Title, f.Description, f.EnumValues = meta.Title, meta.Description, meta.Values
		f.Nullable = notNull == 0 && pk == 0
		f.generated = hidden != 0
		f.autoIncrement = f.Type == "increments"
		f.Managed = f.generated || f.Name == c.OptimisticLock || f.autoIncrement
		if f.Type == "char" {
			if i := strings.IndexByte(f.DeclaredType, '('); i >= 0 {
				f.CharLength, _ = strconv.Atoi(strings.TrimSuffix(f.DeclaredType[i+1:], ")"))
			}
		}
		c.Fields[f.Name], columns[f.Column] = f, f.Name
		if pk != 0 {
			primary[pk] = f.Name
		}
		return nil
	})
	if err != nil {
		return err
	}
	for name := range doc.Fields {
		if _, ok := c.Fields[name]; !ok {
			return fmt.Errorf("metadata field %q has no physical column", name)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(primary)) {
		c.PrimaryKey = append(c.PrimaryKey, primary[key])
	}
	if len(c.PrimaryKey) == 1 && strings.Contains(strings.ToUpper(ddl), "AUTOINCREMENT") {
		name := c.PrimaryKey[0]
		f := c.Fields[name]
		f.Type, f.Managed, f.autoIncrement = "increments", true, true
		c.Fields[name] = f
	}
	if len(c.PrimaryKey) > 0 {
		c.Unique = append(c.Unique, c.PrimaryKey)
	}
	var indexes []string
	err = each(ctx, tx, `SELECT name FROM pragma_index_list(?, ?) WHERE "unique"=1 AND partial=0 AND origin<>'pk' ORDER BY name`, []any{c.Table, schema}, func(row *sql.Rows) error {
		var name string
		if err := row.Scan(&name); err != nil {
			return err
		}
		indexes = append(indexes, name)
		return nil
	})
	if err != nil {
		return err
	}
	for _, index := range indexes {
		var keys []string
		valid := true
		err = each(ctx, tx, `SELECT name FROM pragma_index_info(?, ?) ORDER BY seqno`, []any{index, schema}, func(row *sql.Rows) error {
			var column sql.NullString
			if err := row.Scan(&column); err != nil {
				return err
			}
			name, ok := columns[column.String]
			valid = valid && column.Valid && ok
			keys = append(keys, name)
			return nil
		})
		if err != nil {
			return err
		}
		if valid && len(keys) > 0 {
			c.Unique = append(c.Unique, keys)
		}
	}
	return c.prepareInput(doc)
}

func (c *Collection) prepareInput(doc document) error {
	if f, ok := c.Fields[c.OptimisticLock]; c.OptimisticLock != "" && (!ok || doc.OptimisticLock.Strategy != "increment" || (f.Type != "integer" && f.Type != "bigInt")) {
		return fmt.Errorf("invalid optimistic lock metadata")
	}
	c.input = repoinput.Collection{Name: c.Name, Fields: make(map[string]repoinput.Field, len(c.Fields)+len(doc.Relations)), Primary: c.PrimaryKey, Unique: c.Unique, OptimisticLock: c.OptimisticLock != "", ReadOnly: c.ReadOnly}
	for name, f := range c.Fields {
		c.input.Fields[name] = repoinput.Field{Type: f.Type, Nullable: f.Nullable, Managed: f.Managed, EnumValues: f.EnumValues, CharLength: f.CharLength}
	}
	return nil
}

func (r Relation) many() bool { return r.Type == "hasMany" || r.Type == "belongsToMany" }
func (r *Relation) resolve(source *Collection) bool {
	if r.SourceKey == "" && len(source.PrimaryKey) == 1 {
		r.SourceKey = source.PrimaryKey[0]
	}
	if r.TargetKey == "" && len(r.Target.PrimaryKey) == 1 {
		r.TargetKey = r.Target.PrimaryKey[0]
	}
	has := func(c *Collection, key string) bool { _, ok := c.Fields[key]; return ok }
	switch r.Type {
	case "belongsTo":
		if r.ForeignKey == "" {
			r.ForeignKey = r.Name + "Id"
		}
		return has(source, r.ForeignKey) && has(r.Target, r.TargetKey)
	case "hasOne", "hasMany":
		if r.ForeignKey == "" {
			r.ForeignKey = source.Name + "Id"
		}
		return has(source, r.SourceKey) && has(r.Target, r.ForeignKey)
	case "belongsToMany":
		return r.Through != nil && has(source, r.SourceKey) && has(r.Target, r.TargetKey) && has(r.Through, r.ForeignKey) && has(r.Through, r.OtherKey)
	}
	return false
}

func each(ctx context.Context, db database, query string, args []any, scan func(*sql.Rows) error) error {
	rows, err := db.QueryContext(ctx, query, args...)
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

var snakeBoundary = regexp.MustCompile(`([a-z0-9])([A-Z])`)
var snakeSpace = regexp.MustCompile(`[-\s]+`)
var camelBoundary = regexp.MustCompile(`_[a-z]`)

func physical(name string, underscored bool) string {
	if !underscored {
		return name
	}
	return strings.ToLower(snakeSpace.ReplaceAllString(snakeBoundary.ReplaceAllString(name, `${1}_${2}`), "_"))
}
func camel(name string) string {
	return camelBoundary.ReplaceAllStringFunc(name, func(s string) string { return strings.ToUpper(s[1:]) })
}

func inferredType(decl string) string {
	base, _, _ := strings.Cut(strings.ToUpper(decl), "(")
	switch strings.TrimSpace(base) {
	case "BOOL", "BOOLEAN":
		return "boolean"
	case "BIGINT", "UNSIGNED BIG INT", "INT8":
		return "bigInt"
	case "TINYINT", "SMALLINT", "MEDIUMINT", "INT", "INTEGER", "INT2":
		return "integer"
	case "REAL", "DOUBLE", "DOUBLE PRECISION":
		return "double"
	case "FLOAT":
		return "float"
	case "DECIMAL", "NUMERIC":
		return "decimal"
	case "DATE":
		return "date"
	case "TIME":
		return "time"
	case "TIMESTAMP", "DATETIME":
		return "datetime"
	case "UUID":
		return "uuid"
	case "JSON", "JSONB":
		return "json"
	case "BLOB", "":
		return "blob"
	case "CHAR", "CHARACTER":
		return "char"
	case "TEXT", "CLOB":
		return "text"
	default:
		return "string"
	}
}

func (c *Collection) column(name string) clause {
	quoted, err := c.dialect.Identifier(name)
	if err != nil {
		panic(err) // Physical columns have been validated during catalog loading.
	}
	return quoted
}
