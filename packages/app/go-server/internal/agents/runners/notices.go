package runners

import (
	"context"
	"database/sql"
	"regexp"
	"strings"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/roster"
	"nocobase.local/server/internal/jsjson"
)

type AvailabilityEvents struct {
	fresh, cleared []object
	events         []host.Event
}

func (a *AvailabilityEvents) Emit(bus *host.EventBus) {
	for _, e := range a.events {
		bus.Emit(e)
	}
}

func quotaKey(mark object) string {
	key := []byte{'['}
	for i, v := range [...]any{mark["tool"], nonnil(mark["scope"], "model"), mark["model"], nonnil(mark["window"], "account")} {
		if i > 0 {
			key = append(key, ',')
		}
		key = jsjson.AppendString(key, text(v))
	}
	return string(append(key, ']'))
}

func quotaCleared(p, mark object) host.Event {
	return host.Event{Type: "notice.cleared", Notice: &host.Notice{Key: quotaKey(mark), Type: "runner_quota", Subject: runnerSubject(p)}}
}

var providerWord = regexp.MustCompile(`(^|[-_ ])[a-z]`)
var providerNames = map[string]string{"openrouter": "OpenRouter", "anthropic": "Anthropic", "openai": "OpenAI", "google": "Google", "google-generative-ai": "Google", "azure": "Azure", "amazon-bedrock": "Amazon Bedrock"}

func quotaLabel(tool, scope, target string) string {
	if tool == "antigravity" {
		switch target {
		case "gemini":
			return "Gemini"
		case "3p":
			return "Claude / GPT"
		}
	}
	if scope == "provider" {
		if name := providerNames[strings.ToLower(target)]; name != "" {
			return name
		}
		return strings.TrimSpace(providerWord.ReplaceAllStringFunc(target, func(word string) string { return " " + strings.ToUpper(word[len(word)-1:]) }))
	}
	return roster.ModelLabel(tool, target)
}

func (a *AvailabilityEvents) prepare(ctx context.Context, tx *sql.Tx, bus *host.EventBus, id string, run object, now time.Time) error {
	r, err := getRunner(ctx, tx, id)
	if err != nil {
		return err
	}
	p := r.public
	if bus.Listening("notice.cleared") {
		for _, mark := range a.cleared {
			a.events = append(a.events, quotaCleared(p, mark))
		}
	}
	owner := text(p["ownerUserId"])
	if owner == "" || len(a.fresh) == 0 || !bus.Listening("notice") {
		return nil
	}
	names, err := affectedAgents(ctx, tx, p, text(run["agent_id"]), a.fresh, now)
	if err != nil {
		return err
	}
	var issue any
	if run["subject_kind"] == "issue" {
		issue = run["subject_id"]
	}
	for i, mark := range a.fresh {
		e := quotaCleared(p, mark)
		e.Type = "notice"
		n := e.Notice
		key := n.Key
		n.Key = "runners:quota:" + id + ":" + key + ":" + text(mark["at"])
		n.UserIDs = []string{owner}
		tool, scope, target := text(mark["tool"]), text(mark["scope"]), text(mark["model"])
		label := roster.ToolDisplayName(tool)
		if target != "" {
			label += " · " + quotaLabel(tool, scope, target)
		}
		n.Title = label + " quota exhausted on " + text(p["name"])
		n.Body = "Reset time unknown. Restore the quota, then clear the mark on the runtime page."
		if at := text(mark["resetsAt"]); at != "" {
			n.Body = "Expected reset: " + at + ". Queued work can resume afterwards, or earlier once the quota is restored and the mark is cleared on the runtime page."
		}
		n.Params = map[string]any{"runnerName": p["name"], "affectedAgentNames": strings.Join(names[i], ", "), "runId": run["id"], "agentId": run["agent_id"], "issueId": issue, "tool": tool, "scope": scope, "target": target, "resetsAt": mark["resetsAt"], "quotaKey": key}
		a.events = append(a.events, e)
	}
	return nil
}

func affectedAgents(ctx context.Context, tx *sql.Tx, p object, agentID string, marks []object, now time.Time) ([][]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,name,model_entries,tool,model FROM ag_agents WHERE status='enabled' AND (source='runner' OR (id=? AND deleted_at IS NULL)) ORDER BY name,id`, agentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	report := ToolReport{Enabled: p["enabledTools"], Tools: array(p["tools"])}
	names := make([][]string, len(marks))
	for rows.Next() {
		var id, name string
		var raw, tool, model sql.NullString
		if err := rows.Scan(&id, &name, &raw, &tool, &model); err != nil {
			return nil, err
		}
		if !PolicyMatches(mapping(p["policy"])["agents"], id, name) {
			continue
		}
		entries := array(decoded(raw))
		if len(entries) == 0 && tool.Valid {
			entries = []any{object{"tool": tool.String, "model": model.String}}
		}
		fits := false
		for _, v := range entries {
			m := mapping(v)
			if report.Match(text(m["tool"]), text(m["model"]), now) != nil {
				fits = true
				break
			}
		}
		if !fits {
			continue
		}
		for i, mark := range marks {
			for _, v := range entries {
				m := mapping(v)
				if QuotaBlocksModel(text(m["tool"]), text(m["model"]), []any{mark}, nil, nil, now) {
					names[i] = append(names[i], name)
					break
				}
			}
		}
	}
	return names, rows.Err()
}
