package concurrency

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/sijms/go-ora/v2/network"
)

const (
	defaultDatabaseTTL   = 30 * time.Second
	databasePollInterval = 20 * time.Millisecond
	sqliteNow            = `CAST(unixepoch('subsec') * 1000 AS INTEGER)`
	postgresNow          = `CAST(FLOOR(EXTRACT(EPOCH FROM clock_timestamp()) * 1000) AS BIGINT)`
	mysqlNow             = `FLOOR(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3)) * 1000)`
	oracleNow            = `(SELECT EXTRACT(DAY FROM elapsed)*86400000+EXTRACT(HOUR FROM elapsed)*3600000+
		EXTRACT(MINUTE FROM elapsed)*60000+FLOOR(EXTRACT(SECOND FROM elapsed)*1000)
		FROM (SELECT (SYS_EXTRACT_UTC(SYSTIMESTAMP)-TIMESTAMP '1970-01-01 00:00:00') DAY(9) TO SECOND AS elapsed FROM dual))`
	leaseTable = `"__nocobase_concurrency_leases"`
)

type databaseStore struct {
	db                *sql.DB
	report            Reporter
	adapter           string
	skipSchemaInstall bool
}

func (s databaseStore) start(ctx context.Context) error {
	if s.skipSchemaInstall {
		rows, err := s.db.QueryContext(ctx, `SELECT "resource", "owner", "expires_at" FROM `+leaseTable+` WHERE 1 = 0`)
		if err != nil {
			return err
		}
		return rows.Close()
	}
	const create = `CREATE TABLE IF NOT EXISTS ` + leaseTable + ` (
		"resource" TEXT NOT NULL PRIMARY KEY,
		"owner" TEXT NOT NULL,`
	switch s.adapter {
	case "mysql":
		_, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS `+leaseTable+` (
			"resource" BINARY(32) NOT NULL PRIMARY KEY, "owner" VARBINARY(64) NOT NULL, "expires_at" BIGINT NOT NULL
		) ENGINE=InnoDB`)
		return err
	case "sqlite":
		_, err := s.db.ExecContext(ctx, create+`"expires_at" INTEGER NOT NULL) WITHOUT ROWID`)
		return err
	case "oracle":
		_, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS `+leaseTable+` (
			"resource" RAW(32) PRIMARY KEY, "owner" VARCHAR2(64) NOT NULL, "expires_at" NUMBER(19) NOT NULL
		)`)
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(2146047712, 2)`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, create+`"expires_at" BIGINT NOT NULL)`); err != nil {
		return err
	}
	return tx.Commit()
}

func (s databaseStore) now() string {
	switch s.adapter {
	case "mysql":
		return mysqlNow
	case "postgres":
		return postgresNow
	case "oracle":
		return oracleNow
	default:
		return sqliteNow
	}
}

func (s databaseStore) acquire(ctx context.Context, resource string, ttl time.Duration, immediate bool) (nativeLease, error) {
	if ttl == 0 {
		ttl = defaultDatabaseTTL
	}
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	var key any = resource
	if s.adapter == "mysql" || s.adapter == "oracle" {
		// A fixed-width key fits binary indexes and avoids collation-dependent equality.
		digest := sha256.Sum256([]byte(resource))
		key = digest[:]
	}
	for {
		lease, err := s.tryAcquire(ctx, key, ttl)
		if err != nil || lease.release != nil || immediate {
			return lease, err
		}
		if timer == nil {
			timer = time.NewTimer(databasePollInterval)
		} else {
			timer.Reset(databasePollInterval)
		}
		select {
		case <-ctx.Done():
			return nativeLease{}, ctx.Err()
		case <-timer.C:
		}
	}
}

func (s databaseStore) tryAcquire(ctx context.Context, resource any, ttl time.Duration) (nativeLease, error) {
	// Contenders normally need only a read. The conditional write below is
	// authoritative when two connections both observe a free resource.
	now := s.now()
	var occupied int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM `+leaseTable+`
		WHERE "resource" = ? AND "expires_at" > `+now, resource).Scan(&occupied)
	if !errors.Is(err, sql.ErrNoRows) {
		return nativeLease{}, err
	}
	owner := rand.Text()
	ttlMillis := ttl.Milliseconds()
	insert := `INSERT INTO ` + leaseTable + `("resource", "owner", "expires_at") VALUES (?, ?, ` + now + ` + ?)`
	var result sql.Result
	if s.adapter == "mysql" || s.adapter == "oracle" {
		result, err = s.db.ExecContext(ctx, insert, resource, owner, ttlMillis)
		var mysqlErr *mysql.MySQLError
		var oracleErr *network.OracleError
		if (errors.As(err, &mysqlErr) && mysqlErr.Number == 1062) || (errors.As(err, &oracleErr) && oracleErr.ErrCode == 1) {
			result, err = s.db.ExecContext(ctx, `UPDATE `+leaseTable+` SET "owner" = ?, "expires_at" = `+now+` + ?
				WHERE "resource" = ? AND "expires_at" <= `+now, owner, ttlMillis, resource)
		}
	} else {
		result, err = s.db.ExecContext(ctx, insert+`
			ON CONFLICT("resource") DO UPDATE SET "owner" = excluded."owner", "expires_at" = `+now+` + ?
			WHERE `+leaseTable+`."expires_at" <= `+now, resource, owner, ttlMillis, ttlMillis)
	}
	if err != nil {
		if ctx.Err() != nil {
			// Cancellation can race with a committed write. A token-scoped
			// delete is safe even if another caller now owns the resource.
			if cleanupErr := s.release(resource, owner); cleanupErr != nil {
				reportSafely(s.report, Event{Phase: "cleanup", Cause: cleanupErr})
			}
			return nativeLease{}, ctx.Err()
		}
		return nativeLease{}, err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return nativeLease{}, err
	}

	renewCtx, cancel := context.WithCancel(context.Background())
	var renewal sync.Once
	finished := make(chan struct{})
	return nativeLease{
		release: func() error { return s.release(resource, owner) },
		start: func() {
			renewal.Do(func() {
				go func() {
					defer close(finished)
					s.renew(renewCtx, resource, owner, ttl)
				}()
			})
		},
		stop: func() {
			cancel()
			renewal.Do(func() { close(finished) })
			<-finished
		},
	}, nil
}

func (s databaseStore) release(resource any, owner string) error {
	_, err := s.db.Exec(`DELETE FROM `+leaseTable+` WHERE "resource" = ? AND "owner" = ?`, resource, owner)
	return err
}

func (s databaseStore) renew(ctx context.Context, resource any, owner string, ttl time.Duration) {
	now := s.now()
	timer := time.NewTicker(ttl / 3)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		result, err := s.db.ExecContext(ctx, `UPDATE `+leaseTable+` SET "expires_at" = `+now+` + ?
			WHERE "resource" = ? AND "owner" = ? AND "expires_at" > `+now, ttl.Milliseconds(), resource, owner)
		if err == nil {
			var changed int64
			changed, err = result.RowsAffected()
			if err == nil && changed == 0 {
				return
			}
		}
		if err != nil && ctx.Err() == nil {
			reportSafely(s.report, Event{Phase: "cleanup", Cause: err})
		}
	}
}
