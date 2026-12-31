package roster

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/google/uuid"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/database"
)

var historyFields = []string{"name", "description", "status", "modelEntries", "chat", "toolPolicy", "instructions", "actionScope", "actions", "chatRoles"}

type runnerInput struct {
	Tool         *string         `json:"tool"`
	Model        *string         `json:"model"`
	DisplayModel *string         `json:"displayModel"`
	Description  *string         `json:"description"`
	Effort       json.RawMessage `json:"effort"`
	ActionScope  *string         `json:"actionScope"`
	Actions      []string        `json:"actions"`
}

// ServiceAgentInput contains the catalog model and the initial user settings for its agent.
type ServiceAgentInput struct {
	Model       string   `json:"model"`
	Label       string   `json:"-"`
	Description *string  `json:"description"`
	Effort      *string  `json:"effort"`
	ActionScope *string  `json:"actionScope"`
	ChatRoles   []string `json:"chatRoles"`
	Actions     []string `json:"actions"`
	Enabled     *bool    `json:"enabled"`
}

type serviceInput struct {
	Service string              `json:"modelService"`
	Agents  []ServiceAgentInput `json:"agents"`
}

type patchInput struct {
	Revision       int             `json:"expectedRevision"`
	Name           *string         `json:"name"`
	Description    json.RawMessage `json:"description"`
	Effort         json.RawMessage `json:"effort"`
	ActionScope    *string         `json:"actionScope"`
	Actions        []string        `json:"actions"`
	Enabled        *bool           `json:"enabled"`
	ChatRoles      json.RawMessage `json:"chatRoles"`
	WebSearch      *bool           `json:"webSearch"`
	PermissionMode *string         `json:"permissionMode"`
}

func invalid(message string, details map[string]any) error {
	return problem(apierror.InvalidArgument, "INVALID_REQUEST", message, details)
}
func revisionConflict(revision int) error {
	return problem(apierror.Aborted, "REVISION_CONFLICT", "The agent was changed by someone else since you opened it. Reload it to see what changed, then make your change again.", map[string]any{"revision": revision})
}
func changeIDs(configured func() (string, error)) func() (string, error) {
	if configured != nil {
		return configured
	}
	return func() (string, error) { return uuid.NewString(), nil }
}

