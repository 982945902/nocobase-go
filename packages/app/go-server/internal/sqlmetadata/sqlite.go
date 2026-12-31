package sqlmetadata

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

const sqliteTables = `
FROM main.sqlite_schema AS s
WHERE (?1 = '' OR ?1 = 'main') AND s.type IN ('table', 'view')
  AND s.name NOT GLOB 'sqlite_*'`

var sqliteCatalog = catalog{
	list: `SELECT 'main', s.name, s.type, '' ` + sqliteTables + ` ORDER BY s.name`,
	lookup: `SELECT 'main', s.name, s.type, '', s.sql,
  (SELECT strict FROM pragma_table_list(s.name) WHERE schema = 'main' AND type IN ('table', 'virtual')), NULL ` + sqliteTables + ` AND s.name = ?2`,
	columnsRead:     readSQLiteColumns,
	indexesRead:     readSQLiteIndexes,
	foreignKeysRead: readSQLiteForeignKeys,
}

func readSQLiteColumns(ctx context.Context, conn Querier, table *Table) error {
	const query = `SELECT cid, name, type, "notnull", dflt_value, pk, hidden
FROM pragma_table_xinfo(?, 'main') WHERE hidden <> 1 ORDER BY cid`
	type primaryColumn struct {
		position int
		index    int
	}
	var primary []primaryColumn
	ddl := table.ViewDefinition
	table.Inspection.Aspects["comments"] = "unsupported"
	if table.Kind == "view" {
		table.ViewDefinition = sqliteAfterKeyword(ddl, "as")
	} else {
		table.CheckConstraints = sqliteChecks(ddl)
		table.partial("checkConstraints", "SQLITE_CHECK_CONSTRAINT_PARTIAL", "SQLite check constraints are read from the table definition.")
	}
	generatedWarning := false
	err := scanRows(ctx, conn, query, []any{table.TableName}, func(rows *sql.Rows) error {
		var column Column
		var notNull bool
		var defaultValue sql.NullString
		var pk, hidden int
		if err := rows.Scan(&column.OrdinalPosition, &column.ColumnName, &column.NativeType, &notNull, &defaultValue, &pk, &hidden); err != nil {
			return err
		}
		column.OrdinalPosition++
		column.Nullable = !notNull && pk == 0
		column.Default = parseDefault(defaultValue)
		if hidden == 2 || hidden == 3 {
			column.Generated = &GeneratedColumn{Stored: new(hidden == 3)}
			generatedWarning = true
		}
		setSQLiteType(&column)
		if pk > 0 {
			primary = append(primary, primaryColumn{position: pk, index: len(table.Columns)})
		}
		table.Columns = append(table.Columns, column)
		return nil
	})
	if err != nil {
		return err
	}
	if generatedWarning {
		table.partial("columns", "SQLITE_GENERATED_EXPRESSION_PARTIAL", "SQLite PRAGMA table_xinfo does not expose generated expressions.")
	}
	if len(primary) > 0 {
		slices.SortFunc(primary, func(a, b primaryColumn) int { return a.position - b.position })
		table.PrimaryKey = &KeyConstraint{Columns: make([]string, len(primary))}
		for offset, pk := range primary {
			table.PrimaryKey.Columns[offset] = table.Columns[pk.index].ColumnName
		}
	}
	return nil
}

var sqliteTypeArguments = regexp.MustCompile(`\(\s*(\d+)\s*(?:,\s*(-?\d+)\s*)?\)`)

func setSQLiteType(column *Column) {
	native := strings.ToUpper(column.NativeType)
	column.Affinity = "numeric"
	switch {
	case strings.Contains(native, "INT"):
		column.Affinity = "integer"
	case strings.Contains(native, "CHAR") || strings.Contains(native, "CLOB") || strings.Contains(native, "TEXT"):
		column.Affinity = "text"
	case native == "" || strings.Contains(native, "BLOB"):
		column.Affinity = "blob"
	case strings.Contains(native, "REAL") || strings.Contains(native, "FLOA") || strings.Contains(native, "DOUB"):
		column.Affinity = "real"
	}
	base, _, _ := strings.Cut(native, "(")
	column.DataType = physicalType(base)
	if column.DataType == "integer" || column.DataType == "bigInt" {
		column.IntegerBits = new(64)
	}
	if column.DataType == "float" || column.DataType == "double" {
		column.BinaryPrecision = new(53)
	}
	if matches := sqliteTypeArguments.FindStringSubmatch(column.NativeType); matches != nil {
		first, err := strconv.Atoi(matches[1])
		if err != nil {
			return
		}
		switch column.DataType {
		case "time", "datetime":
			column.FractionalSecondsPrecision = &first
		case "char", "string", "text", "blob":
			column.Length = &first
		case "decimal":
			column.Precision = &first
			if scale, err := strconv.Atoi(matches[2]); err == nil {
				column.Scale = &scale
			}
		}
	}
}

