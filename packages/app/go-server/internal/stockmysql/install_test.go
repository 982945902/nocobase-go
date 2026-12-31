package stockmysql

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

func TestInstall(t *testing.T) {
	path := os.Getenv("STOCKMYSQL_TEST_DSN_FILE")
	if path == "" {
		t.Skip("set STOCKMYSQL_TEST_DSN_FILE to the DSN file for a dedicated empty MySQL or MariaDB database")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := mysql.ParseDSN(strings.TrimSpace(string(raw)))
	if err != nil || cfg.DBName == "" {
		t.Fatal("invalid fixture DSN or missing database name")
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		t.Fatal("invalid fixture connection settings")
	}
	db := sql.OpenDB(connector)
	defer db.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	var tables int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE()`).Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if tables != 0 {
		t.Fatal("fixture database must be empty")
	}
	if _, err := db.ExecContext(ctx, "CREATE TABLE `stockmysql_test_unrelated` (`id` INT PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	installed, installErr := Install(ctx, db)
	if _, err := db.ExecContext(ctx, "DROP TABLE `stockmysql_test_unrelated`"); err != nil {
		t.Fatal(err)
	}
	if installed || installErr == nil || !strings.Contains(installErr.Error(), "non-empty") {
		t.Fatalf("install into an unrelated schema = (%v, %v)", installed, installErr)
	}

	type result struct {
		installed bool
		err       error
	}
	results := make(chan result, 2)
	for range cap(results) {
		go func() {
			installed, err := Install(ctx, db)
			results <- result{installed, err}
		}()
	}
	installs := 0
	for range cap(results) {
		result := <-results
		if result.err != nil {
			t.Fatal(result.err)
		}
		if result.installed {
			installs++
		}
	}
	if installs != 1 {
		t.Fatalf("concurrent fresh installs = %d, want 1", installs)
	}

	data, err := baseline()
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		query string
		want  int
	}{
		{"SELECT COUNT(*) FROM `__nocobase_migrations`", len(data.Migrations)},
		{"SELECT COUNT(*) FROM `__nocobase_collection_metadata`", len(data.Collections)},
		{"SELECT `revision` FROM `config_meta` WHERE `id` = 'store'", int(data.ConfigRevision)},
		{"SELECT COUNT(*) FROM `__nocobase_seeds`", 0},
		{"SELECT COUNT(*) FROM `user`", 0},
		{"SELECT COUNT(*) FROM `authorization_permission_sets`", 0},
	} {
		var got int
		if err := db.QueryRowContext(ctx, check.query).Scan(&got); err != nil || got != check.want {
			t.Fatalf("%s = (%d, %v), want %d", check.query, got, err, check.want)
		}
	}
	if installed, err := Install(ctx, db); err != nil || installed {
		t.Fatalf("stock reinstall = (%v, %v), want (false, nil)", installed, err)
	}
}