func snapshotChange(ctx context.Context, tx *sql.Tx, id string, revision int, action, actor string, changes []map[string]any, now string, generateID func() (string, error)) error {
	changeID, err := generateID()
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO "ag_agent_changes" ("id","agent_id","revision","action","actor_user_id","changes","created_at") VALUES (?,?,?,?,?,?,?)`, changeID, id, revision, action, cleanText(actor), jsonValue(changes), database.UTCDateTime(now))
	return err
}

func writeDefinition(ctx context.Context, db *sql.DB, tx *sql.Tx, values map[string]any, storedEntries any, now string, allowRestore bool) (int, error) {
	// A deleted Chat Agent retains the ID and creation time used by past conversations.
	statement := `INSERT INTO ag_agents
 (id,name,description,type,source,status,tool,model,model_entries,action_scope,actions,owner_user_id,access,max_concurrent_runs,max_attempts,chat_roles,last_reported_at,created_at,updated_at)
 VALUES (?,?,?,?,?,?,?,?,?,?,?,'system','everyone',100,3,?,?,?,?)`
	args := []any{values["id"], values["name"], values["description"], values["type"], values["source"], values["status"], values["tool"], values["model"], jsonValue(storedEntries), values["actionScope"], jsonValue(values["actions"]), jsonNullable(values["chatRoles"]), values["lastReportedAt"], database.UTCDateTime(now), database.UTCDateTime(now)}
	var revision int
	if database.IsOracle(db) {
		statement = `MERGE INTO "ag_agents" a USING (SELECT ? AS "id", ? AS "name", ? AS "description", ? AS "type", ? AS "source", ? AS "status", ? AS "tool", ? AS "model", ? AS "model_entries", ? AS "action_scope", ? AS "actions", ? AS "chat_roles", ? AS "last_reported_at", ? AS "created_at", ? AS "updated_at" FROM dual) v ON (a."id"=v."id")`
		if allowRestore {
			statement += ` WHEN MATCHED THEN UPDATE SET a."name"=v."name",a."description"=v."description",a."type"=v."type",a."source"=v."source",a."status"=v."status",a."tool"=v."tool",a."model"=v."model",a."model_entries"=v."model_entries",a."action_scope"=v."action_scope",a."actions"=v."actions",a."chat_roles"=v."chat_roles",a."last_reported_at"=v."last_reported_at",a."updated_at"=v."updated_at",a."archived_at"=NULL,a."deleted_at"=NULL,a."name_text"=NULL,a."description_text"=NULL,a."avatar"=NULL,a."instructions"=NULL,a."tool_policy"=NULL,a."runner_ids"='[]',a."access"='everyone',a."owner_user_id"='system',a."max_concurrent_runs"=100,a."max_attempts"=3,a."revision"=a."revision"+1 WHERE a."deleted_at" IS NOT NULL`
		}
		statement += ` WHEN NOT MATCHED THEN INSERT ("id","name","description","type","source","status","tool","model","model_entries","action_scope","actions","owner_user_id","access","max_concurrent_runs","max_attempts","chat_roles","last_reported_at","created_at","updated_at") VALUES (v."id",v."name",v."description",v."type",v."source",v."status",v."tool",v."model",v."model_entries",v."action_scope",v."actions",'system','everyone',100,3,v."chat_roles",v."last_reported_at",v."created_at",v."updated_at")`
		result, err := tx.ExecContext(ctx, statement, args...)
		if err != nil {
			return 0, err
		}
		changed, err := result.RowsAffected()
		if err != nil || changed == 0 {
			return 0, err
		}
		err = tx.QueryRowContext(ctx, `SELECT "revision" FROM "ag_agents" WHERE "id"=?`, values["id"]).Scan(&revision)
		return revision, err
	}
	if database.IsMySQL(db) {
		// Keep deleted_at intact until the last assignment, since each assignment sees earlier ones.
		conflict := ` ON DUPLICATE KEY UPDATE id=id`
		if allowRestore {
			var assignments []string
			for _, column := range []string{"name", "description", "type", "source", "status", "tool", "model", "model_entries", "action_scope", "actions", "chat_roles", "last_reported_at", "updated_at", "access", "owner_user_id", "max_concurrent_runs", "max_attempts"} {
				assignments = append(assignments, column+"=IF(deleted_at IS NOT NULL,VALUES("+column+"),"+column+")")
			}
			for _, column := range []string{"archived_at", "name_text", "description_text", "avatar", "instructions", "tool_policy"} {
				assignments = append(assignments, column+"=IF(deleted_at IS NOT NULL,NULL,"+column+")")
			}
			conflict = ` ON DUPLICATE KEY UPDATE ` + strings.Join(assignments, ",") + `,runner_ids=IF(deleted_at IS NOT NULL,'[]',runner_ids),revision=revision+(deleted_at IS NOT NULL),deleted_at=NULL`
		}
		result, err := tx.ExecContext(ctx, statement+conflict, args...)
		if err != nil {
			return 0, err
		}
		changed, err := result.RowsAffected()
		if err != nil || changed == 0 {
			return 0, err
		}
		err = tx.QueryRowContext(ctx, `SELECT revision FROM ag_agents WHERE id=?`, values["id"]).Scan(&revision)
		return revision, err
	}
	if allowRestore {
		statement += ` ON CONFLICT (id) DO UPDATE SET name=excluded.name,description=excluded.description,type=excluded.type,source=excluded.source,status=excluded.status,tool=excluded.tool,model=excluded.model,model_entries=excluded.model_entries,action_scope=excluded.action_scope,actions=excluded.actions,chat_roles=excluded.chat_roles,last_reported_at=excluded.last_reported_at,updated_at=excluded.updated_at,archived_at=NULL,deleted_at=NULL,name_text=NULL,description_text=NULL,avatar=NULL,instructions=NULL,tool_policy=NULL,runner_ids='[]',access='everyone',owner_user_id='system',max_concurrent_runs=100,max_attempts=3,revision=ag_agents.revision+1 WHERE ag_agents.deleted_at IS NOT NULL`
	} else {
		statement += ` ON CONFLICT (id) DO NOTHING`
	}
	err := tx.QueryRowContext(ctx, statement+` RETURNING revision`, args...).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return revision, err
}

func actionScope(value *string, actions []string) string {
	if value != nil {
		return *value
	}
	if actions != nil {
		return "custom"
	}
	return "caller_business"
}

// CreateServiceAgents creates or restores model-backed agents using the caller's transaction.
func CreateServiceAgents(ctx context.Context, h *host.Host, tx *sql.Tx, serviceName, serviceTitle, actorID string, entries []ServiceAgentInput) ([]map[string]any, error) {
	db := h.DB
	if len(entries) > 0 && database.IsOracle(db) {
		// A first definition has no row to lock. Serialize concurrent merges.
		if _, err := tx.ExecContext(ctx, `LOCK TABLE "ag_agents" IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return nil, err
		}
	}
	generateID := changeIDs(h.GenerateID)
	var defaults []string
	now := nowText()
	result := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		id := ChatAgentID(serviceName, entry.Model)
		label := entry.Label
		if label == "" {
			label = entry.Model
		}
		description := pointerText(entry.Description)
		var roles any
		if values := normalizeRoles(entry.ChatRoles); len(values) > 0 {
			roles = values
		}
		status := "enabled"
		if entry.Enabled != nil && !*entry.Enabled {
			status = "disabled"
		}
		var actions []string
		if entry.Actions != nil {
			actions = cleanList(entry.Actions)
		} else {
			if defaults == nil {
				defaults = defaultActions(h)
			}
			actions = defaults
		}
		values := map[string]any{"id": id, "name": limitText(serviceTitle+" · "+label, 200), "description": description, "type": "online", "source": "service", "status": status, "model": entry.Model, "actionScope": actionScope(entry.ActionScope, entry.Actions), "actions": actions, "chatRoles": roles}
		stored := []map[string]any{{"modelService": serviceName, "model": entry.Model, "effort": pointerText(entry.Effort), "webSearch": true}}
		revision, err := writeDefinition(ctx, db, tx, values, stored, now, true)
		if err != nil {
			return nil, err
		}
		if revision == 0 {
			return nil, invalid(serviceTitle+" · "+entry.Model+" is already a Chat Agent.", map[string]any{"reason": "AGENT_EXISTS", "field": "agents"})
		}
		if err = snapshotChange(ctx, tx, id, revision, "created", actorID, []map[string]any{}, now, generateID); err != nil {
			return nil, err
		}
		value, err := required(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		result = append(result, value)
	}
	return result, nil
}

