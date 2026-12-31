package mail

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"regexp"
	"slices"
	"strings"

	goora "github.com/sijms/go-ora/v2"
	"github.com/sijms/go-ora/v2/network"
)

func oracleError(err error, code int) bool {
	var failure *network.OracleError
	return errors.As(err, &failure) && failure.ErrCode == code
}

func oracleClob(value string) goora.Clob { return goora.Clob{String: value, Valid: value != ""} }

func wrapMailConn(c sqlWriter, oracle bool) sqlWriter {
	if oracle {
		return oracleMailConn{c}
	}
	return c
}

type oracleMailConn struct{ sqlWriter }

func (c oracleMailConn) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	query, args = oracleMailQuery(query, args)
	return c.sqlWriter.QueryContext(ctx, query, args...)
}

func (c oracleMailConn) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	query, args = oracleMailQuery(query, args)
	return c.sqlWriter.QueryRowContext(ctx, query, args...)
}

func (c oracleMailConn) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	insert, conflict, upsert := strings.Cut(query, " ON CONFLICT ")
	if !upsert {
		return c.exec(ctx, query, args)
	}
	result, err := c.exec(ctx, insert, args)
	if !oracleError(err, 1) {
		return result, err
	}
	if strings.HasSuffix(conflict, "DO NOTHING") {
		return driver.RowsAffected(0), nil
	}
	update, values, ok := oracleConflictUpdate(insert, conflict, args)
	if !ok {
		return nil, err
	}
	return c.exec(ctx, update, values)
}

func (c oracleMailConn) exec(ctx context.Context, query string, args []any) (sql.Result, error) {
	query, args = oracleMailQuery(query, args)
	return c.sqlWriter.ExecContext(ctx, query, args...)
}

var oracleIdentifier = regexp.MustCompile(`"([a-z_][a-z_0-9]*)"`)
var oracleSQLToken = regexp.MustCompile(`'(?:[^']|'')*'|"(?:[^"]|"")*"|[A-Za-z_][A-Za-z_0-9]*`)
var oracleMailLimit = regexp.MustCompile(` LIMIT ([0-9]+|\?)(?: OFFSET ([0-9]+|\?))?$`)
var oracleMailInsert = regexp.MustCompile(`(?s)^INSERT INTO ([a-z_]+)\s*\(([^)]*)\)\s+VALUES\s*\(([^)]*)\)$`)
var oracleMailUpdate = regexp.MustCompile(`(?s)^UPDATE ([a-z_]+) SET (.+)$`)
var oracleMailAssignment = regexp.MustCompile(`(?:^|,)\s*("?[a-z_]+"?)\s*=\s*\?`)
var oracleColumnType = regexp.MustCompile(`"([a-z_]+)" (clob|varchar2\(\d+\))(?: default '[^']*')?( not null)?`)
var oracleExcluded = regexp.MustCompile(`excluded\.("?[a-z_]+"?)`)

var oracleMailIdentifiers, oracleLobColumns, oracleRequiredStrings = func() (map[string]bool, map[string]bool, map[string]bool) {
	identifiers := map[string]bool{}
	lobs := map[string]bool{}
	required := map[string]bool{}
	for _, migration := range oracleMigrations {
		for _, statement := range migration.Up {
			for _, name := range oracleIdentifier.FindAllStringSubmatch(statement, -1) {
				identifiers[name[1]] = true
			}
			if !strings.HasPrefix(statement, `create table "`) {
				continue
			}
			table := strings.SplitN(statement, `"`, 3)[1]
			for _, column := range oracleColumnType.FindAllStringSubmatch(statement, -1) {
				key := table + "." + column[1]
				if column[2] == "clob" {
					lobs[key] = true
				}
				if column[3] != "" {
					required[key] = true
				}
			}
		}
	}
	lobs["mail_messages.internet_message_id"] = true
	lobs["__nocobase_collection_metadata.document"] = true
	for _, name := range strings.Fields("__nocobase_collection_metadata document permissions metadata") {
		identifiers[name] = true
	}
	for _, spec := range mailGrantTables {
		identifiers[spec.physical], identifiers[spec.primary] = true, true
		for _, column := range spec.columns {
			identifiers[column] = true
		}
	}
	return identifiers, lobs, required
}()

