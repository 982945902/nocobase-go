package migration

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"time"
)

const leaseExpiry = 30 * time.Second

// Reserve a two-integer PostgreSQL advisory lock class for task ledger locks.
// The second integer is the lock table's OID, which identifies its schema too.
const postgresTaskLockClass = 0x4e42544b

var errLockHeld = errors.New("database task lock held")

type LockState struct {
	TableName   string     `json:"tableName"`
	LockedBy    string     `json:"lockedBy"`
	LockedAt    *time.Time `json:"lockedAt"`
	HeartbeatAt *time.Time `json:"heartbeatAt"`
	Expired     bool       `json:"expired"`
}

type LockBusyError struct {
	TableName string
	LockedBy  string
	Waited    time.Duration
	Cause     error
}

func (e *LockBusyError) Error() string {
	if e.LockedBy == "" {
		return fmt.Sprintf("could not acquire database task lock %q after %s", e.TableName, e.Waited.Round(time.Millisecond))
	}
	return fmt.Sprintf("database task lock %q is held by %q after waiting %s", e.TableName, e.LockedBy, e.Waited.Round(time.Millisecond))
}

func (e *LockBusyError) Unwrap() error { return e.Cause }

type UnlockResult struct {
	Released bool       `json:"released"`
	Lock     *LockState `json:"lock,omitempty"`
	Reason   string     `json:"reason,omitempty"`
}

type lease struct {
	ledger
	db      *sql.DB
	session *sql.Conn
	owner   string
	timeout time.Duration
}

func (l ledger) readLock(ctx context.Context, conn Conn) (*LockState, error) {
	exists, err := l.tableExists(ctx, conn, l.lock)
	if err != nil || !exists {
		return nil, err
	}
	return l.readLockRow(ctx, conn, false)
}

func (l ledger) readLockRow(ctx context.Context, conn Conn, forUpdate bool) (*LockState, error) {
	heartbeat := "NULL"
	present, err := l.hasColumn(ctx, conn, l.lock, "heartbeat_at")
	if err != nil {
		return nil, err
	}
	locked := l.dateColumn("locked_at")
	if present {
		heartbeat = l.dateColumn("heartbeat_at")
	}
	if l.mysql {
		// MySQL DATETIME values use UTC in the task ledger, independently of the driver location.
		locked = `CAST(locked_at AS CHAR)`
		heartbeat = `CAST(` + heartbeat + ` AS CHAR)`
	}
	table := l.identifier(l.lock)
	if forUpdate && l.mssql {
		table += ` WITH (UPDLOCK, ROWLOCK)`
	}
	query := `SELECT ` + l.column("locked_by") + `, ` + locked + `, ` + heartbeat + ` FROM ` + table + ` WHERE ` + l.column("id") + ` = 1`
	if forUpdate && !l.mssql {
		query += ` FOR UPDATE`
		if l.oracle {
			query += ` NOWAIT`
		}
	}
	state := &LockState{TableName: l.lock}
	var lockedAt, heartbeatAt any
	err = conn.QueryRowContext(ctx, query).Scan(&state.LockedBy, &lockedAt, &heartbeatAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	state.LockedAt, state.HeartbeatAt = lockDate(lockedAt), lockDate(heartbeatAt)
	proven := state.HeartbeatAt
	if proven == nil {
		proven = state.LockedAt
	}
	state.Expired = proven == nil || time.Since(*proven) > leaseExpiry
	return state, nil
}

func lockDate(value any) *time.Time {
	switch value := value.(type) {
	case int64:
		date := time.UnixMilli(value).UTC()
		return &date
	case float64:
		date := time.UnixMilli(int64(value)).UTC()
		return &date
	case time.Time:
		return &value
	case []byte:
		return lockDate(string(value))
	case string:
		for _, format := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999999", "2006-01-02T15:04:05.999999999"} {
			if date, err := time.Parse(format, value); err == nil {
				return &date
			}
		}
	}
	return nil
}

