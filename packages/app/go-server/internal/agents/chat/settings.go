package chat

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strings"

	"nocobase.local/server/internal/agents/models"
	"nocobase.local/server/internal/agents/roster"
	"nocobase.local/server/internal/agents/runs"
	"nocobase.local/server/internal/agents/usage"
	"nocobase.local/server/internal/database"
)

func (s *service) setting(ctx context.Context, key string) (object, error) {
	var v sql.NullString
	err := s.h.DB.QueryRowContext(ctx, `SELECT "value" FROM "ag_settings" WHERE "key"=?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return jsonObject(v), err
}
func (s *service) hasSource(source string) bool { return s.options.Sources[source] }
func (s *service) readPreferences(ctx context.Context, user string) (object, error) {
	return preferencesOf(ctx, s.h.DB, user)
}
func preferencesOf(ctx context.Context, q databaseQuery, user string) (object, error) {
	var agent, runner, effort sql.NullString
	err := q.QueryRowContext(ctx, `SELECT "default_agent_id","runner_preference","effort" FROM "ag_chat_preferences" WHERE "user_id"=?`, user).Scan(&agent, &runner, &effort)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	if runner.String != "personal" && runner.String != "team" {
		runner.String = "auto"
	}
	return object{"defaultAgentId": nullable(agent), "runnerPreference": runner.String, "effort": nullable(effort)}, err
}
func (s *service) preferences(w http.ResponseWriter, r *http.Request, a actor) error {
	v, err := s.readPreferences(r.Context(), a.id)
	if err != nil {
		return err
	}
	return response(w, 200, v)
}
func (s *service) patchPreferences(w http.ResponseWriter, r *http.Request, a actor) error {
	var in object
	if err := body(w, r, &in); err != nil {
		return err
	}
	ctx := r.Context()
	for key, value := range in {
		switch key {
		case "defaultAgentId":
			if value == nil {
				continue
			}
			id := text(value)
			if id == "" || !length(id, 64) {
				return invalid("Invalid defaultAgentId.")
			}
			if id == "online" {
				if _, err := models.SelectPanel(ctx, s.h, a.perms, nil, nil); err != nil {
					return err
				}
			} else {
				agent, err := s.checkedAgent(ctx, a, id)
				if err != nil {
					return err
				}
				if chat := obj(agent["chat"]); chat != nil {
					if _, err := models.SelectPanel(ctx, s.h, a.perms, nil, &models.ModelRef{ModelService: text(chat["modelService"]), Model: text(chat["model"])}); err != nil {
						return err
					}
				}
			}
		case "runnerPreference":
			if !slices.Contains([]string{"auto", "personal", "team"}, text(value)) {
				return invalid("Invalid runnerPreference.")
			}
		case "effort":
			if value != nil && !slices.Contains([]string{"off", "minimal", "low", "medium", "high", "xhigh", "max", "ultra"}, text(value)) {
				return invalid("Invalid effort.")
			}
		default:
			return invalid("Unknown field " + key + ".")
		}
	}
	v, err := transact(ctx, s.h.DB, func(tx *sql.Tx) (object, error) {
		if len(in) == 0 {
			return preferencesOf(ctx, tx, a.id)
		}
		const insert = `INSERT INTO "ag_chat_preferences" ("user_id","updated_at") VALUES (?,?)`
		ensureRow := insert + ` ON CONFLICT ("user_id") DO NOTHING`
		switch {
		case database.IsMySQL(s.h.DB):
			ensureRow = insert + ` ON DUPLICATE KEY UPDATE "user_id"="ag_chat_preferences"."user_id"`
		case database.IsOracle(s.h.DB):
			// Serialize first writes for this user before checking whether a preferences row exists.
			var userID string
			if err := tx.QueryRowContext(ctx, `SELECT "id" FROM "user" WHERE "id"=? FOR UPDATE`, a.id).Scan(&userID); err != nil {
				return nil, err
			}
			ensureRow = `MERGE INTO "ag_chat_preferences" p USING (SELECT ? AS "user_id", ? AS "updated_at" FROM dual) v ON (p."user_id"=v."user_id") WHEN NOT MATCHED THEN INSERT ("user_id","updated_at") VALUES (v."user_id",v."updated_at")`
		}
		if _, err := tx.ExecContext(ctx, ensureRow, a.id, now()); err != nil {
			return nil, err
		}
		columns := map[string]string{"defaultAgentId": `"default_agent_id"`, "runnerPreference": `"runner_preference"`, "effort": `"effort"`}
		sets := []string{`"updated_at"=?`}
		args := []any{now()}
		for key, value := range in {
			if key == "runnerPreference" && value == "auto" {
				value = nil
			}
			sets = append(sets, columns[key]+"=?")
			args = append(args, value)
		}
		args = append(args, a.id)
		if _, err := tx.ExecContext(ctx, `UPDATE "ag_chat_preferences" SET `+strings.Join(sets, ",")+` WHERE "user_id"=?`, args...); err != nil {
			return nil, err
		}
		return preferencesOf(ctx, tx, a.id)
	})
	if err != nil {
		return err
	}
	return response(w, 200, v)
}
func (s *service) modelAgent(ctx context.Context, provider, model string) (object, error) {
	id := roster.ChatAgentID(provider, model)
	live, err := roster.Get(ctx, s.h.DB, id)
	if err != nil || live != nil {
		return live, err
	}
	var name string
	var avatar sql.NullString
	err = s.h.DB.QueryRowContext(ctx, `SELECT "name","avatar" FROM "ag_agents" WHERE "id"=? AND "source"='service'`, id).Scan(&name, &avatar)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return object{"id": id, "name": name, "avatar": nullable(avatar), "status": "disabled"}, nil
}

func applyModelDefaults(config object, choice models.PanelSelection, overrides object, switched bool) {
	if _, explicit := overrides["thinking"]; !explicit {
		if choice.Effort != nil && (switched || config["thinking"] == nil) {
			config["thinking"] = *choice.Effort
		} else if switched {
			config["thinking"] = "provider-default"
		}
	}
	if !choice.WebSearch {
		config["webSearch"] = false
	}
}

func configuration(c conversation) object {
	meta := jsonObject(c.metadata)
	key := "onlineAgent"
	if c.mode == "runner" {
		key = "runnerOnlineAgent"
	}
	stored := obj(obj(meta[key])["config"])
	v := object{"selectedModel": nil, "scope": []string{}, "tool": []string{}, "toolVersions": object{}, "systemPrompt": ""}
	if c.mode == "runner" {
		v["agentId"] = c.agent
	} else {
		v["agentId"] = "online"
		if c.provider.Valid && c.model.Valid {
			v["selectedModel"] = selectedModel{c.provider.String, c.model.String}
		}
	}
	for _, key := range []string{"scope", "thinking", "webSearch", "model", "tool", "toolVersions", "systemPrompt", "maxSteps", "skill", "variable"} {
		if value, ok := stored[key]; ok {
			v[key] = value
		}
	}
	return v
}
func (s *service) getConfig(w http.ResponseWriter, r *http.Request, a actor) error {
	c, err := owned(r.Context(), s.h.DB, queryID(r), a.id)
	if err != nil {
		return err
	}
	return response(w, 200, configuration(c))
}
func validateConfig(input object, patch bool) error {
	for key, value := range input {
		switch key {
		case "agentId":
			if text(value) == "" || !length(text(value), 64) {
				return invalid("Invalid agentId.")
			}
		case "scope":
			scopes, ok := value.([]any)
			if !ok {
				return invalid("Invalid scope.")
			}
			for _, scope := range scopes {
				if _, ok := scope.(string); !ok {
					return invalid("Invalid scope.")
				}
			}
		case "thinking":
			if !slices.Contains([]string{"provider-default", "none", "minimal", "low", "medium", "high", "xhigh"}, text(value)) {
				return invalid("Invalid thinking level.")
			}
		case "webSearch":
			if _, ok := value.(bool); !ok {
				return invalid("Invalid webSearch.")
			}
		case "context":
			context := obj(value)
			if context == nil {
				return invalid("Invalid context.")
			}
			if supplied, exists := context["variable"]; exists {
				if obj(supplied) == nil {
					return invalid("Business variables must be an object declared by a selected scope.")
				}
				return invalid("Business variables must be declared by the selected scopes.")
			}
			if len(context) != 0 {
				return invalid("Invalid context.")
			}
		case "refreshModels":
			if !patch || value != true || len(input) != 1 {
				return invalid("A model refresh must be the only configuration option.")
			}
		default:
			return invalid("Unknown config field " + key + ".")
		}
	}
	return nil
}

func (s *service) patchConfig(w http.ResponseWriter, r *http.Request, a actor) error {
	var in struct {
		Config object         `json:"config"`
		Model  *selectedModel `json:"selectedModel"`
	}
	if err := body(w, r, &in); err != nil {
		return err
	}
	if in.Config == nil {
		return invalid("config is required.")
	}
	ctx := r.Context()
	id := queryID(r)
	if err := validateConfig(in.Config, true); err != nil {
		return err
	}
	if change := text(in.Config["agentId"]); change != "" {
		if _, err := s.checkedAgent(ctx, a, change); err != nil {
			return err
		}
	}
	before, err := owned(ctx, s.h.DB, id, a.id)
	if err != nil {
		return err
	}
	if in.Model != nil && (in.Model.Provider == "" || in.Model.Model == "") {
		return invalid("Invalid selectedModel.")
	}
	current := before.panelModel()
	var defaults models.PanelSelection
	if current != nil {
		var requested *models.ModelRef
		if in.Model != nil {
			requested = &models.ModelRef{ModelService: in.Model.Provider, Model: in.Model.Model}
		}
		defaults, err = models.SelectPanel(ctx, s.h, a.perms, current, requested)
		if err != nil {
			return err
		}
	} else if in.Model != nil {
		if _, err := models.Select(ctx, s.h, a.id, in.Model.Provider, in.Model.Model); err != nil {
			return err
		}
	}
	c, err := transact(ctx, s.h.DB, func(tx *sql.Tx) (conversation, error) {
		c, err := lockOwned(ctx, tx, id, a.id)
		if err != nil {
			return c, err
		}
		if c.mode != before.mode || c.provider != before.provider || c.model != before.model {
			return c, conflict("The conversation configuration changed.")
		}
		if err := s.ensureIdle(ctx, tx, c); err != nil {
			return c, err
		}
		if in.Config["refreshModels"] == true {
			return c, invalid("This conversation does not have a scope-derived model list.")
		}
		key := "onlineAgent"
		if c.mode == "runner" {
			key = "runnerOnlineAgent"
		}
		meta := jsonObject(c.metadata)
		binding := obj(meta[key])
		if binding == nil {
			binding = object{"version": 1}
			meta[key] = binding
		}
		config := obj(binding["config"])
		if config == nil {
			config = object{}
			binding["config"] = config
		}
		for name, value := range in.Config {
			if name == "agentId" || name == "context" {
				continue
			}
			config[name] = value
		}
		agent, provider, model := c.agent, nullable(c.provider), nullable(c.model)
		if in.Model != nil {
			if c.mode != "online" {
				return c, invalid("Only Chat Agents can select a model.")
			}
			provider, model = in.Model.Provider, in.Model.Model
		}
		if current != nil {
			applyModelDefaults(config, defaults, in.Config, provider != nullable(c.provider) || model != nullable(c.model))
		}
		if requested := text(in.Config["agentId"]); requested != "" && requested != agent && !(c.mode == "online" && requested == "online") {
			if c.mode != "runner" || requested == "online" {
				return c, invalid("Use a new conversation to change its backend.")
			}
			agent = requested
		}
		_, err = tx.ExecContext(ctx, `UPDATE "ag_conversations" SET "metadata"=?,"model_service"=?,"model"=?,"agent_id"=?,"updated_at"=? WHERE "id"=?`, encode(meta), provider, model, agent, now(), id)
		if err != nil {
			return c, err
		}
		return owned(ctx, tx, id, a.id)
	})
	if err != nil {
		return err
	}
	s.changed(ctx, a.id, id, nil)
	return response(w, 200, configuration(c))
}
func supportsEffort(agent object, value string) bool {
	entries, _ := agent["modelEntries"].([]map[string]any)
	for _, entry := range entries {
		tool := text(entry["tool"])
		switch value {
		case "low", "medium", "high", "xhigh":
			if tool == "claude" || tool == "codex" || tool == "opencode" || tool == "pi" {
				return true
			}
		case "max":
			if tool == "claude" || tool == "codex" || tool == "opencode" {
				return true
			}
		case "minimal":
			if tool == "opencode" || tool == "pi" {
				return true
			}
		case "off":
			if tool == "pi" {
				return true
			}
		case "ultra":
			if tool == "codex" {
				return true
			}
		}
	}
	return false
}

func (s *service) runnerChoices(ctx context.Context, c conversation, agent object) ([]object, error) {
	options := []object{}
	if c.mode != "runner" || agent == nil || !roster.MayInvoke(agent, c.owner) {
		return options, nil
	}
	var allowed sql.NullString
	if err := s.h.DB.QueryRowContext(ctx, `SELECT "runner_ids" FROM "ag_agents" WHERE "id"=?`, agent["id"]).Scan(&allowed); err != nil {
		return nil, err
	}
	agentFit := object{"id": agent["id"], "name": agent["name"], "tool": agent["tool"], "model": agent["model"], "model_entries": encode(agent["modelEntries"]), "runner_ids": nullable(allowed)}
	rows, err := s.h.DB.QueryContext(ctx, `SELECT "id","name","status","trust","tools","enabled_tools","policy","load","tool_slots","workspace_usage","unavailable_models","quota_limits","quota_usage" FROM "ag_runners" WHERE "status"='online' AND ("trust"='team' OR "owner_user_id"=?) ORDER BY "name","id"`, c.owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name, status, trust string
		var tools, enabled, policy, load, slots, usage, marks, limits, quota sql.NullString
		if err := rows.Scan(&id, &name, &status, &trust, &tools, &enabled, &policy, &load, &slots, &usage, &marks, &limits, &quota); err != nil {
			return nil, err
		}
		runtime := object{"id": id, "status": status, "tools": nullable(tools), "enabled_tools": nullable(enabled), "policy": nullable(policy), "load": nullable(load), "tool_slots": nullable(slots), "workspace_usage": nullable(usage), "unavailable_models": nullable(marks), "quota_limits": nullable(limits), "quota_usage": nullable(quota)}
		if !runs.RunnerFits(agentFit, runtime) {
			continue
		}
		options = append(options, object{"id": id, "name": name, "status": status, "trust": trust})
	}
	return options, rows.Err()
}
func (s *service) runners(w http.ResponseWriter, r *http.Request, a actor) error {
	c, err := owned(r.Context(), s.h.DB, queryID(r), a.id)
	if err != nil {
		return err
	}
	agent, err := roster.Get(r.Context(), s.h.DB, c.agent)
	if err != nil {
		return err
	}
	v, err := s.runnerChoices(r.Context(), c, agent)
	if err != nil {
		return err
	}
	return response(w, 200, v)
}
func (s *service) switchRunner(w http.ResponseWriter, r *http.Request, a actor) error {
	ctx := r.Context()
	id := queryID(r)
	_, err := transact(ctx, s.h.DB, func(tx *sql.Tx) (conversation, error) {
		c, err := lockOwned(ctx, tx, id, a.id)
		if err != nil {
			return c, err
		}
		if c.mode != "runner" {
			return c, invalid("Only Runner conversations can switch runner.")
		}
		if !c.runner.Valid {
			return c, nil
		}
		_, err = tx.ExecContext(ctx, `UPDATE "ag_conversations" SET "runner_id"=NULL,"updated_at"=? WHERE "id"=?`, now(), id)
		return c, err
	})
	if err != nil {
		return err
	}
	s.changed(ctx, a.id, id, nil)
	return s.get(w, r, a)
}
func (s *service) switchAgent(w http.ResponseWriter, r *http.Request, a actor) error {
	var in struct {
		Agent string `json:"agentId"`
	}
	if err := body(w, r, &in); err != nil {
		return err
	}
	ctx := r.Context()
	id := queryID(r)
	if in.Agent == "" || !length(in.Agent, 64) {
		return invalid("Invalid agentId.")
	}
	agent, err := s.checkedAgent(ctx, a, in.Agent)
	if err != nil {
		return err
	}
	_, err = transact(ctx, s.h.DB, func(tx *sql.Tx) (conversation, error) {
		c, err := lockOwned(ctx, tx, id, a.id)
		if err != nil {
			return c, err
		}
		if c.agent == in.Agent {
			return c, nil
		}
		if c.archived != "" {
			return c, conflict("Restore the conversation before changing agents.")
		}
		if err := s.ensureIdle(ctx, tx, c); err != nil {
			return c, err
		}
		if c.mode != "runner" || agent == nil || agent["source"] == "service" {
			return c, invalid("Only Runner conversations can switch Runner agents.")
		}
		at := now()
		_, err = tx.ExecContext(ctx, `UPDATE "ag_conversations" SET "agent_id"=?,"runner_id"=NULL,"fallback_from_agent_id"=NULL,"thread"="thread"+1,"updated_at"=? WHERE "id"=?`, in.Agent, at, id)
		if err != nil {
			return c, err
		}
		mid, err := nextID(s.h)
		if err != nil {
			return c, err
		}
		_, err = appendMessage(ctx, s.h.DB, tx, c, "system", mid, messageContent("system", "This conversation now uses "+text(agent["name"])+". The conversation history is preserved.", nil), object{"notice": object{"code": "switchedAgent", "agentId": in.Agent, "fromAgentId": c.agent}}, nil, nil, "")
		return c, err
	})
	if err != nil {
		return err
	}
	s.changed(ctx, a.id, id, nil)
	return s.get(w, r, a)
}
func (s *service) usage(w http.ResponseWriter, r *http.Request, a actor) error {
	ctx := r.Context()
	id := queryID(r)
	if _, err := owned(ctx, s.h.DB, id, a.id); err != nil {
		return err
	}
	var input, output, cacheRead, cacheWrite, runs int64
	err := s.h.DB.QueryRowContext(ctx, `SELECT COALESCE(SUM(u."input_tokens"),0),COALESCE(SUM(u."output_tokens"),0),COALESCE(SUM(u."cache_read_tokens"),0),COALESCE(SUM(u."cache_write_tokens"),0),COUNT(DISTINCT u."run_id") FROM "ag_run_usage" u JOIN "ag_runs" r ON r."id"=u."run_id" WHERE r."subject_kind"='conversation' AND r."subject_id"=?`, id).Scan(&input, &output, &cacheRead, &cacheWrite, &runs)
	if err != nil {
		return err
	}
	var used, size sql.NullFloat64
	err = s.h.DB.QueryRowContext(ctx, `SELECT "context_used","context_size" FROM "ag_runs" WHERE "subject_kind"='conversation' AND "subject_id"=? AND "context_updated_at" IS NOT NULL ORDER BY "context_updated_at" DESC,"context_seq" DESC`, id).Scan(&used, &size)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var contextValue any
	if used.Valid && size.Valid {
		contextValue = object{"used": used.Float64, "size": size.Float64}
	}
	var costUSD any
	if runs > 0 {
		rows, err := s.h.DB.QueryContext(ctx, `SELECT u."tool",u."model_service",u."model",SUM(u."input_tokens"),SUM(u."output_tokens"),SUM(u."cache_read_tokens"),SUM(u."cache_write_tokens") FROM "ag_run_usage" u JOIN "ag_runs" r ON r."id"=u."run_id" WHERE r."subject_kind"='conversation' AND r."subject_id"=? GROUP BY u."tool",u."model_service",u."model" ORDER BY MIN(u."id")`, id)
		if err != nil {
			return err
		}
		var buckets []usage.TokenBucket
		for rows.Next() {
			var b usage.TokenBucket
			if err := rows.Scan(&b.Tool, &b.ModelService, &b.Model, &b.InputTokens, &b.OutputTokens, &b.CacheReadTokens, &b.CacheWriteTokens); err != nil {
				rows.Close()
				return err
			}
			buckets = append(buckets, b)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		costs, err := usage.EstimateCosts(ctx, s.h.DB, buckets)
		if err != nil {
			return err
		}
		if cost, ok := costs["USD"]; ok {
			costUSD = cost
		}
	}
	return response(w, 200, object{"inputTokens": input, "outputTokens": output, "cacheReadTokens": cacheRead, "cacheWriteTokens": cacheWrite, "runs": runs, "context": contextValue, "costUsd": costUSD})
}
