package stockmssql

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	_ "github.com/microsoft/go-mssqldb"
	"github.com/microsoft/go-mssqldb/msdsn"

	"nocobase.local/server/internal/stockdb/snapshot"
)

func TestInstallRequiresGeneratedBaseline(t *testing.T) {
	if _, err := fs.Stat(assets, "assets/baseline.json"); !errors.Is(err, fs.ErrNotExist) {
		t.Skip("generated baseline is available")
	}
	installed, err := Install(context.Background(), nil)
	if installed || err == nil || !strings.Contains(err.Error(), "requires generation") {
		t.Fatalf("install without reference baseline = %v, %v", installed, err)
	}
}

// Set STOCKMSSQL_TEST_REFERENCE_DSN_FILE to a disposable database after the
// official Default db apply --no-collections, STOCKMSSQL_TEST_REFERENCE_MANIFEST
// to the deployment's dist/package.json, and STOCKMSSQL_TEST_ADMIN_DSN_FILE to
// a URL DSN with permission to create and drop fixture databases. Both
// connections must default to dbo and target private fixtures.
func TestSQLServerFixture(t *testing.T) {
	referenceFile := os.Getenv("STOCKMSSQL_TEST_REFERENCE_DSN_FILE")
	adminFile := os.Getenv("STOCKMSSQL_TEST_ADMIN_DSN_FILE")
	manifestFile := os.Getenv("STOCKMSSQL_TEST_REFERENCE_MANIFEST")
	if referenceFile == "" || adminFile == "" || manifestFile == "" {
		t.Skip("set STOCKMSSQL_TEST_REFERENCE_DSN_FILE, STOCKMSSQL_TEST_ADMIN_DSN_FILE and STOCKMSSQL_TEST_REFERENCE_MANIFEST for private SQL Server fixtures")
	}
	manifest, err := os.ReadFile(manifestFile)
	if err != nil {
		t.Fatal(err)
	}
	var app struct{ Name, Version string }
	if err := json.Unmarshal(manifest, &app); err != nil || app.Name != "@nocobase/app-template-default" || app.Version == "" {
		t.Fatal("invalid Default template fixture manifest")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	referenceDSN := readFixtureDSN(t, referenceFile)
	adminDSN := readFixtureDSN(t, adminFile)
	adminURL, err := url.Parse(adminDSN)
	if err != nil || adminURL.Scheme != "sqlserver" {
		t.Fatal("fixture admin DSN must be a sqlserver URL")
	}
	reference := openFixture(t, referenceDSN)
	// An unembedded fixture only drives the real reference/replay test. Once
	// generated, the checked-in baseline must also match the official database.
	_, assetErr := fs.Stat(assets, "assets/baseline.json")
	hasBaseline := !errors.Is(assetErr, fs.ErrNotExist)
	var embedded snapshot.Snapshot
	if hasBaseline {
		embedded, err = baseline()
		if err != nil {
			t.Fatal(err)
		}
	}
	want := extractFixture(t, ctx, reference, app.Version)
	if hasBaseline {
		assertSnapshot(t, embedded, want)
	}

	admin := openFixture(t, adminDSN)
	database := "nocobase_stock_" + rand.Text()
	execFixture(t, ctx, admin, "CREATE DATABASE ["+database+"]")
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		execFixture(t, cleanup, admin, "DROP DATABASE ["+database+"]")
	})
	q := adminURL.Query()
	q.Set("database", database)
	adminURL.RawQuery = q.Encode()
	db := openFixture(t, adminURL.String())

	t.Run("reject unrelated objects", func(t *testing.T) {
		execFixture(t, ctx, db, `CREATE TABLE [dbo].[unrelated] ([id] int NOT NULL)`)
		installed, err := installBaseline(ctx, db, want)
		if installed || err == nil || !strings.Contains(err.Error(), "does not contain the stock baseline") {
			t.Fatalf("install on nonempty fixture = %v, %v", installed, err)
		}
		assertFixtureCount(t, ctx, db, `SELECT COUNT(*) FROM sys.tables WHERE schema_id = SCHEMA_ID(N'dbo')`, 1)
		execFixture(t, ctx, db, `DROP TABLE [dbo].[unrelated]`)
	})
	t.Run("roll back partially executed DDL", func(t *testing.T) {
		bad := want
		bad.Schema = append(append([]snapshot.Object(nil), want.Schema...), want.Schema[0])
		installed, err := installBaseline(ctx, db, bad)
		if installed || err == nil || !strings.Contains(err.Error(), "create table") {
			t.Fatalf("install on duplicate DDL = %v, %v", installed, err)
		}
		assertFixtureCount(t, ctx, db, `SELECT COUNT(*) FROM sys.tables WHERE schema_id = SCHEMA_ID(N'dbo')`, 0)
	})
	t.Run("serialize install and compare to official reference", func(t *testing.T) {
		install := func() (bool, error) { return installBaseline(ctx, db, want) }
		if hasBaseline {
			install = func() (bool, error) { return Install(ctx, db) }
		}
		type result struct {
			installed bool
			err       error
		}
		results := make(chan result, 2)
		for range 2 {
			go func() {
				installed, err := install()
				results <- result{installed, err}
			}()
		}
		first, second := <-results, <-results
		if first.err != nil || second.err != nil || first.installed == second.installed {
			t.Fatalf("concurrent installers = %+v, %+v", first, second)
		}
		assertSnapshot(t, extractFixture(t, ctx, db, app.Version), want)
		assertFixtureCount(t, ctx, db, `SELECT COUNT(*) FROM [dbo].[__nocobase_migration_lock]`, 0)
	})
	t.Run("advance identity and detect ledger drift", func(t *testing.T) {
		var id int64
		err := db.QueryRowContext(ctx, `INSERT INTO [dbo].[__nocobase_migrations]
([package_name], [name], [batch], [checksum], [executed_at]) OUTPUT INSERTED.[id]
VALUES (N'fixture', N'fixture-next', 2, REPLICATE(N'a', 64), SYSUTCDATETIME())`).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		if last := want.Migrations[len(want.Migrations)-1].ID; id != last+1 {
			t.Fatalf("next migration identity = %d, want %d", id, last+1)
		}
		if _, err := db.ExecContext(ctx, `UPDATE [dbo].[__nocobase_migrations] SET [checksum] = REPLICATE(N'z', 64) WHERE [id] = @p1`, want.Migrations[0].ID); err != nil {
			t.Fatal(err)
		}
		installed, err := installBaseline(ctx, db, want)
		if installed || err == nil || !strings.Contains(err.Error(), "different package or checksum") {
			t.Fatalf("install on checksum drift = %v, %v", installed, err)
		}
	})
}

