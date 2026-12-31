package stockpg

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"nocobase.local/server/internal/migration"
)

// Keep the frozen migration's reference list in the trusted host. Neither
// configuration documents nor secret values are exposed to plugin callbacks.
var runnerReferences = []struct{ collection, projection string }{
	{"agRuns", "agent_id FROM ag_runs"},
	{"agSessions", "agent_id FROM ag_sessions"},
	{"agRunTokens", "agent_id FROM ag_run_tokens"},
	{"agRunRequests", "agent_id FROM ag_run_requests"},
	{"agRunRequests", "input_actor_id FROM ag_run_requests WHERE input_actor_kind='agent'"},
	{"agRunInputs", "actor_id FROM ag_run_inputs WHERE actor_kind='agent'"},
	{"agConversations", "agent_id FROM ag_conversations"},
	{"agConversations", "fallback_from_agent_id FROM ag_conversations"},
	{"agChatPreferences", "default_agent_id FROM ag_chat_preferences"},
	{"agAgentUsers", "agent_id FROM ag_agent_users"},
	{"agAgentChanges", "agent_id FROM ag_agent_changes WHERE action <> 'created' OR actor_user_id IS NOT NULL"},
	{"agSecrets", "scope_id FROM ag_secrets WHERE scope='agent'"},
	{"agSecretAudits", "scope_id FROM ag_secret_audits WHERE scope='agent'"},
	{"agSkillAttachments", "scope_id FROM ag_skill_attachments WHERE scope='agent'"},
	{"pmIssues", "executor_id FROM pm_issues WHERE executor_type='agent'"},
	{"pmComments", "author_id FROM pm_comments WHERE author_type='agent'"},
	{"pmComments", "deleted_by_id FROM pm_comments WHERE deleted_by_type='agent'"},
	{"pmActivities", "actor_id FROM pm_activities WHERE actor_type='agent'"},
	{"pmPlans", "created_by_id FROM pm_plans WHERE created_by_type='agent'"},
	{"pmPlans", "executed_by_id FROM pm_plans"},
	{"studioProjectInits", "agent_id FROM studio_project_inits"},
	{"studioDelegations", "agent_id FROM studio_delegations"},
	{"studioStageRunGuards", "agent_id FROM studio_stage_run_guards"},
	{"studioInboxNotices", "actor_id FROM studio_inbox_notices WHERE actor_type='agent'"},
}

var runnerDocuments = []struct{ collection, field, table, column string }{
	{"agSettings", "value", "ag_settings", "value"},
	{"pmComments", "origin", "pm_comments", "origin"},
	{"pmActivities", "details", "pm_activities", "details"},
	{"pmPlans", "proposer", "pm_plans", "proposer"},
	{"pmPlans", "sourceData", "pm_plans", "source_data"},
	{"pmPlanRows", "params", "pm_plan_rows", "params"},
	{"pmPlanRows", "result", "pm_plan_rows", "result"},
	{"studioSettings", "value", "studio_settings", "value"},
	{"studioStageRunGuards", "ruleConfig", "studio_stage_run_guards", "rule_config"},
	{"studioInboxNotices", "data", "studio_inbox_notices", "data"},
}

func protectRunnerIDs(value any, candidates map[string]bool) {
	switch v := value.(type) {
	case string:
		if _, ok := candidates[v]; ok {
			candidates[v] = true
		}
	case []any:
		for _, item := range v {
			protectRunnerIDs(item, candidates)
		}
	case map[string]any:
		for key, item := range v {
			protectRunnerIDs(key, candidates)
			protectRunnerIDs(item, candidates)
		}
	}
}

func retirePendingRunners(ctx context.Context, conn migration.Conn) error {
	const pending = `source='runner' AND status='pending'`
	rows, err := conn.QueryContext(ctx, `SELECT id FROM ag_agents WHERE `+pending+` ORDER BY id FOR UPDATE`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil || len(ids) == 0 {
		return err
	}
	collections, err := readCollections(ctx, conn, 0)
	if err != nil {
		return err
	}
	candidates := make(map[string]bool, len(ids))
	for _, id := range ids {
		candidates[id] = false
	}
	var refs []string
	for _, ref := range runnerReferences {
		if collections[ref.collection] {
			refs = append(refs, "SELECT "+ref.projection)
		}
	}
	if len(refs) != 0 {
		rows, err := conn.QueryContext(ctx, `SELECT id FROM ag_agents WHERE `+pending+` AND id IN (`+strings.Join(refs, " UNION ALL ")+")")
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			candidates[id] = true
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	for _, ref := range runnerDocuments {
		if !collections[ref.collection] {
			continue
		}
		rows, err := conn.QueryContext(ctx, `SELECT to_json(`+ref.column+`)::text FROM `+ref.table+` WHERE `+ref.column+` IS NOT NULL`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var raw []byte
			if err := rows.Scan(&raw); err != nil {
				rows.Close()
				return err
			}
			var value any
			err := json.Unmarshal(raw, &value)
			if text, ok := value.(string); ok && err == nil {
				err = json.Unmarshal([]byte(text), &value)
			}
			if err != nil {
				rows.Close()
				return fmt.Errorf("Cannot classify runner agents: invalid JSON in %s.%s.", ref.collection, ref.field)
			}
			protectRunnerIDs(value, candidates)
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	var disable, remove []string
	for _, id := range ids {
		if candidates[id] {
			disable = append(disable, id)
		} else {
			remove = append(remove, id)
		}
	}
	for _, op := range []struct {
		stmt string
		ids  []string
	}{{`UPDATE ag_agents SET status='disabled'`, disable}, {`DELETE FROM ag_agents`, remove}} {
		for batch := range slices.Chunk(op.ids, 200) {
			raw, err := json.Marshal(batch)
			if err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, op.stmt+` WHERE `+pending+` AND id IN (SELECT jsonb_array_elements_text($1::jsonb))`, string(raw)); err != nil {
				return err
			}
		}
	}
	return nil
}
