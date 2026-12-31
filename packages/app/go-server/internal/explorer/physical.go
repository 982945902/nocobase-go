package explorer

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"nocobase.local/server/internal/sqlmetadata"
)

type physicalSchema struct {
	Schema               string               `json:"schema"`
	Table                string               `json:"tableName"`
	Kind                 string               `json:"kind"`
	Strict               *bool                `json:"strict,omitempty"`
	Comment              string               `json:"-"`
	HasInheritedChildren *bool                `json:"-"`
	ViewDefinition       string               `json:"viewDefinition,omitempty"`
	Columns              []physicalColumn     `json:"columns"`
	PrimaryKey           *physicalKey         `json:"primaryKey,omitempty"`
	Unique               []physicalKey        `json:"uniqueConstraints"`
	Indexes              []physicalIndex      `json:"indexes"`
	ForeignKeys          []physicalForeignKey `json:"foreignKeys"`
	Checks               []physicalCheck      `json:"checkConstraints"`
	Inspection           inspection           `json:"inspection"`
}

type physicalColumn struct {
	Name              string              `json:"columnName"`
	Position          int                 `json:"ordinalPosition"`
	Type              string              `json:"dataType"`
	Native            string              `json:"nativeType"`
	Affinity          string              `json:"affinity"`
	Nullable          bool                `json:"nullable"`
	AutoIncrement     bool                `json:"autoIncrement"`
	Default           object              `json:"default,omitempty"`
	Length            *int                `json:"length,omitempty"`
	Precision         *int                `json:"precision,omitempty"`
	Scale             *int                `json:"scale,omitempty"`
	FractionalSeconds *int                `json:"fractionalSecondsPrecision,omitempty"`
	Generated         object              `json:"generated,omitempty"`
	Metadata          *sqlmetadata.Column `json:"-"`
}

type physicalKey struct {
	Columns           []string `json:"columns"`
	Name              string   `json:"-"`
	Deferrable        *bool    `json:"-"`
	InitiallyDeferred *bool    `json:"-"`
}

type physicalIndex struct {
	Name            string             `json:"name"`
	Keys            []indexKey         `json:"keys"`
	Unique          bool               `json:"unique"`
	BacksConstraint map[string]string  `json:"backsConstraint,omitempty"`
	Partial         bool               `json:"partial,omitempty"`
	Predicate       string             `json:"predicate,omitempty"`
	Metadata        *sqlmetadata.Index `json:"-"`
}

type indexKey struct {
	Column         string `json:"columnName,omitempty"`
	Expression     string `json:"expression,omitempty"`
	Order          string `json:"order,omitempty"`
	Nulls          string `json:"-"`
	ColumnEquality *bool  `json:"columnEquality,omitempty"`
}

type physicalForeignKey struct {
	Columns              []string          `json:"columns"`
	ReferencedCollection physicalReference `json:"referencedCollection"`
	ReferencedColumns    []*string         `json:"referencedColumns"`
	OnDelete             string            `json:"onDelete,omitempty"`
	OnUpdate             string            `json:"onUpdate,omitempty"`
	Name                 string            `json:"-"`
	Deferrable           *bool             `json:"-"`
	InitiallyDeferred    *bool             `json:"-"`
}

type physicalReference struct {
	Schema string `json:"schema"`
	Table  string `json:"tableName"`
}

type physicalCheck struct {
	Expression string `json:"expression"`
	Name       string `json:"-"`
}

type inspection struct {
	Aspects  map[string]string   `json:"aspects"`
	Warnings []inspectionWarning `json:"warnings"`
}

type inspectionWarning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Aspect  string `json:"aspect"`
}

var aspectOrder = []string{"columns", "primaryKey", "uniqueConstraints", "indexes", "foreignKeys", "checkConstraints", "comments", "viewDefinition"}

