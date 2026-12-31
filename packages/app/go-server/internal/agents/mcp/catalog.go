package mcp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"unicode"

	"nocobase.local/server/internal/agents/distribution"
)

type object = map[string]any

type command struct {
	ID, OperationID, Method, Path, Action string
	RequiresAll, RequiresAny, Identities  []string
	Parameters                            []parameter
	Output                                struct{ Kind string }
	Body                                  *struct{ Media string }
	ReadBinding                           *struct {
		Path, ResponseField, BodyField string
		Params                         map[string]string
	}
	Idempotency *struct{ Header string }
}

type parameter struct {
	In, Field string
	Required  bool
	Ticket    struct{ Optional bool }
}

type actionSummary struct {
	ID          string `json:"actionId"`
	Summary     string `json:"summary"`
	Description string `json:"description,omitempty"`
	Method      string `json:"method"`
	ReadOnly    bool   `json:"readOnly"`
	Destructive bool   `json:"destructive"`
}

type moduleView struct {
	ID          string `json:"module"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Category    string `json:"category"`
}

type action struct {
	actionSummary
	Module  string `json:"module"`
	Schema  object `json:"inputSchema"`
	command command
	input   actionInput
}

type catalog struct {
	actions []action
	byID    map[string]int
	modules map[string]moduleView
}

func loadCatalog(access distribution.MCPAccess, documentPath string) (catalog, error) {
	var result catalog
	commands, modules, err := access.Catalog()
	if err != nil {
		return result, err
	}
	file, err := os.Open(documentPath)
	if err != nil {
		return result, err
	}
	defer file.Close()
	var document object
	if err := json.NewDecoder(file).Decode(&document); err != nil {
		return result, err
	}
	result.byID = make(map[string]int)
	result.modules = make(map[string]moduleView, len(modules))
	summaries := make(map[string]actionSummary)
	for _, raw := range modules {
		var module struct {
			moduleView
			Actions []actionSummary `json:"actions"`
		}
		if err := json.Unmarshal(raw, &module); err != nil {
			return result, err
		}
		result.modules[module.ID] = module.moduleView
		for _, summary := range module.Actions {
			summaries[summary.ID] = summary
		}
	}
	paths, _ := document["paths"].(object)
	type operationKey struct{ method, id string }
	operationPaths := make(map[operationKey]string)
	for path, entry := range paths {
		methods, _ := entry.(object)
		for method, raw := range methods {
			operation, _ := raw.(object)
			if id, ok := operation["operationId"].(string); ok && id != "" {
				key := operationKey{method, id}
				if _, duplicate := operationPaths[key]; duplicate {
					operationPaths[key] = ""
				} else {
					operationPaths[key] = path
				}
			}
		}
	}
	for _, raw := range commands {
		var cmd command
		if err := json.Unmarshal(raw, &cmd); err != nil {
			return result, err
		}
		switch cmd.Method {
		case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		default:
			continue
		}
		summary, ok := summaries[cmd.ID]
		if !ok || summary.Method != cmd.Method || !slices.Contains(cmd.Identities, "person") || cmd.Output.Kind == "download" || cmd.Body != nil && cmd.Body.Media != "application/json" {
			continue
		}
		if slices.ContainsFunc(cmd.Parameters, func(p parameter) bool {
			return p.In == "file" && p.Required && !p.Ticket.Optional
		}) {
			continue
		}
		method := strings.ToLower(cmd.Method)
		path := operationPaths[operationKey{method, cmd.OperationID}]
		base, bound := strings.CutSuffix(cmd.Path, path)
		if !bound || !validTemplate(path) || base != "" && !strings.HasPrefix(base, "/") || strings.Contains(base, "//") || strings.ContainsAny(base, "?#%\\") {
			continue
		}
		cmd.Path = path
		entry, _ := paths[path].(object)
		op, _ := entry[method].(object)
		if !keyOperation(document, op) {
			continue
		}
		if cmd.ReadBinding != nil {
			cmd.ReadBinding.Path = strings.TrimPrefix(cmd.ReadBinding.Path, base)
			readEntry, _ := paths[cmd.ReadBinding.Path].(object)
			readOp, _ := readEntry["get"].(object)
			if !validTemplate(cmd.ReadBinding.Path) || readOp == nil || !keyOperation(document, readOp) {
				continue
			}
		}
		module, _, _ := strings.Cut(cmd.ID, ":")
		if _, ok := result.modules[module]; !ok {
			return result, fmt.Errorf("MCP command %q has no module", cmd.ID)
		}
		input := inputOf(document, op, cmd)
		result.byID[cmd.ID] = len(result.actions)
		result.actions = append(result.actions, action{summary, module, input.schema, cmd, input})
	}
	return result, nil
}

func keyOperation(document, operation object) bool {
	value := operation["security"]
	if value == nil {
		value = document["security"]
	}
	if value == nil {
		return true
	}
	requirements, valid := value.([]any)
	if !valid {
		return false
	}
	if len(requirements) == 0 {
		return true
	}
	for _, requirement := range requirements {
		if schemes, ok := requirement.(object); ok {
			if _, key := schemes["apiKeyAuth"]; len(schemes) == 0 || key {
				return true
			}
		}
	}
	return false
}

func validTemplate(path string) bool {
	if !strings.HasPrefix(path, "/api/") || path == endpoint || path == endpoint+"/" || path == "/api/" ||
		strings.ContainsAny(path, "?#%\\") || strings.Contains(path, "//") || strings.ContainsFunc(path, unicode.IsControl) {
		return false
	}
	for segment := range strings.SplitSeq(path, "/") {
		if segment == "." || segment == ".." || strings.ContainsAny(segment, "{}") && !pathParam.MatchString(segment) {
			return false
		}
	}
	return true
}
