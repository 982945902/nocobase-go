package models

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"nocobase.local/server/internal/agents/roster"
	"nocobase.local/server/internal/authorization"
)

var toolLabels = map[string]string{
	"claude": "Claude", "codex": "Codex", "opencode": "OpenCode", "pi": "Pi", "antigravity": "Antigravity CLI",
	"dsh": "DeepSeek Harness", "copilot": "GitHub Copilot", "cursor": "Cursor", "qwen": "Qwen Code", "kimi": "Kimi CLI",
	"codebuddy": "CodeBuddy Code", "qoder": "Qoder CLI", "goose": "Goose", "auggie": "Auggie", "droid": "Factory Droid",
	"kilo": "Kilo Code", "cline": "Cline", "amp": "Amp", "vibe": "Mistral Vibe", "command-code": "Command Code", "gemini": "Gemini CLI", "trae": "TRAE CLI",
}

func toolKnown(tool string) bool { return toolLabels[tool] != "" }

func nativeTool(tool string) bool {
	return tool == "claude" || tool == "codex" || tool == "opencode" || tool == "pi"
}

type localized struct {
	En string `json:"en"`
	Zh string `json:"zh"`
}

var suggestions = map[string]localized{
	"claude-opus-4-6": {}, "claude-sonnet-4-6": {}, "gpt-5.5": {}, "gpt-4": {}, "o1": {}, "gpt-4o": {}, "gpt-4o-2024-05-13": {},
	"claude-opus-5-5":  {"Designs, architecture, hard investigations and reviews of important changes.", "方案、架构、疑难排查、重要改动的评审。"},
	"claude-sonnet-5":  {"Well-scoped implementation, small fixes, tests and wording.", "范围清楚的常规实现、小修复、补测试、文案。"},
	"claude-haiku-4-5": {"Small, mechanical changes; cheap and fast.", "小改动、机械性修改，便宜、快。"},
	"claude-fable-5-1": {"Understanding requirements, writing proposals and explanations.", "理解需求、写方案和说明。"},
	"gpt-6.1-sol":      {"Larger implementations, changes across packages and refactoring.", "较大的实现、跨包改动、重构。"},
	"gpt-6-sol":        {"Larger implementations, changes across packages and refactoring.", "较大的实现、跨包改动、重构。"},
	"gpt-6-astra":      {"Code review and reading CI failures.", "代码评审、读 CI 失败。"},
	"gpt-6-luna":       {"Small, mechanical changes; cheap and fast.", "小改动、机械性修改，便宜、快。"},
}

var releaseSuffix = regexp.MustCompile(`-(?:\d{8}|latest)$`)

func normalizeModel(tool, model string) (normalized string, suggestion *localized) {
	if !nativeTool(tool) {
		return model, nil
	}
	model = strings.TrimSpace(model)
	prefix := ""
	if tool == "opencode" || tool == "pi" {
		if index := strings.IndexByte(model, '/'); index > 0 {
			prefix, model = model[:index+1], model[index+1:]
		}
	}
	model = releaseSuffix.ReplaceAllString(model, "")
	key := strings.ToLower(model)
	switch key {
	case "opus":
		key = "claude-opus-5-5"
	case "sonnet":
		key = "claude-sonnet-5"
	case "haiku":
		key = "claude-haiku-4-5"
	}
	if description, found := suggestions[key]; found {
		return prefix + key, &description
	}
	return prefix + model, nil
}

