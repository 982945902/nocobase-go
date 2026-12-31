package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"nocobase.local/server/internal/config"
)

func TestSQLiteManagerLifecycle(t *testing.T) {
	ctx := context.Background()
	storage := t.TempDir()
	filename := "nested/records #?% 空.sqlite"
	manager, err := NewManager(config.Database{Name: "primary", Connections: map[string]map[string]any{
		"primary": {"dialect": "sqlite", "database": filename, "pool": map[string]int{"min": 0, "max": 3}},
		"memory":  {"dialect": "sqlite", "filename": ":memory:", "pool": map[string]int{"min": 0, "idleTimeoutMillis": 1, "maxLifetimeMillis": 1}},
		"other":   {"dialect": "sqlite", "filename": ":memory:"},
	}}, storage)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { manager.Close() })
	if _, err := os.Stat(filepath.Join(storage, "nested")); !os.IsNotExist(err) {
		t.Fatalf("manager prepared storage before opening: %v", err)
	}
	const workers = 16
	results := make(chan *sql.DB, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			db, err := manager.Open(ctx, "")
			if err != nil {
				t.Error(err)
				return
			}
			results <- db
		})
	}
	wg.Wait()
	close(results)
	var db *sql.DB
	for result := range results {
		if db != nil && db != result {
			t.Fatal("concurrent opens returned different pools")
		}
		db = result
	}
	if db == nil || db.Stats().MaxOpenConnections != 3 {
		t.Fatal("missing pool or pool maximum")
	}
	if _, err := os.Stat(filepath.Join(storage, filename)); err != nil {
		t.Fatal(err)
	}
	var foreignKeys int
	if err := db.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil || foreignKeys != 1 {
		t.Fatalf("foreign keys: %d, %v", foreignKeys, err)
	}
	memory, err := manager.Open(ctx, "memory")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := memory.ExecContext(ctx, "CREATE TABLE records (id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	other, err := manager.Open(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}
	var count int
	if err := other.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name = 'records'").Scan(&count); err != nil || count != 0 {
		t.Fatalf("isolated memory schema: %d, %v", count, err)
	}
	if err := memory.QueryRowContext(ctx, "SELECT count(*) FROM records").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.PingContext(ctx); err == nil {
		t.Fatal("database remained open after closing the manager")
	}
	if _, err := manager.Open(ctx, ""); !errors.Is(err, ErrClosed) {
		t.Fatalf("open after close: %v", err)
	}
}

func TestSQLiteOpenCanRetryAfterFailure(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	const filename = "late.sqlite"
	reader, err := NewManager(config.Database{Connections: map[string]map[string]any{
		"main": {"dialect": "sqlite", "filename": filename, "driverOptions": map[string]bool{"fileMustExist": true}},
	}}, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reader.Close() })
	if _, err := reader.Open(ctx, ""); err == nil || strings.Contains(err.Error(), dir) {
		t.Fatalf("first open should fail without reporting its path: %v", err)
	}
	writer, err := NewManager(config.Database{Dialect: "sqlite", Filename: filename}, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { writer.Close() })
	if _, err := writer.Open(ctx, ""); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := reader.Open(cancelled, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("open with canceled context: %v", err)
	}
	if _, err := reader.Open(ctx, ""); err != nil {
		t.Fatal(err)
	}
}

