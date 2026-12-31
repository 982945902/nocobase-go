package stockdb

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

func operation(kind, id, action string) grantOperation {
	return grantOperation{grantResource{kind, id}, action}
}

func rolePage(id string) grantOperation { return operation("page", id, "access") }

func newGrantUpgrade(name, journal string) authorizationUpgrade {
	return authorizationUpgrade{
		name: name, journal: journal, mappings: make(map[grantOperation][]grantOperation),
		humanOnly: make(map[grantOperation]bool), agentIDs: make(map[grantOperation]string),
	}
}

func (upgrade authorizationUpgrade) move(from, to grantOperation, page string, humanOnly bool) {
	upgrade.mappings[from] = []grantOperation{to}
	if page != "" {
		upgrade.mappings[from] = append(upgrade.mappings[from], rolePage(page))
	}
	if humanOnly {
		upgrade.humanOnly[to] = true
	}
}

func (upgrade authorizationUpgrade) migration(collection string) historicalMigration {
	step := historicalMigration{name: upgrade.name, grants: upgrade.run, journal: &upgrade}
	if collection != "" {
		step.statements = []string{`CREATE TABLE main.` + upgrade.journal + ` (
			key varchar(128) NOT NULL, value json NOT NULL, updated_at text NOT NULL,
			CONSTRAINT idx_` + upgrade.journal + `_key PRIMARY KEY (key)
		)`}
		step.created = []string{collection}
	}
	return step
}

var previousUserActions = map[string]string{
	"read": "view", "invite": "invite", "create": "create", "update": "edit", "delete": "delete",
	"disable": "disable", "enable": "enable", "assign-role": "assignRole", "reset-password": "resetPassword",
	"revoke-sessions": "revokeSessions",
}

func historicalUserGrants() historicalMigration {
	upgrade := newGrantUpgrade("202612130001_user_management_grants", "user_authorization_journal")
	upgrade.prepareGrants = prepareHistoricalUserGrants
	for old, action := range previousUserActions {
		from := operation("user", "*", old)
		page := ""
		if old == "read" {
			page = "settings.users"
		}
		upgrade.move(from, operation("resource", "users", action), page, action != "view")
		upgrade.agentIDs[from] = "user"
	}
	return upgrade.migration("userAuthorizationJournal")
}

func prepareHistoricalUserGrants(grants []wireGrant, digest bool) ([]wireGrant, error) {
	if !slices.ContainsFunc(grants, func(grant wireGrant) bool { return grant.Resource.Type == "user" }) {
		return grants, nil
	}
	var actions []string
	records := make(map[string][]string)
	result := make([]wireGrant, 0, len(grants))
	for _, grant := range grants {
		if grant.Resource.Type != "user" {
			result = append(result, grant)
			continue
		}
		for _, entry := range grant.Actions {
			action := entry.text("action")
			if _, supported := previousUserActions[action]; !supported || grant.Resource.ID == "" || (entry["policy"] != nil && string(entry["policy"]) != "null") {
				return nil, errors.New("resolve unsupported legacy user grant before migration")
			}
			ids := records[action]
			if len(ids) == 0 {
				actions = append(actions, action)
			}
			if !slices.Contains(ids, grant.Resource.ID) {
				records[action] = append(ids, grant.Resource.ID)
			}
		}
	}
	for _, action := range actions {
		ids := records[action]
		creation := action == "create" || action == "invite"
		if slices.Contains(ids, "*") {
			entry := wireAction{"action": grantRaw(action)}
			if !creation && !digest {
				entry["policy"] = json.RawMessage(`{"type":"composite","scopes":{"user":"allRecords"}}`)
			}
			result = append(result, wireGrant{Resource: grantResource{"user", "*"}, Actions: []wireAction{entry}})
			continue
		}
		if creation {
			return nil, errors.New("resolve targeted user creation grant before migration")
		}
		slices.Sort(ids)
		policy := grantRaw(struct {
			Scopes map[string]any `json:"scopes"`
			Type   string         `json:"type"`
		}{map[string]any{"user": map[string]any{"type": "records", "ids": ids}}, "composite"})
		entry := wireAction{"action": grantRaw(previousUserActions[action]), "policy": policy}
		result = append(result, wireGrant{Resource: grantResource{"resource", "users"}, Actions: []wireAction{entry}})
	}
	return result, nil
}

