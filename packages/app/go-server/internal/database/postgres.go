package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/stdlib"
)

func IsPostgres(db *sql.DB) bool {
	_, ok := db.Driver().(*stdlib.Driver)
	return ok
}

// NocoBase datetime stores the application's local wall clock. Only datetimeTz stores an instant.
type wallClockCodec struct{ pgtype.TimestampCodec }

type wallClockPlan struct {
	plan     pgtype.EncodePlan
	location *time.Location
}

func (c *wallClockCodec) PlanEncode(m *pgtype.Map, oid uint32, format int16, value any) pgtype.EncodePlan {
	if _, ok := value.(time.Time); ok {
		if plan := c.TimestampCodec.PlanEncode(m, oid, format, pgtype.Timestamp{}); plan != nil {
			return wallClockPlan{plan, c.ScanLocation}
		}
	}
	return c.TimestampCodec.PlanEncode(m, oid, format, value)
}

func (p wallClockPlan) Encode(value any, buf []byte) ([]byte, error) {
	return p.plan.Encode(pgtype.Timestamp{Time: value.(time.Time).In(p.location), Valid: true}, buf)
}

type postgresConn struct{ *stdlib.Conn }

func (c postgresConn) Prepare(query string) (driver.Stmt, error) {
	return c.Conn.Prepare(postgresBinds(query))
}
func (c postgresConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	return c.Conn.PrepareContext(ctx, postgresBinds(query))
}
func (c postgresConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if len(args) > 0 {
		query = postgresBinds(query)
	}
	return c.Conn.QueryContext(ctx, query, args)
}
func (c postgresConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if len(args) > 0 {
		query = postgresBinds(query)
	}
	return c.Conn.ExecContext(ctx, query, args)
}

// Native queries using $n retain PostgreSQL operators. In portable statements ??
// denotes a literal question mark. Never substitute argument values into SQL.
func postgresBinds(s string) string {
	if !strings.Contains(s, "?") {
		return s
	}
	var out strings.Builder
	last, n := 0, 0
	for i := 0; i < len(s); {
		switch ch := s[i]; ch {
		case '\'', '"':
			escape := ch == '\'' && i > 0 && (s[i-1] == 'E' || s[i-1] == 'e')
			i++
			for i < len(s) {
				if escape && s[i] == '\\' {
					i += 2
					continue
				}
				i++
				if s[i-1] == ch {
					if i < len(s) && s[i] == ch {
						i++
						continue
					}
					break
				}
			}
		case '-':
			if !strings.HasPrefix(s[i:], "--") {
				i++
				continue
			}
			k := strings.IndexByte(s[i:], '\n')
			if k < 0 {
				i = len(s)
			} else {
				i += k + 1
			}
		case '/':
			if !strings.HasPrefix(s[i:], "/*") {
				i++
				continue
			}
			i += 2
			for depth := 1; depth > 0 && i < len(s); {
				switch {
				case strings.HasPrefix(s[i:], "/*"):
					depth++
					i += 2
				case strings.HasPrefix(s[i:], "*/"):
					depth--
					i += 2
				default:
					i++
				}
			}
		case '$':
			j := i + 1
			if j < len(s) && s[j] >= '0' && s[j] <= '9' {
				return s
			}
			for j < len(s) && (s[j] == '_' || s[j] >= 'A' && s[j] <= 'Z' || s[j] >= 'a' && s[j] <= 'z' || s[j] >= '0' && s[j] <= '9' || s[j] >= 128) {
				j++
			}
			if j == len(s) || s[j] != '$' {
				i++
				continue
			}
			tag := s[i : j+1]
			i = j + 1
			k := strings.Index(s[i:], tag)
			if k < 0 {
				return s
			}
			i += k + len(tag)
		case '?':
			out.WriteString(s[last:i])
			i++
			if i < len(s) && s[i] == '?' {
				out.WriteByte('?')
				i++
			} else {
				n++
				out.WriteByte('$')
				out.WriteString(strconv.Itoa(n))
			}
			last = i
		default:
			i++
		}
	}
	if last == 0 {
		return s
	}
	out.WriteString(s[last:])
	return out.String()
}
