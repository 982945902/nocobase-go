package mcp

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"nocobase.local/server/internal/agents/distribution"
	"nocobase.local/server/internal/agents/online"
	"nocobase.local/server/internal/apikeys"
)

const maxListedActions = 50

type textContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolResult struct {
	Content []textContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

func textResult(value any) toolResult {
	text, ok := value.(string)
	if !ok {
		raw, _ := json.MarshalIndent(value, "", "  ")
		text = string(raw)
	}
	return toolResult{Content: []textContent{{"text", text}}}
}

func failure(code, message string, status int) toolResult {
	entry := object{"code": code, "message": message}
	if status != 0 {
		entry["status"] = status
	}
	result := textResult(object{"error": entry})
	result.IsError = true
	return result
}

func quoted(value string) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

func matches(query string, fields ...string) bool {
	return query == "" || slices.ContainsFunc(fields, func(field string) bool {
		return strings.Contains(strings.ToLower(field), query)
	})
}

func (s server) tool(r *http.Request, credential *apikeys.Credential, mcp distribution.MCPSettings, name string, args object) (toolResult, error) {
	switch name {
	case "list_modules", "list_actions", "invoke_action":
	default:
		return failure("INVALID_ARGUMENT", "Unknown tool "+quoted(name)+".", 0), nil
	}
	catalog, err := s.catalog()
	if err != nil {
		return toolResult{}, err
	}
	allowed := map[string]bool{online.AgentsView: true}
	for check := range s.h.Authz.RegisteredActions() {
		if check.Resource.Type != "page" && credential.ACL.Can(r.Context(), check) {
			allowed[check.Resource.ID+"/"+check.Action] = true
		}
	}
	scoped := !credential.ACL.CredentialFollowsPerson()
	offered := func(a action) bool {
		cmd := a.command
		if scoped && cmd.Action == "" && len(cmd.RequiresAny) == 0 {
			return false
		}
		if cmd.Action != "" && !allowed[cmd.Action] || slices.ContainsFunc(cmd.RequiresAll, func(key string) bool { return !allowed[key] }) {
			return false
		}
		return len(cmd.RequiresAny) == 0 || slices.ContainsFunc(cmd.RequiresAny, func(key string) bool { return allowed[key] })
	}
	query, _ := args["query"].(string)
	query = strings.ToLower(strings.TrimSpace(query))
	switch name {
	case "invoke_action":
		id, _ := args["actionId"].(string)
		input, ok := args["input"].(object)
		if _, set := args["input"]; set && !ok {
			return failure("INVALID_ARGUMENT", "input must be an object.", 0), nil
		}
		index, ok := catalog.byID[id]
		if !ok {
			return failure("MCP_ACTION_NOT_FOUND", "No action "+quoted(id)+"; call list_actions to find one.", http.StatusNotFound), nil
		}
		a := catalog.actions[index]
		if slices.Contains(mcp.ExcludedModules, a.Module) {
			return failure("MCP_MODULE_CLOSED", "The module "+a.Module+" is not open to MCP clients.", http.StatusForbidden), nil
		}
		if mcp.ReadOnly && !a.ReadOnly {
			return failure("MCP_READ_ONLY", "The MCP Server only runs actions that read; this one changes data.", http.StatusForbidden), nil
		}
		if !offered(a) {
			return failure("MCP_ACTION_FORBIDDEN", "You may not perform this action.", http.StatusForbidden), nil
		}
		return s.invoke(r, a, input), nil
	case "list_modules":
		type listed struct {
			moduleView
			ActionCount int `json:"actionCount"`
		}
		counts := map[string]int{}
		for _, a := range catalog.actions {
			if !slices.Contains(mcp.ExcludedModules, a.Module) && (!mcp.ReadOnly || a.ReadOnly) && offered(a) {
				counts[a.Module]++
			}
		}
		modules := make([]listed, 0, len(counts))
		for id, count := range counts {
			module := catalog.modules[id]
			if matches(query, id, module.Name, module.Description) {
				modules = append(modules, listed{module, count})
			}
		}
		slices.SortFunc(modules, func(a, b listed) int {
			if a.Category != b.Category {
				return strings.Compare(a.Category, b.Category)
			}
			return strings.Compare(a.ID, b.ID)
		})
		return textResult(object{"modules": modules, "readOnly": mcp.ReadOnly}), nil
	default: // list_actions
		modules := map[string]bool{}
		if values, ok := args["modules"].([]any); ok {
			for _, value := range values {
				if id, ok := value.(string); ok {
					modules[id] = true
				}
			}
		}
		if len(modules) == 0 && query == "" {
			return failure("INVALID_ARGUMENT", "Give modules (from list_modules), a query, or both.", 0), nil
		}
		found := make([]action, 0, maxListedActions)
		total := 0
		for _, a := range catalog.actions {
			if len(modules) > 0 && !modules[a.Module] || !matches(query, a.ID, a.Summary, a.Description) || slices.Contains(mcp.ExcludedModules, a.Module) || mcp.ReadOnly && !a.ReadOnly || !offered(a) {
				continue
			}
			total++
			if len(found) < maxListedActions {
				found = append(found, a)
			}
		}
		return textResult(object{"total": total, "truncated": total > len(found), "actions": found}), nil
	}
}