func historicalDataRuleGrants() historicalMigration {
	upgrade := newGrantUpgrade("202612130002_authorization_data_rules", "authorization_rule_journal")
	for _, resource := range [][2]string{{"default-access", "defaultAccess"}, {"sharing-rules", "sharingRules"}, {"restriction-rules", "restrictionRules"}} {
		for _, action := range [][2]string{{"read", "view"}, {"create", "create"}, {"update", "edit"}, {"delete", "delete"}} {
			page := ""
			if action[0] == "read" {
				page = "settings." + resource[1]
			}
			upgrade.move(operation("settings", "authorization."+resource[0], action[0]),
				operation("resource", "authorization."+resource[1], action[1]), page, true)
		}
	}
	upgrade.prepareRule = func(resource grantResource, actions []wireAction) (grantResource, []wireAction, error) {
		if !(resource.Type == "user" && resource.ID == "*" || (resource.Type == "composite" || resource.Type == "resource") && resource.ID == "users") {
			return resource, actions, nil
		}
		next := make([]wireAction, 0, len(actions))
		for _, entry := range actions {
			slot := entry.text("scopeKey")
			if slot != "" && slot != "user" && slot != "users" {
				return resource, nil, errors.New("resolve unknown user rule slot before migration")
			}
			action := entry.text("action")
			switch action {
			case "read", "update", "reset-password", "assign-role", "revoke-sessions":
				action = previousUserActions[action]
			}
			next = append(next, entry.with("action", action).with("scopeKey", "user"))
		}
		return grantResource{"resource", "users"}, next, nil
	}
	return upgrade.migration("authorizationRuleJournal")
}

func historicalPluginGrants() historicalMigration {
	upgrade := newGrantUpgrade("202612130002_authorization_plugin_grants", "authorization_plugin_grant_journal")
	upgrade.mappings[rolePage("*")] = []grantOperation{rolePage("*"), operation("resource", "databaseExplorer", "read"), operation("resource", "fileStorage", "read")}
	for _, entry := range []struct {
		kind, id, action, newID, newAction, page string
		human                                    bool
	}{
		{"page", "database-explorer", "access", "databaseExplorer", "read", "settings.databaseExplorer", false},
		{"page", "file-storage", "access", "fileStorage", "read", "settings.fileStorage", false},
		{"settings", "file-storage", "check", "fileStorage", "", "", false},
		{"settings", "apiKeys", "read", "", "", "settings.apiKeys", true},
		{"settings", "apiKeys", "manage", "", "", "", true},
		{"settings", "personalApiKeys", "create", "", "", "", true},
		{"settings", "authentication.settings", "read", "", "", "settings.authentication", true},
		{"settings", "config.application", "read", "", "", "settings.config", false},
		{"settings", "config.application", "update", "", "manage", "", false},
		{"settings", "foundation.plugins", "read", "", "", "settings.plugins", false},
		{"settings", "notification", "read", "", "", "settings.notifications", false},
		{"settings", "notification", "manage", "", "", "", false},
		{"settings", "scheduler.schedules", "read", "", "", "settings.schedules", false},
		{"settings", "scheduler.schedules", "manage", "", "", "", false},
		{"settings", "demoMode.configuration", "read", "", "", "settings.demoMode", false},
		{"settings", "demoMode.configuration", "configure", "", "manage", "", true},
		{"settings", "demoMode.data", "read", "", "", "settings.demoMode", false},
		{"settings", "demoMode.data", "manage", "", "", "", true},
		{"tableViews", "tableViews", "customize", "", "", "", false},
		{"tableViews", "tableViews", "publish", "", "", "", false},
		{"settings", "kb.indexing", "read", "", "", "", false},
		{"settings", "kb.indexing", "configure", "", "manage", "", true},
		{"settings", "kb.indexing", "rebuild", "", "", "", false},
	} {
		id, action := entry.newID, entry.newAction
		if id == "" {
			id = entry.id
		}
		if action == "" {
			action = entry.action
		}
		upgrade.move(operation(entry.kind, entry.id, entry.action), operation("resource", id, action), entry.page, entry.human)
	}
	for _, action := range []string{"read", "propose", "edit", "manage"} {
		for _, level := range []string{"related", "all"} {
			name := action + "." + level
			upgrade.move(operation("kb", "kb.knowledge", name), operation("resource", "kb.knowledge", name), "", action == "edit" || action == "manage")
		}
	}
	return upgrade.migration("authorizationPluginGrantJournal")
}