func TestManagerValidatesAndKeepsConfigurationSecretsPrivate(t *testing.T) {
	const secret = "SECRET & sslmode=disable (password) @:/%?#"
	for _, test := range []struct {
		name string
		opts map[string]any
	}{
		{"dialect", map[string]any{"dialect": secret}},
		{"host", map[string]any{"dialect": "postgres", "host": secret}},
		{"URI", map[string]any{"dialect": "postgres", "uri": secret}},
		{"port", map[string]any{"dialect": "postgres", "port": 65536}},
		{"pool", map[string]any{"dialect": "postgres", "pool": map[string]int{"min": 3, "max": 2}}},
		{"private memory pool", map[string]any{"dialect": "sqlite", "filename": ":memory:", "pool": map[string]int{"max": 2}}},
		{"socket conflict", map[string]any{"dialect": "mariadb", "socketPath": "/var/run/mysqld.sock", "port": 3306}},
		{"TLS CA", map[string]any{"dialect": "postgres", "ssl": map[string]any{"ca": secret}}},
		{"TLS key", map[string]any{"dialect": "mysql", "ssl": map[string]any{"key": secret}}},
		{"TLS conflict", map[string]any{"dialect": "mssql", "ssl": true, "encrypt": false}},
		{"Oracle descriptor", map[string]any{"dialect": "oracle", "serviceName": secret}},
		{"IPv6 zone", map[string]any{"dialect": "oracle", "host": "fe80::1%zone)(HOST=other"}},
		{"startup delimiter", map[string]any{"dialect": "postgres", "driverOptions": map[string]any{"application_name": secret + "\x00options"}}},
		{"driver override", map[string]any{"dialect": "mysql", "driverOptions": map[string]any{"password": secret}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.opts["password"] = secret
			manager, err := NewManager(config.Database{Connections: map[string]map[string]any{"main": test.opts}}, t.TempDir())
			if manager != nil || err == nil || strings.Contains(err.Error(), secret) {
				t.Fatalf("expected sanitized validation error, got %v", err)
			}
		})
	}
}

func TestConfiguredDialectDrivers(t *testing.T) {
	const password = `p @:/%?#=&[]+ "`
	for _, test := range []struct{ dialect, driverType string }{
		{"sqlite", "*sqlite.Driver"}, {"postgres", "*stdlib.Driver"},
		{"mysql", "*mysql.MySQLDriver"}, {"mariadb", "*mysql.MySQLDriver"},
		{"mssql", "*mssql.Driver"}, {"oracle", "*go_ora.OracleDriver"},
	} {
		t.Run(test.dialect, func(t *testing.T) {
			opts := map[string]any{"dialect": test.dialect, "password": password}
			if test.dialect == "sqlite" {
				opts["filename"] = ":memory:"
			} else {
				opts["host"] = "[::1]"
				opts["ssl"] = true
			}
			manager, err := NewManager(config.Database{Connections: map[string]map[string]any{"main": opts}}, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { manager.Close() })
			if got, err := manager.Dialect(""); err != nil || got != test.dialect {
				t.Fatalf("dialect = %q, %v", got, err)
			}
			if got := fmt.Sprintf("%T", manager.connections["main"].connector.Driver()); got != test.driverType {
				t.Fatalf("driver = %s, want %s", got, test.driverType)
			}
		})
	}
}

func TestPostgresManagerIntegration(t *testing.T) {
	host := os.Getenv("NB_DATABASE_TEST_PG_HOST")
	if host == "" {
		t.Skip("NB_DATABASE_TEST_PG_HOST is unset")
	}
	port := 5432
	if value := os.Getenv("NB_DATABASE_TEST_PG_PORT"); value != "" {
		var err error
		port, err = strconv.Atoi(value)
		if err != nil {
			t.Fatal("invalid test PostgreSQL port")
		}
	}
	const application = "nocobase &%#?+="
	manager, err := NewManager(config.Database{Name: "pg", Connections: map[string]map[string]any{
		"pg": {
			"dialect": "postgres", "host": host, "port": port, "database": "postgres",
			"username": os.Getenv("NB_DATABASE_TEST_PG_USERNAME"), "password": os.Getenv("NB_DATABASE_TEST_PG_PASSWORD"),
			"schema": []string{`odd," name`, "public"}, "driverOptions": map[string]any{"application_name": application},
		},
	}}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { manager.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	db, err := manager.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	var gotApp, gotPath string
	if err := db.QueryRowContext(ctx, "SELECT current_setting('application_name'), current_setting('search_path')").Scan(&gotApp, &gotPath); err != nil {
		t.Fatal(err)
	}
	if gotApp != application || gotPath != `"odd,"" name", "public"` {
		t.Fatalf("session options: application_name = %q, search_path = %q", gotApp, gotPath)
	}
}
