package roster

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"nocobase.local/server/internal/authorization"
)

type runner struct {
	id, name, trust, owner string
	tools                  []map[string]any
	enabled                []string
	policy                 map[string]any
	blocked, quotaUsage    []map[string]any
	disk, quotaLimits      map[string]any
}

func (s routes) runners(ctx context.Context) ([]runner, error) {
	rows, err := s.h.DB.QueryContext(ctx, `SELECT "id","name","trust","owner_user_id","tools","enabled_tools","policy","unavailable_models","workspace_usage","quota_usage","quota_limits" FROM "ag_runners" WHERE "status"='online' ORDER BY "name","id"`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []runner
	for rows.Next() {
		var v runner
		var owner sql.NullString
		var tools, enabled, policy, blocked, usage, quotaUsage, quotaLimits []byte
		if err := rows.Scan(&v.id, &v.name, &v.trust, &owner, &tools, &enabled, &policy, &blocked, &usage, &quotaUsage, &quotaLimits); err != nil {
			return nil, err
		}
		v.owner = owner.String
		v.tools = jsonRows(tools)
		v.blocked = jsonRows(blocked)
		v.quotaUsage = jsonRows(quotaUsage)
		v.quotaLimits = object(quotaLimits)
		_ = json.Unmarshal(enabled, &v.enabled)
		_ = json.Unmarshal(policy, &v.policy)
		var u map[string]any
		_ = json.Unmarshal(usage, &u)
		v.disk, _ = u["disk"].(map[string]any)
		result = append(result, v)
	}
	return result, rows.Err()
}

func matchingModel(tool, first, second string) bool {
	return normalizedModel(tool, first) == normalizedModel(tool, second)
}

func (v runner) allowsAgent(agent map[string]any) bool {
	if min, ok := v.disk["minFreeBytes"].(float64); ok {
		if free, ok := v.disk["freeBytes"].(float64); ok && free < min {
			return false
		}
	}
	if patterns, ok := v.policy["agents"].([]any); ok && !slices.ContainsFunc(patterns, func(pattern any) bool {
		parts := strings.Split(str(pattern), "*")
		for i, part := range parts {
			parts[i] = regexp.QuoteMeta(part)
		}
		matcher, err := regexp.Compile("^" + strings.Join(parts, ".*") + "$")
		return err == nil && (matcher.MatchString(str(agent["id"])) || matcher.MatchString(str(agent["name"])))
	}) {
		return false
	}
	return true
}

func (v runner) offersEntry(tool, model string) bool {
	if v.enabled == nil && effortOptions[tool] == nil || v.enabled != nil && !slices.Contains(v.enabled, tool) {
		return false
	}
	if model != "" && slices.ContainsFunc(v.blocked, func(mark map[string]any) bool {
		return mark["tool"] == tool && mark["reason"] != "toolQuota" && matchingModel(tool, str(mark["model"]), model)
	}) {
		return false
	}
	for _, report := range v.tools {
		if !readyTool(report, tool) {
			continue
		}
		if model == "" {
			return true
		}
		models, _ := report["models"].([]any)
		for _, item := range models {
			if detail, ok := item.(map[string]any); ok && matchingModel(tool, str(detail["id"]), model) {
				return true
			}
		}
	}
	return false
}

type runnerFit struct {
	team, personal, mine int
	names                []string
	choices              []map[string]any
	quota                []map[string]any
}

func fitFor(agent map[string]any, runners []runner, user string) runnerFit {
	fit := runnerFit{names: []string{}, choices: []map[string]any{}, quota: []map[string]any{}}
	now := time.Now()
	entries := entriesOf(agent)
	for _, v := range runners {
		if !v.allowsAgent(agent) {
			continue
		}
		var fits, hasQuota bool
		var earliest time.Time
		for _, entry := range entries {
			tool, model := str(entry["tool"]), str(entry["model"])
			if !v.offersEntry(tool, model) {
				continue
			}
			blocked, reset := v.quotaBlock(tool, model, now)
			if !blocked {
				fits = true
				break
			}
			hasQuota = true
			if !reset.IsZero() && (earliest.IsZero() || reset.Before(earliest)) {
				earliest = reset
			}
		}
		if !fits {
			if hasQuota && (v.trust == "team" || v.owner == user) {
				var reset any
				if !earliest.IsZero() {
					reset = earliest.UTC().Format("2006-01-02T15:04:05.000Z")
				}
				fit.quota = append(fit.quota, map[string]any{"runnerId": v.id, "runnerName": v.name, "resetsAt": reset})
			}
			continue
		}
		trust := "personal"
		if v.trust == "team" {
			fit.team++
			trust = "team"
		} else {
			fit.personal++
			if v.owner != user {
				continue
			}
			fit.mine++
		}
		if len(fit.names) < 3 {
			fit.names = append(fit.names, v.name)
		}
		fit.choices = append(fit.choices, map[string]any{"id": v.id, "name": v.name, "trust": trust})
	}
	return fit
}
func (v runner) quotaBlock(tool, model string, now time.Time) (bool, time.Time) {
	model = normalizedModel(tool, model)
	var blocked, indefinite bool
	var latest time.Time
	accept := func(sample map[string]any, target string) {
		if sample["tool"] != tool {
			return
		}
		scope := str(sample["scope"])
		if scope == "" {
			scope = "model"
		}
		if tool == "antigravity" {
			wantScope, wantTarget := "model", model
			prefix, _, _ := strings.Cut(strings.ToLower(model), "-")
			for _, sep := range []string{"_", " "} {
				prefix, _, _ = strings.Cut(prefix, sep)
			}
			switch prefix {
			case "gemini":
				wantScope, wantTarget = "provider", "gemini"
			case "claude", "gpt":
				wantScope, wantTarget = "provider", "3p"
			}
			if scope != wantScope || target != wantTarget {
				return
			}
		} else {
			provider, _, _ := strings.Cut(model, "/")
			if scope != "tool" && (model == "" || (scope == "provider" && provider != target) || (scope != "provider" && model != target)) {
				return
			}
		}
		if stamp := str(sample["resetsAt"]); stamp != "" {
			reset, err := time.Parse(time.RFC3339Nano, stamp)
			if err != nil || !reset.After(now) {
				return
			}
			if reset.After(latest) {
				latest = reset
			}
		} else {
			indefinite = true
		}
		blocked = true
	}
	for _, mark := range v.blocked {
		if mark["reason"] == "toolQuota" {
			accept(mark, str(mark["model"]))
		}
	}
	if limit, ok := v.quotaLimits[tool].(float64); ok {
		for _, sample := range v.quotaUsage {
			if used, ok := sample["usedPercent"].(float64); ok && used >= limit {
				accept(sample, str(sample["target"]))
			}
		}
	}
	if indefinite {
		return blocked, time.Time{}
	}
	return blocked, latest
}

func (f runnerFit) counts() map[string]any {
	return map[string]any{"team": f.team, "personal": f.personal, "mine": f.mine, "names": f.names}
}
func (f runnerFit) personalOnly() bool { return f.team == 0 && f.personal > 0 }
func (f runnerFit) available() bool    { return f.team+f.mine > 0 }
func reported(agent map[string]any) bool {
	if agent["source"] != "runner" {
		return true
	}
	at, err := time.Parse(time.RFC3339Nano, str(agent["lastReportedAt"]))
	return err == nil && time.Since(at) < 14*24*time.Hour
}

func (s routes) settings(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
	ctx := r.Context()
	user := p.Principal().ID
	var agents []map[string]any
	var err error
	id := r.PathValue("agentId")
	if id == "" {
		agents, err = List(ctx, s.h.DB)
	} else {
		var agent map[string]any
		agent, err = required(ctx, s.h.DB, id)
		agents = []map[string]any{agent}
	}
	if err != nil {
		return err
	}
	runners, err := s.runners(ctx)
	if err != nil {
		return err
	}
	canEdit := p.Can(ctx, authorization.ActionAccess("agents.agents", "manage"))
	for _, agent := range agents {
		fit := fitFor(agent, runners, user)
		agent["runners"] = fit.counts()
		agent["personalOnly"] = fit.personalOnly()
		agent["quota"] = fit.quota
		agent["busy"] = 0
		agent["reported"] = reported(agent)
		agent["suggestion"] = nil
		agent["canEdit"] = canEdit && agent["source"] != "system"
		agent["canDelete"] = false
		agent["effort"] = nil
		agent["efforts"] = []string{}
		agent["unusable"] = nil
		if agent["source"] == "service" {
			chat, _ := agent["chat"].(map[string]any)
			agent["effort"] = chat["effort"]
			agent["efforts"] = reasoning
			agent["canDelete"] = canEdit
			service, err := getModelService(ctx, s.h.DB, str(chat["modelService"]))
			if err != nil {
				return err
			}
			reason, problem := serviceStatus(agent, service)
			agent["unusable"] = reason
			agent["serviceProblem"] = problem
			agent["serviceTitle"] = nil
			if service != nil {
				agent["serviceTitle"] = service.title
			}
			continue
		}
		if entries := entriesOf(agent); len(entries) > 0 {
			agent["effort"] = entries[0]["effort"]
			if efforts := effortOptions[str(entries[0]["tool"])]; efforts != nil {
				agent["efforts"] = efforts
			}
		}
		switch {
		case agent["status"] == "disabled":
			agent["unusable"] = "disabled"
		case len(entriesOf(agent)) == 0:
			agent["unusable"] = "notConfigured"
		case !reported(agent):
			agent["unusable"] = "unreported"
		case !fit.available() && fit.personalOnly():
			agent["unusable"] = "othersPersonal"
		case !fit.available():
			agent["unusable"] = "noRunner"
		}
		if err := s.h.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM "ag_runs" WHERE "agent_id"=? AND "status" IN ('queued','dispatched','running')`, agent["id"]).Scan(&fit.mine); err != nil {
			return err
		}
		agent["busy"] = fit.mine
	}
	if id != "" {
		return render(w, http.StatusOK, agents[0], nil)
	}
	return listResponse(w, agents)
}

func (s routes) available(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
	ctx := r.Context()
	agents, err := List(ctx, s.h.DB)
	if err != nil {
		return err
	}
	runners, err := s.runners(ctx)
	if err != nil {
		return err
	}
	out := []map[string]any{}
	for _, agent := range agents {
		if agent["source"] != "runner" || !MayInvoke(agent, p.Principal().ID) || !reported(agent) {
			continue
		}
		fit := fitFor(agent, runners, p.Principal().ID)
		var busy int
		if err := s.h.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM "ag_runs" WHERE "agent_id"=? AND "status" IN ('queued','dispatched','running')`, agent["id"]).Scan(&busy); err != nil {
			return err
		}
		out = append(out, map[string]any{"id": agent["id"], "name": agent["name"], "goodAt": str(agent["description"]), "tool": agent["tool"], "model": agent["model"], "online": fit.available(), "runners": fit.counts(), "quota": fit.quota, "personalOnly": fit.personalOnly(), "busy": busy})
	}
	return listResponse(w, out)
}

