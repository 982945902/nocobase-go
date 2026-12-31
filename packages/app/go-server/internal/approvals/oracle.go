package approvals

import (
	"context"
	"database/sql"
	"regexp"
	"slices"
	"strings"

	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/migration"
)

type oracleApprovalConn struct{ migration.Conn }

func (oracleApprovalConn) IsOracle() bool { return true }

func approvalDDLConn(conn migration.Conn) migration.Conn {
	if oracle, ok := conn.(oracleApprovalConn); ok {
		return oracle.Conn
	}
	return conn
}

func approvalOracle(conn migration.Conn) bool {
	if db, ok := conn.(*sql.DB); ok {
		return database.IsOracle(db)
	}
	engine, ok := conn.(interface{ IsOracle() bool })
	return ok && engine.IsOracle()
}

var (
	oracleApprovalWord   = regexp.MustCompile(`'([^']|'')*'|"([^"]|"")*"|[a-zA-Z_][a-zA-Z_0-9]*`)
	oracleApprovalLimit  = regexp.MustCompile(` LIMIT ([0-9]+|\?)$`)
	oracleApprovalCast   = regexp.MustCompile(`CAST\(((?:"[^"]+"|[a-z_][a-z_0-9]*)(?:\.(?:"[^"]+"|[a-z_][a-z_0-9]*))?) AS text\)`)
	oracleApprovalInsert = regexp.MustCompile(`^INSERT INTO (approval_flows|approval_flow_settings) (.*) ON CONFLICT \(key\) DO NOTHING$`)
)

func approvalSQLOracle(query string, args []any) (string, []any) {
	// Approval SQL uses logical lowercase names, matching the Node collection
	// builder's quoted Oracle identifiers. Keep string literals and explicit
	// identifiers intact, including those assembled from a business collection.
	query = oracleApprovalCast.ReplaceAllStringFunc(query, func(cast string) string {
		column := oracleApprovalCast.FindStringSubmatch(cast)[1]
		switch column {
		case "env", "origin", "localized_titles", "write_back_results", "response", "ext", "payload", "grants", "value", "permissions", "metadata", "import_request", "actions":
			return column
		case "updated_at":
			return `TO_CHAR(updated_at,'YYYY-MM-DD HH24:MI:SS.FF9')`
		default:
			return `CAST(` + column + ` AS VARCHAR2(4000))`
		}
	})
	if strings.HasSuffix(query, ` LIMIT ? OFFSET ?`) {
		query = strings.TrimSuffix(query, ` LIMIT ? OFFSET ?`) + ` OFFSET ? ROWS FETCH NEXT ? ROWS ONLY`
		args = slices.Clone(args)
		args[len(args)-2], args[len(args)-1] = args[len(args)-1], args[len(args)-2]
	} else {
		query = oracleApprovalLimit.ReplaceAllString(query, ` FETCH FIRST $1 ROWS ONLY`)
	}
	if strings.HasPrefix(query, `SELECT EXISTS`) {
		query = `SELECT CASE WHEN ` + strings.TrimPrefix(query, `SELECT `) + ` THEN 1 ELSE 0 END FROM DUAL`
	} else if strings.HasPrefix(query, `SELECT (SELECT `) {
		query += ` FROM DUAL`
	}
	query = oracleApprovalWord.ReplaceAllStringFunc(query, func(word string) string {
		if word[0] == '\'' || word[0] == '"' {
			return word
		}
		switch strings.ToUpper(word) {
		case "TRUE":
			return "1"
		case "FALSE":
			return "0"
		case "SELECT", "INSERT", "UPDATE", "DELETE", "AS", "DISTINCT", "FROM", "INTO", "VALUES", "SET", "WHERE", "LEFT", "JOIN", "ON", "AND", "OR", "NOT", "IN", "EXISTS", "IS", "NULL", "CASE", "WHEN", "THEN", "ELSE", "END", "ORDER", "BY", "GROUP", "ASC", "DESC", "NULLS", "LAST", "OFFSET", "ROWS", "FETCH", "NEXT", "FIRST", "ONLY", "FOR", "RETURNING", "LIKE", "ESCAPE", "COALESCE", "NULLIF", "LOWER", "COUNT", "SUM", "MAX", "MIN", "CAST", "VARCHAR2", "TO_CHAR", "DUAL", "CONFLICT", "DO", "NOTHING":
			return word
		default:
			return `"` + word + `"`
		}
	})
	for i, arg := range args {
		if flag, ok := arg.(bool); ok {
			args = slices.Clone(args)
			args[i] = oracleApprovalBool(flag)
			for j := i + 1; j < len(args); j++ {
				if flag, ok := args[j].(bool); ok {
					args[j] = oracleApprovalBool(flag)
				}
			}
			break
		}
	}
	return query, args
}

func oracleApprovalBool(flag bool) int64 {
	if flag {
		return 1
	}
	return 0
}

func (c oracleApprovalConn) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if insert := oracleApprovalInsert.FindStringSubmatch(query); insert != nil {
		// A unique-index hint skips duplicate keys without a race between checking
		// and inserting a flow during concurrent startup or settings updates.
		query, args = approvalSQLOracle(`INSERT INTO `+insert[1]+` `+insert[2], args)
		hint := `INSERT /*+ IGNORE_ROW_ON_DUPKEY_INDEX("` + insert[1] + `" ("key")) */`
		return c.Conn.ExecContext(ctx, hint+strings.TrimPrefix(query, "INSERT"), args...)
	}
	query, args = approvalSQLOracle(query, args)
	return c.Conn.ExecContext(ctx, query, args...)
}

func (c oracleApprovalConn) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	query, args = approvalSQLOracle(query, args)
	return c.Conn.QueryContext(ctx, query, args...)
}

func (c oracleApprovalConn) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	query, args = approvalSQLOracle(query, args)
	return c.Conn.QueryRowContext(ctx, query, args...)
}
