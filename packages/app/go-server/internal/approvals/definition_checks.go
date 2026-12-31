package approvals

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"nocobase.local/server/internal/apierror"
)

func (s *service) versionProblems(ctx context.Context, def version) []object {
	problems := []object{}
	add := func(code, file, message string) {
		problems = append(problems, object{"level": "error", "code": code, "file": file, "message": message})
	}
	for _, file := range []string{"approval.json", "flow.json", "model.json", "permissions.json"} {
		source, exists := def.Files[file]
		if !exists {
			add("FILE_MISSING", file, "The approval package requires this file.")
			continue
		}
		var document object
		if json.Unmarshal([]byte(source), &document) != nil || document == nil {
			add("JSON_SYNTAX", file, "The file must contain a JSON object.")
		}
	}
	if len(problems) != 0 {
		return problems
	}
	model, err := def.model()
	if err != nil {
		add("MODEL_INVALID", "flow.json", err.Error())
		return problems
	}
	if asString(model.Approval["name"]) == "" {
		add("SCHEMA", "approval.json", "The approval requires a name.")
	}
	if !model.safeTemplate(asString(model.Approval["title"]), true) || !model.safeTemplate(asString(model.Approval["refKey"]), false) {
		add("FIELD_UNKNOWN", "approval.json", "Title and reference templates can use only fields visible at every step.")
	}
	for _, text := range asObject(model.Approval["localizedTitles"]) {
		if !model.safeTemplate(asString(text), true) {
			add("FIELD_UNKNOWN", "approval.json", "Localized titles can use only fields visible at every step.")
			break
		}
	}
	keys := slices.Sorted(maps.Keys(model.Places))
	for _, key := range keys {
		step := model.Places[key]
		if key == "start" || key == "resubmit" || key == "end" {
			add("NODE_KEY_RESERVED", "flow.json", "The workflow uses a reserved node key: "+key)
		}
		switch step.Type {
		case "approve", "handle":
			if step.Assignee == nil || len(asObject(step.Assignee)) == 0 && len(asList(step.Assignee)) == 0 {
				add("NO_ASSIGNEE_NODE", "flow.json", "The step has no assignee: "+key)
			}
		case "cc":
			if len(asList(step.To)) == 0 {
				add("NO_ASSIGNEE_NODE", "flow.json", "The copy step has no recipient: "+key)
			}
		case "branch":
			fallback := 0
			branchKeys := map[string]bool{}
			for index, route := range step.Branches {
				if route.Key == "" || branchKeys[route.Key] {
					add("BRANCH_KEY_DUPLICATE", "flow.json", "A branch requires a unique key in "+key)
				}
				branchKeys[route.Key] = true
				if route.Else {
					fallback++
					if index != len(step.Branches)-1 {
						add("BRANCH_ELSE_NOT_LAST", "flow.json", "The fallback branch must be last: "+key)
					}
				} else if route.When == "" {
					add("WHEN_SYNTAX", "flow.json", "A conditional branch requires a condition: "+route.Key)
				} else if s.conditionSyntax != nil {
					if _, err := s.conditionSyntax.Call(ctx, json.RawMessage(jsonText(route.When))); err != nil {
						add("WHEN_SYNTAX", "flow.json", "The condition cannot be parsed: "+route.Key)
					}
				}
			}
			if fallback == 0 {
				add("BRANCH_ELSE_MISSING", "flow.json", "The branch has no fallback: "+key)
			} else if fallback > 1 {
				add("BRANCH_ELSE_MULTIPLE", "flow.json", "The branch has more than one fallback: "+key)
			}
		default:
			add("FEATURE_UNAVAILABLE", "flow.json", "The node type is unavailable: "+step.Type)
		}
	}
	for _, file := range slices.Sorted(maps.Keys(def.Files)) {
		if file == "hooks.ts" {
			add("HOOKS_SHAPE", file, "Place each hook in hooks/<moment>.ts.")
			continue
		}
		if !strings.HasPrefix(file, "hooks/") || !strings.HasSuffix(file, ".ts") || strings.Count(file, "/") != 1 {
			continue
		}
		event := strings.TrimSuffix(strings.TrimPrefix(file, "hooks/"), ".ts")
		if !validHookMoment(model, event) {
			add("HOOKS_UNKNOWN_NODE", file, "The hook references an unavailable workflow moment.")
			continue
		}
		if _, err := s.hookFor(def, file); err != nil {
			add("HOOKS_COMPILE", file, err.Error())
		}
	}
	return append(problems, s.functionProblems(ctx, def)...)
}

func validHookMoment(model workflow, event string) bool {
	if event == "beforeStart" || event == "afterStart" || event == "afterEnd" {
		return true
	}
	parts := strings.Split(event, ".")
	if len(parts) != 3 || parts[0] != "node" || model.Places[parts[1]] == nil {
		return false
	}
	kind := model.Places[parts[1]].Type
	if kind == "cc" {
		return parts[2] == "afterEnter" || parts[2] == "afterLeave"
	}
	return (kind == "approve" || kind == "handle") && slices.Contains([]string{"beforeAct", "afterAct", "afterEnter", "afterLeave"}, parts[2])
}

func definitionIssues(problems []object) error {
	return apierror.New(apierror.Options{
		Status: apierror.InvalidArgument, Reason: "DEFINITION_INVALID", Domain: "approvalFlows",
		Message: "The approval definition is invalid.", Metadata: map[string]any{"problems": problems},
	})
}
