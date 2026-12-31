package database

import (
	"context"
	"database/sql/driver"
	"errors"
)

// SQLGuard sees the original statement and its connection before the driver runs it.
type SQLGuard func(ctx context.Context, connection, dialect, query string) error

type guardedConn struct {
	driver.Conn
	name, dialect string
	guard         SQLGuard
}

func (c guardedConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c guardedConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if err := c.guard(ctx, c.name, c.dialect, query); err != nil {
		return nil, err
	}
	var stmt driver.Stmt
	var err error
	if preparer, ok := c.Conn.(driver.ConnPrepareContext); ok {
		stmt, err = preparer.PrepareContext(ctx, query)
	} else {
		stmt, err = c.Conn.Prepare(query)
		if err == nil && ctx.Err() != nil {
			stmt.Close()
			return nil, ctx.Err()
		}
	}
	if err != nil {
		return nil, err
	}
	return guardedStmt{Stmt: stmt, conn: c, query: query}, nil
}

func (c guardedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := c.guard(ctx, c.name, c.dialect, query); err != nil {
		return nil, err
	}
	if execer, ok := c.Conn.(driver.ExecerContext); ok {
		return execer.ExecContext(ctx, query, args)
	}
	if execer, ok := c.Conn.(driver.Execer); ok {
		values, err := positionalArgs(ctx, args)
		if err != nil {
			return nil, err
		}
		return execer.Exec(query, values)
	}
	return nil, driver.ErrSkip
}

func (c guardedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := c.guard(ctx, c.name, c.dialect, query); err != nil {
		return nil, err
	}
	if queryer, ok := c.Conn.(driver.QueryerContext); ok {
		return queryer.QueryContext(ctx, query, args)
	}
	if queryer, ok := c.Conn.(driver.Queryer); ok {
		values, err := positionalArgs(ctx, args)
		if err != nil {
			return nil, err
		}
		return queryer.Query(query, values)
	}
	return nil, driver.ErrSkip
}

func (c guardedConn) BeginTx(ctx context.Context, options driver.TxOptions) (driver.Tx, error) {
	if conn, ok := c.Conn.(driver.ConnBeginTx); ok {
		return conn.BeginTx(ctx, options)
	}
	if options.Isolation != 0 || options.ReadOnly {
		return nil, errors.New("driver does not support the transaction options")
	}
	tx, err := c.Conn.Begin()
	if err == nil && ctx.Err() != nil {
		tx.Rollback()
		return nil, ctx.Err()
	}
	return tx, err
}

func (c guardedConn) Ping(ctx context.Context) error {
	if conn, ok := c.Conn.(driver.Pinger); ok {
		return conn.Ping(ctx)
	}
	return nil
}

func (c guardedConn) ResetSession(ctx context.Context) error {
	if conn, ok := c.Conn.(driver.SessionResetter); ok {
		return conn.ResetSession(ctx)
	}
	return nil
}

func (c guardedConn) IsValid() bool {
	conn, ok := c.Conn.(driver.Validator)
	return !ok || conn.IsValid()
}

func (c guardedConn) CheckNamedValue(value *driver.NamedValue) error {
	if conn, ok := c.Conn.(driver.NamedValueChecker); ok {
		return conn.CheckNamedValue(value)
	}
	return driver.ErrSkip
}

type guardedStmt struct {
	driver.Stmt
	conn  guardedConn
	query string
}

func (s guardedStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if err := s.conn.guard(ctx, s.conn.name, s.conn.dialect, s.query); err != nil {
		return nil, err
	}
	if stmt, ok := s.Stmt.(driver.StmtExecContext); ok {
		return stmt.ExecContext(ctx, args)
	}
	values, err := positionalArgs(ctx, args)
	if err != nil {
		return nil, err
	}
	return s.Stmt.Exec(values)
}

func (s guardedStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if err := s.conn.guard(ctx, s.conn.name, s.conn.dialect, s.query); err != nil {
		return nil, err
	}
	if stmt, ok := s.Stmt.(driver.StmtQueryContext); ok {
		return stmt.QueryContext(ctx, args)
	}
	values, err := positionalArgs(ctx, args)
	if err != nil {
		return nil, err
	}
	return s.Stmt.Query(values)
}

func (s guardedStmt) CheckNamedValue(value *driver.NamedValue) error {
	if stmt, ok := s.Stmt.(driver.NamedValueChecker); ok {
		return stmt.CheckNamedValue(value)
	}
	return s.conn.CheckNamedValue(value)
}

func (s guardedStmt) ColumnConverter(index int) driver.ValueConverter {
	if stmt, ok := s.Stmt.(driver.ColumnConverter); ok {
		return stmt.ColumnConverter(index)
	}
	return driver.DefaultParameterConverter
}

func positionalArgs(ctx context.Context, args []driver.NamedValue) ([]driver.Value, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	values := make([]driver.Value, len(args))
	for i, arg := range args {
		if arg.Name != "" {
			return nil, errors.New("driver does not support named parameters")
		}
		values[i] = arg.Value
	}
	return values, nil
}