func inspectSchema(ctx context.Context, tx *sql.Tx, table string) (*physicalSchema, error) {
	s := &physicalSchema{
		Schema: "main", Table: table, Columns: []physicalColumn{}, Unique: []physicalKey{},
		Indexes: []physicalIndex{}, ForeignKeys: []physicalForeignKey{}, Checks: []physicalCheck{},
		Inspection: inspection{Aspects: make(map[string]string, len(aspectOrder)), Warnings: []inspectionWarning{}},
	}
	for _, aspect := range aspectOrder {
		s.Inspection.Aspects[aspect] = "complete"
	}
	s.Inspection.Aspects["comments"] = "unsupported"
	var ddl sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT type,sql FROM main.sqlite_schema WHERE name=? AND type IN ('table','view')`, table).Scan(&s.Kind, &ddl); err != nil {
		return nil, err
	}
	if s.Kind == "table" {
		var strict bool
		if err := tx.QueryRowContext(ctx, `SELECT strict FROM pragma_table_list(?) WHERE schema='main'`, table).Scan(&strict); err != nil {
			return nil, err
		}
		s.Strict = &strict
	} else {
		s.ViewDefinition = sqlSuffix(viewAs, ddl.String)
	}
	if err := s.readColumns(ctx, tx); err != nil {
		return nil, err
	}
	if err := s.readIndexes(ctx, tx, ddl.Valid && !collateSQL.MatchString(ddl.String)); err != nil {
		return nil, err
	}
	if err := s.readForeignKeys(ctx, tx); err != nil {
		return nil, err
	}
	if s.Kind == "table" {
		s.Checks = checkConstraints(ddl.String)
		s.Inspection.Aspects["checkConstraints"] = "partial"
		s.warn("SQLITE_CHECK_CONSTRAINT_PARTIAL", "SQLite check constraints are parsed from the schema SQL and may be incomplete.", "checkConstraints")
	}
	return s, nil
}

func (s *physicalSchema) warn(code, message, aspect string) {
	s.Inspection.Warnings = append(s.Inspection.Warnings, inspectionWarning{code, message, aspect})
}

func (s *physicalSchema) readColumns(ctx context.Context, tx *sql.Tx) error {
	primary := map[int]string{}
	generated := false
	err := forRows(ctx, tx, `SELECT cid,name,type,"notnull",dflt_value,pk,hidden FROM pragma_table_xinfo(?, 'main') ORDER BY cid`, []any{s.Table}, func(row *sql.Rows) error {
		var column physicalColumn
		var nonnull bool
		var defaultSQL sql.NullString
		var pk, hidden int
		if err := row.Scan(&column.Position, &column.Name, &column.Native, &nonnull, &defaultSQL, &pk, &hidden); err != nil {
			return err
		}
		if pk > 0 {
			primary[pk] = column.Name
		}
		if hidden == 1 {
			return nil
		}
		column.Position++
		column.Type, column.Affinity = physicalType(column.Native), affinity(column.Native)
		column.Nullable = !nonnull && pk == 0
		column.Default = columnDefault(defaultSQL.String)
		column.setTypeModifiers()
		if hidden == 2 || hidden == 3 {
			generated = true
			column.Generated = object{"stored": hidden == 3}
		}
		s.Columns = append(s.Columns, column)
		return nil
	})
	if err != nil {
		return err
	}
	if len(primary) > 0 {
		s.PrimaryKey = &physicalKey{Columns: make([]string, len(primary))}
		for pk, name := range primary {
			s.PrimaryKey.Columns[pk-1] = name
		}
		if len(primary) == 1 {
			for i := range s.Columns {
				column := &s.Columns[i]
				column.AutoIncrement = column.Name == primary[1] && strings.EqualFold(strings.TrimSpace(column.Native), "integer")
			}
		}
	}
	if generated {
		s.Inspection.Aspects["columns"] = "partial"
		s.warn("SQLITE_GENERATED_EXPRESSION_PARTIAL", "SQLite reports generated columns but does not expose every generated expression through PRAGMA table_xinfo.", "columns")
	}
	return nil
}

func (s *physicalSchema) readIndexes(ctx context.Context, tx *sql.Tx, binaryColumns bool) error {
	var keys, columns []string
	status := "complete"
	err := forRows(ctx, tx, `SELECT il.name,il."unique",il.origin,il.partial,s.sql,xi.seqno,xi.name,xi."desc",xi.coll
		FROM pragma_index_list(?, 'main') AS il
		LEFT JOIN main.sqlite_schema AS s ON s.type='index' AND s.name=il.name
		LEFT JOIN pragma_index_xinfo(il.name, 'main') AS xi ON xi.key=1
		ORDER BY il.seq,xi.seqno`, []any{s.Table}, func(row *sql.Rows) error {
		var name, origin string
		var unique, partial bool
		var ddl, column, collation sql.NullString
		var seq, desc sql.NullInt64
		if err := row.Scan(&name, &unique, &origin, &partial, &ddl, &seq, &column, &desc, &collation); err != nil {
			return err
		}
		if len(s.Indexes) == 0 || s.Indexes[len(s.Indexes)-1].Name != name {
			if len(s.Indexes) != 0 {
				s.addUnique(s.Indexes[len(s.Indexes)-1], columns)
			}
			columns = nil
			var predicate string
			keys, predicate = parseIndex(ddl.String)
			index := physicalIndex{Name: name, Keys: []indexKey{}, Unique: unique, Partial: partial}
			switch origin {
			case "pk":
				index.BacksConstraint = map[string]string{"kind": "primaryKey"}
			case "u":
				index.BacksConstraint = map[string]string{"kind": "unique"}
			}
			if partial {
				index.Predicate = predicate
			}
			s.Indexes = append(s.Indexes, index)
		}
		if !seq.Valid {
			return nil
		}
		index := &s.Indexes[len(s.Indexes)-1]
		key := indexKey{Order: "asc"}
		if desc.Int64 == 1 {
			key.Order = "desc"
		}
		switch {
		case column.Valid && column.String != "":
			key.Column = column.String
			columns = append(columns, column.String)
			if !binaryColumns || collation.String != "BINARY" {
				no := false
				key.ColumnEquality = &no
			}
		case seq.Int64 < int64(len(keys)) && keys[seq.Int64] != "":
			key.Expression = keys[seq.Int64]
		default:
			key = indexKey{Expression: "<unavailable>"}
			status = "partial"
			s.warn("SQLITE_INDEX_EXPRESSION_PARTIAL", fmt.Sprintf("SQLite index %q contains an expression that could not be parsed.", name), "indexes")
		}
		index.Keys = append(index.Keys, key)
		return nil
	})
	if err != nil {
		return err
	}
	if len(s.Indexes) != 0 {
		s.addUnique(s.Indexes[len(s.Indexes)-1], columns)
	}
	for _, index := range s.Indexes {
		if index.Partial && index.Predicate == "" {
			status = "partial"
			s.warn("SQLITE_INDEX_PREDICATE_PARTIAL", fmt.Sprintf("SQLite partial index %q predicate could not be parsed.", index.Name), "indexes")
		}
	}
	s.Inspection.Aspects["uniqueConstraints"], s.Inspection.Aspects["indexes"] = status, status
	return nil
}

func (s *physicalSchema) addUnique(index physicalIndex, columns []string) {
	if index.BacksConstraint["kind"] == "unique" && len(columns) == len(index.Keys) {
		s.Unique = append(s.Unique, physicalKey{Columns: columns})
	}
}

func (s *physicalSchema) readForeignKeys(ctx context.Context, tx *sql.Tx) error {
	lastID := -1
	return forRows(ctx, tx, `SELECT id,"table","from","to",on_delete,on_update FROM pragma_foreign_key_list(?, 'main') ORDER BY id,seq`, []any{s.Table}, func(row *sql.Rows) error {
		var id int
		var target, from, onDelete, onUpdate string
		var to *string
		if err := row.Scan(&id, &target, &from, &to, &onDelete, &onUpdate); err != nil {
			return err
		}
		if id != lastID {
			s.ForeignKeys = append(s.ForeignKeys, physicalForeignKey{
				ReferencedCollection: physicalReference{Schema: "main", Table: target},
				OnDelete:             physicalAction(onDelete), OnUpdate: physicalAction(onUpdate),
			})
			lastID = id
		}
		key := &s.ForeignKeys[len(s.ForeignKeys)-1]
		key.Columns = append(key.Columns, from)
		key.ReferencedColumns = append(key.ReferencedColumns, to)
		return nil
	})
}

func physicalAction(value string) string {
	switch value {
	case "NO ACTION":
		return "noAction"
	case "RESTRICT":
		return "restrict"
	case "CASCADE":
		return "cascade"
	case "SET NULL":
		return "setNull"
	case "SET DEFAULT":
		return "setDefault"
	default:
		return ""
	}
}

var (
	modifiers      = regexp.MustCompile(`\((\d+)(?:\s*,\s*(\d+))?\)`)
	precisionOnly  = regexp.MustCompile(`\(\d+\)`)
	integerType    = regexp.MustCompile(`^(smallint|integer|int|int2|int4|mediumint|tinyint)(\s+unsigned)?$`)
	collateSQL     = regexp.MustCompile(`(?i)\bcollate\b`)
	viewAs         = regexp.MustCompile(`(?is)\bAS\s+(.+)$`)
	indexWhere     = regexp.MustCompile(`(?is)\bWHERE\s+(.+)$`)
	indexDirection = regexp.MustCompile(`(?i)\s+(ASC|DESC)\s*$`)
	checkSQL       = regexp.MustCompile(`(?i)\bCHECK\s*\(`)
	literalNumber  = regexp.MustCompile(`^-?(\d+\.?\d*|\.\d+)$`)
	castSuffix     = regexp.MustCompile(`::[\w." ]+$`)
)

func physicalType(native string) string {
	typ := strings.ToLower(strings.TrimSpace(native))
	base, _, _ := strings.Cut(typ, "(")
	base = strings.TrimSpace(base)
	switch canonical := strings.Join(strings.Fields(precisionOnly.ReplaceAllString(typ, "")), " "); canonical {
	case "date", "time", "datetime":
		return canonical
	case "timestamp":
		return "datetime"
	}
	switch base {
	case "char", "character", "nchar":
		return "char"
	case "varchar", "varchar2", "character varying", "nvarchar", "nvarchar2":
		return "string"
	case "text", "tinytext", "mediumtext", "longtext", "citext", "clob", "nclob", "long":
		return "text"
	case "boolean", "bool":
		return "boolean"
	case "float", "real", "float4", "binary_float":
		return "float"
	case "uuid":
		return "uuid"
	}
	switch {
	case integerType.MatchString(base):
		return "integer"
	case anyPrefix(base, "bigint", "int8"):
		return "bigInt"
	case anyPrefix(base, "decimal", "numeric", "number"):
		return "decimal"
	case anyPrefix(base, "double", "float8", "binary_double"):
		return "double"
	case strings.HasPrefix(base, "json"):
		return "json"
	case anyPrefix(base, "blob", "bytea", "binary", "varbinary", "tinyblob", "mediumblob", "longblob", "raw", "long raw"):
		return "blob"
	default:
		return "native"
	}
}

func affinity(native string) string {
	typ := strings.ToUpper(native)
	switch {
	case strings.Contains(typ, "INT"):
		return "integer"
	case strings.Contains(typ, "CHAR") || strings.Contains(typ, "CLOB") || strings.Contains(typ, "TEXT"):
		return "text"
	case typ == "" || strings.Contains(typ, "BLOB"):
		return "blob"
	case strings.Contains(typ, "REAL") || strings.Contains(typ, "FLOA") || strings.Contains(typ, "DOUB"):
		return "real"
	default:
		return "numeric"
	}
}

func anyPrefix(value string, prefixes ...string) bool {
	return slices.ContainsFunc(prefixes, func(prefix string) bool { return strings.HasPrefix(value, prefix) })
}

func (c *physicalColumn) setTypeModifiers() {
	match := modifiers.FindStringSubmatch(c.Native)
	if match == nil {
		return
	}
	first, err := strconv.Atoi(match[1])
	if err != nil {
		return
	}
	switch {
	case anyPrefix(strings.ToLower(c.Native), "decimal", "numeric"):
		c.Precision = &first
		if second, err := strconv.Atoi(match[2]); err == nil {
			c.Scale = &second
		}
	case c.Type == "date" || c.Type == "time" || c.Type == "datetime":
		c.FractionalSeconds = &first
	default:
		c.Length = &first
	}
}

func columnDefault(expression string) object {
	expression = strings.TrimSpace(expression)
	if expression == "" {
		return nil
	}
	result := object{"expression": expression}
	value := expression
	for len(value) >= 2 && value[0] == '(' && value[len(value)-1] == ')' {
		value = strings.TrimSpace(value[1 : len(value)-1])
	}
	value = strings.TrimSpace(castSuffix.ReplaceAllString(value, ""))
	switch {
	case strings.EqualFold(value, "null"):
		result["value"] = nil
	case strings.EqualFold(value, "true"), strings.EqualFold(value, "false"):
		result["value"] = strings.EqualFold(value, "true")
	case literalNumber.MatchString(value):
		if number, err := strconv.ParseFloat(value, 64); err == nil {
			result["value"] = number
		} else {
			result["value"] = nil
		}
	case len(value) > 0 && (value[0] == '\'' || value[0] == '"') && value[len(value)-1] == value[0]:
		quote := value[:1]
		if len(value) == 1 {
			result["value"] = ""
		} else {
			result["value"] = strings.ReplaceAll(value[1:len(value)-1], quote+quote, quote)
		}
	}
	return result
}

func sqlSuffix(pattern *regexp.Regexp, text string) string {
	if match := pattern.FindStringSubmatch(text); match != nil {
		return strings.TrimSpace(match[1])
	}
	return ""
}

func parseIndex(ddl string) ([]string, string) {
	open := strings.IndexByte(ddl, '(')
	if open < 0 {
		return nil, ""
	}
	close := matchingParen(ddl, open)
	if close < 0 {
		return nil, ""
	}
	keys := []string{}
	start := open + 1
	add := func(end int) {
		if text := strings.TrimSpace(ddl[start:end]); text != "" {
			keys = append(keys, strings.TrimSpace(indexDirection.ReplaceAllString(text, "")))
		}
		start = end + 1
	}
	walkSQL(ddl[start:close], func(pos, depth int, char byte) bool {
		if char == ',' && depth == 0 {
			add(open + 1 + pos)
		}
		return true
	})
	add(close)
	return keys, sqlSuffix(indexWhere, ddl[close+1:])
}

func checkConstraints(ddl string) []physicalCheck {
	checks := []physicalCheck{}
	for {
		match := checkSQL.FindStringIndex(ddl)
		if match == nil {
			return checks
		}
		open := match[1] - 1
		close := matchingParen(ddl, open)
		if close < 0 {
			return checks
		}
		checks = append(checks, physicalCheck{Expression: strings.TrimSpace(ddl[open+1 : close])})
		ddl = ddl[close+1:]
	}
}

func matchingParen(ddl string, open int) int {
	close := -1
	walkSQL(ddl[open:], func(pos, depth int, char byte) bool {
		if char == ')' && depth == 0 {
			close = open + pos
			return false
		}
		return true
	})
	return close
}

func walkSQL(text string, visit func(pos, depth int, char byte) bool) {
	depth := 0
	var quote byte
	for i := 0; i < len(text); i++ {
		char := text[i]
		if quote != 0 {
			if char == quote {
				if i+1 < len(text) && text[i+1] == quote {
					i++
				} else {
					quote = 0
				}
			}
			continue
		}
		switch char {
		case '\'', '"', '`':
			quote = char
		case '[':
			quote = ']'
		case '(':
			depth++
		case ')':
			depth--
		}
		if !visit(i, depth, char) {
			return
		}
	}
}
