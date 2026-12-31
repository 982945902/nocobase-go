package database

import (
	"context"
	"database/sql/driver"
	"fmt"
	"time"
)

// UTCDateTime keeps the application's JSON timestamp format. Drivers that
// require typed timestamps receive a time.Time, including on prepared queries.
type UTCDateTime string

func (d UTCDateTime) Value() (driver.Value, error) { return string(d), nil }
func (d *UTCDateTime) Scan(v any) error {
	var tm time.Time
	switch x := v.(type) {
	case nil:
		*d = ""
		return nil
	case time.Time:
		tm = x
	case []byte:
		return d.Scan(string(x))
	case string:
		var err error
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05", "2006-01-02T15:04:05", "2006-01-02 15:04:05Z07:00"} {
			tm, err = time.Parse(layout, x)
			if err == nil {
				break
			}
		}
		if err != nil {
			return fmt.Errorf("invalid UTC date")
		}
	default:
		return fmt.Errorf("unsupported timestamp type %T", v)
	}
	*d = UTCDateTime(tm.UTC().Format("2006-01-02T15:04:05.000Z"))
	return nil
}

type mysqlDriverConnection interface {
	driver.Conn
	driver.ConnPrepareContext
	driver.ConnBeginTx
	driver.SessionResetter
	driver.Validator
	driver.Pinger
	driver.QueryerContext
	driver.ExecerContext
	driver.NamedValueChecker
}
type mysqlDriverStatement interface {
	driver.Stmt
	driver.StmtExecContext
	driver.StmtQueryContext
	driver.NamedValueChecker
}
type mysqlTimeConn struct{ mysqlDriverConnection }
type mysqlTimeStmt struct{ mysqlDriverStatement }

func checkTime(n *driver.NamedValue, c driver.NamedValueChecker) error {
	switch t := n.Value.(type) {
	case *UTCDateTime:
		if t == nil {
			n.Value = nil
			return nil
		}
		n.Value = *t
		return checkTime(n, c)
	case UTCDateTime:
		tm, err := time.Parse(time.RFC3339Nano, string(t))
		if err != nil {
			return fmt.Errorf("invalid UTC date bind")
		}
		n.Value = tm.UTC()
		return nil
	default:
		return c.CheckNamedValue(n)
	}
}
func (c mysqlTimeConn) CheckNamedValue(n *driver.NamedValue) error {
	return checkTime(n, c.mysqlDriverConnection)
}
func (s mysqlTimeStmt) CheckNamedValue(n *driver.NamedValue) error {
	return checkTime(n, s.mysqlDriverStatement)
}
func (c mysqlTimeConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}
func (c mysqlTimeConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	stmt, err := c.mysqlDriverConnection.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	return mysqlTimeStmt{stmt.(mysqlDriverStatement)}, nil
}
