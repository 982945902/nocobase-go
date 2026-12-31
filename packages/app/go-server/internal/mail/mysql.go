package mail

import (
	"errors"
	"regexp"
	"strings"

	"github.com/go-sql-driver/mysql"
)

func mysqlDuplicate(err error) bool {
	var duplicate *mysql.MySQLError
	return errors.As(err, &duplicate) && duplicate.Number == 1062
}

var excludedColumn = regexp.MustCompile(`excluded\.("[a-z_]+"|[a-z_]+)`)

// upsertSQL adapts mail inserts whose conflicting unique key identifies the same row.
// Conditional or ambiguous conflicts are handled at their call sites.
func upsertSQL(mysql bool, query string) string {
	if !mysql {
		return query
	}
	insert, conflict, _ := strings.Cut(query, " ON CONFLICT ")
	if _, update, ok := strings.Cut(conflict, "DO UPDATE SET "); ok {
		return insert + " ON DUPLICATE KEY UPDATE " + excludedColumn.ReplaceAllString(update, "VALUES($1)")
	}
	_, columns, _ := strings.Cut(insert, "(")
	column, _, _ := strings.Cut(columns, ",")
	return insert + " ON DUPLICATE KEY UPDATE " + column + "=" + column
}

func (s *service) textID(column string) string {
	if s.oracle {
		return "CAST(" + column + " AS VARCHAR2(255))"
	}
	if s.mysql {
		return "CONVERT(" + column + " USING utf8mb4) COLLATE utf8mb4_bin"
	}
	return "CAST(" + column + " AS TEXT)"
}
