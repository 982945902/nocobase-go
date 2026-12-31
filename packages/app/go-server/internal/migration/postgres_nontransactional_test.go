package migration

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
)

func openPostgresTaskFixture(t *testing.T) (*sql.DB, *sql.DB) {
	t.Helper()
	dsn := os.Getenv("STOCKPG_TEST_ADMIN_DSN")
	if dsn == "" {
		t.Skip("STOCKPG_TEST_ADMIN_DSN is unset")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid PostgreSQL integration connection settings")
	}
	admin := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = admin.Close() })
	schema := "migration_task_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	sqlExec(t, admin, `CREATE SCHEMA `+identifier(schema))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, `DROP SCHEMA `+identifier(schema)+` CASCADE`); err != nil {
			t.Error(err)
		}
	})
	definition := map[string]any{
		"dialect": "postgres", "host": cfg.Host, "port": cfg.Port, "database": cfg.Database,
		"username": cfg.User, "password": cfg.Password, "ssl": cfg.TLSConfig != nil, "schema": schema,
	}
	manager, err := database.NewManager(config.Database{Connections: map[string]map[string]any{
		"main": definition, "peer": definition,
	}}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	open := func(name string) *sql.DB {
		t.Helper()
		db, err := manager.Open(t.Context(), name)
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		return db
	}
	return open("main"), open("peer")
}

