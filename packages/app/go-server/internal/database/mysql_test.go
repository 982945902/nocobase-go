package database

import (
	"os"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
	"nocobase.local/server/internal/config"
)

func TestMySQLSocketPool(t *testing.T) {
	path := os.Getenv("NB_MYSQL_TEST_DSN_FILE")
	if path == "" {
		t.Skip("requires a local MySQL or MariaDB fixture")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	opts, err := mysql.ParseDSN(strings.TrimSpace(string(data)))
	if err != nil || opts.Net != "unix" {
		t.Fatal("expected a private MySQL unix socket")
	}
	cfg := config.Database{Name: "local", Connections: map[string]map[string]any{"local": {"dialect": "mysql", "username": opts.User, "password": opts.Passwd, "socketPath": opts.Addr, "database": opts.DBName}}}
	m, err := NewManager(cfg, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	pool, err := m.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if !IsMySQL(pool) {
		t.Fatal("expected mysql pool")
	}
	for range 2 {
		conn, err := pool.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		const date UTCDateTime = "2026-01-01T23:59:59.123Z"
		if _, err := conn.ExecContext(t.Context(), "CREATE TEMPORARY TABLE time_binds (stamp DATETIME(3), ordinary VARCHAR(80))"); err != nil {
			t.Fatal(err)
		}
		stmt, err := conn.PrepareContext(t.Context(), "INSERT INTO time_binds VALUES (?,?)")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := stmt.ExecContext(t.Context(), date, string(date)); err != nil {
			t.Fatal(err)
		}
		stmt.Close()
		var stamp UTCDateTime
		var ordinary string
		if err := conn.QueryRowContext(t.Context(), "SELECT stamp,ordinary FROM time_binds WHERE stamp=?", date).Scan(&stamp, &ordinary); err != nil || stamp != date || ordinary != string(date) {
			t.Fatal(err, stamp, ordinary)
		}
		var n int
		if err := conn.QueryRowContext(t.Context(), `SELECT "key" FROM (SELECT 42 AS "key") AS x`).Scan(&n); err != nil || n != 42 {
			t.Fatal(n, err)
		}
	}
}
