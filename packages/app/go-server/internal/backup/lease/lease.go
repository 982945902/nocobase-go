// Package lease coordinates application startup and local Drive deletion across processes.
package lease

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"modernc.org/sqlite"
)

func DeletionPath(root string) string {
	return filepath.Join(root, ".nocobase-backup", "deletions.sqlite")
}

func Wait(ctx context.Context, file string, exclusive bool) (func() error, error) {
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		release, err := Try(ctx, file, exclusive)
		if err != nil || release != nil {
			return release, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func Try(ctx context.Context, file string, exclusive bool) (func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		return nil, err
	}
	locator := (&url.URL{Scheme: "file", Path: file, RawQuery: "mode=rwc"}).String()
	db, err := sql.Open("sqlite", locator)
	if err != nil {
		return nil, err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		db.Close()
		return nil, err
	}
	release := sync.OnceValue(func() error {
		_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		return errors.Join(conn.Close(), db.Close())
	})
	statement := "BEGIN"
	if exclusive {
		statement = "BEGIN EXCLUSIVE"
	}
	if _, err = conn.ExecContext(ctx, statement); err == nil {
		var version int
		err = conn.QueryRowContext(ctx, "PRAGMA schema_version").Scan(&version)
	}
	if err != nil {
		release()
		if Busy(err) {
			return nil, nil
		}
		return nil, err
	}
	return release, nil
}

func Busy(err error) bool {
	var sqliteErr *sqlite.Error
	return errors.As(err, &sqliteErr) && sqliteErr.Code()&255 == 5
}
