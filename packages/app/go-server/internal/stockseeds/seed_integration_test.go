package stockseeds_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/stockdb"
	"nocobase.local/server/internal/stockmysql"
	"nocobase.local/server/internal/stockpg"
	"nocobase.local/server/internal/stockseeds"
)

func TestStockSeedsSQLite(t *testing.T) {
	manager, err := database.NewManager(config.Database{Dialect: "sqlite", Filename: "stock.sqlite"}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { manager.Close() })
	db, err := manager.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if installed, err := stockdb.Install(t.Context(), db); !installed || err != nil {
		t.Fatalf("install stock schema = %v, %v", installed, err)
	}
	assertStockSeeds(t, db)
}

func TestStockSeedsPostgres(t *testing.T) {
	dsn := os.Getenv("STOCKPG_TEST_ADMIN_DSN")
	if dsn == "" {
		t.Skip("STOCKPG_TEST_ADMIN_DSN is unset")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid PostgreSQL integration connection settings")
	}
	admin := stdlib.OpenDB(*cfg)
	defer admin.Close()
	name := "stockseed_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.ExecContext(t.Context(), `CREATE DATABASE `+name+` TEMPLATE template0`); err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, `DROP DATABASE `+name); err != nil {
			t.Error(err)
		}
	}()
	manager, err := database.NewManager(config.Database{Connections: map[string]map[string]any{
		"main": {"dialect": "postgres", "database": name, "host": cfg.Host, "port": cfg.Port, "username": cfg.User, "password": cfg.Password, "ssl": false},
	}}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	db, err := manager.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if installed, err := stockpg.Install(t.Context(), db); !installed || err != nil {
		t.Fatalf("install stock PostgreSQL schema = %v, %v", installed, err)
	}
	assertStockSeeds(t, db)
}

func TestStockSeedsMySQL(t *testing.T) {
	path := os.Getenv("NOCOBASE_TEST_MYSQL_STOCK_DSN_FILE")
	if path == "" {
		t.Skip("set NOCOBASE_TEST_MYSQL_STOCK_DSN_FILE to a blank MySQL or MariaDB scratch database")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal("read MySQL stock fixture configuration")
	}
	cfg, err := mysql.ParseDSN(strings.TrimSpace(string(data)))
	if err != nil || cfg.DBName == "" {
		t.Fatal("invalid MySQL stock fixture configuration")
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		t.Fatal("open MySQL stock fixture configuration")
	}
	db := sql.OpenDB(connector)
	defer db.Close()
	var count int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM information_schema.tables WHERE table_schema = DATABASE()`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("stock MySQL fixture requires an empty scratch schema, table count = %d, %v", count, err)
	}
	if installed, err := stockmysql.Install(t.Context(), db); !installed || err != nil {
		t.Fatalf("install stock MySQL schema = %v, %v", installed, err)
	}
	defer clearMySQLFixture(t, db)
	assertStockSeeds(t, db)
}

func clearMySQLFixture(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Error(err)
		return
	}
	defer conn.Close()
	rows, err := conn.QueryContext(ctx, `SELECT table_name FROM information_schema.tables WHERE table_schema = DATABASE() AND table_type = 'BASE TABLE'`)
	if err != nil {
		t.Error(err)
		return
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			t.Error(err)
			return
		}
		tables = append(tables, "`"+strings.ReplaceAll(name, "`", "``")+"`")
	}
	if err := rows.Err(); err != nil {
		t.Error(err)
		return
	}
	if _, err := conn.ExecContext(ctx, `SET SESSION foreign_key_checks = 0`); err != nil {
		t.Error(err)
		return
	}
	if _, err := conn.ExecContext(ctx, `DROP TABLE `+strings.Join(tables, ", ")); err != nil {
		t.Error(err)
	}
}

