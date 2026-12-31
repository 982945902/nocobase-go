package stockpg

import (
	"context"
	"errors"

	"nocobase.local/server/internal/migration"
)

const rulesToStore = "202612190001_api_keys_rules_config_store"

type pgStep struct {
	tables, indexes, statements []string
}

var postgresSteps = map[string]pgStep{
	"202610240051_web_push_subscriptions":      {tables: []string{"web_push_subscriptions"}},
	"202612120001_notification_query_indexes":  {indexes: []string{"notification_deliveries_recipient_idx", "notification_deliveries_channel_created_idx", "notification_deliveries_lease_idx", "notification_dispatches_created_idx", "notification_dispatches_kind_created_idx", "notification_dispatches_source_reference_idx", "notification_preferences_kind_user_idx"}},
	"202612130001_user_management_grants":      {tables: []string{"user_authorization_journal"}},
	"202612130002_authorization_data_rules":    {tables: []string{"authorization_rule_journal"}},
	"202612130002_authorization_plugin_grants": {tables: []string{"authorization_plugin_grant_journal"}},
	"202612130003_agent_access":                {tables: []string{"ag_authorization_journal"}},
	"202612130003_user_record_scopes":          {statements: []string{`ALTER TABLE "user" ADD COLUMN department_id varchar(128), ADD COLUMN is_protected boolean NOT NULL DEFAULT false, ADD COLUMN level varchar(64) NOT NULL DEFAULT 'member'`}},
	"202612140001_authorization_role_grants":   {tables: []string{"authorization_role_grant_journal"}},
	"202612150001_ag_agent_action_scope":       {statements: []string{`ALTER TABLE ag_agents ADD COLUMN action_scope varchar(32)`}},
	"202612170001_ag_mcp_client_access":        {},
	"202612180001_department_directory":        {tables: []string{"departments", "department_job_titles", "department_assignments", "department_scope_entries"}},
	"202612180002_user_directory_indexes":      {indexes: []string{"user_inv_status_created_id", "user_department_idx", "user_protected_idx", "user_level_idx"}},
	"202612180003_add_user_last_disabled_at":   {statements: []string{`ALTER TABLE "user" ADD COLUMN last_disabled_at timestamp(3) without time zone`, `UPDATE "user" SET last_disabled_at=disabled_at WHERE disabled_at IS NOT NULL`}},
	"202612190003_scheduler_attempts":          {statements: []string{`ALTER TABLE schedule_occurrences ADD COLUMN attempt integer`}},
	"202612210001_notification_source_labels":  {statements: []string{`ALTER TABLE notification_dispatches ADD COLUMN source_label varchar(191), ADD COLUMN source_path text`}, indexes: []string{"notification_dispatches_source_label_idx"}},
	"202612230002_ag_shipped_skills":           {statements: []string{`ALTER TABLE ag_skill_versions ADD COLUMN app_name varchar(200), ADD COLUMN app_version varchar(64)`}, tables: []string{"ag_shipped_skills"}},
}

func copyKeyRules(ctx context.Context, conn migration.Conn) error {
	var available bool
	if err := conn.QueryRowContext(ctx, `SELECT count(*)=2 FROM __nocobase_collection_metadata WHERE name IN ('apiKeyRules','configEntries')`).Scan(&available); err != nil || !available {
		return err
	}
	const entries = `WITH rules AS (
 SELECT * FROM api_key_rules WHERE id='default'
 ), entries(path,value,updated_by) AS (
 SELECT 'apiKeys.allowSameAsMe',to_json(allow_same_as_me IS TRUE),updated_by_id FROM rules
 UNION ALL SELECT 'apiKeys.personalMaxDays',to_json(coalesce(personal_max_days,0)),updated_by_id FROM rules
 UNION ALL SELECT 'apiKeys.idleDisableDays',to_json(coalesce(idle_disable_days,0)),updated_by_id FROM rules
 UNION ALL SELECT 'apiKeys.personalDefaultDays',to_json(personal_default_days),updated_by_id FROM rules WHERE personal_default_days IS NOT NULL
 ) `
	var pending bool
	if err := conn.QueryRowContext(ctx, entries+`SELECT EXISTS (SELECT 1 FROM entries e WHERE NOT EXISTS (SELECT 1 FROM config_entries c WHERE c.path=e.path))`).Scan(&pending); err != nil || !pending {
		return err
	}
	lock, err := conn.ExecContext(ctx, `UPDATE config_meta SET revision=revision+1,updated_at=now() AT TIME ZONE 'UTC' WHERE id='store'`)
	if err != nil {
		return err
	}
	if n, err := lock.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return errors.New("The configuration store migration has not been applied.")
	}
	_, err = conn.ExecContext(ctx, entries+`INSERT INTO config_entries(path,value,updated_at,updated_by)
 SELECT path,value,now() AT TIME ZONE 'UTC',updated_by FROM entries ON CONFLICT(path) DO NOTHING`)
	return err
}
