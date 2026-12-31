package stockdb

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"nocobase.local/server/internal/migration"
)

func openTestDB(t *testing.T, name string) *sql.DB {
	t.Helper()
	dsn := url.URL{Scheme: "file", Path: name, RawQuery: "_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestInstallStockBaseline(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t, filepath.Join(t.TempDir(), "stock.sqlite"))
	if installed, err := Install(ctx, db); !installed || err != nil {
		t.Fatalf("Install = %v, %v", installed, err)
	}
	data, err := baseline()
	if err != nil {
		t.Fatal(err)
	}
	runner, err := migration.New(db, migration.Options{})
	if err != nil {
		t.Fatal(err)
	}
	history, err := runner.History(ctx)
	if err != nil || len(history) != len(data.Migrations) {
		t.Fatalf("migration history length = %d, err = %v", len(history), err)
	}
	for i, row := range history {
		want := data.Migrations[i]
		if row.ID != want.ID || row.Name != want.Name || row.PackageName != want.Package || row.Batch != want.Batch || row.Checksum != want.Checksum || row.ExecutedAt == "" {
			t.Fatalf("incorrect installed history at row %d", i)
		}
	}
	for _, table := range []string{
		"__nocobase_seeds", "__nocobase_collection_metadata_cache_8f1e6afc", "user", "account",
		"config_entries", "config_nodes", "ag_model_prices", "authorization_permission_sets",
		"authorization_permission_set_assignments", "schedule_definitions", "schedule_occurrences",
	} {
		var count int
		if err := db.QueryRow(`SELECT count(*) FROM "` + table + `"`).Scan(&count); err != nil || count != 0 {
			t.Fatalf("%s contains %d rows, err = %v", table, count, err)
		}
	}
	if _, err := db.Exec(`UPDATE config_meta SET revision = 7 WHERE id = 'store'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE application_data (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if installed, err := Install(ctx, db); installed || err != nil {
		t.Fatalf("repeat Install = %v, %v", installed, err)
	}
	var revision int
	if err := db.QueryRow(`SELECT revision FROM config_meta WHERE id = 'store'`).Scan(&revision); err != nil || revision != 7 {
		t.Fatalf("existing config store revision = %d, err = %v", revision, err)
	}
	if _, err := db.Exec(`DELETE FROM __nocobase_migrations WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if installed, err := Install(ctx, db); installed || err == nil || !strings.Contains(err.Error(), "missing migration") {
		t.Fatalf("Install with incomplete migration history = %v, %v", installed, err)
	}
}

func TestInstallRejectsPartialSchema(t *testing.T) {
	db := openTestDB(t, filepath.Join(t.TempDir(), "partial.sqlite"))
	if _, err := db.Exec(`CREATE TABLE user (id TEXT PRIMARY KEY); INSERT INTO user VALUES ('existing')`); err != nil {
		t.Fatal(err)
	}
	if installed, err := Install(context.Background(), db); installed || err == nil || !strings.Contains(err.Error(), "missing table") {
		t.Fatalf("Install on partial schema = %v, %v", installed, err)
	}
	var id string
	if err := db.QueryRow(`SELECT id FROM user`).Scan(&id); err != nil || id != "existing" {
		t.Fatalf("partial database original data = %q, err = %v", id, err)
	}
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE type = 'table'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("partial database table count = %d, err = %v", count, err)
	}
}

func TestInstallRollsBackOnSQLiteFull(t *testing.T) {
	ctx := context.Background()
	name := filepath.Join(t.TempDir(), "full.sqlite")
	db := openTestDB(t, name)
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA max_page_count = 8`); err != nil {
		t.Fatal(err)
	}
	installed, err := Install(ctx, db)
	var sqliteErr *sqlite.Error
	if installed || !errors.As(err, &sqliteErr) || sqliteErr.Code() != sqlite3.SQLITE_FULL {
		t.Fatalf("Install with a full database = %v, %v", installed, err)
	}
	unrestricted := openTestDB(t, name)
	if installed, err := Install(ctx, unrestricted); !installed || err != nil {
		t.Fatalf("retry after failed transaction = %v, %v", installed, err)
	}
}

func TestConcurrentInstall(t *testing.T) {
	name := filepath.Join(t.TempDir(), "concurrent.sqlite")
	databases := []*sql.DB{openTestDB(t, name), openTestDB(t, name)}
	start := make(chan struct{})
	var wg sync.WaitGroup
	installed := make([]bool, len(databases))
	for i, db := range databases {
		wg.Go(func() {
			<-start
			var err error
			installed[i], err = Install(context.Background(), db)
			if err != nil {
				t.Errorf("Install = %v, %v", installed[i], err)
			}
		})
	}
	close(start)
	wg.Wait()
	if installed[0] == installed[1] {
		t.Fatalf("exactly one caller must install, got %v", installed)
	}
}
