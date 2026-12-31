package demomode

import (
	"database/sql"
	"strings"

	"nocobase.local/server/internal/database"
)

func mysqlDialect(dialect string) bool {
	return dialect == "mysql" || dialect == "mariadb"
}

func (s *Service) insertIfMissing(query, keys, unchanged string) string {
	if database.IsOracle(s.db) {
		table, _, _ := strings.Cut(strings.TrimPrefix(query, "INSERT INTO "), "(")
		table = strings.TrimSpace(table)
		columns := strings.Split(keys, ",")
		for i, column := range columns {
			columns[i] = `"` + strings.Trim(column, ` "`) + `"`
		}
		return strings.Replace(query, "INSERT INTO ", "INSERT /*+ IGNORE_ROW_ON_DUPKEY_INDEX("+table+" ("+strings.Join(columns, ",")+")) */ INTO ", 1)
	}
	if database.IsMySQL(s.db) {
		return query + ` ON DUPLICATE KEY UPDATE ` + unchanged + `=` + unchanged
	}
	return query + ` ON CONFLICT (` + keys + `) DO NOTHING`
}

type sqlWrite struct {
	statement, table, schema string
}

type token struct {
	kind byte
	text string
}

func writes(query, dialect string, visit func(sqlWrite)) {
	var local [32]token
	statement := local[:0]
	for i := 0; i < len(query); {
		t, next := scanToken(query, i, dialect)
		i = next
		switch t.kind {
		case 0:
		case ';':
			classify(statement, dialect, visit)
			statement = statement[:0]
		default:
			statement = append(statement, t)
		}
	}
	classify(statement, dialect, visit)
}

func scanToken(s string, i int, dialect string) (token, int) {
	ch := s[i]
	if ch == ' ' || ch >= '\t' && ch <= '\r' {
		return token{}, i + 1
	}
	mysql := mysqlDialect(dialect)
	dashComment := strings.HasPrefix(s[i:], "--") && (!mysql || i+2 == len(s) || s[i+2] <= ' ' || s[i+2] == 127)
	if dashComment || mysql && ch == '#' {
		if end := strings.IndexByte(s[i:], '\n'); end >= 0 {
			return token{}, i + end + 1
		}
		return token{}, len(s)
	}
	if strings.HasPrefix(s[i:], "/*") {
		var comment token
		if mysql && (strings.HasPrefix(s[i:], "/*!") || strings.HasPrefix(s[i:], "/*M!") || strings.HasPrefix(s[i:], "/*+")) {
			comment.kind = '!'
		}
		depth := 1
		for i += 2; i < len(s); i++ {
			switch {
			case dialect == "postgres" && strings.HasPrefix(s[i:], "/*"):
				depth++
				i++
			case strings.HasPrefix(s[i:], "*/"):
				depth--
				if depth == 0 {
					return comment, i + 2
				}
				i++
			}
		}
		return comment, len(s)
	}
	if ch == '\'' || ch == '"' || ch == '`' || ch == '[' && dialect == "sqlite" {
		end := ch
		if ch == '[' {
			end = ']'
		}
		escaped := ch == '\'' && dialect == "postgres" && i > 0 && (s[i-1] == 'e' || s[i-1] == 'E') && (i == 1 || !wordByte(s[i-2]))
		for j := i + 1; j < len(s); j++ {
			// MySQL may interpret backslashes in string literals differently
			// depending on the session SQL mode. Guarded queries can bind values.
			if mysql && ch == '\'' && s[j] == '\\' {
				return token{kind: '!'}, len(s)
			}
			if escaped && s[j] == '\\' {
				j++
				continue
			}
			if s[j] == end {
				if ch != '[' && j+1 < len(s) && s[j+1] == end {
					j++
					continue
				}
				if ch == '\'' {
					return token{kind: '\''}, j + 1
				}
				name := strings.ReplaceAll(s[i+1:j], string(end)+string(end), string(end))
				if !mysql && dialect != "oracle" {
					name = strings.ToLower(name)
				}
				return token{kind: 'i', text: name}, j + 1
			}
		}
		return token{kind: '?'}, len(s)
	}
	if ch == '$' && dialect == "postgres" {
		j := i + 1
		if j < len(s) && (s[j] < '0' || s[j] > '9') {
			for j < len(s) && s[j] != '$' && wordByte(s[j]) {
				j++
			}
			if j < len(s) && s[j] == '$' {
				tag := s[i : j+1]
				if end := strings.Index(s[j+1:], tag); end >= 0 {
					return token{kind: '\''}, j + 1 + end + len(tag)
				}
				return token{kind: '?'}, len(s)
			}
		}
	}
	if wordByte(ch) {
		j := i + 1
		for j < len(s) && wordByte(s[j]) {
			j++
		}
		name := s[i:j]
		if dialect == "oracle" {
			name = strings.ToUpper(name)
		} else if !mysql {
			name = strings.ToLower(name)
		}
		return token{kind: 'w', text: name}, j
	}
	return token{kind: ch}, i + 1
}