func oracleMailQuery(query string, args []any) (string, []any) {
	args = oracleMailBinds(query, args)
	if limit := oracleMailLimit.FindStringSubmatchIndex(query); limit != nil {
		count := query[limit[2]:limit[3]]
		offset := ""
		if limit[4] >= 0 {
			offset = query[limit[4]:limit[5]]
			if count == "?" && offset == "?" {
				args = slices.Clone(args)
				n := len(args)
				args[n-2], args[n-1] = args[n-1], args[n-2]
			}
		}
		query = query[:limit[0]]
		if offset != "" {
			query += " OFFSET " + offset + " ROWS"
		}
		query += " FETCH FIRST " + count + " ROWS ONLY"
	}
	query = oracleSQLToken.ReplaceAllStringFunc(query, func(token string) string {
		switch token {
		case "TRUE":
			return "1"
		case "FALSE":
			return "0"
		}
		if oracleMailIdentifiers[token] {
			return `"` + token + `"`
		}
		return token
	})
	return query, args
}

func oracleMailBinds(query string, args []any) []any {
	var copied bool
	set := func(i int, value any) {
		if !copied {
			args = slices.Clone(args)
			copied = true
		}
		args[i] = value
	}
	for i, arg := range args {
		if value, ok := arg.(bool); ok {
			if value {
				set(i, int64(1))
			} else {
				set(i, int64(0))
			}
		}
	}
	bindString := func(index int, table, column string) {
		value, ok := args[index].(string)
		if !ok {
			return
		}
		key := table + "." + strings.TrimSpace(strings.Trim(column, `"`))
		if value == "" && oracleRequiredStrings[key] {
			// Oracle VARCHAR2 treats empty text as NULL, including required subjects.
			value = "\x00"
			set(index, value)
		}
		if oracleLobColumns[key] {
			set(index, oracleClob(value))
		}
	}
	if table, columns, values, ok := oracleInsertParts(query); ok {
		index := 0
		for i, value := range values {
			if value == "?" {
				bindString(index, table, columns[i])
				index++
			}
		}
	} else if match := oracleMailUpdate.FindStringSubmatch(query); match != nil {
		setClause, _, _ := strings.Cut(match[2], " WHERE ")
		for _, assignment := range oracleMailAssignment.FindAllStringSubmatchIndex(setClause, -1) {
			index := strings.Count(setClause[:assignment[1]], "?") - 1
			bindString(index, match[1], setClause[assignment[2]:assignment[3]])
		}
	}
	return args
}

func oracleInsertParts(query string) (table string, columns, values []string, ok bool) {
	match := oracleMailInsert.FindStringSubmatch(query)
	if match == nil {
		return "", nil, nil, false
	}
	columns, values = strings.Split(match[2], ","), strings.Split(match[3], ",")
	for i := range columns {
		columns[i] = strings.TrimSpace(columns[i])
	}
	for i := range values {
		values[i] = strings.TrimSpace(values[i])
	}
	return match[1], columns, values, len(columns) == len(values)
}

func oracleConflictUpdate(insert, conflict string, args []any) (string, []any, bool) {
	table, columns, values, ok := oracleInsertParts(insert)
	if !ok {
		return "", nil, false
	}
	keys, update, ok := strings.Cut(conflict, ") DO UPDATE SET ")
	if !ok {
		return "", nil, false
	}
	keys = strings.TrimPrefix(keys, "(")
	indexByColumn := make(map[string]int, len(columns))
	index := 0
	for i, value := range values {
		if value == "?" {
			indexByColumn[strings.Trim(columns[i], `"`)] = index
			index++
		}
	}
	var bound []any
	bind := func(column string) string {
		if i, found := indexByColumn[strings.Trim(column, `"`)]; found {
			bound = append(bound, args[i])
			return "?"
		}
		return "NULL"
	}
	assignments, condition, _ := strings.Cut(update, " WHERE ")
	replace := func(sql string) string {
		return oracleExcluded.ReplaceAllStringFunc(sql, func(token string) string {
			return bind(strings.TrimPrefix(token, "excluded."))
		})
	}
	assignments = replace(assignments)
	predicates := make([]string, 0, strings.Count(keys, ",")+2)
	for _, key := range strings.Split(keys, ",") {
		key = strings.TrimSpace(key)
		predicates = append(predicates, key+"="+bind(key))
	}
	if condition != "" {
		predicates = append(predicates, replace(condition))
	}
	return "UPDATE " + table + " SET " + assignments + " WHERE " + strings.Join(predicates, " AND "), bound, true
}

var oracleMailBooleans = map[string]bool{
	"failed": true, "closed": true, "can_send": true, "read": true, "starred": true,
	"draft": true, "todo": true, "history_complete": true, "recovering": true,
}