func readSQLiteIndexes(ctx context.Context, conn Querier, table *Table) error {
	binaryColumns := true
	if table.Kind == "table" {
		for _, token := range sqliteTokens(table.ViewDefinition) {
			if token == "collate" {
				binaryColumns = false
				break
			}
		}
		table.ViewDefinition = ""
	}
	const query = `SELECT il.name, il."unique", il.origin, il.partial, s.sql, x.seqno, x.name, x."desc", x.coll
FROM pragma_index_list(?, 'main') AS il
LEFT JOIN main.sqlite_schema AS s ON s.type = 'index' AND s.name = il.name
JOIN pragma_index_xinfo(il.name, 'main') AS x ON x.key = 1
ORDER BY il.name, x.seqno`
	var expressions []string
	var hasPrimaryIndex bool
	err := scanRows(ctx, conn, query, []any{table.TableName}, func(rows *sql.Rows) error {
		var index Index
		var origin string
		var ddl, name, collation sql.NullString
		var position int
		var descending bool
		if err := rows.Scan(&index.Name, &index.Unique, &origin, &index.Partial, &ddl, &position, &name, &descending, &collation); err != nil {
			return err
		}
		last := len(table.Indexes) - 1
		if last < 0 || table.Indexes[last].Name != index.Name {
			index.Keys = []IndexKey{}
			expressions, index.Predicate = sqliteIndexDefinition(ddl.String)
			switch origin {
			case "pk":
				hasPrimaryIndex = true
				index.BacksConstraint = &ConstraintRef{Kind: "primaryKey"}
			case "u":
				index.BacksConstraint = &ConstraintRef{Kind: "unique"}
				table.UniqueConstraints = append(table.UniqueConstraints, KeyConstraint{Columns: []string{}})
			}
			if index.Partial && index.Predicate == "" {
				table.partial("indexes", "SQLITE_INDEX_PREDICATE_PARTIAL", fmt.Sprintf("Could not read the predicate for SQLite index %q.", index.Name))
			}
			table.Indexes = append(table.Indexes, index)
			last++
		}
		key := IndexKey{Order: "asc"}
		if descending {
			key.Order = "desc"
		}
		if name.Valid {
			key.ColumnName = name.String
			// SQLite does not expose the declared column collation through PRAGMA.
			// An explicit COLLATE may make index equality differ from column equality.
			if !binaryColumns || collation.String != "BINARY" {
				key.ColumnEquality = new(false)
			}
			if origin == "u" {
				constraint := &table.UniqueConstraints[len(table.UniqueConstraints)-1]
				constraint.Columns = append(constraint.Columns, name.String)
			}
		} else if position < len(expressions) {
			key.Expression = expressions[position]
		} else {
			table.partial("indexes", "SQLITE_INDEX_EXPRESSION_PARTIAL", fmt.Sprintf("Could not read an expression for SQLite index %q.", index.Name))
			return nil
		}
		table.Indexes[last].Keys = append(table.Indexes[last].Keys, key)
		return nil
	})
	if err != nil {
		return err
	}
	// A sole INTEGER primary key without a backing index aliases the rowid.
	// WITHOUT ROWID and the historical inline PRIMARY KEY DESC both have an index.
	if !hasPrimaryIndex && table.PrimaryKey != nil && len(table.PrimaryKey.Columns) == 1 {
		for offset := range table.Columns {
			column := &table.Columns[offset]
			if column.ColumnName == table.PrimaryKey.Columns[0] && strings.EqualFold(strings.TrimSpace(column.NativeType), "INTEGER") {
				column.AutoIncrement = true
			}
		}
	}
	return nil
}