func wordByte(ch byte) bool {
	return ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '_' || ch == '$' || ch >= 128
}

func keyword(tokens []token, i int) string {
	if i < len(tokens) && tokens[i].kind == 'w' {
		return strings.ToLower(tokens[i].text)
	}
	return ""
}

func target(tokens []token, i int, statement string) string {
	switch statement {
	case "insert", "replace", "merge", "update", "delete", "truncate":
	default:
		return ""
	}
	if (statement == "insert" || statement == "update") && keyword(tokens, i) == "or" {
		i += 2
	}
	switch statement {
	case "insert", "replace", "merge":
		if keyword(tokens, i) != "into" {
			return ""
		}
		i++
	case "delete":
		if keyword(tokens, i) != "from" {
			return ""
		}
		i++
	case "truncate":
		if keyword(tokens, i) == "table" {
			i++
		}
	}
	if keyword(tokens, i) == "only" {
		i++
	}
	var table string
	for i < len(tokens) && (tokens[i].kind == 'w' || tokens[i].kind == 'i') {
		table = tokens[i].text
		if i+1 >= len(tokens) || tokens[i+1].kind != '.' {
			break
		}
		i += 2
	}
	return table
}

// mysqlWrite accepts writes with one unambiguous target. MySQL also supports
// multi-table updates and deletes, whose effects cannot be decided by one name.
func mysqlWrite(tokens []token, statement string) sqlWrite {
	write := sqlWrite{statement: statement}
	i := 1
	switch statement {
	case "insert":
		if keyword(tokens, i) != "into" {
			return write
		}
		i++
	case "delete":
		if keyword(tokens, i) != "from" {
			return write
		}
		i++
	case "update":
	default:
		return write
	}
	if i >= len(tokens) || tokens[i].kind != 'w' && tokens[i].kind != 'i' {
		return write
	}
	table := tokens[i].text
	var schema string
	i++
	if i+1 < len(tokens) && tokens[i].kind == '.' && (tokens[i+1].kind == 'w' || tokens[i+1].kind == 'i') {
		schema, table = table, tokens[i+1].text
		i += 2
	}
	if keyword(tokens, i) == "as" && i+1 < len(tokens) && (tokens[i+1].kind == 'w' || tokens[i+1].kind == 'i') {
		i += 2
	}
	if statement == "update" && keyword(tokens, i) != "set" {
		return write
	}
	if statement == "delete" && i < len(tokens) {
		switch keyword(tokens, i) {
		case "where", "order", "limit":
		default:
			return write
		}
	}
	write.table, write.schema = table, schema
	return write
}

