package migration

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
)

func TestDialectLedgerIntegration(t *testing.T) {
	for _, fixture := range []struct{ dialect, dsnFile string }{
		{"oracle", "NOCOBASE_TEST_ORACLE_DSN_FILE"},
		{"mssql", "NOCOBASE_TEST_MSSQL_DSN_FILE"},
		{"postgres", "NOCOBASE_TEST_POSTGRES_DSN_FILE"},
	} {
		t.Run(fixture.dialect, func(t *testing.T) {
			db := openLedgerFixture(t, fixture.dialect, fixture.dsnFile)
			checkDialectLedger(t, db)
		})
	}
}

func openLedgerFixture(t *testing.T, dialect, setting string) *sql.DB {
	t.Helper()
	path := os.Getenv(setting)
	if path == "" {
		t.Skipf("set %s to a private scratch database", setting)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal("read ledger fixture configuration")
	}
	dsn := strings.TrimSpace(string(data))
	definition := map[string]any{"dialect": dialect}
	if dialect == "postgres" {
		cfg, err := pgx.ParseConfig(dsn)
		if err != nil || cfg.Database == "" {
			t.Fatal("invalid PostgreSQL fixture configuration")
		}
		definition["host"], definition["port"] = cfg.Host, int(cfg.Port)
		definition["username"], definition["password"] = cfg.User, cfg.Password
		definition["database"], definition["ssl"] = cfg.Database, cfg.TLSConfig != nil
	} else {
		u, err := url.Parse(dsn)
		if err != nil || u.User == nil || u.Hostname() == "" {
			t.Fatal("invalid native fixture URL")
		}
		definition["host"], definition["username"] = u.Hostname(), u.User.Username()
		definition["password"], _ = u.User.Password()
		if u.Port() != "" {
			port, err := strconv.Atoi(u.Port())
			if err != nil {
				t.Fatal("invalid fixture port")
			}
			definition["port"] = port
		}
		if dialect == "oracle" {
			service := strings.TrimPrefix(u.Path, "/")
			if u.Scheme != "oracle" || service == "" {
				t.Fatal("Oracle fixture URL requires a service name")
			}
			definition["serviceName"] = service
		} else {
			q := u.Query()
			if u.Scheme != "sqlserver" || q.Get("database") == "" {
				t.Fatal("SQL Server fixture URL requires a database")
			}
			definition["database"] = q.Get("database")
			definition["encrypt"] = q.Get("encrypt") == "true"
			definition["trustServerCertificate"] = strings.EqualFold(q.Get("TrustServerCertificate"), "true")
		}
	}
	manager, err := database.NewManager(config.Database{Connections: map[string]map[string]any{"main": definition}}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	db, err := manager.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func checkDialectLedger(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := t.Context()
	prefix := "nb_" + uuid.NewString()[:8]
	l := ledger{oracle: database.IsOracle(db), mssql: database.IsMSSQL(db), postgres: database.IsPostgres(db)}
	c := l.column
	options := Options{
		MigrationTable: prefix + "_migrations", MigrationLockTable: prefix + "_migration_lock",
		SeedTable: prefix + "_seeds", SeedLockTable: prefix + "_seed_lock",
		LockTimeout: 2 * time.Second, OnChecksumMismatch: Error,
	}
	dataTable, failedTable := prefix+"_data", prefix+"_failed"
	for _, name := range []string{dataTable, failedTable, options.MigrationTable, options.MigrationLockTable, options.SeedTable, options.SeedLockTable} {
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			present, err := l.tableExists(cleanup, db, name)
			if err == nil && present {
				_, err = db.ExecContext(cleanup, `DROP TABLE `+l.identifier(name))
			}
			if err != nil {
				t.Errorf("drop fixture table %q: %v", name, err)
			}
		})
	}
	if l.oracle {
		for _, name := range []string{options.MigrationTable, options.SeedTable} {
			t.Cleanup(func() {
				cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if _, err := db.ExecContext(cleanup, `DROP SEQUENCE `+l.identifier(oracleObjectName(name, "seq"))); err != nil && !oracleError(err, 2289) {
					t.Errorf("drop fixture sequence: %v", err)
				}
			})
		}
	}
	data := l.identifier(dataTable)
	migration := createTask("20260101_create_data", data)
	migration.ShouldRun = func(_ context.Context, conn Conn) (bool, error) {
		dialect := conn.(interface {
			IsOracle() bool
			IsMSSQL() bool
		})
		return dialect.IsOracle() == l.oracle && dialect.IsMSSQL() == l.mssql, nil
	}
	failure := errors.New("roll back seed data")
	fail := true
	seed := Seed{Source: Source{Name: "20260102_seed_data", PackageName: "app", Checksum: "seed-source"}, Run: func(ctx context.Context, conn Conn) error {
		if _, err := conn.ExecContext(ctx, `INSERT INTO `+data+` VALUES (?)`, 1); err != nil {
			return err
		}
		if fail {
			return failure
		}
		return nil
	}}
	options.Migrations, options.Seeds = []Migration{migration}, []Seed{seed}
	r := newRunner(t, db, options)
	if p, err := r.Preview(ctx, nil); err != nil || p.Pending != 2 {
		t.Fatalf("fresh preview = %+v, %v", p, err)
	}
	if run, err := r.Latest(ctx); err != nil || len(run.Executed) != 1 {
		t.Fatalf("initial migration = %+v, %v", run, err)
	}
	if _, err := r.Seed(ctx, SeedOptions{}); !errors.Is(err, failure) {
		t.Fatalf("failed seed = %v", err)
	}
	if count := queryCount(t, db, `SELECT COUNT(*) FROM `+data); count != 0 {
		t.Fatalf("failed seed committed %d rows", count)
	}
	if history, err := r.SeedHistory(ctx); err != nil || len(history) != 0 {
		t.Fatalf("failed seed history = %+v, %v", history, err)
	}

	lock := l.identifier(options.SeedLockTable)
	sqlExec(t, db, `ALTER TABLE `+lock+` DROP COLUMN `+c("heartbeat_at"))
	clock := l.nativeClock()
	if l.postgres {
		clock = "clock_timestamp()"
	}
	sqlExec(t, db, `INSERT INTO `+lock+` (`+c("id")+`, `+c("locked_by")+`, `+c("locked_at")+`) VALUES (1, ?, `+clock+`)`, "fixture holder")
	if unlock, err := r.Unlock(ctx, true, false); err != nil || unlock.Released || unlock.Reason != "active" {
		t.Fatalf("active lease = %+v, %v", unlock, err)
	}
	stale := clock + ` - INTERVAL '40' SECOND`
	if l.mssql {
		stale = `DATEADD(second, -40, ` + clock + `)`
	}
	sqlExec(t, db, `UPDATE `+lock+` SET `+c("locked_at")+` = `+stale)
	fail = false
	if result, err := r.Seed(ctx, SeedOptions{}); err != nil || len(result.Executed) != 1 {
		t.Fatalf("stale takeover = %+v, %v", result, err)
	}
	if state, err := r.Lock(ctx, true); state != nil || err != nil {
		t.Fatalf("seed lock remained = %+v, %v", state, err)
	}

	for _, name := range []string{options.MigrationTable, options.SeedTable} {
		sqlExec(t, db, `UPDATE `+l.identifier(name)+` SET `+c("checksum")+` = ?`, "changed")
	}
	seedTable := l.identifier(options.SeedTable)
	for _, column := range []string{"package_name", "status"} {
		sqlExec(t, db, `ALTER TABLE `+seedTable+` DROP COLUMN `+c(column))
	}
	preview, err := r.Preview(ctx, nil)
	if err != nil || len(preview.Changes) != 2 || preview.Pending != 0 {
		t.Fatalf("checksum preview = %+v, %v", preview, err)
	}
	constraint := l.identifier(prefix + "_guard")
	sqlExec(t, db, `ALTER TABLE `+seedTable+` ADD CONSTRAINT `+constraint+` CHECK (`+c("checksum")+` <> 'seed-source')`)
	if err := r.RepairApproved(ctx, nil, preview.Changes); err == nil {
		t.Fatal("approved repair passed a rejecting seed constraint")
	}
	if after, err := r.Preview(ctx, nil); err != nil || !reflect.DeepEqual(after.Changes, preview.Changes) {
		t.Fatalf("failed repair changed history = %+v, %v", after, err)
	}
	sqlExec(t, db, `ALTER TABLE `+seedTable+` DROP CONSTRAINT `+constraint)
	if err := r.RepairApproved(ctx, nil, preview.Changes); err != nil {
		t.Fatal(err)
	}
	if p, err := r.Preview(ctx, nil); err != nil || len(p.Changes) != 0 || p.Pending != 0 {
		t.Fatalf("repaired preview = %+v, %v", p, err)
	}
	if result, err := r.Rollback(ctx, false); err != nil || !reflect.DeepEqual(result.RolledBack, []string{migration.Name}) {
		t.Fatalf("migration rollback = %+v, %v", result, err)
	}

	failed := l.identifier(failedTable)
	failure = errors.New("roll back DML after DDL")
	task := createTask("20260103_failed_data", failed)
	task.Up = func(ctx context.Context, conn Conn) error {
		if _, err := conn.ExecContext(ctx, `CREATE TABLE `+failed+` (value INTEGER)`); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO `+failed+` VALUES (?)`, 1); err != nil {
			return err
		}
		return failure
	}
	options.Migrations = []Migration{task}
	r = newRunner(t, db, options)
	if _, err := r.Latest(ctx); !errors.Is(err, failure) {
		t.Fatalf("failed migration = %v", err)
	}
	if exists, err := l.tableExists(ctx, db, failedTable); err != nil || exists != l.oracle {
		t.Fatalf("failed migration table exists = %v, %v", exists, err)
	}
	if l.oracle && queryCount(t, db, `SELECT COUNT(*) FROM `+failed) != 0 {
		t.Fatal("Oracle migration committed DML after the implicit DDL commit")
	}
	if history, err := r.History(ctx); err != nil || len(history) != 0 {
		t.Fatalf("failed migration history = %+v, %v", history, err)
	}
}
