package concurrency

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	_ "modernc.org/sqlite"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
)

func startService(t *testing.T, db *sql.DB, appName string, config any, options Options) *Service {
	t.Helper()
	s := New(db, appName, options)
	t.Cleanup(func() {
		if err := s.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if err := s.Boot(config); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	return s
}

func getLock(t *testing.T, service *Service, resource string, names ...string) Lock {
	t.Helper()
	manager, err := service.GetManager(t.Context(), names...)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := manager.CreateLock(resource)
	if err != nil {
		t.Fatal(err)
	}
	return lock
}

func take(t *testing.T, lock Lock) Lease {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	lease, err := lock.Lock(ctx)
	if err != nil || lease == nil {
		t.Fatalf("lock = %v, %v", lease, err)
	}
	return lease
}

func release(t *testing.T, lease Lease) {
	t.Helper()
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
}

func requireBusy(t *testing.T, lock Lock, timeout time.Duration) {
	t.Helper()
	if lease, err := lock.TryLock(t.Context(), timeout); lease != nil || err != nil {
		t.Fatalf("try lock = %v, %v, want busy", lease, err)
	}
}

func eventually(t *testing.T, predicate func() bool) {
	t.Helper()
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for !predicate() {
		select {
		case <-deadline.C:
			t.Fatal("condition did not become true")
		case <-ticker.C:
		}
	}
}

type acquisition struct {
	lease Lease
	err   error
}

func TestMutexQueueCancellationTimeoutAndHandoff(t *testing.T) {
	s := startService(t, nil, "app", nil, Options{})
	lock := getLock(t, s, "queue").(*managedLock)
	held := take(t, lock)
	queued := func(n int) {
		eventually(t, func() bool {
			lock.queue.mu.Lock()
			defer lock.queue.mu.Unlock()
			return lock.queue.waiting.Len() == n
		})
	}
	wait := func(ctx context.Context) <-chan acquisition {
		result := make(chan acquisition, 1)
		go func() {
			lease, err := lock.Lock(ctx)
			result <- acquisition{lease, err}
		}()
		return result
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceled := wait(ctx)
	queued(1)
	first := wait(t.Context())
	queued(2)
	second := wait(t.Context())
	queued(3)
	requireBusy(t, lock, 2*time.Millisecond)
	queued(3)
	cancel()
	if got := <-canceled; got.lease != nil || !errors.Is(got.err, ErrAbort) || !errors.Is(got.err, context.Canceled) {
		t.Fatalf("canceled waiter = %+v", got)
	}
	release(t, held)
	requireBusy(t, lock, 0)
	grant := func(result <-chan acquisition) Lease {
		t.Helper()
		select {
		case got := <-result:
			if got.err != nil || got.lease == nil {
				t.Fatalf("queued acquisition = %+v", got)
			}
			return got.lease
		case <-time.After(time.Second):
			t.Fatal("queued request never received its turn")
			return nil
		}
	}
	firstLease := grant(first)
	select {
	case got := <-second:
		t.Fatalf("second waiter bypassed first: %+v", got)
	default:
	}
	release(t, firstLease)
	release(t, grant(second))
	release(t, held)
}

func TestMutexExecutorAndShutdown(t *testing.T) {
	s := startService(t, nil, "app", nil, Options{})
	manager, err := s.GetManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	lock := getLock(t, s, "work")
	executor, err := manager.CreateSynchronous("work", LockOptions{TTL: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entered := make(chan struct{})
	finish, finishRunner := context.WithCancel(context.Background())
	defer finishRunner()
	businessErr := errors.New("business failure")
	result := make(chan error, 1)
	go func() {
		_, err := executor.Run(ctx, func() (any, error) {
			close(entered)
			<-finish.Done()
			return nil, businessErr
		})
		result <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("executor did not start")
	}
	cancel()
	busy, err := executor.TryRun(t.Context(), 4*time.Millisecond, func() (any, error) {
		t.Error("busy executor ran callback")
		return nil, nil
	})
	if err != nil || busy.Acquired {
		t.Fatalf("try run = %+v, %v", busy, err)
	}
	pending := make(chan error, 1)
	go func() { _, err := lock.Lock(t.Context()); pending <- err }()
	shutdownCtx, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	if err := s.Shutdown(shutdownCtx); err != nil {
		t.Fatal(err)
	}
	if err := <-pending; !errors.Is(err, ErrAbort) {
		t.Fatalf("pending waiter = %v", err)
	}
	select {
	case <-result:
		t.Fatal("shutdown finished an active runner")
	default:
	}
	if _, err := manager.CreateLock("new"); !errors.Is(err, ErrAbort) {
		t.Fatalf("create after shutdown = %v", err)
	}
	finishRunner()
	select {
	case err := <-result:
		if err != businessErr {
			t.Fatalf("runner result = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("the runner did not settle")
	}
}

func TestConfigurationValidationAndResourceIdentity(t *testing.T) {
	for _, cfg := range []map[string]any{
		{"memory": map[string]any{"adapter": "mutex"}},
		{"backends": nil},
		{"default": "memory"},
		{"default": "default", "backends": map[string]any{"default": map[string]any{"adapter": "mutex"}}},
		{"backends": map[string]any{"9name": map[string]any{"adapter": "mutex"}}},
		{"backends": map[string]any{"memory": map[string]any{"adapter": "mutex", "ttl": 2147483648}}},
		{"backends": map[string]any{"memory": map[string]any{"adapter": "mutex", "ttl": 1.5}}},
		{"backends": map[string]any{"memory": map[string]any{"adapter": "mutex", "connection": map[string]any{}}}},
	} {
		if err := ValidateConfig(cfg, "app"); !errors.Is(err, ErrConfiguration) {
			t.Errorf("invalid config %+v returned %v", cfg, err)
		}
	}
	encoded := EncodeResourceKey("空间\u2028<script>", "a:\"\\\n\x01")
	want := "nb-concurrency:v2:" + base64.RawURLEncoding.EncodeToString([]byte("[\"空间\u2028<script>\",\"a:\\\"\\\\\\n\\u0001\"]"))
	if encoded != want {
		t.Fatalf("resource encoding = %q, want %q", encoded, want)
	}
	if EncodeResourceKey("a:b", "c") == EncodeResourceKey("a", "b:c") {
		t.Fatal("different resource tuples share a key")
	}
}

func TestStartupSnapshotAndLiveDefaultSelection(t *testing.T) {
	backends := map[string]any{
		"left":      map[string]any{"adapter": "mutex", "namespace": "left"},
		"right":     map[string]any{"adapter": "mutex", "namespace": "right"},
		"duplicate": map[string]any{"adapter": "mutex", "namespace": "left"},
		"unused":    map[string]any{"adapter": "unknown"},
	}
	cfg := map[string]any{"default": "left", "backends": backends}
	s := startService(t, nil, "app", cfg, Options{})
	left := take(t, getLock(t, s, "resource"))
	defer release(t, left)
	backends["right"].(map[string]any)["namespace"] = "left"
	cfg["default"] = "right"
	if err := s.SelectDefault(cfg); err != nil {
		t.Fatal(err)
	}
	release(t, take(t, getLock(t, s, "resource")))
	requireBusy(t, getLock(t, s, "resource", "left"), 0)
	for _, name := range []string{"", "default", "missing", "duplicate", "unused"} {
		if _, err := s.GetManager(t.Context(), name); !errors.Is(err, ErrConfiguration) {
			t.Errorf("GetManager(%q) = %v", name, err)
		}
	}
	description, err := s.Describe()
	if err != nil || description.Default != "right" || description.Sharing != "local" || len(description.Selections) != 1 || description.Selections[0].Backend != "left" {
		t.Fatalf("describe = %+v, %v", description, err)
	}
}

type controlledInstance struct {
	manager *managedManager
	entered chan struct{}
	exit    chan struct{}
	closes  atomic.Int32
	failure error
}

func (i *controlledInstance) Manager() Manager { return i.manager }

func (i *controlledInstance) Start(context.Context) error {
	close(i.entered)
	<-i.exit
	return nil
}

func (i *controlledInstance) Shutdown(ctx context.Context) error {
	if i.closes.Add(1) == 1 {
		close(i.exit)
		return i.failure
	}
	return i.manager.Shutdown(ctx)
}

func TestShutdownInterruptsInitializationAndRetriesOnlyFailedInstance(t *testing.T) {
	s := New(nil, "app", Options{})
	cleanupFailure := errors.New("close failed")
	instance := &controlledInstance{
		manager: newManager(BackendConfig{}, nil), entered: make(chan struct{}), exit: make(chan struct{}), failure: cleanupFailure,
	}
	var creates atomic.Int32
	if err := s.RegisterImplementation("controlled", Implementation{
		Validate: func(BackendConfig) error { return nil },
		Create: func(BackendConfig) (Instance, error) {
			creates.Add(1)
			return instance, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{"backends": map[string]any{"lazy": map[string]any{"adapter": "controlled"}}}
	if err := s.Boot(cfg); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	lock := getLock(t, s, "owned")
	lease := take(t, lock)
	result := make(chan error, 1)
	go func() { _, err := s.GetManager(t.Context(), "lazy"); result <- err }()
	select {
	case <-instance.entered:
	case <-time.After(time.Second):
		t.Fatal("lazy initialization did not start")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); !errors.Is(err, ErrClose) || !errors.Is(err, cleanupFailure) {
		t.Fatalf("first shutdown = %v", err)
	}
	if err := <-result; !errors.Is(err, ErrAbort) {
		t.Fatalf("initialization = %v", err)
	}
	release(t, lease)
	if _, err := lock.TryLock(t.Context(), 0); !errors.Is(err, ErrAbort) {
		t.Fatalf("sibling instance after shutdown = %v", err)
	}
	if err := s.Shutdown(ctx); err != nil || creates.Load() != 1 || instance.closes.Load() != 2 {
		t.Fatalf("retry shutdown = %v; creates = %d; closes = %d", err, creates.Load(), instance.closes.Load())
	}
}

func TestSQLiteLeaseCompetitionRenewalAndStaleOwner(t *testing.T) {
	path := "file:" + filepath.Join(t.TempDir(), "leases.sqlite") + "?_pragma=busy_timeout(2000)"
	open := func() *sql.DB {
		t.Helper()
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	testDatabaseLeaseCompetition(t, open(), open(), "sqlite")
}

func TestPostgreSQLLeaseCompetitionRenewalAndStaleOwner(t *testing.T) {
	open := openPostgresLeaseSchema(t)
	testDatabaseLeaseCompetition(t, open(), open(), "postgres")
}

func TestPostgreSQLLocksUsePreparedSchema(t *testing.T) {
	db := openPostgresLeaseSchema(t)()
	ctx := t.Context()
	cfg := map[string]any{"default": "shared", "backends": map[string]any{
		"shared": map[string]any{"adapter": "postgres"},
	}}
	s := New(db, "app", Options{SkipSchemaInstall: true})
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	if err := s.Boot(cfg); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err == nil {
		t.Fatal("database lock startup accepted a missing lease table")
	}
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT to_regclass('__nocobase_concurrency_leases') IS NOT NULL`).Scan(&exists); err != nil || exists {
		t.Fatalf("lease table exists after startup: %t, %v", exists, err)
	}
	_ = startService(t, db, "app", cfg, Options{})
	_ = startService(t, db, "app", cfg, Options{SkipSchemaInstall: true})
}

func openPostgresLeaseSchema(t *testing.T) func() *sql.DB {
	t.Helper()
	dsn := os.Getenv("NOCOBASE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set NOCOBASE_TEST_POSTGRES_DSN to run the PostgreSQL integration test")
	}
	opts, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	schema := "nb_leases_" + uuid.NewString()
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(), "DROP SCHEMA "+quoted+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	return func() *sql.DB {
		t.Helper()
		manager, err := database.NewManager(config.Database{Connections: map[string]map[string]any{"main": {
			"dialect": "postgres", "host": opts.Host, "port": int(opts.Port), "username": opts.User,
			"password": opts.Password, "database": opts.Database, "ssl": opts.TLSConfig != nil, "schema": schema,
		}}}, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = manager.Close() })
		db, err := manager.Open(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
}

func TestOracleLeaseCompetitionRenewalAndStaleOwner(t *testing.T) {
	root := os.Getenv("NOCOBASE_SCHEDULER_ORACLE_ROOT")
	if root == "" {
		t.Skip("set NOCOBASE_SCHEDULER_ORACLE_ROOT to run against an Oracle scratch schema")
	}
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	open := func() *sql.DB {
		manager, err := database.NewManager(cfg.Database, t.TempDir())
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
	testDatabaseLeaseCompetition(t, open(), open(), "oracle")
}

func testDatabaseLeaseCompetition(t *testing.T, leftDB, rightDB *sql.DB, adapter string) {
	t.Helper()
	cfg := map[string]any{"default": "shared", "backends": map[string]any{
		"shared": map[string]any{"adapter": adapter, "ttl": 300},
	}}
	left := startService(t, leftDB, "app", cfg, Options{})
	right := startService(t, rightDB, "app", cfg, Options{})
	other := startService(t, rightDB, "other", cfg, Options{})
	a, b := getLock(t, left, "resource"), getLock(t, right, "resource")
	begin := make(chan struct{})
	results := make(chan acquisition, 2)
	for _, lock := range []Lock{a, b} {
		go func() {
			<-begin
			lease, err := lock.TryLock(t.Context(), 0)
			results <- acquisition{lease, err}
		}()
	}
	close(begin)
	first, second := <-results, <-results
	if first.err != nil || second.err != nil || (first.lease != nil) == (second.lease != nil) {
		t.Fatalf("simultaneous attempts = %+v and %+v, want one owner", first, second)
	}
	if first.lease != nil {
		release(t, first.lease)
	} else {
		release(t, second.lease)
	}
	original := take(t, a)
	requireBusy(t, b, 6*time.Millisecond)
	release(t, take(t, getLock(t, other, "resource")))

	resource := EncodeResourceKey("app", "resource")
	var key any = resource
	if adapter == "oracle" {
		digest := sha256.Sum256([]byte(resource))
		key = digest[:]
	}
	var owner string
	var expiry int64
	if err := rightDB.QueryRow(`SELECT "owner", "expires_at" FROM `+leaseTable+` WHERE "resource" = ?`, key).Scan(&owner, &expiry); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		var renewed int64
		err := rightDB.QueryRow(`SELECT "expires_at" FROM `+leaseTable+` WHERE "resource" = ? AND "owner" = ?`, key, owner).Scan(&renewed)
		if err != nil {
			t.Fatal(err)
		}
		return renewed > expiry
	})
	if _, err := rightDB.Exec(`UPDATE `+leaseTable+` SET "expires_at" = 0 WHERE "resource" = ?`, key); err != nil {
		t.Fatal(err)
	}
	replacement := take(t, b)
	release(t, original)
	requireBusy(t, a, 0)
	release(t, replacement)
	take(t, a)
	if err := left.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	release(t, take(t, b))
}

func TestSQLiteReleaseRetryAndExecutorBusinessError(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "leases.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := map[string]any{"default": "shared", "backends": map[string]any{"shared": map[string]any{"adapter": "sqlite"}}}
	var automaticFailures atomic.Int32
	s := startService(t, db, "app", cfg, Options{Report: func(event Event) {
		if event.Phase == "release" && errors.Is(event.Cause, ErrRelease) {
			automaticFailures.Add(1)
			panic("broken reporter")
		}
	}})
	a := getLock(t, s, "manual")
	b := getLock(t, s, "automatic")
	lease := take(t, a)
	if _, err := db.Exec(`CREATE TRIGGER block_release BEFORE DELETE ON __nocobase_concurrency_leases
		BEGIN SELECT RAISE(ABORT, 'blocked'); END`); err != nil {
		t.Fatal(err)
	}
	if err := lease.Release(); !errors.Is(err, ErrRelease) {
		t.Fatalf("first release = %v", err)
	}
	requireBusy(t, a, 0)
	businessErr := errors.New("business failure")
	value, err := NewSynchronousExecutor(b, s.options.Report).Run(t.Context(), func() (any, error) {
		return "partial", businessErr
	})
	if err != businessErr || value != "partial" || automaticFailures.Load() != 1 {
		t.Fatalf("executor = %v, %v; diagnostics = %d", value, err, automaticFailures.Load())
	}
	if _, err := db.Exec(`DROP TRIGGER block_release`); err != nil {
		t.Fatal(err)
	}
	release(t, lease)
	release(t, take(t, a))
	if err := s.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := db.QueryRow(`SELECT count(*) FROM __nocobase_concurrency_leases`).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("shutdown retained %d SQLite lease rows: %v", remaining, err)
	}
}