func assertStockSeeds(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := t.Context()
	seeds := stockseeds.Seeds(config.Config{InitialAdmin: config.InitialAdmin{Username: "Seed.Admin", Password: "test-fixture-password"}})
	runner, err := migration.New(db, migration.Options{Seeds: seeds, OnChecksumMismatch: migration.Error, LockTimeout: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, seed := range seeds {
		names = append(names, seed.Name)
	}
	if len(names) != 6 {
		t.Fatalf("stock seed registrations = %v", names)
	}
	if result, err := runner.Seed(ctx, migration.SeedOptions{}); err != nil || !reflect.DeepEqual(result.Executed, names) || len(result.Warnings) != 0 {
		t.Fatalf("stock seed result = %+v, %v", result, err)
	}
	if result, err := runner.Seed(ctx, migration.SeedOptions{}); err != nil || len(result.Executed) != 0 || !reflect.DeepEqual(result.Skipped, names) || len(result.Warnings) != 0 {
		t.Fatalf("repeated stock seeds = %+v, %v", result, err)
	}
	user, key, textType := `"user"`, `"key"`, "text"
	var now any = time.Now().UnixMilli()
	if database.IsMySQL(db) {
		user, key, textType = "`user`", "`key`", "CHAR"
		now = time.Now().UTC().Format("2006-01-02 15:04:05")
	} else if database.IsPostgres(db) {
		now = time.Now().UTC()
	}
	for _, check := range []struct {
		query string
		want  int
	}{
		{`SELECT count(*) FROM ` + user + ` u JOIN account a ON a.user_id = u.id WHERE u.username = 'seed.admin' AND u.email_verified = true AND a.provider_id = 'credential'`, 1},
		{`SELECT count(*) FROM authorization_permission_sets WHERE ` + key + ` IN ('root', 'member') AND CAST(grants AS ` + textType + `) = '"[]"'`, 2},
		{`SELECT count(*) FROM authorization_permission_set_assignments a JOIN ` + user + ` u ON a.subject_id = u.id WHERE u.username = 'seed.admin' AND a.subject_type = 'user' AND a.permission_set_key IN ('root', 'member')`, 2},
		{`SELECT count(*) FROM authorization_permission_set_assignments WHERE subject_type = 'authenticated'`, 0},
		{`SELECT count(*) FROM ag_model_prices`, 169},
		{`SELECT count(*) FROM ag_model_prices WHERE model IN ('gpt-6.2-astra*', 'gpt-6.2-sol*')`, 6},
	} {
		var count int
		if err := db.QueryRowContext(ctx, check.query).Scan(&count); err != nil || count != check.want {
			t.Fatalf("%s = %d, %v, want %d", check.query, count, err, check.want)
		}
	}
	history, err := runner.SeedHistory(ctx)
	if err != nil || len(history) != len(seeds) {
		t.Fatalf("stock seed history = %+v, %v", history, err)
	}
	for i, row := range history {
		if row.Name != seeds[i].Name || row.PackageName != seeds[i].PackageName || row.Checksum != seeds[i].Checksum || row.Status != "executed" || row.ExecutedAt == nil || row.DurationMs == nil {
			t.Fatalf("stock seed history row %d = %+v", i, row)
		}
	}
	if lock, err := runner.Lock(ctx, true); err != nil || lock != nil {
		t.Fatalf("stock seed lock after success = %+v, %v", lock, err)
	}

	if _, err := db.ExecContext(ctx, `INSERT INTO __nocobase_seed_lock VALUES (1, 'stock-holder', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	var busy *migration.LockBusyError
	if _, err := runner.Seed(ctx, migration.SeedOptions{}); !errors.As(err, &busy) || busy.LockedBy != "stock-holder" {
		t.Fatalf("stock seed lock contention = %v", err)
	}
	if result, err := runner.Unlock(ctx, true, false); err != nil || result.Released || result.Reason != "active" {
		t.Fatalf("unlock active stock seed lock = %+v, %v", result, err)
	}
	if result, err := runner.Unlock(ctx, true, true); err != nil || !result.Released {
		t.Fatalf("force unlock stock seed lock = %+v, %v", result, err)
	}

	if _, err := db.ExecContext(ctx, `UPDATE __nocobase_seeds SET checksum = 'drift' WHERE name = ?`, seeds[0].Name); err != nil {
		t.Fatal(err)
	}
	if result, err := runner.Seed(ctx, migration.SeedOptions{}); err == nil || !strings.Contains(err.Error(), "checksum changed") || len(result.Executed) != 0 {
		t.Fatalf("stock seed checksum drift = %+v, %v", result, err)
	}
	if lock, err := runner.Lock(ctx, true); err != nil || lock != nil {
		t.Fatalf("stock seed lock after checksum drift = %+v, %v", lock, err)
	}
}