func (s routes) chatDirectory(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
	cards, err := s.cards(r.Context(), p)
	if err != nil {
		return err
	}
	id := r.PathValue("agentId")
	result := []map[string]any{}
	for _, card := range cards {
		if id != "" && card["id"] != id {
			continue
		}
		item := map[string]any{"id": card["id"], "name": card["name"], "description": card["description"], "avatar": card["avatar"]}
		if id != "" {
			return render(w, http.StatusOK, item, nil)
		}
		result = append(result, item)
	}
	if id != "" {
		return missing()
	}
	return listResponse(w, result)
}

func (s routes) chatCards(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
	cards, err := s.cards(r.Context(), p)
	if err != nil {
		return err
	}
	available := slices.ContainsFunc(cards, func(card map[string]any) bool { return card["mode"] == "online" })
	return render(w, http.StatusOK, cards, map[string]any{"total": len(cards), "chatAgentsAvailable": available})
}

func (s routes) cards(ctx context.Context, p *authorization.Permissions) ([]map[string]any, error) {
	user := p.Principal().ID
	agents, err := List(ctx, s.h.DB)
	if err != nil {
		return nil, err
	}
	runners, err := s.runners(ctx)
	if err != nil {
		return nil, err
	}
	system, err := teamDefault(ctx, s.h.DB)
	if err != nil {
		return nil, err
	}
	var mine sql.NullString
	if err = s.h.DB.QueryRowContext(ctx, `SELECT "default_agent_id" FROM "ag_chat_preferences" WHERE "user_id"=?`, user).Scan(&mine); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	coding := []map[string]any{}
	online := []map[string]any{}
	for _, agent := range agents {
		if !MayChat(agent, p) {
			continue
		}
		id := str(agent["id"])
		card := map[string]any{"id": id, "name": agent["name"], "description": agent["description"], "nameText": agent["nameText"], "descriptionText": agent["descriptionText"], "avatar": agent["avatar"], "isMyDefault": id == mine.String, "isSystemDefault": id == system, "runnerNames": []string{}, "personalOnly": false}
		if agent["source"] == "service" {
			chat, _ := agent["chat"].(map[string]any)
			service, err := getModelService(ctx, s.h.DB, str(chat["modelService"]))
			if err != nil {
				return nil, err
			}
			if unusable, _ := serviceStatus(agent, service); unusable != nil {
				continue
			}
			card["mode"] = "online"
			card["chatModel"] = map[string]any{"modelService": chat["modelService"], "model": chat["model"]}
			card["availability"] = map[string]any{"online": true, "reason": nil, "onlineRunners": 0}
			online = append(online, card)
			continue
		}
		if agent["source"] != "runner" || !MayInvoke(agent, user) {
			continue
		}
		fit := fitFor(agent, runners, user)
		var reason any
		if !fit.available() {
			reason = "noRunner"
			if fit.personal > 0 {
				reason = "othersPersonal"
			}
		}
		card["mode"] = "runner"
		card["availability"] = map[string]any{"online": fit.available(), "reason": reason, "onlineRunners": fit.mine + fit.team}
		card["runnerNames"] = fit.names
		card["runners"] = fit.choices
		card["personalOnly"] = fit.personalOnly()
		card["quota"] = fit.quota
		entry := entriesOf(agent)[0]
		tool, model := str(entry["tool"]), str(entry["model"])
		card["effort"] = entry["effort"]
		card["efforts"] = effortOptions[tool]
		card["model"] = model
		card["modelTitle"] = model
		card["shortName"] = agent["name"]
		coding = append(coding, card)
	}
	if len(online) > 0 {
		if system == "" || system == "online" {
			online[0]["isSystemDefault"] = true
		}
		if mine.String == "online" {
			online[0]["isMyDefault"] = true
		}
	}
	return append(coding, online...), nil
}