func createRunner(ctx context.Context, h *host.Host, tx *sql.Tx, in runnerInput, actorID string) (map[string]any, error) {
	tool, model := *in.Tool, *in.Model
	var effort any
	if in.Effort == nil {
		effort = initialEffort(tool)
	} else {
		value, err := optionalText(in.Effort, "effort", 32)
		if err != nil {
			return nil, err
		}
		effort = value
		if err = checkEffort(tool, str(effort)); err != nil {
			return nil, err
		}
	}
	id := RunnerAgentID(tool, model)
	var display string
	if in.DisplayModel != nil {
		display = *in.DisplayModel
	}
	base := runnerName(tool, model, display)
	name := base
	rows, err := tx.QueryContext(ctx, `SELECT name FROM ag_agents WHERE deleted_at IS NULL AND substr(name,1,?)=?`, len([]rune(base)), base)
	if err != nil {
		return nil, err
	}
	taken := map[string]bool{}
	for rows.Next() {
		var value string
		if err = rows.Scan(&value); err != nil {
			rows.Close()
			return nil, err
		}
		taken[value] = true
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if taken[name] {
		if tool == "opencode" || tool == "pi" {
			if provider, _, ok := strings.Cut(normalizedModel(tool, model), "/"); ok && provider != "" {
				name += " (" + sanitizeAgentName(provider) + ")"
			}
		}
		base = name
		for suffix := 2; taken[name]; suffix++ {
			name = fmt.Sprintf("%s #%d", base, suffix)
		}
	}
	now := nowText()
	var storedModel any
	if model != "" {
		storedModel = model
	}
	var actions []string
	if in.Actions == nil {
		actions = defaultActions(h)
	} else {
		actions = cleanList(in.Actions)
	}
	values := map[string]any{"id": id, "name": name, "description": pointerText(in.Description), "type": "runner", "source": "runner", "status": "enabled", "tool": tool, "model": storedModel, "actionScope": actionScope(in.ActionScope, in.Actions), "actions": actions, "lastReportedAt": database.UTCDateTime(now)}
	entries := []map[string]any{{"tool": tool, "model": storedModel, "effort": effort}}
	revision, err := writeDefinition(ctx, h.DB, tx, values, entries, now, false)
	if err != nil {
		return nil, err
	}
	if revision == 0 {
		return nil, invalid("An agent for this tool and model already exists: enable it from the agent list instead.", map[string]any{"reason": "AGENT_EXISTS"})
	}
	if err = snapshotChange(ctx, tx, id, revision, "created", actorID, []map[string]any{}, now, changeIDs(h.GenerateID)); err != nil {
		return nil, err
	}
	return required(ctx, tx, id)
}

func pointerText(value *string) any {
	if value == nil {
		return nil
	}
	return cleanText(*value)
}
func optionalText(raw json.RawMessage, field string, max int) (any, error) {
	var value *string
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, input(field, "Expected a string or null.")
	}
	if value != nil && len([]rune(*value)) > max {
		return nil, input(field, "Text is too long.")
	}
	return pointerText(value), nil
}
func limitText(text string, max int) string {
	chars := []rune(text)
	if len(chars) > max {
		return string(chars[:max])
	}
	return text
}

