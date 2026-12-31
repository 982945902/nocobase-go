package stockoracle

import (
	"context"
	"database/sql"
	"net"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/stockdb/snapshot"
)

// In a private Oracle Free 23 PDB, create a disposable account and grant
// CREATE SESSION, CREATE TABLE, CREATE SEQUENCE, CREATE TRIGGER, CREATE VIEW,
// and EXECUTE on SYS.DBMS_LOCK. Give it quota on USERS. Run with
// STOCKORACLE_TEST_DSN_FILE pointing to a mode-0600 file containing a loopback
// oracle://user:password@127.0.0.1:port/FREEPDB1 DSN. Recreate the account for
// each run. The test leaves the Organization profile installed for inspection.
func TestInstall(t *testing.T) {
	path := os.Getenv("STOCKORACLE_TEST_DSN_FILE")
	if path == "" {
		t.Skip("set STOCKORACLE_TEST_DSN_FILE for a disposable empty Oracle application account")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	dsn, err := url.Parse(strings.TrimSpace(string(raw)))
	if err != nil || dsn.Scheme != "oracle" || dsn.User == nil || dsn.User.Username() == "" || dsn.Port() == "" || dsn.Path == "" || dsn.RawQuery != "" {
		t.Fatal("invalid private Oracle fixture DSN")
	}
	if ip := net.ParseIP(dsn.Hostname()); !ip.IsLoopback() {
		t.Fatal("Oracle fixture must use a loopback listener")
	}
	db, err := sql.Open("oracle", dsn.String())
	if err != nil {
		t.Fatal("open private Oracle fixture")
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	var objects int
	var maintained string
	if err := db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM user_objects), oracle_maintained FROM user_users`).Scan(&objects, &maintained); err != nil {
		t.Fatal(err)
	}
	if objects != 0 || maintained != "N" {
		t.Fatal("fixture must be a fresh Oracle application user")
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE "stockoracle_test_unrelated" ("id" NUMBER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	installed, installErr := Install(ctx, db)
	if _, err := db.ExecContext(ctx, `DROP TABLE "stockoracle_test_unrelated" PURGE`); err != nil {
		t.Fatal(err)
	}
	if installed || installErr == nil || !strings.Contains(installErr.Error(), "non-empty") {
		t.Fatalf("install in unrelated schema = (%v, %v)", installed, installErr)
	}

	data, err := baseline()
	if err != nil {
		t.Fatal(err)
	}
	if !t.Run("default", func(t *testing.T) {
		checkInstallProfile(t, ctx, db, snapshot.Profile{}, data)
	}) {
		return
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cleanupErr := cleanSchema(ctx, conn, data.Schema)
	conn.Close()
	if cleanupErr != nil {
		t.Fatal(cleanupErr)
	}
	t.Run("organization", func(t *testing.T) {
		checkInstallProfile(t, ctx, db, snapshot.Profile{Organization: true}, data)
	})
}

func checkInstallProfile(t *testing.T, ctx context.Context, db *sql.DB, profile snapshot.Profile, data baselineData) {
	t.Helper()
	data.Snapshot = profile.Select(data.Snapshot)
	type result struct {
		installed bool
		err       error
	}
	results := make(chan result, 2)
	for range cap(results) {
		go func() {
			installed, err := InstallProfile(ctx, db, profile)
			results <- result{installed, err}
		}()
	}
	installs := 0
	for range cap(results) {
		result := <-results
		if result.err != nil {
			t.Error(result.err)
		}
		if result.installed {
			installs++
		}
	}
	if installs != 1 || t.Failed() {
		t.Fatalf("concurrent fresh installs = %d, want 1", installs)
	}

	for _, check := range []struct {
		query string
		want  int
	}{
		{`SELECT COUNT(*) FROM "__nocobase_migrations"`, len(data.Migrations)},
		{`SELECT COUNT(*) FROM "__nocobase_collection_metadata"`, len(data.Collections)},
		{`SELECT "revision" FROM "config_meta" WHERE "id" = 'store'`, int(data.ConfigRevision)},
		{`SELECT COUNT(*) FROM "__nocobase_seeds"`, 0},
		{`SELECT COUNT(*) FROM "user"`, 0},
	} {
		var got int
		if err := db.QueryRowContext(ctx, check.query).Scan(&got); err != nil || got != check.want {
			t.Fatalf("%s = (%d, %v), want %d", check.query, got, err, check.want)
		}
	}
	for _, migration := range data.Migrations {
		got := migration
		err := db.QueryRowContext(ctx, `SELECT "id", "package_name", "batch", "checksum" FROM "__nocobase_migrations" WHERE "name" = :1`, migration.Name).
			Scan(&got.ID, &got.Package, &got.Batch, &got.Checksum)
		if err != nil || got != migration {
			t.Fatalf("Oracle migration %q changed during installation: %v, %v", migration.Name, got, err)
		}
	}
	for _, collection := range data.Collections {
		var document string
		var revision int64
		if err := db.QueryRowContext(ctx, `SELECT "document", "revision" FROM "__nocobase_collection_metadata" WHERE "name" = :1`, collection.Name).Scan(&document, &revision); err != nil {
			t.Fatal(err)
		}
		if revision != collection.Revision || document != collection.Document {
			t.Fatalf("Oracle collection %q changed during installation", collection.Name)
		}
	}
	if installed, err := InstallProfile(ctx, db, profile); err != nil || installed {
		t.Fatalf("stock reinstall = (%v, %v), want (false, nil)", installed, err)
	}
	var nextID int64
	if _, err := db.ExecContext(ctx, `INSERT INTO "__nocobase_migrations" ("package_name", "name", "batch", "checksum", "executed_at")
		VALUES ('fixture', 'stockoracle_test_next_id', 2, 'fixture', CURRENT_TIMESTAMP) RETURNING "id" INTO :1`, sql.Out{Dest: &nextID}); err != nil {
		t.Fatalf("stock Oracle migration autoincrement: %v", err)
	}
	if lastID := data.Migrations[len(data.Migrations)-1].ID; nextID != lastID+1 {
		t.Fatalf("stock Oracle migration next ID = %d, want %d", nextID, lastID+1)
	}
}
