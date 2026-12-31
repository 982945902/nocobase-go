package stockdb

import (
	"context"
	"database/sql"
	"time"
)

var beta10Migrations = []historicalMigration{
	{
		name: "202612180001_department_directory",
		statements: []string{
			`CREATE TABLE main.departments (
				id varchar(64), name varchar(100) NOT NULL, parent_id varchar(64), sort integer NOT NULL,
				deleted_at text, deleted_by_id varchar(64), records_disposition varchar(16),
				records_transferred_to_id varchar(64), created_at text NOT NULL, updated_at text NOT NULL,
				CONSTRAINT idx_departments_id PRIMARY KEY (id)
			)`,
			`CREATE INDEX main.idx_departments_parent ON departments (parent_id)`,
			`CREATE TABLE main.department_job_titles (
				id varchar(64), name varchar(50) NOT NULL, enabled boolean NOT NULL DEFAULT '1',
				created_at text NOT NULL, updated_at text NOT NULL, CONSTRAINT idx_department_job_titles_id PRIMARY KEY (id)
			)`,
			`CREATE UNIQUE INDEX main.uq_department_job_titles_name ON department_job_titles (name)`,
			`CREATE TABLE main.department_assignments (
				id varchar(64), user_id varchar(64) NOT NULL, department_id varchar(64) NOT NULL, job_title_id varchar(64),
				is_primary boolean NOT NULL DEFAULT '0', is_leader boolean NOT NULL DEFAULT '0', started_at text NOT NULL,
				ended_at text, created_at text NOT NULL, updated_at text NOT NULL,
				CONSTRAINT idx_department_assignments_id PRIMARY KEY (id)
			)`,
			`CREATE INDEX main.idx_department_assignments_userId ON department_assignments (user_id, ended_at)`,
			`CREATE INDEX main.idx_department_assignments_departmentId ON department_assignments (department_id, ended_at)`,
			`CREATE INDEX main.idx_department_assignments_isLeader ON department_assignments (is_leader, ended_at)`,
			`CREATE INDEX main.idx_department_assignments_job_title ON department_assignments (job_title_id)`,
			`CREATE TABLE main.department_scope_entries (
				id varchar(64), ancestor_id varchar(64) NOT NULL, department_id varchar(64) NOT NULL, mode varchar(8) NOT NULL,
				CONSTRAINT idx_department_scope_entries_id PRIMARY KEY (id)
			)`,
			`CREATE UNIQUE INDEX main.uq_department_scope_entries_pair ON department_scope_entries (ancestor_id, department_id)`,
			`CREATE INDEX main.idx_department_scope_entries_lookup ON department_scope_entries (ancestor_id, mode, department_id)`,
			`CREATE INDEX main.idx_department_scope_entries_department ON department_scope_entries (department_id)`,
		},
		created: []string{"departments", "departmentJobTitles", "departmentAssignments", "departmentScopeEntries"},
	},
	{
		name:     "202612190001_api_keys_rules_config_store",
		backfill: migrateAPIKeyRules,
	},
	{
		name: "202612190001_scheduler_governor",
		statements: []string{
			`ALTER TABLE main.schedule_definitions ADD COLUMN scope varchar(255)`,
			`ALTER TABLE main.schedule_definitions ADD COLUMN job_name varchar(255)`,
			`ALTER TABLE main.schedule_definitions ADD COLUMN backend_name varchar(255)`,
			`ALTER TABLE main.schedule_definitions ADD COLUMN visibility varchar(255) NOT NULL DEFAULT 'business'`,
			`ALTER TABLE main.schedule_definitions ADD COLUMN title_i18n text`,
			`ALTER TABLE main.schedule_definitions ADD COLUMN description_i18n text`,
			`ALTER TABLE main.schedule_definitions ADD COLUMN every_ms integer`,
			`ALTER TABLE main.schedule_definitions ADD COLUMN overlap varchar(255) NOT NULL DEFAULT 'skip'`,
			`ALTER TABLE main.schedule_definitions ADD COLUMN pausable boolean NOT NULL DEFAULT '0'`,
			`ALTER TABLE main.schedule_definitions ADD COLUMN manual_trigger boolean NOT NULL DEFAULT '0'`,
			`ALTER TABLE main.schedule_definitions ADD COLUMN active_lease_token varchar(255)`,
			`ALTER TABLE main.schedule_definitions ADD COLUMN active_occurrence_id varchar(255)`,
			`ALTER TABLE main.schedule_definitions ADD COLUMN lease_expires_at text`,
			`UPDATE main.schedule_definitions SET scope = '@nocobase/app-plugin-scheduler',
				job_name = replace(replace(key, '%', '%25'), ':', '%3A'), visibility = 'business',
				pausable = 1, manual_trigger = 0 WHERE scope IS NULL`,
			`CREATE UNIQUE INDEX main.schedule_definitions_scope_job_unique ON schedule_definitions (app_name, scope, job_name)`,
			`CREATE INDEX main.schedule_definitions_lifecycle_visibility_idx ON schedule_definitions (app_name, lifecycle_state, visibility)`,
			`ALTER TABLE main.schedule_occurrences ADD COLUMN trigger_type varchar(255) NOT NULL DEFAULT 'scheduled'`,
			`ALTER TABLE main.schedule_occurrences ADD COLUMN duration_ms integer`,
			`ALTER TABLE main.schedule_occurrences ADD COLUMN triggered_by_user_id varchar(255)`,
			`ALTER TABLE main.schedule_occurrences ADD COLUMN lease_token varchar(255)`,
			`ALTER TABLE main.schedule_occurrences ADD COLUMN lease_expires_at text`,
			`CREATE INDEX main.schedule_occurrences_schedule_status_idx ON schedule_occurrences (schedule_id, status)`,
			`CREATE INDEX main.schedule_occurrences_schedule_keyset_idx ON schedule_occurrences (schedule_id, scheduled_at, id)`,
			`CREATE INDEX main.schedule_occurrences_status_keyset_idx ON schedule_occurrences (status, scheduled_at, id)`,
		},
		altered: []collectionFields{
			{"scheduleDefinitions", map[string]string{
				"scope": "string", "jobName": "string", "backendName": "string", "visibility": "string",
				"titleI18n": "text", "descriptionI18n": "text", "everyMs": "integer", "overlap": "string",
				"pausable": "boolean", "manualTrigger": "boolean", "activeLeaseToken": "string",
				"activeOccurrenceId": "string", "leaseExpiresAt": "datetimeTz",
			}},
			{"scheduleOccurrences", map[string]string{
				"triggerType": "string", "durationMs": "integer", "triggeredByUserId": "string",
				"leaseToken": "string", "leaseExpiresAt": "datetimeTz",
			}},
		},
	},
	{
		name: "202612190002_scheduler_run_limits",
		statements: []string{
			`ALTER TABLE main.schedule_definitions ADD COLUMN scheduled_count integer NOT NULL DEFAULT '0'`,
			`UPDATE main.schedule_definitions SET scheduled_count = run_count WHERE scheduled_count = 0 AND run_count > 0`,
			`DROP INDEX main.schedule_occurrences_target_reference_idx`,
			`ALTER TABLE main.schedule_occurrences DROP COLUMN observation_deadline_at`,
		},
		altered: []collectionFields{
			{"scheduleDefinitions", map[string]string{"scheduledCount": "integer"}},
			{"scheduleOccurrences", map[string]string{"observationDeadlineAt": ""}},
		},
	},
	{
		name:       "202612190003_scheduler_attempts",
		statements: []string{`ALTER TABLE main.schedule_occurrences ADD COLUMN attempt integer`},
		altered:    []collectionFields{{"scheduleOccurrences", map[string]string{"attempt": "integer"}}},
	},
}