func checkEffort(tool, effort string) error {
	if effort == "" {
		return nil
	}
	allowed := effortOptions[tool]
	if tool == "" {
		allowed = reasoning
	}
	if slices.Contains(allowed, effort) {
		return nil
	}
	message := fmt.Sprintf("%s takes no reasoning effort %s: use one of %s.", tool, effort, strings.Join(allowed, ", "))
	if tool == "" {
		message = fmt.Sprintf("A Chat Agent takes no thinking level %s: use one of %s.", effort, strings.Join(allowed, ", "))
	}
	return invalid(message, map[string]any{"reason": "EFFORT_UNSUPPORTED"})
}

func lockDefinition(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, `UPDATE ag_agents SET id=id WHERE id=?`, id)
	return err
}
func teamDefault(ctx context.Context, tx databaseQuery) (string, error) {
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT "value" FROM "ag_settings" WHERE "key"='chat'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return str(object(raw)["defaultAgentId"]), err
}

func patchAgent(ctx context.Context, tx *sql.Tx, id, actor string, in patchInput, generateID func() (string, error)) (map[string]any, error) {
	if err := lockDefinition(ctx, tx, id); err != nil {
		return nil, err
	}
	before, err := required(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if before["source"] == "system" {
		return nil, invalid("This agent is kept by the application: change it in the application’s settings.", map[string]any{"reason": "AGENT_MANAGED"})
	}
	chat := before["source"] == "service"
	var effort any
	if in.Effort != nil {
		effort, err = optionalText(in.Effort, "effort", 32)
		if err != nil {
			return nil, err
		}
		if chat || len(entriesOf(before)) > 0 {
			tool := str(before["tool"])
			if !chat {
				tool = str(entriesOf(before)[0]["tool"])
			}
			if err = checkEffort(tool, str(effort)); err != nil {
				return nil, err
			}
		}
	}
	if chat && in.PermissionMode != nil {
		return nil, invalid("A Chat Agent has no coding tool permissions.", map[string]any{"reason": "FIELD_UNSUPPORTED", "field": "permissionMode"})
	}
	if !chat && in.WebSearch != nil {
		return nil, invalid("A Coding Agent searches the web through its tool.", map[string]any{"reason": "FIELD_UNSUPPORTED", "field": "webSearch"})
	}
	if before["revision"] != in.Revision {
		return nil, revisionConflict(before["revision"].(int))
	}
	after := make(map[string]any, len(before))
	for k, v := range before {
		after[k] = v
	}
	if in.ChatRoles != nil {
		var roleValues []string
		if err = json.Unmarshal(in.ChatRoles, &roleValues); err != nil {
			return nil, input("chatRoles", "Expected an array of role keys or null.")
		}
		if err = validateRoles(roleValues); err != nil {
			return nil, err
		}
		after["chatRoles"] = nil
		if roles := normalizeRoles(roleValues); len(roles) > 0 {
			defaultID, err := teamDefault(ctx, tx)
			if err != nil {
				return nil, err
			}
			if id == defaultID {
				return nil, invalid("The team default agent must stay open to everyone: choose another team default first.", map[string]any{"field": "chatRoles", "reason": "AGENT_TEAM_DEFAULT"})
			}
			after["chatRoles"] = roles
		}
	}
	if in.Description != nil {
		description, err := optionalText(in.Description, "description", 10000)
		if err != nil {
			return nil, err
		}
		after["description"] = description
		if before["description"] != description {
			after["descriptionText"] = nil
		}
	}
	if in.Name != nil {
		after["nameText"] = nil
		name := strings.TrimSpace(*in.Name)
		if len([]rune(name)) > 200 {
			return nil, input("name", "Text is too long.")
		}
		if name == "" {
			if !chat {
				name = runnerName(str(before["tool"]), str(before["model"]), "")
			} else if model, ok := before["chat"].(map[string]any); ok {
				serviceName, modelName := str(model["modelService"]), str(model["model"])
				service, err := getModelService(ctx, tx, serviceName)
				if err != nil {
					return nil, err
				}
				title, label := serviceName, modelName
				if service != nil {
					title = service.title
					if offered := service.models[modelName]; str(offered["label"]) != "" {
						label = str(offered["label"])
					}
				}
				name = limitText(title+" · "+label, 200)
			}
		}
		if name != "" {
			after["name"] = name
		}
	}
	if in.Enabled != nil {
		after["status"] = "disabled"
		if *in.Enabled {
			after["status"] = "enabled"
		}
	}
	if in.ActionScope != nil {
		after["actionScope"] = *in.ActionScope
	}
	if in.Actions != nil {
		after["actions"] = cleanList(in.Actions)
	}
	if in.PermissionMode != nil {
		policy := map[string]any{}
		if existing, ok := before["toolPolicy"].(map[string]any); ok {
			for k, v := range existing {
				policy[k] = v
			}
		}
		policy["permissionMode"] = *in.PermissionMode
		after["toolPolicy"] = policy
	}
	var storedEntries any = entriesOf(before)
	if existing, ok := before["chat"].(map[string]any); ok {
		model := map[string]any{}
		for k, v := range existing {
			model[k] = v
		}
		if in.WebSearch != nil {
			model["webSearch"] = *in.WebSearch
		}
		if in.Effort != nil {
			model["effort"] = effort
		}
		after["chat"] = model
		storedEntries = []map[string]any{model}
	} else if entries := entriesOf(before); len(entries) > 0 && in.Effort != nil {
		copied := slices.Clone(entries)
		first := map[string]any{}
		for k, v := range copied[0] {
			first[k] = v
		}
		first["effort"] = effort
		copied[0] = first
		after["modelEntries"] = copied
		storedEntries = copied
	}
	changes := make([]map[string]any, 0)
	for _, key := range historyFields {
		previous, next := before[key], after[key]
		equal := reflect.DeepEqual(previous, next)
		if a, ok := previous.([]string); ok {
			if b, ok := next.([]string); ok {
				equal = len(a) == len(b)
				for _, v := range a {
					equal = equal && slices.Contains(b, v)
				}
			}
		}
		if !equal {
			changes = append(changes, map[string]any{"field": key, "before": previous, "after": next})
		}
	}
	if len(changes) == 0 {
		return before, nil
	}
	now := nowText()
	_, err = tx.ExecContext(ctx, `UPDATE ag_agents SET name=?,name_text=?,description=?,description_text=?,status=?,model_entries=?,tool_policy=?,action_scope=?,actions=?,chat_roles=?,revision=revision+1,updated_at=? WHERE id=? AND revision=?`, after["name"], jsonNullable(after["nameText"]), after["description"], jsonNullable(after["descriptionText"]), after["status"], jsonValue(storedEntries), jsonNullable(after["toolPolicy"]), after["actionScope"], jsonValue(after["actions"]), jsonNullable(after["chatRoles"]), database.UTCDateTime(now), id, in.Revision)
	if err != nil {
		return nil, err
	}
	action := "updated"
	if before["status"] != after["status"] {
		action = str(after["status"])
	}
	if action == "disabled" {
		if err = withdrawQueued(ctx, tx, id, actor, now); err != nil {
			return nil, err
		}
	}
	if err = snapshotChange(ctx, tx, id, in.Revision+1, action, actor, changes, now, generateID); err != nil {
		return nil, err
	}
	return required(ctx, tx, id)
}

func deleteAgent(ctx context.Context, tx *sql.Tx, id, actor string, generateID func() (string, error)) error {
	if err := lockDefinition(ctx, tx, id); err != nil {
		return err
	}
	before, err := required(ctx, tx, id)
	if err != nil {
		return err
	}
	if before["source"] != "service" {
		return invalid("Only a Chat Agent is removed: disable a Coding Agent instead.", map[string]any{"reason": "AGENT_MANAGED"})
	}
	defaultID, err := teamDefault(ctx, tx)
	if err != nil {
		return err
	}
	if id == defaultID {
		return invalid("This agent is the team default: choose another team default first.", map[string]any{"reason": "AGENT_TEAM_DEFAULT"})
	}
	now := nowText()
	_, err = tx.ExecContext(ctx, `UPDATE ag_agents SET status='disabled',deleted_at=?,updated_at=?,revision=revision+1 WHERE id=?`, database.UTCDateTime(now), database.UTCDateTime(now), id)
	if err != nil {
		return err
	}
	return snapshotChange(ctx, tx, id, before["revision"].(int)+1, "archived", actor, []map[string]any{}, now, generateID)
}