func classify(tokens []token, dialect string, visit func(sqlWrite)) {
	for len(tokens) > 0 && tokens[0].kind == '(' {
		tokens = tokens[1:]
	}
	if len(tokens) == 0 {
		return
	}
	statement := keyword(tokens, 0)
	mysql := mysqlDialect(dialect)
	if dialect == "oracle" {
		classifyOracle(tokens, statement, visit)
		return
	}
	if mysql {
		for _, t := range tokens {
			if t.kind == '!' {
				visit(sqlWrite{statement: statement})
				return
			}
		}
	}
	switch statement {
	case "select", "values", "table", "with", "explain":
		for i, t := range tokens {
			if t.kind == 'w' {
				switch keyword(tokens, i) {
				case "insert", "delete", "merge", "replace", "upsert":
					if statement == "with" || statement == "explain" {
						visit(sqlWrite{statement: statement, table: target(tokens, i+1, keyword(tokens, i))})
						return
					}
				case "update":
					if (statement == "with" || statement == "explain") && (i == 0 || keyword(tokens, i-1) != "for") {
						visit(sqlWrite{statement: statement, table: target(tokens, i+1, keyword(tokens, i))})
						return
					}
				case "into":
					visit(sqlWrite{statement: statement}) // SELECT INTO creates a table.
					return
				}
			}
			if mysql && t.kind == ':' && i+1 < len(tokens) && tokens[i+1].kind == '=' {
				visit(sqlWrite{statement: statement})
				return
			}
			if (t.kind == 'w' || t.kind == 'i') && i+1 < len(tokens) && tokens[i+1].kind == '(' {
				switch strings.ToLower(t.text) {
				case "nextval", "setval", "lo_import", "lo_export", "lo_create", "lo_unlink", "load_extension", "set_config":
					visit(sqlWrite{statement: statement})
					return
				case "get_lock", "release_lock", "release_all_locks", "last_insert_id":
					if mysql && (strings.ToLower(t.text) != "last_insert_id" || i+2 >= len(tokens) || tokens[i+2].kind != ')') {
						visit(sqlWrite{statement: statement})
						return
					}
				}
			}
		}
	case "pragma":
		name := keyword(tokens, 1)
		if len(tokens) > 3 && tokens[2].kind == '.' {
			name = keyword(tokens, 3)
		}
		for _, t := range tokens {
			if t.kind == '(' {
				switch name {
				case "table_info", "table_xinfo", "index_info", "index_xinfo", "index_list", "foreign_key_list", "foreign_key_check", "integrity_check", "quick_check":
					continue
				default:
					visit(sqlWrite{statement: statement})
					return
				}
			}
			if t.kind == '=' || t.text == "wal_checkpoint" || t.text == "optimize" || t.text == "incremental_vacuum" {
				visit(sqlWrite{statement: statement})
				return
			}
		}
	case "show", "describe", "desc", "begin", "commit", "end", "rollback", "savepoint", "release":
	case "start":
		if mysql && keyword(tokens, 1) != "transaction" {
			visit(sqlWrite{statement: statement})
		}
	case "set", "reset":
		name := keyword(tokens, 1)
		if name == "local" || name == "session" {
			name = keyword(tokens, 2)
		}
		if mysql || name != "statement_timeout" && name != "lock_timeout" {
			visit(sqlWrite{statement: statement})
		}
	default:
		if mysql {
			visit(mysqlWrite(tokens, statement))
		} else {
			visit(sqlWrite{statement: statement, table: target(tokens, 1, statement)})
		}
	}
}

func classifyOracle(tokens []token, statement string, visit func(sqlWrite)) {
	for i, t := range tokens {
		word := keyword(tokens, i)
		if t.kind == '@' || word == "nextval" ||
			statement == "with" && (word == "function" || word == "procedure") {
			visit(sqlWrite{statement: statement})
			return
		}
	}
	switch statement {
	case "select", "with":
		classify(tokens, "postgres", visit)
	case "insert", "update", "delete":
		visit(mysqlWrite(tokens, statement))
	default:
		visit(sqlWrite{statement: statement})
	}
}

func (s *Service) firstRow(query string) string {
	if database.IsOracle(s.db) {
		return query + ` FETCH FIRST 1 ROW ONLY`
	}
	return query + ` LIMIT 1`
}

func (s *Service) existsSQL(query string) string {
	if database.IsOracle(s.db) {
		return `SELECT CASE WHEN EXISTS (` + query + `) THEN 1 ELSE 0 END FROM dual`
	}
	return `SELECT EXISTS (` + query + `)`
}

func (s *Service) datasetClaimSQL() string {
	const query = `UPDATE "demo_mode_datasets" SET "state"=?,"operation_id"=?,"operation"=?,"actor_id"=?,"percent"=0,"updated_at"=?,"finished_at"=NULL,"failure"=NULL WHERE "id"=? AND "state"=? AND "updated_at"=? AND ("operation_id"=? OR ("operation_id" IS NULL AND ?`
	if database.IsOracle(s.db) {
		return query + `=1))`
	}
	return query + `))`
}

func (s *Service) nullLease(id sql.NullString) any {
	if database.IsOracle(s.db) {
		if id.Valid {
			return 0
		}
		return 1
	}
	return !id.Valid
}