func readFixtureDSN(t *testing.T, path string) string {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	dsn := strings.TrimSpace(string(contents))
	config, err := msdsn.Parse(dsn)
	if err != nil || config.Database == "" {
		t.Fatal("invalid SQL Server fixture DSN or missing explicit database")
	}
	return dsn
}

func openFixture(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlserver", dsn)
	if err != nil {
		t.Fatal("invalid SQL Server fixture connection settings")
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func extractFixture(t *testing.T, ctx context.Context, db *sql.DB, version string) snapshot.Snapshot {
	t.Helper()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		t.Fatal("failed to begin private SQL Server fixture inspection")
	}
	defer tx.Rollback()
	data, err := ExtractReference(ctx, tx, version)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func assertSnapshot(t *testing.T, actual, want snapshot.Snapshot) {
	t.Helper()
	if actual.Version != want.Version || actual.AppVersion != want.AppVersion || actual.ConfigRevision != want.ConfigRevision {
		t.Fatal("snapshot header differs from official reference")
	}
	compareFixtureRows(t, "schema object", actual.Schema, want.Schema)
	compareFixtureRows(t, "migration", actual.Migrations, want.Migrations)
	compareFixtureRows(t, "collection", actual.Collections, want.Collections)
}

func compareFixtureRows[T comparable](t *testing.T, kind string, actual, want []T) {
	t.Helper()
	if len(actual) != len(want) {
		t.Fatalf("got %d %ss, want %d", len(actual), kind, len(want))
	}
	for i, row := range actual {
		if row != want[i] {
			t.Fatalf("%s %d differs from official reference: %+v != %+v", kind, i, row, want[i])
		}
	}
}

func assertFixtureCount(t *testing.T, ctx context.Context, db *sql.DB, query string, want int) {
	t.Helper()
	var count int
	if err := db.QueryRowContext(ctx, query).Scan(&count); err != nil || count != want {
		t.Fatalf("count = %d, want %d (%v)", count, want, err)
	}
}

func execFixture(t *testing.T, ctx context.Context, db *sql.DB, query string) {
	t.Helper()
	if _, err := db.ExecContext(ctx, query); err != nil {
		t.Fatal(err)
	}
}
