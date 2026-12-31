package tsdatabase

import (
	"crypto/sha256"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/moe"
)

func TestWorkflowPostgresUpgrades(t *testing.T) {
	for _, name := range []string{"lifecycle", "office-flows"} {
		t.Run(name, func(t *testing.T) {
			dsn := os.Getenv("STOCKPG_TEST_ADMIN_DSN")
			if dsn == "" {
				t.Skip("requires isolated PostgreSQL build server")
			}
			requirePackager(t)
			ctx := t.Context()
			t.Setenv(postgresCaptureDSN, dsn)
			file := filepath.Join(t.TempDir(), "database.js")
			if err := Package(ctx, "../../../../examples/app-plugin-"+name+"-example", file); err != nil {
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
			if name == "lifecycle" {
				testLifecycleUpgrade(t, db, runner)
			} else {
				testOfficeFlowsUpgrade(t, db, runner)
			}
		})
	}
}

func workflowFixtureExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func workflowFixtureCount(t *testing.T, db *sql.DB, query string, want int) {
	t.Helper()
	var got int
	if err := db.QueryRowContext(t.Context(), query).Scan(&got); err != nil || got != want {
		t.Fatalf("%s = %d, want %d (%v)", query, got, want, err)
	}
}

func testLifecycleUpgrade(t *testing.T, db *sql.DB, runner *migration.Runner) {
	ctx := t.Context()
	if _, err := runner.UpTo(ctx, "202610160002_workflow_category_color"); err != nil {
		t.Fatal(err)
	}
	workflowFixtureExec(t, db, `INSERT INTO lifecycle_example_parameter_heads (id, scope, group_key, status, revision)
		VALUES ('prior-ticket', 'demo', 'ticketPolicy', 'current', 1)`)
	version := fmt.Sprintf("%x", sha256.Sum256([]byte(`["demo","ticketPolicy",1]`)))
	workflowFixtureExec(t, db, `INSERT INTO lifecycle_example_parameter_versions (id, payload, selection_counts)
		VALUES ($1, '{"values":{"waitMinutes":9}}', '{}')`, version)
	workflowFixtureExec(t, db, `INSERT INTO lifecycle_example_tickets (subject, description, category, priority, requester_id, status, status_changed_at, created_at)
		VALUES ('Existing ticket', 'description', 'technical', 'normal', 'lin', 'awaitingCustomer', '2026-11-02T08:00:00Z', '2026-11-02T08:00:00Z')`)
	workflowFixtureExec(t, db, `UPDATE __nocobase_collection_metadata
		SET document = jsonb_set(document::jsonb, '{title}', '"Custom ticket title"')::text WHERE name = 'lifecycleExampleTickets'`)
	if _, err := runner.UpTo(ctx, "202611130002_lifecycle_example_definition_binding"); err != nil {
		t.Fatal(err)
	}
	workflowFixtureExec(t, db, `UPDATE lifecycle_example_tickets SET lifecycle_definition = 'unknown'`)
	if _, err := runner.Latest(ctx); err == nil || !strings.Contains(err.Error(), "DEFINITION_BINDING_UNKNOWN") {
		t.Fatalf("expected lifecycle preflight conflict, got %v", err)
	}
	workflowFixtureCount(t, db, `SELECT count(*) FROM pg_catalog.pg_attribute
		WHERE attrelid = 'lifecycle_example_tickets'::regclass AND attname = 'lifecycle_due_at' AND NOT attisdropped`, 0)
	workflowFixtureExec(t, db, `UPDATE lifecycle_example_tickets SET lifecycle_definition = 'tickets'`)
	if _, err := runner.Latest(ctx); err != nil {
		t.Fatal(err)
	}
	workflowFixtureCount(t, db, `SELECT count(*) FROM lifecycle_example_parameter_heads WHERE group_key = 'lifecycle.tickets.ticketPolicy' AND revision = 1`, 1)
	workflowFixtureCount(t, db, `SELECT count(*) FROM lifecycle_example_parameter_snapshots
		WHERE payload->>'recordId' = '1' AND payload #>> '{values,waitMinutes}' = '9'`, 1)
	workflowFixtureCount(t, db, `SELECT count(*) FROM lifecycle_example_tickets
		WHERE lifecycle_definition = 'tickets' AND lifecycle_due_at = '2026-11-02T08:09:00Z'`, 1)
	workflowFixtureCount(t, db, `SELECT count(*) FROM __nocobase_collection_metadata
		WHERE name = 'lifecycleExampleTickets' AND document::jsonb->>'title' = 'Custom ticket title'`, 1)
	workflowFixtureCount(t, db, `SELECT count(*) FROM pg_catalog.pg_constraint WHERE conrelid = 'lifecycle_example_transitions'::regclass AND conname = 'lc_example_journal_version'`, 1)
	workflowFixtureCount(t, db, `SELECT count(*) FROM pg_catalog.pg_index
		WHERE indrelid = 'lifecycle_example_transitions'::regclass AND indisunique
		AND pg_get_indexdef(indexrelid) LIKE '%(lifecycle, record_id, version)'`, 0)
}

func testOfficeFlowsUpgrade(t *testing.T, db *sql.DB, runner *migration.Runner) {
	ctx := t.Context()
	if _, err := runner.UpTo(ctx, "202611130003_office_flows_definition_binding"); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Seed(ctx, migration.SeedOptions{}); err != nil {
		t.Fatal(err)
	}
	workflowFixtureCount(t, db, `SELECT count(*) FROM office_flows_departments`, 5)
	workflowFixtureCount(t, db, `SELECT count(*) FROM office_flows_management_groups`, 2)
	workflowFixtureExec(t, db, `UPDATE office_flows_holidays SET name = 'Production holiday' WHERE date = '2026-01-01'`)
	workflowFixtureExec(t, db, `INSERT INTO office_flows_data_requests
		(number, applicant_id, subject, reason, volume, frequency, scope, status, status_changed_at, created_at, lifecycle_definition)
		VALUES ('DR-1', 'lina', 'Existing request', 'Reporting', 'small', 'once', 'internal', 'draft', '2026-11-02T08:00:00Z', '2026-11-02T08:00:00Z', 'unknown')`)
	if _, err := runner.Latest(ctx); err == nil || !strings.Contains(err.Error(), "DEFINITION_BINDING_UNKNOWN") {
		t.Fatalf("expected preflight conflict, got %v", err)
	}
	workflowFixtureCount(t, db, `SELECT count(*) FROM __nocobase_collection_metadata WHERE name = 'officeFlowsParameterSnapshots'`, 0)
	workflowFixtureExec(t, db, `UPDATE office_flows_data_requests SET lifecycle_definition = 'dataRequests'`)
	workflowFixtureExec(t, db, `INSERT INTO office_flows_data_requests
		(number, applicant_id, subject, reason, volume, frequency, scope, status, status_changed_at, created_at, lifecycle_definition)
		SELECT 'DR-' || id, 'lina', 'Existing request', 'Reporting', 'small', 'once', 'internal', 'draft',
			'2026-11-02T08:00:00Z', '2026-11-02T08:00:00Z', 'dataRequests' FROM generate_series(2, 501) AS id`)
	if _, err := runner.Latest(ctx); err != nil {
		t.Fatal(err)
	}
	workflowFixtureCount(t, db, `SELECT count(*) FROM office_flows_parameter_snapshots
		WHERE payload->>'recordId' = '1' AND payload::jsonb #> '{values,holidays}' @> '[{"date":"2026-01-01","name":"Production holiday"}]'`, 1)
	if _, err := runner.Rollback(ctx, false); err == nil || !strings.Contains(err.Error(), "snapshots and receipts are retained") {
		t.Fatalf("expected rollback refusal, got %v", err)
	}
	workflowFixtureCount(t, db, `SELECT count(*) FROM office_flows_parameter_snapshots`, 501)
	workflowFixtureExec(t, db, `DELETE FROM office_flows_parameter_snapshots`)
	if result, err := runner.Rollback(ctx, false); err != nil || len(result.RolledBack) != 1 {
		t.Fatalf("rollback empty upgrade: %+v, %v", result, err)
	}
	workflowFixtureCount(t, db, `SELECT count(*) FROM __nocobase_collection_metadata WHERE name IN ('officeFlowsParameterSnapshots', 'officeFlowsCreationRequests')`, 0)
}
