package migration

import (
	"context"
	"fmt"
	"strings"
	"time"

	"nocobase.local/server/internal/sampledata"
)

var _ sampledata.Ledger = (*Runner)(nil)

// WithSamples shares the seed lease with file seeds and other service runs.
// Service callbacks use their own repositories, so no transaction or database
// connection is held open across a callback.
func (r *Runner) WithSamples(ctx context.Context, writable bool, run func(context.Context, sampledata.Store) error) error {
	store := sampleStore{ledger: r.seedLedger, conn: r.db}
	if !writable {
		return run(ctx, store)
	}
	return r.withLease(ctx, r.seedLedger, func(lock lease) error {
		store.lock = &lock
		if lock.implicitDDL() {
			// withLease already starts a heartbeat for these dialects.
			return run(ctx, store)
		}
		// File seeds keep their lease alive inside each transaction. Service
		// samples need it renewed while they work on other connections.
		beatCtx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			ticker := time.NewTicker(leaseExpiry / 6)
			defer ticker.Stop()
			for {
				select {
				case <-beatCtx.Done():
					return
				case <-ticker.C:
					heartbeat, cancel := context.WithTimeout(beatCtx, leaseExpiry/6)
					_ = retryLock(heartbeat, func() error { return lock.touch(heartbeat, lock.db) })
					cancel()
				}
			}
		}()
		defer func() { stop(); <-done }()
		return run(ctx, store)
	})
}

type sampleStore struct {
	ledger
	conn Conn
	lock *lease
}

func (s sampleStore) History(ctx context.Context) ([]sampledata.Record, error) {
	records := []sampledata.Record{}
	exists, err := s.tableExists(ctx, s.conn, s.table)
	if err != nil || !exists {
		return records, err
	}
	hasStatus, err := s.hasColumn(ctx, s.conn, s.table, "status")
	if err != nil {
		return nil, err
	}
	status := `'executed'`
	if hasStatus {
		status = `CASE ` + s.column("status") + ` WHEN 'skipped' THEN 'skipped' ELSE 'executed' END`
	}
	name := s.column("name")
	rows, err := s.conn.QueryContext(ctx, `SELECT `+name+`, `+status+` FROM `+s.identifier(s.table)+` WHERE `+name+` LIKE ?`, sampledata.RecordPrefix+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var row sampledata.Record
		if err := rows.Scan(&row.Name, &row.Status); err != nil {
			return nil, err
		}
		if strings.HasPrefix(row.Name, sampledata.RecordPrefix) {
			records = append(records, row)
		}
	}
	return records, rows.Err()
}

func (s sampleStore) RecordExecuted(ctx context.Context, entry sampledata.Entry) error {
	if s.lock == nil {
		return fmt.Errorf("sample data history is read-only")
	}
	return s.lock.step(ctx, func(conn Conn) error {
		if err := s.ensure(ctx, conn); err != nil {
			return err
		}
		return s.recordExecuted(ctx, conn, entry)
	})
}

func (s sampleStore) recordExecuted(ctx context.Context, conn Conn, entry sampledata.Entry) error {
	clock := s.nativeClock()
	checksum := sampleChecksum(entry.Name)
	args := []any{checksum}
	if clock == "" {
		clock = "?"
		args = append(args, s.timestamp(time.Now()))
	}
	args = append(args, entry.DurationMs)
	table, c := s.identifier(s.table), s.column
	updated, err := conn.ExecContext(ctx, `UPDATE `+table+` SET `+c("checksum")+` = ?, `+c("executed_at")+` = `+clock+`, `+c("duration_ms")+` = ?, `+c("status")+` = 'executed' WHERE `+c("name")+` = ? AND `+c("status")+` = 'skipped'`, append(args, entry.Name)...)
	if err != nil {
		return err
	}
	count, err := updated.RowsAffected()
	if err != nil || count != 0 {
		return err
	}
	columns := []string{c("package_name"), c("name"), c("checksum"), c("executed_at"), c("duration_ms"), c("status")}
	_, err = conn.ExecContext(ctx, `INSERT INTO `+table+` (`+strings.Join(columns, ", ")+`) VALUES (?, ?, ?, `+clock+`, ?, 'executed')`, append([]any{entry.PackageName, entry.Name}, args...)...)
	return err
}

// The original seeder uses the record name in place of a source checksum.
func sampleChecksum(name string) string {
	checksum := "entry:" + name
	units := 0
	for i, r := range checksum {
		units++
		if r > 0xffff {
			units++
		}
		if units > 128 {
			return checksum[:i]
		}
	}
	return checksum
}
