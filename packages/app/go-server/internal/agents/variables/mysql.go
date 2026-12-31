package variables

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"time"
)

// MySQLLockedMutation serializes related writes when they span multiple tables or files.
// The named lock is connection-scoped, so hold the dedicated connection through commit.
func MySQLLockedMutation[T any](ctx context.Context, db *sql.DB, scope string, fn func(*sql.Tx) (T, error)) (result T, err error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return result, err
	}
	defer conn.Close()
	var acquired sql.NullBool
	if err = conn.QueryRowContext(ctx, `SELECT GET_LOCK(SHA2(CONCAT(DATABASE(), ':', ?), 256), 15)`, scope).Scan(&acquired); err != nil {
		return result, err
	}
	if !acquired.Bool {
		return result, errors.New("could not acquire agent mutation lock")
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		var released sql.NullBool
		releaseErr := conn.QueryRowContext(cleanup, `SELECT RELEASE_LOCK(SHA2(CONCAT(DATABASE(), ':', ?), 256))`, scope).Scan(&released)
		if releaseErr != nil || !released.Bool {
			// A session that might still hold the lock must never return to the pool.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			if releaseErr != nil && err != nil {
				err = errors.Join(err, releaseErr)
			}
		}
	}()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	result, err = fn(tx)
	if err != nil {
		return result, err
	}
	return result, tx.Commit()
}