func historicalAgentGrants() historicalMigration {
	upgrade := newGrantUpgrade("202612130003_agent_access", "ag_authorization_journal")
	for _, entry := range [][2]string{{"agents", "agents"}, {"services", "models"}, {"runners", "runtimes"}, {"skills", "skills"}, {"prices", "usage"}} {
		id := "agents." + entry[0]
		upgrade.move(operation("settings", id, "read"), operation("resource", id, "read"), "settings."+entry[1], false)
		upgrade.move(operation("settings", id, "manage"), operation("resource", id, "manage"), "", entry[0] != "skills")
	}
	for _, action := range []string{"edit.related", "edit.all"} {
		upgrade.move(operation("agents", "agents.agents", action), operation("resource", "agents.workspace", action), "", false)
	}
	return upgrade.migration("agAuthorizationJournal")
}

func historicalRoleGrants() historicalMigration {
	upgrade := newGrantUpgrade("202612140001_authorization_role_grants", "authorization_role_grant_journal")
	upgrade.exactKeys = true
	for _, action := range [][2]string{{"read", "view"}, {"create", "create"}, {"update", "edit"}, {"delete", "delete"}, {"assign", "assign"}} {
		page := ""
		if action[0] == "read" {
			page = "settings.roles"
		}
		upgrade.move(operation("settings", "authorization.permission-sets", action[0]), operation("resource", "authorization.roles", action[1]), page, true)
	}
	return upgrade.migration("authorizationRoleGrantJournal")
}

func historicalMCPGrants() historicalMigration {
	upgrade := newGrantUpgrade("202612170001_ag_mcp_client_access", "ag_authorization_journal")
	upgrade.exactKeys = true
	for _, kind := range []string{"resource", "settings"} {
		upgrade.move(operation(kind, "agents.mcp", "use"), operation("resource", "agents.mcpClient", "use"), "", false)
	}
	return upgrade.migration("")
}

func dropHistoricalConfigGrants(ctx context.Context, conn grantStore, now time.Time) error {
	query := `SELECT id, key, grants FROM ` + conn.prefix + `authorization_permission_sets WHERE substr(key, 1, 11) <> 'system-key-' ORDER BY key`
	rows, err := readAuthorizationRows(ctx, conn, authorizationTables[0], query, nil)
	if err != nil {
		return err
	}
	for _, row := range rows {
		text := unwrapGrantJSON(row.text("grants"))
		if !json.Valid([]byte(text)) {
			return errors.New("invalid historical configuration grants")
		}
		if !strings.HasPrefix(strings.TrimSpace(text), "[") {
			continue
		}
		grants, err := decodeGrantJSON[[]json.RawMessage]([]byte(text))
		if err != nil {
			return err
		}
		kept := slices.DeleteFunc(grants, func(raw json.RawMessage) bool {
			var grant struct {
				Resource grantResource `json:"resource"`
			}
			if json.Unmarshal(raw, &grant) != nil {
				return false
			}
			resource := grant.Resource
			return resource.ID == "config.application" && (resource.Type == "resource" || resource.Type == "settings") || resource == (grantResource{"page", "settings.config"})
		})
		if len(grants) == len(kept) {
			continue
		}
		encoded, err := encodeGrantJSON(kept)
		if err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `UPDATE `+conn.prefix+`authorization_permission_sets SET grants = $1, revision = $2, updated_at = $3 WHERE id = $4`, string(grantRaw(encoded)), uuid.NewString(), sqliteTimestamp(now), row.id); err != nil {
			return err
		}
	}
	return nil
}
