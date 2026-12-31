package stockdb

import (
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"nocobase.local/server/internal/stockdb/snapshot"
)

func openHistoricalFixture(t *testing.T, beta int) *sql.DB {
	t.Helper()
	// Produced by db apply --no-collections on each unmodified published
	// Default release using a private SQLite file and a synthetic administrator.
	// The SQLite adapter is registered as a production dependency for the test.
	fixture, err := os.Open(fmt.Sprintf("testdata/default-3.0.0-beta.%d.sqlite.gz", beta))
	if err != nil {
		t.Fatal(err)
	}
	defer fixture.Close()
	reader, err := gzip.NewReader(fixture)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	path := filepath.Join(t.TempDir(), "stock.sqlite")
	dest, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(dest, reader)
	closeErr := dest.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("copy fixture: %v, close: %v", err, closeErr)
	}
	return openTestDB(t, path)
}

func TestUpgradePublishedSQLiteReleases(t *testing.T) {
	for _, prior := range []struct{ beta, history, missing int }{
		{1, 97, 23}, {2, 107, 14}, {3, 107, 14}, {4, 107, 14}, {5, 108, 13},
		{6, 109, 12}, {7, 109, 12}, {8, 112, 12}, {9, 109, 12}, {10, 115, 8},
		{11, 120, 3}, {12, 110, 2}, {13, 111, 1}, {14, 111, 1}, {15, 111, 1},
	} {
		t.Run(fmt.Sprintf("beta.%d", prior.beta), func(t *testing.T) {
			db := openHistoricalFixture(t, prior.beta)
			const history = `SELECT json_group_array(json_array(id, package_name, name, batch, checksum, executed_at, duration_ms))
				FROM (SELECT * FROM __nocobase_migrations WHERE id <= ? ORDER BY id)`
			var before string
			if err := db.QueryRow(history, prior.history).Scan(&before); err != nil {
				t.Fatal(err)
			}
			rows, err := db.Query(`SELECT name FROM __nocobase_migrations`)
			if err != nil {
				t.Fatal(err)
			}
			originalNames := make(map[string]bool)
			for rows.Next() {
				var name string
				if err := rows.Scan(&name); err != nil {
					t.Fatal(err)
				}
				originalNames[name] = true
			}
			if err := rows.Close(); err != nil || len(originalNames) != prior.history {
				t.Fatalf("original migration count: %d, %v", len(originalNames), err)
			}
			execUpgradeFixtureSQL(t, db, `INSERT INTO notification_dispatches
				(id, source_type, source_reference_id, created_at, updated_at) VALUES ('dispatch', 'order', '42', 'before', 'before');
				INSERT INTO ag_skills (id, slug, name, description, created_at, updated_at)
				VALUES ('skill', 'skill', 'Skill', 'Fixture', 'before', 'before');
				INSERT INTO ag_skill_versions (id, skill_id, version, name, description, content, content_hash, created_at)
				VALUES ('v1', 'skill', 1, 'Skill', 'Fixture', 'historical content', 'hash', 'before');
				UPDATE config_meta SET revision = 9 WHERE id = 'store'`)
			var userID string
			if err := db.QueryRow(`SELECT id FROM user WHERE email = 'fixture-admin@example.test'`).Scan(&userID); err != nil {
				t.Fatal(err)
			}
			if changed, err := Install(t.Context(), db); !changed || err != nil {
				t.Fatalf("Install = %v, %v", changed, err)
			}
			if changed, err := Install(t.Context(), db); changed || err != nil {
				t.Fatalf("second Install = %v, %v", changed, err)
			}
			var after string
			if err := db.QueryRow(history, prior.history).Scan(&after); err != nil || after != before {
				t.Fatalf("original ledger changed: %v", err)
			}
			catalog, err := MigrationCatalog()
			if err != nil {
				t.Fatal(err)
			}
			inserted := 0
			for _, want := range catalog {
				if originalNames[want.Name] {
					continue
				}
				inserted++
				var name, pkg, checksum string
				var batch int
				var duration sql.NullInt64
				err := db.QueryRow(`SELECT name, package_name, checksum, batch, duration_ms FROM __nocobase_migrations WHERE id = ?`, prior.history+inserted).
					Scan(&name, &pkg, &checksum, &batch, &duration)
				if err != nil || name != want.Name || pkg != want.Package || checksum != want.Checksum || batch != 2 || !duration.Valid {
					t.Fatalf("new ledger row = (%q, %q, %q, %d, %v), err = %v", name, pkg, checksum, batch, duration, err)
				}
			}
			if inserted != prior.missing {
				t.Fatalf("inserted %d migrations, wanted %d", inserted, prior.missing)
			}
			assertUpgradeMetadata(t, db)
			var preserved bool
			err = db.QueryRow(`SELECT
				EXISTS (SELECT 1 FROM user WHERE id = ? AND two_factor_enabled = 0)
				AND EXISTS (SELECT 1 FROM notification_dispatches WHERE id = 'dispatch' AND source_reference_id = '42' AND source_label IS NULL AND source_path IS NULL)
				AND EXISTS (SELECT 1 FROM ag_skill_versions WHERE id = 'v1' AND content = 'historical content' AND app_name IS NULL AND app_version IS NULL)
				AND EXISTS (SELECT 1 FROM config_meta WHERE id = 'store' AND revision = 9)`, userID).Scan(&preserved)
			if err != nil || !preserved {
				t.Fatalf("historical data preserved = %v, %v", preserved, err)
			}
			if _, err := db.Exec(`INSERT INTO two_factor (id, secret, backup_codes, user_id) VALUES ('factor', 'synthetic', '[]', ?)`, userID); err != nil {
				t.Fatal(err)
			}
			var defaults bool
			err = db.QueryRow(`SELECT verified = 1 AND failed_verification_count = 0 AND locked_until IS NULL FROM two_factor WHERE id = 'factor'`).Scan(&defaults)
			if err != nil || !defaults {
				t.Fatalf("two-factor defaults = %v, %v", defaults, err)
			}
		})
	}
}