type runnerTool struct {
	Kind          string `json:"kind"`
	Authenticated bool   `json:"authenticated"`
	Status        string `json:"status"`
	StatusReason  string `json:"statusReason"`
	StatusDetail  string `json:"statusDetail"`
	Detection     string `json:"modelsDetectionStatus"`
	Models        []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"models"`
}

type runnerReport struct {
	name, status string
	tools        []runnerTool
	enabled      []string
}

func (runner runnerReport) enabledTool(tool string) bool {
	if runner.enabled == nil {
		return nativeTool(tool)
	}
	return slices.Contains(runner.enabled, tool)
}

func (tool runnerTool) ready() bool {
	return tool.Authenticated && (tool.Status == "" || tool.Status == "ready")
}

type toolStatus struct {
	Status string `json:"status"`
	Reason string `json:"statusReason,omitempty"`
	Detail string `json:"statusDetail,omitempty"`
}

type toolGroup struct {
	Tool             string `json:"tool"`
	ModelCount       int    `json:"modelCount"`
	RunnerCount      int    `json:"runnerCount"`
	RecommendedCount int    `json:"recommendedCount"`
	toolStatus
}

type modelRunners struct {
	Ready int      `json:"ready"`
	Total int      `json:"total"`
	Names []string `json:"names"`
}

type availableModel struct {
	Tool         string       `json:"tool"`
	Model        string       `json:"model"`
	DisplayModel string       `json:"displayModel,omitempty"`
	AgentID      *string      `json:"agentId"`
	Status       *string      `json:"status"`
	Recommended  bool         `json:"recommended"`
	Suggestion   *localized   `json:"suggestion"`
	Availability string       `json:"availability"`
	Runners      modelRunners `json:"runners"`
}

type toolAvailability struct {
	toolStatus
	count    int
	ready    bool
	priority int
	models   map[string]int
	names    map[string][]string
}

var reasonPriority = []string{"notLoggedIn", "signInUnconfirmed", "notConfigured", "versionTooOld", "otherProgram", "timeout", "startFailed"}

func bucket(info runnerTool) toolStatus {
	status := "failed"
	switch info.StatusReason {
	case "notLoggedIn", "notConfigured":
		status = "needsSetup"
	case "versionTooOld":
		status = "versionTooOld"
	case "":
		if info.Status == "needsLogin" {
			return toolStatus{Status: "needsSetup"}
		}
	}
	return toolStatus{Status: status, Reason: info.StatusReason, Detail: info.StatusDetail}
}

func readRunnerReports(ctx context.Context, db store) ([]runnerReport, error) {
	rows, err := db.QueryContext(ctx, `SELECT "name","status","tools","enabled_tools" FROM "ag_runners" ORDER BY "id"`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	reports := []runnerReport{}
	for rows.Next() {
		var runner runnerReport
		var tools, enabled []byte
		if err := rows.Scan(&runner.name, &runner.status, &tools, &enabled); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(tools, &runner.tools); err != nil {
			return nil, err
		}
		if len(enabled) != 0 {
			if err := json.Unmarshal(enabled, &runner.enabled); err != nil {
				return nil, err
			}
		}
		reports = append(reports, runner)
	}
	return reports, rows.Err()
}

func availability(ctx context.Context, db store) (map[string]*toolAvailability, map[string]*availableModel, error) {
	runners, err := readRunnerReports(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	tools := map[string]*toolAvailability{}
	combos := map[string]*availableModel{}
	for _, runner := range runners {
		selected := map[string]bool{}
		reported := map[string]bool{}
		for _, info := range runner.tools {
			tool := info.Kind
			if !toolKnown(tool) || !runner.enabledTool(tool) {
				continue
			}
			status := tools[tool]
			if status == nil {
				status = &toolAvailability{toolStatus: toolStatus{Status: "failed"}, priority: len(reasonPriority) + 1, models: map[string]int{}, names: map[string][]string{}}
				tools[tool] = status
			}
			ready := info.ready()
			if runner.status == "online" {
				if !selected[tool] {
					status.count++
					selected[tool] = true
				}
				if ready {
					status.ready = true
					status.toolStatus = toolStatus{Status: "available"}
				} else if !status.ready {
					priority := slices.Index(reasonPriority, info.StatusReason)
					if info.StatusReason == "" || priority < 0 {
						priority = len(reasonPriority)
					}
					if priority < status.priority {
						status.priority, status.toolStatus = priority, bucket(info)
					}
				}
			}
			if !ready {
				continue
			}
			add := func(model, label string) {
				model, description := normalizeModel(tool, model)
				id := roster.RunnerAgentID(tool, model)
				if combos[id] == nil {
					combos[id] = &availableModel{Tool: tool, Model: model, DisplayModel: label, Suggestion: description}
				}
				if runner.status == "online" && !reported[id] {
					reported[id] = true
					status.models[model]++
					if len(status.names[model]) < 5 {
						status.names[model] = append(status.names[model], runner.name)
					}
				}
			}
			if !nativeTool(tool) && info.Detection == "unsupported" {
				add("", "")
				continue
			}
			for _, model := range info.Models {
				add(model.ID, model.Name)
			}
		}
	}
	rows, err := db.QueryContext(ctx, `SELECT "id","tool",COALESCE("model",''),"status" FROM "ag_agents" WHERE "source" = 'runner' AND "tool" IS NOT NULL AND "status" IN ('enabled','disabled') AND "deleted_at" IS NULL ORDER BY "id"`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, tool, status string
		var modelName sql.NullString
		if err := rows.Scan(&id, &tool, &modelName, &status); err != nil {
			return nil, nil, err
		}
		model := modelName.String
		if !toolKnown(tool) {
			continue
		}
		key := roster.RunnerAgentID(tool, model)
		row := combos[key]
		if row == nil {
			_, description := normalizeModel(tool, model)
			row = &availableModel{Tool: tool, Model: model, Suggestion: description}
			combos[key] = row
		}
		row.AgentID, row.Status = new(id), new(status)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	for _, row := range combos {
		if tools[row.Tool] == nil {
			row.Availability = "failed"
			row.Runners.Names = []string{}
			continue
		}
		status := tools[row.Tool]
		row.Runners = modelRunners{status.models[row.Model], status.count, status.names[row.Model]}
		if row.Runners.Names == nil {
			row.Runners.Names = []string{}
		}
		row.Availability = status.Status
		if row.Runners.Ready > 0 {
			row.Availability = "available"
		} else if status.ready {
			row.Availability = "failed"
		}
	}
	return tools, combos, nil
}

func (m routes) availableModels(w http.ResponseWriter, r *http.Request, _ *authorization.Permissions) error {
	query := r.URL.Query()
	tool, needle, status := query.Get("tool"), strings.ToLower(strings.TrimSpace(query.Get("q"))), query.Get("status")
	if query.Has("tool") && !toolKnown(tool) || query.Has("status") && !slices.Contains([]string{"available", "needsSetup", "versionTooOld", "failed"}, status) || !limit(query.Get("q"), 200) {
		return invalid("Invalid availability filter.")
	}
	paging := func(key string, fallback, maximum int) (int, error) {
		if !query.Has(key) {
			return fallback, nil
		}
		value, err := strconv.Atoi(query.Get(key))
		if err != nil || value < 1 || value > maximum {
			return 0, invalid("Invalid pagination.")
		}
		return value, nil
	}
	page, err := paging("page", 1, 9007199254740991)
	if err != nil {
		return err
	}
	size, err := paging("pageSize", 50, 200)
	if err != nil {
		return err
	}
	tools, combos, err := availability(r.Context(), m.h.DB)
	if err != nil {
		return err
	}
	matchesTool := func(tool string) bool {
		return strings.Contains(tool, needle) || strings.Contains(strings.ToLower(toolLabels[tool]), needle)
	}
	models := []availableModel{}
	for _, row := range combos {
		if tool != "" && row.Tool != tool || status != "" && status != row.Availability {
			continue
		}
		if matchesTool(row.Tool) || strings.Contains(strings.ToLower(row.Model), needle) || strings.Contains(strings.ToLower(row.DisplayModel), needle) {
			models = append(models, *row)
		}
	}
	data := any(models)
	total := len(models)
	if tool == "" {
		counts := map[string]int{}
		recommended := map[string]int{}
		for _, model := range models {
			counts[model.Tool]++
			if model.Recommended {
				recommended[model.Tool]++
			}
		}
		groups := []toolGroup{}
		for tool, avail := range tools {
			count := counts[tool]
			if avail.count == 0 || status != "" && status != avail.Status && count == 0 || needle != "" && count == 0 && !matchesTool(tool) {
				continue
			}
			groups = append(groups, toolGroup{Tool: tool, ModelCount: count, RunnerCount: avail.count, RecommendedCount: recommended[tool], toolStatus: avail.toolStatus})
		}
		slices.SortFunc(groups, func(a, b toolGroup) int { return strings.Compare(a.Tool, b.Tool) })
		size, page, total, data = len(groups), 1, len(groups), groups
	} else {
		label := func(model availableModel) string {
			if model.DisplayModel != "" {
				return model.DisplayModel
			}
			return model.Model
		}
		slices.SortFunc(models, func(a, b availableModel) int {
			if order := strings.Compare(strings.ToLower(label(a)), strings.ToLower(label(b))); order != 0 {
				return order
			}
			return strings.Compare(a.Model, b.Model)
		})
		start := total
		if page-1 <= total/size {
			start = min((page-1)*size, total)
		}
		data = models[start:min(start+size, total)]
	}
	return respond(w, http.StatusOK, map[string]any{"data": data, "meta": map[string]int{"total": total, "page": page, "pageSize": size}})
}
