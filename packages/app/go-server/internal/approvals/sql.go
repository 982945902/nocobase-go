package approvals

import (
	"context"
	"database/sql"
	"regexp"
	"strings"

	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/migration"
)

// The approval queries use ANSI identifier quotes. Normalize MySQL's different
// text-cast name and its reserved key identifier at the database boundary.
type mysqlApprovalConn struct{ migration.Conn }

var mysqlApprovalIdentifier = regexp.MustCompile(`'([^']|'')*'|"([^"]|"")*"|` + "`[^`]*`" + `|\b(?:key|cursor)\b`)

func (mysqlApprovalConn) IsMySQL() bool { return true }

func approvalSQLMySQL(query string) string {
	query = mysqlApprovalIdentifier.ReplaceAllStringFunc(query, func(word string) string {
		if word == "key" || word == "cursor" {
			return `"` + word + `"`
		}
		return word
	})
	query = strings.ReplaceAll(query, ` ON CONFLICT ("key") DO NOTHING`, ` ON DUPLICATE KEY UPDATE "key"="key"`)
	query = strings.ReplaceAll(query, ` AS text)`, ` AS CHAR)`)
	return strings.ReplaceAll(query, ` DESC NULLS LAST`, ` DESC`)
}

func (c mysqlApprovalConn) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return c.Conn.ExecContext(ctx, approvalSQLMySQL(query), args...)
}

func (c mysqlApprovalConn) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return c.Conn.QueryContext(ctx, approvalSQLMySQL(query), args...)
}

func (c mysqlApprovalConn) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return c.Conn.QueryRowContext(ctx, approvalSQLMySQL(query), args...)
}

func approvalMySQL(conn migration.Conn) bool {
	if db, ok := conn.(*sql.DB); ok {
		return database.IsMySQL(db)
	}
	if engine, ok := conn.(interface{ IsMySQL() bool }); ok {
		return engine.IsMySQL()
	}
	return false
}

func approvalRuntimeConn(conn migration.Conn, mysql bool) migration.Conn {
	if mysql {
		return mysqlApprovalConn{conn}
	}
	if approvalOracle(conn) {
		return oracleApprovalConn{conn}
	}
	return conn
}

func unwrapApprovalConn(conn migration.Conn) migration.Conn {
	switch wrapped := conn.(type) {
	case mysqlApprovalConn:
		conn = wrapped.Conn
	case oracleApprovalConn:
		conn = wrapped.Conn
	}
	return conn
}

func approvalTx(conn migration.Conn) *sql.Tx {
	conn = unwrapApprovalConn(conn)
	if pending, ok := conn.(*functionTransaction); ok {
		return pending.Tx
	}
	tx, _ := conn.(*sql.Tx)
	return tx
}

func (s *service) db() migration.Conn {
	return approvalRuntimeConn(s.host.DB, database.IsMySQL(s.host.DB))
}

func insertApprovalID(ctx context.Context, db migration.Conn, query string, args ...any) (int64, error) {
	if approvalMySQL(db) {
		result, err := db.ExecContext(ctx, query, args...)
		if err != nil {
			return 0, err
		}
		return result.LastInsertId()
	}
	var id int64
	if approvalOracle(db) {
		_, err := db.ExecContext(ctx, query+` RETURNING id INTO ?`, append(args, sql.Out{Dest: &id})...)
		return id, err
	}
	err := db.QueryRowContext(ctx, query+` RETURNING id`, args...).Scan(&id)
	return id, err
}
