package tsdatabase

import (
	"os"
	"path/filepath"
	"testing"

	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/moe"
)

func TestPrintPostgresTasks(t *testing.T) {
	dsn := os.Getenv("STOCKPG_TEST_ADMIN_DSN")
	if dsn == "" {
		t.Skip("requires isolated PostgreSQL build server")
	}
	requirePackager(t)
	t.Setenv(postgresCaptureDSN, dsn)
	file := filepath.Join(t.TempDir(), "database.js")
	ctx := t.Context()
	if err := Package(ctx, "../../../../examples/app-plugin-template-print-example", file); err != nil {
		t.Fatal(err)
	}
	db := pluginPostgresFixture(t, dsn)
	t.Setenv("PATH", t.TempDir())
	t.Setenv(postgresCaptureDSN, "")
	opts, err := Load(file, db, moe.Compiler{})
	if err != nil {
		t.Fatal(err)
	}
	runner, err := migration.New(db, opts)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := runner.Latest(ctx); err != nil || len(result.Executed) != 1 {
		t.Fatalf("migrate: %+v, %v", result, err)
	}
	if result, err := runner.Seed(ctx, migration.SeedOptions{}); err != nil || len(result.Executed) != 2 {
		t.Fatalf("seed: %+v, %v", result, err)
	}
	count := func(query string, want int) {
		t.Helper()
		var got int
		if err := db.QueryRowContext(ctx, query).Scan(&got); err != nil || got != want {
			t.Fatalf("%s = %d, want %d (%v)", query, got, want, err)
		}
	}
	count(`SELECT count(*) FROM template_print_example_invoices WHERE customer_name='Hill Studio'`, 2)
	count(`SELECT count(*) FROM template_print_example_invoice_lines`, 4)
	if _, err := db.ExecContext(ctx, `DELETE FROM template_print_example_invoice_lines WHERE invoice_id='print-invoice-1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM __nocobase_seeds WHERE name LIKE '%template_print_example%'`); err != nil {
		t.Fatal(err)
	}
	if result, err := runner.Seed(ctx, migration.SeedOptions{}); err != nil || len(result.Executed) != 2 {
		t.Fatalf("replay seeds: %+v, %v", result, err)
	}
	count(`SELECT count(*) FROM template_print_example_invoice_lines WHERE invoice_id='print-invoice-1'`, 0)
	count(`SELECT count(*) FROM template_print_example_invoice_lines WHERE invoice_id='print-invoice-2'`, 2)
	if result, err := runner.Rollback(ctx, false); err != nil || len(result.RolledBack) != 1 {
		t.Fatalf("rollback: %+v, %v", result, err)
	}
	count(`SELECT count(*) FROM __nocobase_collection_metadata WHERE name LIKE 'templatePrintExample%'`, 0)
}
