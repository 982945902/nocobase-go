package tsdatabase_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/stockpg"
	"nocobase.local/server/internal/tsdatabase"
)

func TestSalesPostgresTasks(t *testing.T) {
	dsn := os.Getenv("STOCKPG_TEST_ADMIN_DSN")
	if dsn == "" {
		t.Skip("requires isolated PostgreSQL build server")
	}
	tsdatabase.RequirePackager(t)
	t.Setenv(tsdatabase.PostgresCaptureDSN, dsn)
	file := filepath.Join(t.TempDir(), "database.js")
	if err := tsdatabase.Package(t.Context(), "../../../../examples/app-plugin-authorization-example", file); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	t.Setenv(tsdatabase.PostgresCaptureDSN, "")

	for _, scenario := range []string{"full", "without optional rules", "existing member"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			db := salesPostgresFixture(t, dsn)
			run := func(query string) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query); err != nil {
					t.Fatal(err)
				}
			}
			count := func(query string, expected int) {
				t.Helper()
				var count int
				if err := db.QueryRowContext(ctx, query).Scan(&count); err != nil || count != expected {
					t.Fatalf("%s = %d, want %d (%v)", query, count, expected, err)
				}
			}
			if scenario == "without optional rules" {
				run(`DROP TABLE authorization_sharing_rule_assignments, authorization_sharing_rules, authorization_restriction_rule_assignments, authorization_restriction_rules, authorization_default_access_rules`)
				run(`DELETE FROM __nocobase_collection_metadata WHERE name IN ('authorizationSharingRuleAssignments', 'authorizationSharingRules', 'authorizationRestrictionRuleAssignments', 'authorizationRestrictionRules', 'authorizationDefaultAccessRules')`)
			}
			opts, err := tsdatabase.Load(file, db, moe.Compiler{})
			if err != nil {
				t.Fatal(err)
			}
			runner, err := migration.New(db, opts)
			if err != nil {
				t.Fatal(err)
			}
			var userDocument string
			var userRevision int
			readUserMetadata := func(document *string, revision *int) {
				t.Helper()
				if err := db.QueryRowContext(ctx, `SELECT document, revision FROM __nocobase_collection_metadata WHERE name = 'user'`).Scan(document, revision); err != nil {
					t.Fatal(err)
				}
			}
			readUserMetadata(&userDocument, &userRevision)
			if result, err := runner.UpTo(ctx, opts.Migrations[0].Name); err != nil || len(result.Executed) != 1 {
				t.Fatalf("create collections: %+v, %v", result, err)
			}
			run(`UPDATE __nocobase_collection_metadata SET document = jsonb_set(document::jsonb, '{fields,deliveryReference,title}', '"Shipping reference"')::text WHERE name = 'authorizationExampleOrders'`)
			if result, err := runner.Latest(ctx); err != nil || len(result.Executed) != 1 {
				t.Fatalf("make delivery reference nullable: %+v, %v", result, err)
			}
			const retainedTitle = `SELECT count(*) FROM __nocobase_collection_metadata WHERE name = 'authorizationExampleOrders' AND document::jsonb #>> '{fields,deliveryReference,title}' = 'Shipping reference'`
			count(retainedTitle, 1)
			if scenario == "existing member" {
				run(`INSERT INTO authorization_example_sales_members (id, region) VALUES ('existing-user', 'West')`)
			}
			before := time.Now().Truncate(time.Millisecond)
			if result, err := runner.Seed(ctx, migration.SeedOptions{}); err != nil || len(result.Executed) != 1 {
				t.Fatalf("seed: %+v, %v", result, err)
			}
			if result, err := runner.Seed(ctx, migration.SeedOptions{}); err != nil || len(result.Executed) != 0 || len(result.Skipped) != 1 {
				t.Fatalf("repeated seed: %+v, %v", result, err)
			}
			var document string
			var revision int
			readUserMetadata(&document, &revision)
			if document != userDocument || revision != userRevision {
				t.Fatal("seed changed the user collection metadata")
			}
			if scenario == "existing member" {
				count(`SELECT count(*) FROM authorization_example_sales_members`, 1)
				count(`SELECT count(*) FROM "user"`, 0)
				return
			}
			count(`SELECT count(*) FROM authorization_example_sales_members`, 6)
			count(`SELECT count(*) FROM authorization_permission_sets WHERE json_array_length(grants)>0`, 4)
			if scenario == "full" {
				count(`SELECT count(*) FROM authorization_default_access_rules`, 3)
				count(`SELECT count(*) FROM authorization_sharing_rule_assignments`, 4)
				count(`SELECT count(*) FROM authorization_restriction_rule_assignments`, 18)
			}
			var userID, accountID, hash string
			var created time.Time
			if err := db.QueryRowContext(ctx, `SELECT u.id, a.id, a.password, u.created_at FROM "user" u JOIN account a ON a.user_id = u.id WHERE u.username = 'sales_engineer'`).Scan(&userID, &accountID, &hash, &created); err != nil {
				t.Fatal(err)
			}
			if uuid.Validate(userID) != nil || uuid.Validate(accountID) != nil || len(hash) != 161 || created.Before(before.UTC()) || created.After(time.Now().UTC().Add(time.Millisecond)) {
				t.Fatalf("invalid generated seed credentials or timestamp: %s", created)
			}
			if _, err := runner.Rollback(ctx, false); err == nil || !strings.Contains(err.Error(), "Fill missing order delivery references before rolling back.") {
				t.Fatalf("expected rollback refusal, got %v", err)
			}
			count(`SELECT count(*) FROM __nocobase_migrations WHERE package_name='@nocobase/app-plugin-authorization-example'`, 2)
			run(`UPDATE authorization_example_orders SET delivery_reference='filled' WHERE delivery_reference IS NULL`)
			if result, err := runner.Rollback(ctx, false); err != nil || len(result.RolledBack) != 1 {
				t.Fatalf("restore not null: %+v, %v", result, err)
			}
			count(retainedTitle, 1)
			count(`SELECT count(*) FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='authorization_example_orders' AND column_name='delivery_reference' AND is_nullable='NO'`, 1)
			if result, err := runner.Rollback(ctx, false); err != nil || len(result.RolledBack) != 1 {
				t.Fatalf("drop sales collections: %+v, %v", result, err)
			}
			count(`SELECT count(*) FROM __nocobase_migrations WHERE package_name='@nocobase/app-plugin-authorization-example'`, 0)
		})
	}
}

func salesPostgresFixture(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	db := tsdatabase.PluginPostgresFixture(t, dsn)
	if _, err := stockpg.Install(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	return db
}