func TestUpgradeHistoricalOrganizationProfile(t *testing.T) {
	db := openHistoricalFixture(t, 8)
	profile := snapshot.Profile{Organization: true}
	if changed, err := InstallProfile(t.Context(), db, profile); !changed || err != nil {
		t.Fatalf("InstallProfile = %v, %v", changed, err)
	}
	if changed, err := InstallProfile(t.Context(), db, profile); changed || err != nil {
		t.Fatalf("second InstallProfile = %v, %v", changed, err)
	}
	var correct bool
	err := db.QueryRow(`SELECT
		EXISTS (SELECT 1 FROM sqlite_schema WHERE name = 'organization_departments')
		AND NOT EXISTS (SELECT 1 FROM sqlite_schema WHERE name = 'departments')
		AND (SELECT count(*) FROM __nocobase_migrations WHERE package_name = '@nocobase/app-plugin-organization' AND batch = 1) = 3
		AND NOT EXISTS (SELECT 1 FROM __nocobase_migrations WHERE package_name = '@nocobase/app-plugin-department')
		AND EXISTS (SELECT 1 FROM __nocobase_migrations WHERE name = '202612250001_create_two_factor' AND batch = 2)`).Scan(&correct)
	if err != nil || !correct {
		t.Fatalf("Organization profile upgrade = %v, %v", correct, err)
	}
}

func TestUpgradeBeta10LegacyData(t *testing.T) {
	db := openHistoricalFixture(t, 10)
	execUpgradeFixtureSQL(t, db, `
		INSERT INTO api_key_rules (id, allow_same_as_me, personal_max_days, personal_default_days, idle_disable_days, updated_by_id, updated_at)
		VALUES ('default', 1, NULL, 8, 7, 'original-author', 'before');
		INSERT INTO config_entries (path, value, updated_at, updated_by) VALUES ('apiKeys.idleDisableDays', 30, 'before', 'configured-author');
		UPDATE config_meta SET revision = 4 WHERE id = 'store';
		UPDATE __nocobase_migrations SET batch = 7 WHERE name = '202612180004_index_authentication_people';
		INSERT INTO schedule_definitions (id, app_name, key, source_type, title, definition_hash, cron, timezone, target_type,
			target_config, run_count, created_at, updated_at)
		VALUES ('schedule', 'app', 'a:%b', 'legacy', 'A', 'hash', '* * * * *', 'UTC', 'plugin', '{}', 3, 'before', 'before');
		INSERT INTO schedule_occurrences (id, schedule_id, definition_hash, status, target_type, started_at, last_started_at,
			created_at, updated_at, observation_deadline_at)
		VALUES ('occurrence', 'schedule', 'hash', 'succeeded', 'plugin', 'before', 'before', 'before', 'before', 'obsolete')`)
	if changed, err := Install(t.Context(), db); !changed || err != nil {
		t.Fatalf("Install = %v, %v", changed, err)
	}
	assertUpgradeMetadata(t, db)
	var migrated bool
	err := db.QueryRow(`SELECT
		EXISTS (SELECT 1 FROM config_meta WHERE id = 'store' AND revision = 5)
		AND EXISTS (SELECT 1 FROM config_entries WHERE path = 'apiKeys.allowSameAsMe' AND json_type(value) = 'true' AND updated_by = 'original-author')
		AND EXISTS (SELECT 1 FROM config_entries WHERE path = 'apiKeys.personalMaxDays' AND value = 0 AND updated_by = 'original-author')
		AND EXISTS (SELECT 1 FROM config_entries WHERE path = 'apiKeys.personalDefaultDays' AND value = 8 AND updated_by = 'original-author')
		AND EXISTS (SELECT 1 FROM config_entries WHERE path = 'apiKeys.idleDisableDays' AND value = 30 AND updated_by = 'configured-author' AND updated_at = 'before')
		AND EXISTS (SELECT 1 FROM api_key_rules WHERE id = 'default' AND idle_disable_days = 7)
		AND EXISTS (SELECT 1 FROM schedule_definitions WHERE id = 'schedule' AND key = 'a:%b' AND job_name = 'a%3A%25b'
			AND scope = '@nocobase/app-plugin-scheduler' AND visibility = 'business' AND pausable = 1 AND manual_trigger = 0
			AND scheduled_count = 3 AND run_count = 3)
		AND EXISTS (SELECT 1 FROM schedule_occurrences WHERE id = 'occurrence' AND schedule_id = 'schedule'
			AND status = 'succeeded' AND trigger_type = 'scheduled' AND attempt IS NULL)
		AND NOT EXISTS (SELECT 1 FROM pragma_table_info('schedule_occurrences') WHERE name = 'observation_deadline_at')
		AND NOT EXISTS (SELECT 1 FROM sqlite_schema WHERE name = 'schedule_occurrences_target_reference_idx')
		AND (SELECT count(*) FROM __nocobase_migrations WHERE batch = 8) = 8
		AND (SELECT name FROM __nocobase_migrations WHERE batch = 8 ORDER BY id LIMIT 1) = '202612180001_department_directory'
		AND EXISTS (SELECT 1 FROM __nocobase_migrations WHERE name = '202612180004_index_authentication_people' AND batch = 7)
		AND NOT EXISTS (SELECT 1 FROM pragma_foreign_key_check)`).Scan(&migrated)
	if err != nil || !migrated {
		t.Fatalf("legacy data migration = %v, %v", migrated, err)
	}
}