func (r *Runner) withLease(ctx context.Context, l ledger, run func(lease) error) (err error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	lock := lease{ledger: l, db: r.db, owner: fmt.Sprintf("%d:%x", os.Getpid(), nonce), timeout: r.options.LockTimeout}
	if err := lock.acquire(ctx); err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), lock.timeout)
		defer cancel()
		if releaseErr := retryLock(cleanup, func() error {
			_, err := lock.deleteOwner(cleanup, lock.db, lock.owner)
			return err
		}); releaseErr != nil {
			err = errors.Join(err, fmt.Errorf("release database task lock %q: %w", l.lock, releaseErr))
		}
	}()
	if l.implicitDDL() {
		// An implicit DDL commit can release the row lock during a task.
		beatCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			timer := time.NewTicker(leaseExpiry / 6)
			defer timer.Stop()
			for {
				select {
				case <-beatCtx.Done():
					return
				case <-timer.C:
					beat, stop := context.WithTimeout(beatCtx, leaseExpiry/6)
					_ = lock.touch(beat, lock.db)
					stop()
				}
			}
		}()
		defer func() { cancel(); <-done }()
	}
	return run(lock)
}

func (l lease) acquire(parent context.Context) error {
	ctx, cancel := context.WithTimeout(parent, l.timeout)
	defer cancel()
	started := time.Now()
	var holder string
	var ready bool
	err := retryLock(ctx, func() error {
		if l.mysql || l.oracle || l.mssql {
			if !ready {
				if err := l.ensureLock(ctx, l.db); err != nil {
					return err
				}
				ready = true
			}
			if l.mysql {
				return l.acquireMySQL(ctx, &holder)
			}
			return l.acquireNative(ctx, &holder)
		}
		return transaction(ctx, l.db, func(tx *sql.Tx) error {
			if err := l.ensureLock(ctx, tx); err != nil {
				return err
			}
			state, err := l.readLockRow(ctx, tx, false)
			if err != nil {
				return err
			}
			if state != nil && !state.Expired {
				holder = state.LockedBy
				return errLockHeld
			}
			table := identifier(l.lock)
			now := time.Now()
			if l.postgres {
				if err := l.guardPostgresLease(ctx, tx); err != nil {
					return err
				}
				// A transactional task holds the row lock until it commits.
				// Recheck expiration against its committed heartbeat after any wait.
				result, err := tx.ExecContext(ctx, `INSERT INTO `+table+` AS held (id, locked_by, locked_at, heartbeat_at)
					VALUES (1, ?, clock_timestamp(), clock_timestamp())
					ON CONFLICT (id) DO UPDATE SET locked_by = excluded.locked_by, locked_at = clock_timestamp(), heartbeat_at = clock_timestamp()
					WHERE COALESCE(held.heartbeat_at, held.locked_at) < ?`, l.owner, now.Add(-leaseExpiry))
				if err != nil {
					return err
				}
				count, err := result.RowsAffected()
				if err == nil && count == 0 {
					return errLockHeld
				}
				return err
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO `+table+` (id, locked_by, locked_at, heartbeat_at) VALUES (1, ?, ?, ?)
				ON CONFLICT (id) DO UPDATE SET locked_by = excluded.locked_by, locked_at = excluded.locked_at, heartbeat_at = excluded.heartbeat_at`, l.owner, now.UnixMilli(), now.UnixMilli())
			return err
		})
	})
	if err != nil && parent.Err() != nil {
		return parent.Err()
	}
	if err != nil && ctx.Err() == context.DeadlineExceeded {
		return &LockBusyError{TableName: l.lock, LockedBy: holder, Waited: time.Since(started), Cause: context.DeadlineExceeded}
	}
	return err
}

func (l lease) acquireMySQL(ctx context.Context, holder *string) error {
	state, err := l.readLockRow(ctx, l.db, false)
	if err != nil {
		return err
	}
	table := l.identifier(l.lock)
	if state == nil {
		_, err = l.db.ExecContext(ctx, `INSERT INTO `+table+` (id, locked_by, locked_at, heartbeat_at)
			VALUES (1, ?, UTC_TIMESTAMP(), UTC_TIMESTAMP())`, l.owner)
		if mysqlError(err, 1062) {
			return errLockHeld
		}
		return err
	}
	*holder = state.LockedBy
	if !state.Expired {
		return errLockHeld
	}
	result, err := l.db.ExecContext(ctx, `UPDATE `+table+` SET locked_by = ?, locked_at = UTC_TIMESTAMP(), heartbeat_at = UTC_TIMESTAMP()
		WHERE id = 1 AND locked_by = ? AND COALESCE(heartbeat_at, locked_at) < UTC_TIMESTAMP() - INTERVAL ? SECOND`,
		l.owner, state.LockedBy, int(leaseExpiry/time.Second))
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count == 0 {
		return errLockHeld
	}
	return err
}

func (l lease) ensureLock(ctx context.Context, conn Conn) error {
	table := l.identifier(l.lock)
	dateType := l.dateType()
	exists, err := l.tableExists(ctx, conn, l.lock)
	if err != nil {
		return err
	}
	if !exists {
		if l.oracle || l.mssql {
			return l.createNativeLock(ctx, conn)
		}
		_, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS `+table+` (id integer PRIMARY KEY, locked_by varchar(191) NOT NULL, locked_at `+dateType+` NOT NULL, heartbeat_at `+dateType+`)`+l.tableEngine())
		var coded interface{ SQLState() string }
		if l.postgres && errors.As(err, &coded) && (coded.SQLState() == "23505" || coded.SQLState() == "42P07") {
			// Concurrent first-time creation can race in PostgreSQL's catalogs.
			return errLockHeld
		}
		return err
	}
	if !l.postgres && !l.mysql && !l.oracle && !l.mssql {
		// Reserve the SQLite writer before checking the existing lease.
		if _, err := conn.ExecContext(ctx, `UPDATE `+table+` SET id = id WHERE 0`); err != nil {
			return err
		}
	}
	present, err := l.hasColumn(ctx, conn, l.lock, "heartbeat_at")
	if err != nil || present {
		return err
	}
	add := ` ADD COLUMN `
	if l.postgres {
		add = ` ADD COLUMN IF NOT EXISTS `
	}
	if l.oracle || l.mssql {
		return l.addNativeColumn(ctx, conn, l.lock, "heartbeat_at", dateType+" NULL")
	}
	_, err = conn.ExecContext(ctx, `ALTER TABLE `+table+add+`heartbeat_at `+dateType)
	if l.mysql && mysqlError(err, 1060) {
		return nil // A concurrent runner added the legacy column.
	}
	return err
}

// guardPostgresLease coordinates lease changes with an autocommit task's session lock.
func (l ledger) guardPostgresLease(ctx context.Context, tx *sql.Tx) error {
	var locked bool
	err := tx.QueryRowContext(ctx, `SELECT pg_catalog.pg_try_advisory_xact_lock(?, pg_catalog.to_regclass(?)::oid::integer)`,
		postgresTaskLockClass, l.identifier(l.lock)).Scan(&locked)
	if err == nil && !locked {
		return errLockHeld
	}
	return err
}

func (l lease) task(ctx context.Context, nonTransactional bool, run, record func(Conn) error) (err error) {
	if !l.postgres || !nonTransactional {
		return l.step(ctx, func(conn Conn) error {
			if err := run(conn); err != nil {
				return err
			}
			return record(conn)
		})
	}
	return l.guardedSession(ctx, nil, func(guarded lease) error {
		conn := guarded.session
		if err := run(taskConnection{Conn: conn}); err != nil {
			if ctx.Err() != nil && errors.Is(err, driver.ErrBadConn) {
				return ctx.Err()
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return transaction(ctx, conn, func(tx *sql.Tx) error {
			if err := record(tx); err != nil {
				return err
			}
			return l.touch(ctx, tx)
		})
	})
}

// Keep the installer lock across commits without borrowing a second pool slot.
// Nontransactional tasks also take the ledger guard on this same connection.
func (l lease) guardedSession(ctx context.Context, external *[2]int32, run func(lease) error) (err error) {
	lockCtx, cancel := context.WithTimeout(ctx, l.timeout)
	defer cancel()
	conn := l.session
	if conn == nil {
		conn, err = l.db.Conn(lockCtx)
		if err != nil {
			return err
		}
		defer conn.Close()
		l.session = conn
	}
	key := [2]int32{postgresTaskLockClass, 0}
	if external != nil {
		key = *external
	} else if err := conn.QueryRowContext(lockCtx, `SELECT pg_catalog.to_regclass(?)::oid::integer`, l.identifier(l.lock)).Scan(&key[1]); err != nil {
		return err
	}
	return WithPostgresGuard(ctx, conn, key, l.timeout, func() error {
		// Check ownership after acquiring the session lock: force-unlock may have won the race.
		if err := l.touch(lockCtx, conn); err != nil {
			return err
		}
		return run(l)
	})
}

// WithPostgresGuard keeps a PostgreSQL advisory lock across transaction boundaries.
func WithPostgresGuard(ctx context.Context, conn *sql.Conn, key [2]int32, timeout time.Duration, run func() error) (err error) {
	lockCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err = retryLock(lockCtx, func() error {
		var locked bool
		if err := conn.QueryRowContext(lockCtx, `SELECT pg_catalog.pg_try_advisory_lock($1, $2)`, key[0], key[1]).Scan(&locked); err != nil {
			// The server might have granted the lock before the query was canceled.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			return err
		}
		if !locked {
			return errLockHeld
		}
		return nil
	})
	if err != nil {
		return err
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		defer stop()
		var unlocked bool
		releaseErr := conn.QueryRowContext(cleanup, `SELECT pg_catalog.pg_advisory_unlock($1, $2)`, key[0], key[1]).Scan(&unlocked)
		if releaseErr != nil || !unlocked {
			// Never return a connection that might still hold a session lock to the pool.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		if releaseErr != nil && !errors.Is(releaseErr, sql.ErrConnDone) {
			err = errors.Join(err, fmt.Errorf("release PostgreSQL guard %v: %w", key, releaseErr))
		}
	}()
	return run()
}

// AtomicStep commits a builder operation and its metadata on the task's pinned session.
func AtomicStep(ctx context.Context, conn Conn, run Action) error {
	if task, ok := conn.(taskConnection); ok {
		conn = task.Conn
	}
	session, ok := conn.(*sql.Conn)
	if !ok {
		return errors.New("autocommit migration requires a dedicated PostgreSQL session")
	}
	return transaction(ctx, session, func(tx *sql.Tx) error {
		return run(ctx, taskConnection{Conn: tx})
	})
}

// step commits task DML and its history together. MySQL and Oracle DDL commit implicitly.
func (l lease) step(ctx context.Context, run func(Conn) error) error {
	lockCtx, cancel := context.WithTimeout(ctx, l.timeout)
	defer cancel()
	conn := l.session
	var err error
	if conn == nil {
		conn, err = l.db.Conn(lockCtx)
		if err != nil {
			return err
		}
		defer conn.Close()
	}
	if l.mysql {
		// After an implicit DDL commit, keep subsequent DML transactional on this session.
		var autoCommit bool
		if err := conn.QueryRowContext(lockCtx, `SELECT @@autocommit`).Scan(&autoCommit); err != nil {
			return err
		}
		if autoCommit {
			defer func() {
				cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), l.timeout)
				defer stop()
				if _, err := conn.ExecContext(cleanup, `SET SESSION autocommit = 1`); err != nil {
					_ = conn.Raw(func(any) error { return driver.ErrBadConn })
				}
			}()
			if _, err := conn.ExecContext(lockCtx, `SET SESSION autocommit = 0`); err != nil {
				return err
			}
		}
	}
	var tx *sql.Tx
	err = retryLock(lockCtx, func() error {
		var err error
		tx, err = conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if err = l.touch(lockCtx, tx); err != nil {
			_ = tx.Rollback()
		}
		return err
	})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// The adapter keeps transaction controls outside the callback's method set.
	if err := run(taskConnection{Conn: tx, mysql: l.mysql, oracle: l.oracle, mssql: l.mssql}); err != nil {
		return err
	}
	if err := l.touch(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

type taskConnection struct {
	Conn
	mysql  bool
	oracle bool
	mssql  bool
}

func (c taskConnection) IsMySQL() bool  { return c.mysql }
func (c taskConnection) IsOracle() bool { return c.oracle }
func (c taskConnection) IsMSSQL() bool  { return c.mssql }

func (l ledger) deleteOwner(ctx context.Context, conn Conn, owner string) (sql.Result, error) {
	return conn.ExecContext(ctx, `DELETE FROM `+l.identifier(l.lock)+` WHERE `+l.column("id")+` = 1 AND `+l.column("locked_by")+` = ?`, owner)
}

func (l lease) touch(ctx context.Context, conn Conn) error {
	table := l.identifier(l.lock)
	var result sql.Result
	var err error
	if l.postgres {
		result, err = conn.ExecContext(ctx, `UPDATE `+table+` SET heartbeat_at = clock_timestamp() WHERE id = 1 AND locked_by = ?`, l.owner)
	} else if l.mysql {
		result, err = conn.ExecContext(ctx, `UPDATE `+table+` SET heartbeat_at = UTC_TIMESTAMP() WHERE id = 1 AND locked_by = ?`, l.owner)
	} else if l.oracle || l.mssql {
		result, err = conn.ExecContext(ctx, `UPDATE `+table+` SET `+l.column("heartbeat_at")+` = `+l.nativeClock()+` WHERE `+l.column("id")+` = 1 AND `+l.column("locked_by")+` = ?`, l.owner)
	} else {
		result, err = conn.ExecContext(ctx, `UPDATE `+table+` SET heartbeat_at = ? WHERE id = 1 AND locked_by = ?`, time.Now().UnixMilli(), l.owner)
	}
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil || count == 1 {
		return err
	}
	if l.mysql {
		// Legacy DATETIME columns have second precision. A matched update may be unchanged.
		var owner string
		err := conn.QueryRowContext(ctx, `SELECT locked_by FROM `+table+` WHERE id = 1 FOR UPDATE`).Scan(&owner)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if owner == l.owner {
			return nil
		}
	}
	return fmt.Errorf("database task lock %q was lost", l.lock)
}

func transaction(ctx context.Context, conn interface {
	BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
}, run func(*sql.Tx) error) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := run(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func retryLock(ctx context.Context, run func() error) error {
	delay := 10 * time.Millisecond
	for ctx.Err() == nil {
		err := run()
		if !errors.Is(err, errLockHeld) && !sqliteBusy(err) && !mysqlError(err, 1205) && !mysqlError(err, 1213) && !nativeLockBusy(err) {
			return err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		delay = min(delay*2, 100*time.Millisecond)
	}
	return ctx.Err()
}

func sqliteBusy(err error) bool {
	var coded interface{ Code() int }
	if !errors.As(err, &coded) {
		return false
	}
	code := coded.Code() & 0xff
	return code == 5 || code == 6 // SQLITE_BUSY or SQLITE_LOCKED, including extended codes.
}

func (r *Runner) Lock(ctx context.Context, seeds bool) (*LockState, error) {
	return r.ledger(seeds).readLock(ctx, r.db)
}

func (r *Runner) Unlock(ctx context.Context, seeds, force bool) (UnlockResult, error) {
	l := r.ledger(seeds)
	result := UnlockResult{}
	ctx, cancel := context.WithTimeout(ctx, r.options.LockTimeout)
	defer cancel()
	err := retryLock(ctx, func() error {
		return transaction(ctx, r.db, func(tx *sql.Tx) error {
			state, err := l.readLock(ctx, tx)
			if (l.postgres || l.mysql || l.oracle || l.mssql) && err == nil && state != nil && (force || state.Expired) {
				if l.postgres {
					if err := l.guardPostgresLease(ctx, tx); err != nil {
						return err
					}
				}
				state, err = l.readLockRow(ctx, tx, true)
			}
			result = UnlockResult{Lock: state}
			if err != nil {
				return err
			}
			if state == nil {
				result.Reason = "not-held"
				return nil
			}
			if !force && !state.Expired {
				result.Reason = "active"
				return nil
			}
			deleted, err := l.deleteOwner(ctx, tx, state.LockedBy)
			if err != nil {
				return err
			}
			count, err := deleted.RowsAffected()
			result.Released = count == 1
			return err
		})
	})
	return result, err
}
