package stockdb

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

var earlyHistoricalMigrations = []historicalMigration{
	{
		name: "202610240051_web_push_subscriptions",
		statements: []string{
			`CREATE TABLE main.web_push_subscriptions (
				id varchar(64) NOT NULL, user_id varchar(64) NOT NULL, endpoint_hash varchar(64) NOT NULL,
				subscription_sealed text NOT NULL, name varchar(100) NOT NULL, locale varchar(100) NOT NULL,
				enabled boolean NOT NULL DEFAULT '1', created_at text NOT NULL, updated_at text NOT NULL,
				CONSTRAINT idx_web_push_subscriptions_id PRIMARY KEY (id)
			)`,
			`CREATE UNIQUE INDEX main.idx_web_push_subscriptions_endpoint_hash ON web_push_subscriptions (endpoint_hash)`,
			`CREATE INDEX main.idx_web_push_subscriptions_user_id ON web_push_subscriptions (user_id)`,
		},
		created: []string{"webPushSubscriptions"},
	},
	{
		name: "202612110001_ag_model_usage_day",
		statements: []string{
			`ALTER TABLE main.ag_model_usage ADD COLUMN day varchar(10) NULL`,
			`UPDATE main.ag_model_usage SET day = CASE WHEN typeof(created_at) IN ('integer', 'real')
				THEN strftime('%Y-%m-%d', created_at / 1000.0, 'unixepoch')
				ELSE date(created_at) END WHERE day IS NULL`,
		},
		altered:  []collectionFields{{"agModelUsage", map[string]string{"day": "string"}}},
		backfill: requireHistoricalUsageDates,
	},
	{
		name: "202612120001_notification_query_indexes",
		statements: []string{
			`CREATE INDEX main.notification_deliveries_recipient_idx ON notification_deliveries (recipient_key)`,
			`CREATE INDEX main.notification_deliveries_channel_created_idx ON notification_deliveries (channel_name, created_at)`,
			`CREATE INDEX main.notification_deliveries_lease_idx ON notification_deliveries (status, lease_expires_at)`,
			`CREATE INDEX main.notification_dispatches_created_idx ON notification_dispatches (created_at, id)`,
			`CREATE INDEX main.notification_dispatches_kind_created_idx ON notification_dispatches (kind, created_at)`,
			`CREATE INDEX main.notification_dispatches_source_reference_idx ON notification_dispatches (source_reference_id)`,
			`CREATE INDEX main.notification_preferences_kind_user_idx ON notification_preferences (kind, user_id)`,
		},
	},
	historicalUserGrants(),
	historicalDataRuleGrants(),
	historicalPluginGrants(),
	historicalAgentGrants(),
	{
		name: "202612130003_user_record_scopes",
		statements: []string{
			`ALTER TABLE main.user ADD COLUMN department_id varchar(128) NULL`,
			`ALTER TABLE main.user ADD COLUMN is_protected boolean NOT NULL DEFAULT '0'`,
			`ALTER TABLE main.user ADD COLUMN level varchar(64) NOT NULL DEFAULT 'member'`,
		},
		altered: []collectionFields{{"user", map[string]string{"departmentId": "string", "isProtected": "boolean", "level": "string"}}},
	},
	historicalRoleGrants(),
	{
		name:       "202612150001_ag_agent_action_scope",
		statements: []string{`ALTER TABLE main.ag_agents ADD COLUMN action_scope varchar(32) NULL`},
		altered:    []collectionFields{{"agAgents", map[string]string{"actionScope": "string"}}},
	},
	{
		name:   "202612150001_config_access_grants",
		grants: dropHistoricalConfigGrants,
	},
	historicalMCPGrants(),
	{
		name: "202612180002_user_directory_indexes",
		statements: []string{
			`CREATE INDEX main.user_inv_status_created_id ON user_invitations (status, created_at, id)`,
			`CREATE INDEX main.user_department_idx ON user (department_id)`,
			`CREATE INDEX main.user_protected_idx ON user (is_protected)`,
			`CREATE INDEX main.user_level_idx ON user (level)`,
		},
	},
	{
		name: "202612180003_add_user_last_disabled_at",
		statements: []string{
			`ALTER TABLE main.user ADD COLUMN last_disabled_at text NULL`,
			`UPDATE main.user SET last_disabled_at = strftime('%Y-%m-%dT%H:%M:%f', disabled_at) WHERE disabled_at IS NOT NULL`,
		},
		altered:  []collectionFields{{"user", map[string]string{"lastDisabledAt": "datetime"}}},
		backfill: requireHistoricalDisabledDates,
	},
	{
		name: "202612180004_index_authentication_people",
		statements: []string{
			`CREATE INDEX main.usr_live_created ON user (kind, deleted_at, created_at)`,
			`CREATE INDEX main.usr_live_name ON user (kind, deleted_at, name)`,
		},
	},
}

func requireHistoricalDisabledDates(ctx context.Context, conn *sql.Conn, _ time.Time) error {
	var invalid bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM main.user WHERE disabled_at IS NOT NULL AND last_disabled_at IS NULL)`).Scan(&invalid); err != nil {
		return err
	}
	if invalid {
		return errors.New("invalid historical account disable timestamp")
	}
	return nil
}

func requireHistoricalUsageDates(ctx context.Context, conn *sql.Conn, _ time.Time) error {
	var invalid bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM main.ag_model_usage WHERE day IS NULL)`).Scan(&invalid); err != nil {
		return err
	}
	if invalid {
		return errors.New("invalid model usage creation date")
	}
	return nil
}