func readSQLiteForeignKeys(ctx context.Context, conn Querier, table *Table) error {
	const query = `SELECT f.id, f."from", f."table", coalesce(f."to", p.name), f.on_update, f.on_delete
FROM pragma_foreign_key_list(?, 'main') AS f
LEFT JOIN pragma_table_xinfo(f."table", 'main') AS p ON f."to" IS NULL AND p.pk = f.seq + 1
ORDER BY f.id, f.seq`
	previous := -1
	return scanRows(ctx, conn, query, []any{table.TableName}, func(rows *sql.Rows) error {
		var id int
		var column, referencedTable, updated, deleted string
		var referencedColumn sql.NullString
		if err := rows.Scan(&id, &column, &referencedTable, &referencedColumn, &updated, &deleted); err != nil {
			return err
		}
		if previous != id {
			previous = id
			table.ForeignKeys = append(table.ForeignKeys, ForeignKey{
				ReferencedCollection: CollectionIdentity{Schema: table.Schema, TableName: referencedTable},
				ReferencedColumns:    []string{}, OnUpdate: referentialAction(updated), OnDelete: referentialAction(deleted),
			})
		}
		key := &table.ForeignKeys[len(table.ForeignKeys)-1]
		key.Columns = append(key.Columns, column)
		if referencedColumn.Valid {
			key.ReferencedColumns = append(key.ReferencedColumns, referencedColumn.String)
		} else {
			table.partial("foreignKeys", "SQLITE_REFERENCED_COLUMN_UNAVAILABLE", fmt.Sprintf("Could not resolve the implicit foreign key target on %q.", referencedTable))
		}
		return nil
	})
}

// sqliteTokens iterates SQLite DDL tokens needed to delimit expressions. Quoted
// names, values and comments cannot contribute structural punctuation or words.
func sqliteTokens(sqlText string) func(func(int, string) bool) {
	return func(yield func(int, string) bool) {
		for i := 0; i < len(sqlText); {
			start := i
			character := sqlText[i]
			i++
			switch {
			case strings.HasPrefix(sqlText[start:], "--"):
				end := strings.IndexByte(sqlText[i:], '\n')
				if end < 0 {
					return
				}
				i += end + 1
			case strings.HasPrefix(sqlText[start:], "/*"):
				end := strings.Index(sqlText[i+1:], "*/")
				if end < 0 {
					return
				}
				i += end + 3
			case character == '\'' || character == '"' || character == '`' || character == '[':
				end := character
				if character == '[' {
					end = ']'
				}
				for i < len(sqlText) {
					i++
					if sqlText[i-1] != end {
						continue
					}
					if character == '[' || i == len(sqlText) || sqlText[i] != end {
						break
					}
					i++
				}
			case sqliteWordByte(character):
				for i < len(sqlText) && sqliteWordByte(sqlText[i]) {
					i++
				}
				if !yield(start, strings.ToLower(sqlText[start:i])) {
					return
				}
			case character == '(' || character == ')' || character == ',':
				if !yield(start, sqlText[start:i]) {
					return
				}
			}
		}
	}
}

func sqliteWordByte(character byte) bool {
	return character >= 0x80 || character == '_' || character == '$' || unicode.IsLetter(rune(character)) || unicode.IsDigit(rune(character))
}

func sqliteAfterKeyword(ddl, keyword string) string {
	depth := 0
	for offset, token := range sqliteTokens(ddl) {
		switch token {
		case "(":
			depth++
		case ")":
			depth--
		case keyword:
			if depth == 0 {
				return strings.TrimSpace(ddl[offset+len(keyword):])
			}
		}
	}
	return ""
}

func sqliteIndexDefinition(ddl string) ([]string, string) {
	var expressions []string
	depth, start := 0, 0
	for offset, token := range sqliteTokens(ddl) {
		switch token {
		case "(":
			depth++
			if depth == 1 {
				start = offset + 1
			}
		case ")", ",":
			if depth == 1 {
				expressions = append(expressions, sqliteIndexExpression(ddl[start:offset]))
				start = offset + 1
			}
			if token == ")" {
				depth--
				if depth == 0 {
					return expressions, sqliteAfterKeyword(ddl[offset+1:], "where")
				}
			}
		}
	}
	return nil, ""
}

var sqliteIndexOrder = regexp.MustCompile(`(?i)\s+(?:asc|desc)\s*$`)

func sqliteIndexExpression(expression string) string {
	return strings.TrimSpace(sqliteIndexOrder.ReplaceAllString(expression, ""))
}

func sqliteChecks(ddl string) []CheckConstraint {
	checks := []CheckConstraint{}
	depth, start := 0, -1
	var wantExpression bool
	for offset, token := range sqliteTokens(ddl) {
		switch {
		case start >= 0:
			switch token {
			case "(":
				depth++
			case ")":
				depth--
				if depth == 0 {
					checks = append(checks, CheckConstraint{Expression: strings.TrimSpace(ddl[start:offset])})
					start = -1
				}
			}
		case wantExpression && token == "(":
			start, depth, wantExpression = offset+1, 1, false
		default:
			wantExpression = token == "check"
		}
	}
	return checks
}
