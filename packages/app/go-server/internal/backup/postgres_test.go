package backup

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/stockpg"
)

func postgresTestAdmin(t *testing.T) (Connection, *sql.DB) {
	t.Helper()
	socket := os.Getenv("NB_BACKUP_TEST_PG_SOCKET")
	if socket == "" {
		t.Skip("set NB_BACKUP_TEST_PG_SOCKET to a disposable local PostgreSQL socket directory")
	}
	if !filepath.IsAbs(socket) {
		t.Fatal("expected an absolute local socket directory")
	}
	c := Connection{Dialect: "postgres", Host: socket, Database: "postgres", Username: "nbparity"}
	admin, err := postgresDB(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	return c, admin
}

func createPostgresTestDatabase(t *testing.T, admin *sql.DB, template string) string {
	t.Helper()
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	name := "nb_backup_test_" + hex.EncodeToString(suffix[:])
	if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+quote(name)+" TEMPLATE "+quote(template)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(cleanup, "DROP DATABASE "+quote(name)+" WITH (FORCE)"); err != nil {
			t.Error(err)
		}
	})
	return name
}

func TestPostgresBackupScope(t *testing.T) {
	c, admin := postgresTestAdmin(t)
	c.Database = createPostgresTestDatabase(t, admin, "nocobase_reference")
	c.Name, c.Schema, c.MigrationSchema = "tenant", "tenant_a", "tenant_a"
	ctx := t.Context()
	db, err := postgresDB(c)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.ExecContext(ctx, `CREATE SCHEMA tenant_a; CREATE SCHEMA tenant_b;
 CREATE TABLE tenant_a.items (value TEXT); INSERT INTO tenant_a.items VALUES ('saved');
 CREATE TABLE tenant_b.items (value TEXT); INSERT INTO tenant_b.items VALUES ('neighbor');
 CREATE TABLE tenant_a.root (key INTEGER) PARTITION BY RANGE (key);
 CREATE TABLE tenant_b.bound PARTITION OF tenant_a.root FOR VALUES FROM (1) TO (20)`); err != nil {
		t.Fatal(err)
	}
	info, err := probe(ctx, c)
	if err != nil || info.Schema != "tenant_a" || info.MajorVersion < 15 {
		t.Fatalf("unexpected server info %+v, %v", info, err)
	}
	if _, err = postgresClear(ctx, db, c.Schema); err == nil {
		t.Fatal("cleanup accepted a cross-schema partition")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, `LOCK TABLE tenant_a.items IN ACCESS SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	expectBackupError(t, postgresIdle(ctx, c), "RESTORE_APP_RUNNING")
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, `DROP TABLE tenant_b.bound; DROP TABLE tenant_a.root`); err != nil {
		t.Fatal(err)
	}
	plan, err := postgresClear(ctx, db, c.Schema)
	if err != nil || !strings.Contains(plan, `"tenant_a"."items" RESTRICT`) || strings.Contains(plan, `"tenant_b"`) {
		t.Fatalf("unsafe schema cleanup %q, %v", plan, err)
	}
	for _, tool := range []string{"pg_dump", "pg_restore", "psql"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Logf("scoped probe, cleanup plan and idle guard verified; %s unavailable for native archive round trip", tool)
			return
		}
	}
	target := Target{AppName: "backup-pg-test", AppVersion: "1.0.0", Connections: []Connection{c}, WithStoppedApp: func(ctx context.Context, operation func() error) error {
		return guardStopped(ctx, t.TempDir(), nil, []Connection{c}, operation)
	}}
	file := filepath.Join(t.TempDir(), "tenant.tar.gz")
	if _, err = Create(ctx, target, CreateOptions{Output: file}); err != nil {
		t.Fatalf("create: %v (%v)", err, err)
	}
	if _, err = db.ExecContext(ctx, `UPDATE tenant_a.items SET value='changed'; CREATE TABLE tenant_a.later (name TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err = Restore(ctx, file, target, RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	var value, neighbor string
	var later bool
	if err = db.QueryRowContext(ctx, `SELECT (SELECT value FROM tenant_a.items),(SELECT value FROM tenant_b.items),to_regclass('tenant_a.later') IS NOT NULL`).Scan(&value, &neighbor, &later); err != nil {
		t.Fatal(err)
	}
	if value != "saved" || neighbor != "neighbor" || later {
		t.Fatalf("wrong restored state: %q %q %t", value, neighbor, later)
	}

	c.Schema, c.MigrationSchema = "", "public"
	c.MigrationCatalog = migrationCatalog(stockpg.MigrationCatalog)
	target.Connections[0] = c
	file = filepath.Join(t.TempDir(), "database.tar.gz")
	if _, err = Create(ctx, target, CreateOptions{Output: file}); err != nil {
		t.Fatalf("create full database archive: %v", err)
	}
	if _, err = db.ExecContext(ctx, `CREATE SCHEMA later; UPDATE tenant_a.items SET value='changed again'`); err != nil {
		t.Fatal(err)
	}
	_, err = Restore(ctx, file, target, RestoreOptions{})
	expectBackupError(t, err, "RESTORE_APP_RUNNING")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(ctx, file, target, RestoreOptions{}); err != nil {
		t.Fatalf("restore full database: %v", err)
	}
	fresh, err := postgresDB(c)
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if err = fresh.QueryRowContext(ctx, `SELECT (SELECT value FROM tenant_a.items), EXISTS(SELECT FROM pg_namespace WHERE nspname='later')`).Scan(&value, &later); err != nil {
		t.Fatal(err)
	}
	if value != "saved" || later {
		t.Fatalf("wrong database state after restore: %q, extra schema present %t", value, later)
	}
}