func migrateAPIKeyRules(ctx context.Context, conn *sql.Conn, now time.Time) error {
	stamp := now.UTC().Format("2006-01-02T15:04:05.000Z")
	result, err := conn.ExecContext(ctx, `WITH rules AS (
		SELECT allow_same_as_me, personal_max_days, personal_default_days, idle_disable_days, updated_by_id
		FROM main.api_key_rules WHERE id = 'default'
	), entries(path, value, updated_by) AS (
		SELECT 'apiKeys.allowSameAsMe', CASE WHEN allow_same_as_me = 1 THEN 'true' ELSE 'false' END, updated_by_id FROM rules
		UNION ALL SELECT 'apiKeys.personalMaxDays', COALESCE(personal_max_days, 0), updated_by_id FROM rules
		UNION ALL SELECT 'apiKeys.idleDisableDays', COALESCE(idle_disable_days, 0), updated_by_id FROM rules
		UNION ALL SELECT 'apiKeys.personalDefaultDays', personal_default_days, updated_by_id FROM rules WHERE personal_default_days IS NOT NULL
	)
	INSERT INTO main.config_entries (path, value, updated_at, updated_by)
	SELECT path, value, ?, updated_by FROM entries WHERE true ON CONFLICT (path) DO NOTHING`, stamp)
	if err != nil {
		return err
	}
	inserted, err := result.RowsAffected()
	if err != nil || inserted == 0 {
		return err
	}
	_, err = conn.ExecContext(ctx, `UPDATE main.config_meta SET revision = revision + 1, updated_at = ? WHERE id = 'store'`, stamp)
	return err
}
