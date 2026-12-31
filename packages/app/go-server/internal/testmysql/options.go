// Package testmysql provides local database fixtures for integration tests.
package testmysql

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/stockmysql"
)

// Open installs the baseline into a dedicated scratch schema, and keeps other
// optional plugin tests out of that schema until this test's cleanups finish.
func Open(t *testing.T) *sql.DB {
	t.Helper()
	const setting = "NOCOBASE_TEST_OPTIONS_MYSQL_DSN_FILE"
	path := os.Getenv(setting)
	if path == "" {
		t.Skip("set " + setting + " to a private MySQL or MariaDB scratch schema DSN file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal("read private fixture DSN file")
	}
	cfg, err := mysql.ParseDSN(strings.TrimSpace(string(data)))
	if err != nil || cfg.Net != "unix" || cfg.DBName == "" {
		t.Fatal("the fixture DSN must select a private scratch schema over a Unix socket")
	}
	manager, err := database.NewManager(config.Database{Connections: map[string]map[string]any{
		"main": {"dialect": "mysql", "socketPath": cfg.Addr, "username": cfg.User, "password": cfg.Passwd, "database": cfg.DBName},
	}}, t.TempDir())
	if err != nil {
		t.Fatal("configure private MySQL fixture")
	}
	t.Cleanup(func() {
		if err := manager.Close(); err != nil {
			t.Error(err)
		}
	})
	db, err := manager.Open(t.Context(), "")
	if err != nil {
		t.Fatal("open private MySQL fixture")
	}
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal("reserve private MySQL fixture connection")
	}
	t.Cleanup(func() { _ = conn.Close() })
	const lockSQL = `CONCAT('nocobase:options:', MD5(DATABASE()))`
	var locked sql.NullBool
	if err := conn.QueryRowContext(t.Context(), `SELECT GET_LOCK(`+lockSQL+`, 60)`).Scan(&locked); err != nil {
		t.Fatalf("lock optional plugin fixture: %v", err)
	}
	if !locked.Bool {
		t.Fatal("optional plugin fixture is still in use")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if _, err := conn.ExecContext(ctx, `DO RELEASE_LOCK(`+lockSQL+`)`); err != nil {
			t.Error(err)
		}
	})
	if _, err := stockmysql.Install(t.Context(), db); err != nil {
		t.Fatalf("install stock fixture: %v", err)
	}
	return db
}