func TestPostgresExternalRollbackSession(t *testing.T) {
	db, peer := openPostgresTaskFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	key := [2]int32{119, 0}
	if err := db.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&key[1]); err != nil {
		t.Fatal(err)
	}
	guard := func(want bool) {
		t.Helper()
		var available bool
		if err := peer.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(?, ?)`, key[0], key[1]).Scan(&available); err != nil || available != want {
			t.Fatalf("installer lock available=%v, want %v: %v", available, want, err)
		}
	}
	sqlExec(t, db, `CREATE TABLE phase (id integer primary key)`)
	blocked := errors.New("refuse first migration")
	fail := true
	tasks := []Migration{
		{Source: Source{Name: "01_first", Checksum: "first"}, Up: func(ctx context.Context, c Conn) error {
			_, err := c.ExecContext(ctx, `INSERT INTO phase VALUES(1)`)
			return err
		}, Down: func(ctx context.Context, c Conn) error {
			guard(false)
			var rows int
			if err := peer.QueryRowContext(ctx, `SELECT count(*) FROM phase`).Scan(&rows); err != nil || rows != 1 {
				t.Fatalf("previous rollback not committed: %d %v", rows, err)
			}
			if _, err := c.ExecContext(ctx, `DELETE FROM phase WHERE id=1`); err != nil {
				return err
			}
			if fail {
				return blocked
			}
			return nil
		}},
		{Source: Source{Name: "02_second", Checksum: "second"}, NonTransactional: true, Up: func(ctx context.Context, c Conn) error {
			_, err := c.ExecContext(ctx, `INSERT INTO phase VALUES(2)`)
			return err
		}, Down: func(ctx context.Context, c Conn) error {
			guard(false)
			_, err := c.ExecContext(ctx, `DELETE FROM phase WHERE id=2`)
			return err
		}},
	}
	if _, err := newRunner(t, db, Options{Migrations: tasks}).Latest(ctx); err != nil {
		t.Fatal(err)
	}
	runner := newRunner(t, db, Options{})
	result, err := runner.RollbackWithExternal(ctx, false, tasks, &key)
	if !errors.Is(err, blocked) || len(result.RolledBack) != 1 || result.RolledBack[0] != "02_second" {
		t.Fatalf("unexpected partial rollback: %+v, %v", result, err)
	}
	guard(true)
	fail = false
	result, err = runner.RollbackWithExternal(ctx, false, tasks, &key)
	if err != nil || len(result.RolledBack) != 1 || result.RolledBack[0] != "01_first" {
		t.Fatalf("unexpected resumed rollback: %+v, %v", result, err)
	}
	guard(true)
}

func TestPostgresTaskTransactionBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name             string
		nonTransactional bool
		partialRows      int
	}{
		{name: "default"},
		{name: "nontransactional", nonTransactional: true, partialRows: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, _ := openPostgresTaskFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			sqlExec(t, db, `CREATE TABLE task_data (name text PRIMARY KEY)`)
			failUp, failDown, failSeed := true, true, true
			action := func(stmt string, fail *bool) Action {
				return func(ctx context.Context, conn Conn) error {
					if _, err := conn.ExecContext(ctx, stmt); err != nil {
						return err
					}
					if *fail {
						_, err := conn.ExecContext(ctx, `SELECT 1 / 0`)
						return err
					}
					return nil
				}
			}
			migration := Migration{
				Source: Source{Name: "01_migration", Checksum: "migration"}, NonTransactional: tc.nonTransactional,
				Up:   action(`INSERT INTO task_data VALUES ('migration') ON CONFLICT DO NOTHING`, &failUp),
				Down: action(`DELETE FROM task_data WHERE name = 'migration'`, &failDown),
			}
			seed := Seed{
				Source: Source{Name: "01_seed", Checksum: "seed"}, NonTransactional: tc.nonTransactional,
				Run: action(`INSERT INTO task_data VALUES ('seed') ON CONFLICT DO NOTHING`, &failSeed),
			}
			runner := newRunner(t, db, Options{Migrations: []Migration{migration}, Seeds: []Seed{seed}})
			assertFailure := func(err error) {
				t.Helper()
				var sqlErr *pgconn.PgError
				if !errors.As(err, &sqlErr) || sqlErr.Code != "22012" {
					t.Fatalf("expected division by zero from callback, got %v", err)
				}
			}
			assertState := func(history func(context.Context) ([]HistoryRecord, error), name string, rows, entries int) {
				t.Helper()
				var count int
				if err := db.QueryRowContext(ctx, `SELECT count(*) FROM task_data WHERE name = ?`, name).Scan(&count); err != nil || count != rows {
					t.Fatalf("%s rows = %d, want %d, error = %v", name, count, rows, err)
				}
				records, err := history(ctx)
				if err != nil || len(records) != entries {
					t.Fatalf("%s history = %+v, want %d entries, error = %v", name, records, entries, err)
				}
			}

			up, err := runner.Latest(ctx)
			assertFailure(err)
			if len(up.Executed) != 0 {
				t.Fatalf("failed migration reported success: %+v", up)
			}
			assertState(runner.History, "migration", tc.partialRows, 0)
			failUp = false
			up, err = runner.Latest(ctx)
			if err != nil || len(up.Executed) != 1 || up.Executed[0] != migration.Name || up.Batch != 1 {
				t.Fatalf("migration retry = %+v, %v", up, err)
			}
			assertState(runner.History, "migration", 1, 1)

			down, err := runner.Rollback(ctx, false)
			assertFailure(err)
			if len(down.RolledBack) != 0 {
				t.Fatalf("failed rollback reported success: %+v", down)
			}
			assertState(runner.History, "migration", 1-tc.partialRows, 1)
			failDown = false
			down, err = runner.Rollback(ctx, false)
			if err != nil || len(down.RolledBack) != 1 || down.RolledBack[0] != migration.Name {
				t.Fatalf("rollback retry = %+v, %v", down, err)
			}
			assertState(runner.History, "migration", 0, 0)

			seeded, err := runner.Seed(ctx, SeedOptions{})
			assertFailure(err)
			if len(seeded.Executed) != 0 {
				t.Fatalf("failed seed reported success: %+v", seeded)
			}
			assertState(runner.SeedHistory, "seed", tc.partialRows, 0)
			failSeed = false
			seeded, err = runner.Seed(ctx, SeedOptions{})
			if err != nil || len(seeded.Executed) != 1 || seeded.Executed[0] != seed.Name {
				t.Fatalf("seed retry = %+v, %v", seeded, err)
			}
			assertState(runner.SeedHistory, "seed", 1, 1)
		})
	}
}

func TestPostgresTaskAutocommitLease(t *testing.T) {
	db, peerDB := openPostgresTaskFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var poolPID int
	if err := db.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&poolPID); err != nil {
		t.Fatal(err)
	}
	entered := make(chan int, 1)
	resume := make(chan struct{})
	migration := Migration{
		Source: Source{Name: "01_autocommit", Checksum: "autocommit"}, Irreversible: true, NonTransactional: true,
		Up: func(ctx context.Context, conn Conn) error {
			var pid int
			if err := conn.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
				return err
			}
			entered <- pid
			select {
			case <-resume:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}
	options := Options{Migrations: []Migration{migration}, LockTimeout: 150 * time.Millisecond}
	runner := newRunner(t, db, options)
	peer := newRunner(t, peerDB, options)
	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		_, runErr = runner.Latest(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	select {
	case pid := <-entered:
		if pid != poolPID {
			t.Fatalf("task backend PID = %d, want %d", pid, poolPID)
		}
	case <-done:
		t.Fatalf("task exited before running callback: %v", runErr)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	sqlExec(t, peerDB, `UPDATE `+identifier(MigrationLockTable)+` SET heartbeat_at = clock_timestamp() - INTERVAL '31 seconds'`)
	if state, err := peer.Lock(ctx, false); err != nil || state == nil || !state.Expired {
		t.Fatalf("expected expired lease timestamp during callback, got %+v, %v", state, err)
	}
	var busy *LockBusyError
	if _, err := peer.Latest(ctx); !errors.As(err, &busy) {
		t.Fatalf("concurrent runner reclaimed an expired lease during the callback: %v", err)
	}
	if result, err := peer.Unlock(ctx, false, true); result.Released || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("force unlock during callback = %+v, %v", result, err)
	}
	close(resume)
	<-done
	if runErr != nil {
		t.Fatal(runErr)
	}
	var reusedPID int
	if err := db.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&reusedPID); err != nil || reusedPID != poolPID {
		t.Fatalf("pooled backend PID = %d, want %d, error = %v", reusedPID, poolPID, err)
	}
	if result, err := peer.Latest(ctx); err != nil || len(result.Skipped) != 1 || result.Skipped[0] != migration.Name {
		t.Fatalf("peer could not reacquire lease after success: %+v, %v", result, err)
	}

	pending := Migration{
		Source: Source{Name: "02_pending", Checksum: "pending"}, Irreversible: true, NonTransactional: true,
		Up: statement(`CREATE TABLE should_not_run (id integer)`),
	}
	options.Migrations = append(options.Migrations, pending)
	options.MigrationFilter = func(Source) bool {
		result, err := peer.Unlock(ctx, false, true)
		if err != nil || !result.Released {
			t.Fatalf("force unlock before callback = %+v, %v", result, err)
		}
		return true
	}
	runner = newRunner(t, db, options)
	if _, err := runner.Latest(ctx); err == nil || !strings.Contains(err.Error(), "was lost") {
		t.Fatalf("expected lost lease before callback, got %v", err)
	}
	if exists, err := runner.migrationLedger.tableExists(ctx, db, "should_not_run"); err != nil || exists {
		t.Fatalf("callback with lost lease created a table: exists = %v, error = %v", exists, err)
	}
}

func TestPostgresTaskAutocommitCancellation(t *testing.T) {
	db, peerDB := openPostgresTaskFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	migration := Migration{
		Source: Source{Name: "01_canceled", Checksum: "canceled"}, Irreversible: true, NonTransactional: true,
		Up: func(ctx context.Context, conn Conn) error {
			if _, err := conn.ExecContext(ctx, `CREATE TABLE canceled_task (id integer)`); err != nil {
				return err
			}
			cancel()
			return nil
		},
	}
	options := Options{Migrations: []Migration{migration}, LockTimeout: time.Second}
	runner := newRunner(t, db, options)
	if _, err := runner.Latest(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled run returned %v", err)
	}
	check, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	if records, err := runner.History(check); err != nil || len(records) != 0 {
		t.Fatalf("canceled task history = %+v, %v", records, err)
	}
	migration.Up = statement(`CREATE INDEX CONCURRENTLY canceled_task_id ON canceled_task (id)`)
	options.Migrations = []Migration{migration}
	peer := newRunner(t, peerDB, options)
	if result, err := peer.Latest(check); err != nil || len(result.Executed) != 1 || result.Executed[0] != migration.Name {
		t.Fatalf("retry of canceled task = %+v, %v", result, err)
	}
}
