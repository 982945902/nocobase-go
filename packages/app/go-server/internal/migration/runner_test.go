package migration

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func openDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func newRunner(t *testing.T, db *sql.DB, options Options) *Runner {
	t.Helper()
	r, err := New(db, options)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func statement(query string) Action {
	return func(ctx context.Context, conn Conn) error {
		_, err := conn.ExecContext(ctx, query)
		return err
	}
}

func sqlExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func queryCount(t *testing.T, db *sql.DB, query string) int {
	t.Helper()
	var count int
	if err := db.QueryRowContext(t.Context(), query).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func createTask(name, table string) Migration {
	return Migration{
		Source: Source{Name: name, PackageName: "plugin", Checksum: "source-" + name, LegacyChecksum: "artifact-" + name},
		Up:     statement("CREATE TABLE " + table + " (value INTEGER)"),
		Down:   statement("DROP TABLE " + table),
	}
}

func TestFreshTargetBatchAndRollback(t *testing.T) {
	ctx := t.Context()
	db := openDB(t, filepath.Join(t.TempDir(), "fresh.sqlite"))
	first, last := createTask("20260101_a", "first_task"), createTask("20260103_c", "last_task")
	conditional := createTask("20260102_b", "guarded_task")
	conditional.ShouldRun = func(context.Context, Conn) (bool, error) { return false, nil }
	r := newRunner(t, db, Options{Migrations: []Migration{last, conditional, first}})
	if records, err := r.History(ctx); err != nil || len(records) != 0 {
		t.Fatalf("history=%+v err=%v", records, err)
	}
	if preview, err := r.Rollback(ctx, true); err != nil || preview.Batch != 0 {
		t.Fatalf("preview=%+v err=%v", preview, err)
	}
	if repair, err := r.Repair(ctx, RepairOptions{DryRun: true}); err != nil || len(repair.Repaired) != 0 {
		t.Fatalf("repair=%+v err=%v", repair, err)
	}
	if got := queryCount(t, db, "SELECT count(*) FROM sqlite_schema WHERE type = 'table'"); got != 0 {
		t.Fatalf("dry readers created %d tables", got)
	}
	if _, err := r.UpTo(ctx, "unknown"); err == nil {
		t.Fatal("invalid migration target succeeded")
	}
	if run, err := r.UpTo(ctx, conditional.Name); err != nil || run.Batch != 1 || !reflect.DeepEqual(run.Executed, []string{first.Name}) || !reflect.DeepEqual(run.Skipped, []string{conditional.Name}) {
		t.Fatalf("target result=%+v err=%v", run, err)
	}
	if run, err := r.Latest(ctx); err != nil || run.Batch != 2 || !reflect.DeepEqual(run.Executed, []string{last.Name}) {
		t.Fatalf("latest result=%+v err=%v", run, err)
	}
	if run, err := r.Latest(ctx); err != nil || run.Batch != 2 || len(run.Executed) != 0 {
		t.Fatalf("repeat result=%+v err=%v", run, err)
	}
	if preview, err := r.Rollback(ctx, true); err != nil || preview.Batch != 2 || !reflect.DeepEqual(preview.RolledBack, []string{last.Name}) {
		t.Fatalf("preview=%+v err=%v", preview, err)
	}
	if got := queryCount(t, db, "SELECT count(*) FROM sqlite_schema WHERE name = 'last_task'"); got != 1 {
		t.Fatal("rollback preview removed schema")
	}
	if rollback, err := r.Rollback(ctx, false); err != nil || !reflect.DeepEqual(rollback.RolledBack, []string{last.Name}) {
		t.Fatalf("rollback=%+v err=%v", rollback, err)
	}
	if records, err := r.History(ctx); err != nil || len(records) != 1 || records[0].Name != first.Name || records[0].Batch != 1 {
		t.Fatalf("history=%+v err=%v", records, err)
	}
}

func TestFailedTasksKeepEarlierCommits(t *testing.T) {
	ctx := t.Context()
	db := openDB(t, filepath.Join(t.TempDir(), "failed.sqlite"))
	first, last := createTask("20260101_first", "first_task"), createTask("20260102_last", "last_task")
	failure := errors.New("task failed")
	lastUp, lastDown := last.Up, last.Down
	last.Up = func(ctx context.Context, conn Conn) error {
		if err := lastUp(ctx, conn); err != nil {
			return err
		}
		return failure
	}
	r := newRunner(t, db, Options{Migrations: []Migration{last, first}})
	if result, err := r.Latest(ctx); !errors.Is(err, failure) || !reflect.DeepEqual(result.Executed, []string{first.Name}) {
		t.Fatalf("failed up result=%+v err=%v", result, err)
	}
	if got := queryCount(t, db, "SELECT count(*) FROM sqlite_schema WHERE name = 'last_task'"); got != 0 {
		t.Fatal("failed up committed its DDL")
	}
	last.Up = lastUp
	last.Down = func(ctx context.Context, conn Conn) error {
		if err := lastDown(ctx, conn); err != nil {
			return err
		}
		return failure
	}
	r = newRunner(t, db, Options{Migrations: []Migration{last, first}, Seeds: []Seed{{Source: Source{Name: "default_seed", Checksum: "source-seed"}, Run: func(ctx context.Context, conn Conn) error {
		if _, err := conn.ExecContext(ctx, "INSERT INTO first_task VALUES (1)"); err != nil {
			return err
		}
		return failure
	}}}})
	if _, err := r.Latest(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Rollback(ctx, false); !errors.Is(err, failure) {
		t.Fatalf("rollback error=%v", err)
	}
	if got := queryCount(t, db, "SELECT count(*) FROM sqlite_schema WHERE name = 'last_task'"); got != 1 {
		t.Fatal("failed down committed its DDL")
	}
	if records, err := r.History(ctx); err != nil || len(records) != 2 || records[1].Name != last.Name {
		t.Fatalf("failed down history=%+v err=%v", records, err)
	}
	if _, err := r.Seed(ctx, SeedOptions{}); !errors.Is(err, failure) {
		t.Fatalf("seed err=%v", err)
	}
	if records, err := r.SeedHistory(ctx); err != nil || len(records) != 0 {
		t.Fatalf("failed seed history=%+v err=%v", records, err)
	}
	if got := queryCount(t, db, "SELECT count(*) FROM first_task"); got != 0 {
		t.Fatal("failed seed committed a row")
	}
}

func TestOriginalHistoryUpgradeAndSamples(t *testing.T) {
	ctx := t.Context()
	db := openDB(t, filepath.Join(t.TempDir(), "upgrade.sqlite"))
	sqlExec(t, db, `CREATE TABLE __nocobase_migrations (id integer PRIMARY KEY AUTOINCREMENT, name varchar(191) NOT NULL UNIQUE, batch integer NOT NULL, checksum varchar(128) NOT NULL, executed_at datetime NOT NULL, duration_ms integer)`)
	sqlExec(t, db, `INSERT INTO __nocobase_migrations VALUES (12, '20260101_legacy', 4, 'artifact', 1770000000123, 20)`)
	sqlExec(t, db, `CREATE TABLE __nocobase_seeds (id integer PRIMARY KEY AUTOINCREMENT, name varchar(191) NOT NULL UNIQUE, checksum varchar(128) NOT NULL, executed_at datetime NOT NULL, duration_ms integer)`)
	sqlExec(t, db, `INSERT INTO __nocobase_seeds VALUES (5, '20260101_default', 'legacy-seed', '2026-02-02T00:00:00Z', NULL)`)
	sqlExec(t, db, `CREATE TABLE __nocobase_migration_lock (id integer PRIMARY KEY, locked_by varchar(191) NOT NULL, locked_at datetime NOT NULL)`)
	sqlExec(t, db, `INSERT INTO __nocobase_migration_lock VALUES (1, 'exited-node-process', ?)`, time.Now().Add(-time.Minute).UnixMilli())
	next := createTask("20260102_next", "next_task")
	r := newRunner(t, db, Options{
		OnChecksumMismatch: Error,
		Migrations:         []Migration{next, {Source: Source{Name: "20260101_legacy", Checksum: "canonical", LegacyChecksum: "artifact"}, Irreversible: true, Up: statement("INVALID SQL")}},
		Seeds: []Seed{
			{Source: Source{Name: "20260101_default", Checksum: "canonical-seed", LegacyChecksum: "legacy-seed"}, Run: statement("INVALID SQL")},
			{Source: Source{Name: "20260102_sample", Checksum: "sample"}, Sample: true, Run: statement("INSERT INTO next_task VALUES (42)")},
		},
	})
	if lock, err := r.Lock(ctx, false); err != nil || lock == nil || !lock.Expired {
		t.Fatalf("legacy lock=%+v err=%v", lock, err)
	}
	if before, err := r.SeedHistory(ctx); err != nil || len(before) != 1 || before[0].Status != executed || before[0].PackageName != "app" || before[0].ExecutedAt != "2026-02-02T00:00:00Z" {
		t.Fatalf("legacy seed history=%+v err=%v", before, err)
	}
	if run, err := r.Latest(ctx); err != nil || run.Batch != 5 || !reflect.DeepEqual(run.Executed, []string{next.Name}) || len(run.Warnings) != 0 {
		t.Fatalf("upgrade result=%+v err=%v", run, err)
	}
	if history, err := r.History(ctx); err != nil || len(history) != 2 || history[0].ID != 12 || history[0].Checksum != "canonical" || history[0].ExecutedAt != int64(1770000000123) || history[0].Batch != 4 {
		t.Fatalf("upgraded history=%+v err=%v", history, err)
	}
	if seed, err := r.Seed(ctx, SeedOptions{}); err != nil || len(seed.Executed) != 0 || !reflect.DeepEqual(seed.SkippedSamples, []string{"20260102_sample"}) {
		t.Fatalf("seed result=%+v err=%v", seed, err)
	}
	if history, err := r.SeedHistory(ctx); err != nil || len(history) != 1 || history[0].Checksum != "canonical-seed" {
		t.Fatalf("disabled samples history=%+v err=%v", history, err)
	}
	sqlExec(t, db, `INSERT INTO __nocobase_seeds (id, package_name, name, checksum, executed_at, status) VALUES (77, 'app', '20260102_sample', 'legacy-skipped', 1, 'skipped')`)
	if seed, err := r.Seed(ctx, SeedOptions{SamplesOnly: true}); err != nil || !reflect.DeepEqual(seed.Executed, []string{"20260102_sample"}) {
		t.Fatalf("sample result=%+v err=%v", seed, err)
	}
	if history, err := r.SeedHistory(ctx); err != nil || len(history) != 2 || history[1].ID != 77 || history[1].Status != executed || history[1].Checksum != "sample" {
		t.Fatalf("sample history=%+v err=%v", history, err)
	}
	if got := queryCount(t, db, "SELECT count(*) FROM next_task WHERE value = 42"); got != 1 {
		t.Fatalf("sample applied %d times", got)
	}
}

func TestDivergedSourcesAndRepair(t *testing.T) {
	ctx := t.Context()
	db := openDB(t, filepath.Join(t.TempDir(), "drift.sqlite"))
	old := createTask("20260101_old", "old_task")
	middle := createTask("20260102_middle", "middle_task")
	newest := createTask("20260103_newest", "newest_task")
	r := newRunner(t, db, Options{Migrations: []Migration{middle, old}})
	if _, err := r.UpTo(ctx, old.Name); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Latest(ctx); err != nil {
		t.Fatal(err)
	}
	r = newRunner(t, db, Options{Migrations: []Migration{old}})
	if _, err := r.Latest(ctx); err == nil || !strings.Contains(err.Error(), "database is newer") {
		t.Fatalf("newer history error=%v", err)
	}
	r = newRunner(t, db, Options{Migrations: []Migration{middle, newest}, OnMissingSource: Error})
	if _, err := r.Latest(ctx); err == nil || !strings.Contains(err.Error(), "missing from migration sources") {
		t.Fatalf("strict missing source error=%v", err)
	}
	r = newRunner(t, db, Options{Migrations: []Migration{old, newest}})
	if _, err := r.Rollback(ctx, false); err == nil || !strings.Contains(err.Error(), "cannot roll back") {
		t.Fatalf("incomplete rollback error=%v", err)
	}
	middle.Checksum = "edited-source"
	r = newRunner(t, db, Options{Migrations: []Migration{middle, newest}, OnChecksumMismatch: Error})
	if _, err := r.Latest(ctx); err == nil || !strings.Contains(err.Error(), "checksum changed") {
		t.Fatalf("strict checksum error=%v", err)
	}
	if _, err := r.Rollback(ctx, true); err == nil || !strings.Contains(err.Error(), "checksum changed") {
		t.Fatalf("rollback target checksum error=%v", err)
	}
	preview, err := r.Repair(ctx, RepairOptions{DryRun: true})
	if err != nil || len(preview.Repaired) != 1 || preview.Repaired[0].Name != middle.Name {
		t.Fatalf("repair preview=%+v err=%v", preview, err)
	}
	if records, err := r.History(ctx); err != nil || len(records) != 2 || records[1].Checksum == middle.Checksum {
		t.Fatalf("dry repair changed history=%+v err=%v", records, err)
	}
	if repaired, err := r.Repair(ctx, RepairOptions{}); err != nil || !reflect.DeepEqual(repaired.Repaired, preview.Repaired) {
		t.Fatalf("repair=%+v err=%v", repaired, err)
	}
	if run, err := r.Latest(ctx); err != nil || len(run.Warnings) != 1 || run.Warnings[0].Kind != missingSource || !reflect.DeepEqual(run.Executed, []string{newest.Name}) {
		t.Fatalf("run after repair=%+v err=%v", run, err)
	}
	middle.Checksum = "edited-again"
	r = newRunner(t, db, Options{Migrations: []Migration{middle, newest}, OnChecksumMismatch: Error})
	if result, err := r.Rollback(ctx, false); err != nil || len(result.Warnings) != 2 || !reflect.DeepEqual(result.RolledBack, []string{newest.Name}) {
		t.Fatalf("rollback with older divergence=%+v err=%v", result, err)
	}
}

func TestConcurrentRunnersShareCommittedHistory(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "shared.sqlite")
	firstDB, secondDB := openDB(t, path), openDB(t, path)
	firstDB.SetMaxOpenConns(1)
	secondDB.SetMaxOpenConns(1)
	started, release := make(chan struct{}), make(chan struct{})
	var invocations atomic.Int32
	task := createTask("20260101_once", "one_task")
	up := task.Up
	task.Up = func(ctx context.Context, conn Conn) error {
		if invocations.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return up(ctx, conn)
	}
	first := newRunner(t, firstDB, Options{Migrations: []Migration{task}})
	impatient := newRunner(t, secondDB, Options{Migrations: []Migration{task}, LockTimeout: 60 * time.Millisecond})
	second := newRunner(t, secondDB, Options{Migrations: []Migration{task}})
	firstDone := make(chan error, 1)
	go func() { _, err := first.Latest(ctx); firstDone <- err }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if lock, err := second.Lock(ctx, false); err != nil || lock == nil || lock.Expired {
		t.Fatalf("active lock=%+v err=%v", lock, err)
	}
	if unlocked, err := second.Unlock(ctx, false, false); err != nil || unlocked.Released || unlocked.Reason != "active" {
		t.Fatalf("active unlock result=%+v err=%v", unlocked, err)
	}
	var busy *LockBusyError
	if _, err := impatient.Latest(ctx); !errors.As(err, &busy) {
		t.Fatalf("contention err=%v", err)
	}
	secondDone := make(chan error, 1)
	go func() {
		result, err := second.Latest(ctx)
		if err == nil && (len(result.Executed) != 0 || !reflect.DeepEqual(result.Skipped, []string{task.Name})) {
			err = errors.New("second runner did not skip the committed migration")
		}
		secondDone <- err
	}()
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	if err := <-secondDone; err != nil {
		t.Fatal(err)
	}
	if invocations.Load() != 1 {
		t.Fatalf("applied migration %d times", invocations.Load())
	}
	if lock, err := second.Lock(ctx, false); err != nil || lock != nil {
		t.Fatalf("released lock=%+v err=%v", lock, err)
	}
}

func TestRollbackReversesWholeBatchByID(t *testing.T) {
	ctx := t.Context()
	db := openDB(t, filepath.Join(t.TempDir(), "reverse.sqlite"))
	var sequence []string
	first, second := createTask("20260101_first", "first_task"), createTask("20260102_second", "second_task")
	for _, task := range []*Migration{&first, &second} {
		down := task.Down
		name := task.Name
		task.Down = func(ctx context.Context, conn Conn) error {
			sequence = append(sequence, name)
			return down(ctx, conn)
		}
	}
	r := newRunner(t, db, Options{Migrations: []Migration{second, first}})
	if run, err := r.Latest(ctx); err != nil || run.Batch != 1 || !reflect.DeepEqual(run.Executed, []string{first.Name, second.Name}) {
		t.Fatalf("run=%+v err=%v", run, err)
	}
	if _, err := r.Rollback(ctx, false); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(sequence, []string{second.Name, first.Name}) {
		t.Fatalf("rollback order=%v", sequence)
	}
}
