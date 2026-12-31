package migration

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
)

// NOCOBASE_TEST_MYSQL_DSN_FILE points to a private scratch schema on MySQL or MariaDB.
func TestMySQLRunner(t *testing.T) {
	path := os.Getenv("NOCOBASE_TEST_MYSQL_DSN_FILE")
	if path == "" {
		t.Skip("set NOCOBASE_TEST_MYSQL_DSN_FILE to test MySQL or MariaDB")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal("read MySQL fixture configuration")
	}
	cfg, err := mysql.ParseDSN(strings.TrimSpace(string(data)))
	if err != nil || cfg.DBName == "" {
		t.Fatal("invalid MySQL fixture configuration")
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		t.Fatal("open MySQL fixture configuration")
	}
	db := sql.OpenDB(connector)
	defer db.Close()

	newTables := func(t *testing.T) (Options, string) {
		prefix := "ledger_" + uuid.NewString()[:8] + "`"
		options := Options{
			MigrationTable: prefix + "migrations", MigrationLockTable: prefix + "migration_lock",
			SeedTable: prefix + "seeds", SeedLockTable: prefix + "seed_lock", LockTimeout: 150 * time.Millisecond,
			OnChecksumMismatch: Error,
		}
		l := ledger{mysql: true}
		dataTable := l.identifier(prefix + "data")
		for _, table := range []string{dataTable, l.identifier(options.MigrationTable), l.identifier(options.MigrationLockTable), l.identifier(options.SeedTable), l.identifier(options.SeedLockTable)} {
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				if _, err := db.ExecContext(ctx, `DROP TABLE IF EXISTS `+table); err != nil {
					t.Errorf("clean MySQL fixture table: %v", err)
				}
			})
		}
		return options, dataTable
	}

	t.Run("migration, seed, preview and rollback", func(t *testing.T) {
		ctx := t.Context()
		options, table := newTables(t)
		task := createTask("20261201_data", table)
		options.Migrations = []Migration{task}
		seed := Seed{Source: Source{Name: "20261202_seed", PackageName: "app", Checksum: "seed-source"}, Run: statement(`INSERT INTO ` + table + ` VALUES (1)`)}
		options.Seeds = []Seed{seed}
		runner := newRunner(t, db, options)
		if preview, err := runner.Preview(ctx, nil); err != nil || preview.Pending != 2 || len(preview.Changes) != 0 {
			t.Fatalf("fresh preview = %+v, %v", preview, err)
		}
		if run, err := runner.UpTo(ctx, task.Name); err != nil || !reflect.DeepEqual(run.Executed, []string{task.Name}) || run.Batch != 1 {
			t.Fatalf("apply MySQL DDL = %+v, %v", run, err)
		}
		if result, err := runner.Seed(ctx, SeedOptions{}); err != nil || !reflect.DeepEqual(result.Executed, []string{seed.Name}) {
			t.Fatalf("seed = %+v, %v", result, err)
		}
		if result, err := runner.Latest(ctx); err != nil || len(result.Executed) != 0 || len(result.Skipped) != 1 {
			t.Fatalf("migration replay = %+v, %v", result, err)
		}
		for _, l := range []ledger{runner.migrationLedger, runner.seedLedger} {
			sqlExec(t, db, `UPDATE `+l.identifier(l.table)+` SET checksum = 'drift'`)
		}
		preview, err := runner.Preview(ctx, nil)
		if err != nil || preview.Pending != 0 || len(preview.Changes) != 2 {
			t.Fatalf("preview checksum drift = %+v, %v", preview, err)
		}
		if err := runner.RepairApproved(ctx, nil, preview.Changes[:1]); err == nil {
			t.Fatal("accepted an incomplete checksum repair plan")
		}
		if err := runner.RepairApproved(ctx, nil, preview.Changes); err != nil {
			t.Fatal(err)
		}
		if preview, err := runner.Preview(ctx, nil); err != nil || preview.Pending != 0 || len(preview.Changes) != 0 {
			t.Fatalf("repaired preview = %+v, %v", preview, err)
		}
		if count := queryCount(t, db, `SELECT count(*) FROM `+table); count != 1 {
			t.Fatalf("seed row count = %d", count)
		}
		for _, dry := range []bool{true, false} {
			if result, err := runner.Rollback(ctx, dry); err != nil || !reflect.DeepEqual(result.RolledBack, []string{task.Name}) {
				t.Fatalf("rollback dry=%v = %+v, %v", dry, result, err)
			}
		}
		if history, err := runner.History(ctx); err != nil || len(history) != 0 {
			t.Fatalf("rolled back history = %+v, %v", history, err)
		}
	})

	t.Run("legacy history and stale locks", func(t *testing.T) {
		ctx := t.Context()
		options, table := newTables(t)
		sentinel := errors.New("seed callback failed")
		seed := Seed{Source: Source{Name: "20261202_seed", Checksum: "canonical", LegacyChecksum: "artifact"}, Run: func(ctx context.Context, conn Conn) error {
			if _, err := conn.ExecContext(ctx, `INSERT INTO `+table+` VALUES (1)`); err != nil {
				return err
			}
			return sentinel
		}}
		options.Seeds = []Seed{seed}
		runner := newRunner(t, db, options)
		l := runner.seedLedger
		history, lock := l.identifier(l.table), l.identifier(l.lock)
		sqlExec(t, db, `CREATE TABLE `+table+` (value INTEGER) ENGINE=InnoDB`)
		sqlExec(t, db, `CREATE TABLE `+history+` (id INTEGER UNSIGNED AUTO_INCREMENT PRIMARY KEY,
			name VARCHAR(191) NOT NULL UNIQUE, checksum VARCHAR(128) NOT NULL, executed_at DATETIME NOT NULL, duration_ms INTEGER) ENGINE=InnoDB`)
		sqlExec(t, db, `CREATE TABLE `+lock+` (id INTEGER PRIMARY KEY, locked_by VARCHAR(191) NOT NULL, locked_at DATETIME NOT NULL) ENGINE=InnoDB`)
		sqlExec(t, db, `INSERT INTO `+lock+` VALUES (1, 'legacy holder', UTC_TIMESTAMP())`)
		var busy *LockBusyError
		if _, err := runner.Seed(ctx, SeedOptions{}); !errors.As(err, &busy) || busy.LockedBy != "legacy holder" {
			t.Fatalf("active lock error = %v", err)
		}
		if result, err := runner.Unlock(ctx, true, false); err != nil || result.Released || result.Reason != "active" {
			t.Fatalf("unlock active lease = %+v, %v", result, err)
		}
		sqlExec(t, db, `UPDATE `+lock+` SET locked_at = UTC_TIMESTAMP() - INTERVAL 31 SECOND`)
		if _, err := runner.Seed(ctx, SeedOptions{}); !errors.Is(err, sentinel) {
			t.Fatalf("takeover and seed failure = %v", err)
		}
		if rows := queryCount(t, db, `SELECT count(*) FROM `+table); rows != 0 {
			t.Fatalf("failed seed persisted %d rows", rows)
		}
		if state, err := runner.Lock(ctx, true); err != nil || state != nil {
			t.Fatalf("lock after failed seed = %+v, %v", state, err)
		}
		sqlExec(t, db, `INSERT INTO `+history+` (name, checksum, executed_at) VALUES (?, ?, UTC_TIMESTAMP())`, seed.Name, seed.LegacyChecksum)
		if result, err := runner.Seed(ctx, SeedOptions{}); err != nil || !reflect.DeepEqual(result.Skipped, []string{seed.Name}) {
			t.Fatalf("old seed history replay = %+v, %v", result, err)
		}
		if records, err := runner.SeedHistory(ctx); err != nil || len(records) != 1 || records[0].PackageName != "app" || records[0].Status != executed || records[0].Checksum != seed.Checksum {
			t.Fatalf("legacy seed history = %+v, %v", records, err)
		}
	})

	t.Run("approved repair rolls back both legacy ledgers", func(t *testing.T) {
		ctx := t.Context()
		options, _ := newTables(t)
		migration := Migration{Source: Source{Name: "migration", Checksum: "target-migration"}, Up: statement(`SELECT 1`), Irreversible: true}
		seed := Seed{Source: Source{Name: "seed", Checksum: "target-seed"}, Run: statement(`SELECT 1`)}
		options.Migrations, options.Seeds = []Migration{migration}, []Seed{seed}
		runner := newRunner(t, db, options)
		m := runner.migrationLedger.identifier(options.MigrationTable)
		s := runner.seedLedger.identifier(options.SeedTable)
		sqlExec(t, db, `CREATE TABLE `+m+` (id INTEGER UNSIGNED AUTO_INCREMENT PRIMARY KEY, name VARCHAR(191) NOT NULL UNIQUE,
			batch INTEGER NOT NULL, checksum VARCHAR(128) NOT NULL, executed_at DATETIME NOT NULL, duration_ms INTEGER) ENGINE=InnoDB`)
		sqlExec(t, db, `CREATE TABLE `+s+` (id INTEGER UNSIGNED AUTO_INCREMENT PRIMARY KEY, name VARCHAR(191) NOT NULL UNIQUE,
			checksum VARCHAR(128) NOT NULL, executed_at DATETIME NOT NULL, duration_ms INTEGER) ENGINE=InnoDB`)
		sqlExec(t, db, `INSERT INTO `+m+` (name, batch, checksum, executed_at) VALUES ('migration', 1, 'recorded-migration', UTC_TIMESTAMP())`)
		sqlExec(t, db, `INSERT INTO `+s+` (name, checksum, executed_at) VALUES ('seed', 'recorded-seed', UTC_TIMESTAMP())`)
		trigger := runner.seedLedger.identifier(options.SeedTable + "_blocked")
		sqlExec(t, db, `CREATE TRIGGER `+trigger+` BEFORE UPDATE ON `+s+` FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'fixture rejects seed repair'`)
		preview, err := runner.Preview(ctx, nil)
		if err != nil || len(preview.Changes) != 2 {
			t.Fatalf("legacy preview = %+v, %v", preview, err)
		}
		if err := runner.RepairApproved(ctx, nil, preview.Changes); err == nil || !strings.Contains(err.Error(), "fixture rejects seed repair") {
			t.Fatalf("approved repair error = %v", err)
		}
		if after, err := runner.Preview(ctx, nil); err != nil || !reflect.DeepEqual(after.Changes, preview.Changes) {
			t.Fatalf("partially committed repair = %+v, %v", after, err)
		}
		sqlExec(t, db, `DROP TRIGGER `+trigger)
		if err := runner.RepairApproved(ctx, nil, preview.Changes); err != nil {
			t.Fatal(err)
		}
		if after, err := runner.Preview(ctx, nil); err != nil || len(after.Changes) != 0 {
			t.Fatalf("repaired legacy preview = %+v, %v", after, err)
		}
	})

	t.Run("DML after DDL rolls back on failure", func(t *testing.T) {
		options, table := newTables(t)
		task := createTask("20261203_partial", table)
		sentinel := errors.New("migration callback failed")
		task.Up = func(ctx context.Context, conn Conn) error {
			if _, err := conn.ExecContext(ctx, `CREATE TABLE `+table+` (value INTEGER) ENGINE=InnoDB`); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `INSERT INTO `+table+` VALUES (1)`); err != nil {
				return err
			}
			return sentinel
		}
		options.Migrations = []Migration{task}
		runner := newRunner(t, db, options)
		if _, err := runner.Latest(t.Context()); !errors.Is(err, sentinel) {
			t.Fatalf("migration callback failure = %v", err)
		}
		if rows := queryCount(t, db, `SELECT count(*) FROM `+table); rows != 0 {
			t.Fatalf("failed migration persisted %d rows after DDL", rows)
		}
		if history, err := runner.History(t.Context()); err != nil || len(history) != 0 {
			t.Fatalf("failed migration history = %+v, %v", history, err)
		}
	})
}