func assertUpgradeMetadata(t *testing.T, db *sql.DB) {
	t.Helper()
	data, err := baseline()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range data.Collections {
		var text string
		var revision int64
		if err := db.QueryRow(`SELECT document, revision FROM __nocobase_collection_metadata WHERE name = ?`, want.Name).Scan(&text, &revision); err != nil {
			t.Fatal(err)
		}
		var actualDoc, wantDoc any
		if err := json.Unmarshal([]byte(text), &actualDoc); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(want.Document), &wantDoc); err != nil {
			t.Fatal(err)
		}
		if revision != want.Revision || !reflect.DeepEqual(actualDoc, wantDoc) {
			t.Errorf("collection %s differs from original TypeScript metadata (revision %d, want %d)", want.Name, revision, want.Revision)
		}
	}
}

func TestHistoricalUpgradeRejectsChecksumDrift(t *testing.T) {
	db := openHistoricalFixture(t, 11)
	execUpgradeFixtureSQL(t, db, `UPDATE __nocobase_migrations SET checksum = 'unexpected' WHERE id = 1`)
	changed, err := Install(t.Context(), db)
	if changed || err == nil || !strings.Contains(err.Error(), "different package or checksum") {
		t.Fatalf("Install = %v, %v", changed, err)
	}
	assertOldSchema(t, db)
}

func TestHistoricalUpgradeRollsBackSQLAndHistory(t *testing.T) {
	db := openHistoricalFixture(t, 11)
	execUpgradeFixtureSQL(t, db, `CREATE TRIGGER stop_migration BEFORE INSERT ON __nocobase_migrations
		WHEN new.name = '202612250001_create_two_factor' BEGIN SELECT RAISE(ABORT, 'test rollback'); END`)
	changed, err := Install(t.Context(), db)
	if changed || err == nil || !strings.Contains(err.Error(), "test rollback") {
		t.Fatalf("Install = %v, %v", changed, err)
	}
	assertOldSchema(t, db)
	execUpgradeFixtureSQL(t, db, `DROP TRIGGER stop_migration`)
	if changed, err := Install(t.Context(), db); !changed || err != nil {
		t.Fatalf("retry Install = %v, %v", changed, err)
	}
}

func assertOldSchema(t *testing.T, db *sql.DB) {
	t.Helper()
	var unchanged bool
	err := db.QueryRowContext(context.Background(), `SELECT
		NOT EXISTS (SELECT 1 FROM sqlite_schema WHERE name IN ('ag_shipped_skills', 'two_factor', 'notification_dispatches_source_label_idx'))
		AND NOT EXISTS (SELECT 1 FROM pragma_table_info('user') WHERE name = 'two_factor_enabled')
		AND NOT EXISTS (SELECT 1 FROM pragma_table_info('ag_skill_versions') WHERE name = 'app_version')
		AND NOT EXISTS (SELECT 1 FROM pragma_table_info('notification_dispatches') WHERE name = 'source_label')
		AND NOT EXISTS (SELECT 1 FROM __nocobase_migrations WHERE id > 120)
		AND EXISTS (SELECT 1 FROM __nocobase_collection_metadata WHERE name = 'user' AND revision = 6)`).Scan(&unchanged)
	if err != nil || !unchanged {
		t.Fatalf("original SQLite state unchanged = %v, %v", unchanged, err)
	}
}

func execUpgradeFixtureSQL(t *testing.T, db *sql.DB, query string) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query); err != nil {
		t.Fatal(err)
	}
}
