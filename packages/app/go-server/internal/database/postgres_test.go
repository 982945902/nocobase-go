package database

import (
	"nocobase.local/server/internal/config"
	"os"
	"testing"
	"time"
)

func TestPostgresBinds(t *testing.T) {
	for sql, want := range map[string]string{
		`select ?, '?', "?", 'it''s ?' , ?`: `select $1, '?', "?", 'it''s ?' , $2`,
		`select $fn$ ? $fn$, $$ ?? $$, ?`:   `select $fn$ ? $fn$, $$ ?? $$, $1`,
		`select E'a\'?', ?, foo ?? 'key'`:   `select E'a\'?', $1, foo ? 'key'`,
		`select a ? 'foo' and b = $1`:       `select a ? 'foo' and b = $1`,
		"/* ? /*?*/ */ select ? -- ?\n,?":   "/* ? /*?*/ */ select $1 -- ?\n,$2",
	} {
		if got := postgresBinds(sql); got != want {
			t.Errorf("%s => %s, want %s", sql, got, want)
		}
	}
}

func TestPostgresBindingsThroughManager(t *testing.T) {
	host := os.Getenv("NB_DATABASE_TEST_PG_HOST")
	if host == "" {
		t.Skip("requires isolated PostgreSQL")
	}
	m, err := NewManager(config.Database{Dialect: "postgres", Database: "postgres", Host: host, Port: 5432, Username: os.Getenv("NB_DATABASE_TEST_PG_USERNAME")}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	db, err := m.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if !IsPostgres(db) {
		t.Fatal("incorrect dialect detection")
	}
	instant := time.Date(2026, 12, 28, 22, 17, 58, 123000000, time.UTC)
	var local, zoned, literal time.Time
	var wall string
	if err := db.QueryRowContext(t.Context(), `SELECT ?::timestamp, ?::timestamptz, '2026-12-28 11:57:18.837'::timestamp, to_char(?::timestamp, 'YYYY-MM-DD HH24:MI:SS.MS')`, instant, instant, instant).Scan(&local, &zoned, &literal, &wall); err != nil {
		t.Fatal(err)
	}
	if !local.Equal(instant) || !zoned.Equal(instant) || wall != instant.Local().Format("2006-01-02 15:04:05.000") || !literal.Equal(time.Date(2026, 12, 28, 11, 57, 18, 837000000, time.Local)) {
		t.Fatalf("local=%v zoned=%v literal=%v wall=%s", local, zoned, literal, wall)
	}
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(t.Context(), `CREATE TEMP TABLE params (id int, label text)`); err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.PrepareContext(t.Context(), `INSERT INTO params VALUES (?, ?)`)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	if _, err := stmt.ExecContext(t.Context(), 5, "a'?"); err != nil {
		t.Fatal(err)
	}
	var label string
	if err := tx.QueryRowContext(t.Context(), `SELECT label || '?' FROM params WHERE id = ?`, 5).Scan(&label); err != nil || label != "a'??" {
		t.Fatal(label, err)
	}
}
