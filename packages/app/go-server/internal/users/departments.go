package users

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// DepartmentDirectory provides the department-backed conditions contributed by
// the Departments plugin.
type DepartmentDirectory interface {
	DepartmentsByID(context.Context, []string) (map[string]DepartmentSummary, error)
	DepartmentsOf(context.Context, []string) (map[string][]UserDepartment, error)
	MembersOf(context.Context, []string, bool) ([]DepartmentPerson, error)
	LeadersOf(context.Context, []string) (map[string][]DepartmentPerson, error)
	SuperiorsOf(context.Context, string, int, bool) (DepartmentSuperiors, error)
}

type DepartmentSummary struct {
	ID, Name    string
	AncestorIDs []string
}

type UserDepartment struct {
	DepartmentSummary
	AssignmentID        string
	IsPrimary, IsLeader bool
}

type DepartmentPerson struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Username string `json:"username"`
	Disabled bool   `json:"disabled"`
}

type DepartmentSuperiors struct {
	Levels   [][]DepartmentPerson
	Fallback string
}

var departmentScopeTypes = []scopeType{
	{"department.members", "Department members", "userScopes.members", "@nocobase/app-plugin-department"},
	{"department.leaders", "Department leaders", "userScopes.leaders", "@nocobase/app-plugin-department"},
	{"department.subjectLeaders", "Leaders of the primary department", "userScopes.subjectLeaders", "@nocobase/app-plugin-department"},
	{"department.subjectSuperiors", "Superiors", "userScopes.subjectSuperiors", "@nocobase/app-plugin-department"},
}

func traceText(key, text string, values map[string]any) scopeTraceText {
	if values == nil {
		values = map[string]any{}
	}
	return scopeTraceText{Text: text, Key: "peopleTrace." + key, NS: "@nocobase/app-plugin-department", Values: &values}
}

func traceNote(key, text string) *scopeTraceText {
	note := traceText(key, text, nil)
	return &note
}

func departmentTrace(level int, dep DepartmentSummary) scopeTraceText {
	if level == 0 {
		return scopeTraceText{Text: dep.Name}
	}
	return traceText("up", fmt.Sprintf("Parent department, level %d: %s", level, dep.Name), map[string]any{"up": level, "department": dep.Name})
}

func primaryPath(ctx context.Context, directory DepartmentDirectory, subject string) ([]DepartmentSummary, error) {
	jobs, err := directory.DepartmentsOf(ctx, []string{subject})
	if err != nil {
		return nil, err
	}
	for _, job := range jobs[subject] {
		if !job.IsPrimary {
			continue
		}
		path := []DepartmentSummary{job.DepartmentSummary}
		if len(job.AncestorIDs) == 0 {
			return path, nil
		}
		parents, err := directory.DepartmentsByID(ctx, job.AncestorIDs)
		if err != nil {
			return nil, err
		}
		for i := len(job.AncestorIDs) - 1; i >= 0; i-- {
			if parent, ok := parents[job.AncestorIDs[i]]; ok {
				path = append(path, parent)
			}
		}
		return path, nil
	}
	return nil, nil
}

func departmentLocation(path []DepartmentSummary, up int) ([]scopeTraceStep, bool) {
	if len(path) == 0 {
		return []scopeTraceStep{{Label: traceText("noPrimary", "No primary department", nil)}}, false
	}
	var trace []scopeTraceStep
	if up > 0 {
		trace = append(trace, scopeTraceStep{Label: departmentTrace(0, path[0])})
	}
	if up >= len(path) {
		return append(trace, scopeTraceStep{Label: traceText("beyondRoot", fmt.Sprintf("No parent department at level %d", up), map[string]any{"up": up})}), false
	}
	return trace, true
}

func departmentPeople(people []DepartmentPerson, enabledOnly bool) []string {
	ids := make([]string, 0, len(people))
	for _, person := range people {
		if !enabledOnly || !person.Disabled {
			ids = append(ids, person.ID)
		}
	}
	return ids
}

func (h *handler) departmentCondition(ctx context.Context, index int, condition string, params json.RawMessage, subject string, wrong func(string) error) (scopeAnswer, error) {
	var result scopeAnswer
	directory := h.options.Departments
	switch condition {
	case "department.members", "department.leaders":
		return resolveDepartmentPeople(ctx, directory, index, condition == "department.members", params, subject, wrong)
	case "department.subjectLeaders":
		if decodeFields(params, &struct{}{}) != nil || len(params) == 0 || params[0] != '{' {
			return result, wrong("params")
		}
		path, err := primaryPath(ctx, directory, subject)
		if err != nil {
			return result, err
		}
		if len(path) == 0 {
			result.trace = []scopeTraceStep{{Label: traceText("noPrimary", "No primary department", nil)}}
			return result, nil
		}
		id := path[0].ID
		groups, err := directory.LeadersOf(ctx, []string{id})
		if err != nil {
			return result, err
		}
		result.ids = departmentPeople(groups[id], false)
		step := scopeTraceStep{Label: departmentTrace(0, path[0])}
		if len(departmentPeople(groups[id], true)) == 0 {
			step.Note = traceNote("vacant", "no leader")
		}
		result.trace = []scopeTraceStep{step}
	case "department.subjectSuperiors":
		var input struct {
			Level int    `json:"level"`
			Type  string `json:"type"`
		}
		if decodeFields(params, &input) != nil || input.Level < 1 {
			return result, wrong("params.level")
		}
		if input.Type != "" && input.Type != "department" && input.Type != "direct" {
			return result, wrong("params.type")
		}
		group, err := directory.SuperiorsOf(ctx, subject, input.Level, input.Type == "direct")
		if err != nil {
			return result, err
		}
		for i := range min(input.Level, len(group.Levels)+1) {
			label := traceText("directSuperior", "Direct superior", nil)
			if i > 0 {
				label = traceText("level", fmt.Sprintf("Superior, level %d", i+1), map[string]any{"level": i + 1})
			}
			step := scopeTraceStep{Label: label}
			if i >= len(group.Levels) {
				step.Note = traceNote("noSuperior", "none")
			} else {
				if i == 0 && group.Fallback == "noDirectSuperior" {
					step.Note = traceNote("byDepartment", "no direct superior set, found by department")
				}
				if i < input.Level-1 {
					step.userIDs = departmentPeople(group.Levels[i], false)
				} else {
					result.ids = departmentPeople(group.Levels[i], false)
				}
			}
			result.trace = append(result.trace, step)
		}
	default:
		return result, scopeError(index, "USER_SCOPE_TYPE_NOT_FOUND", "type", fmt.Sprintf("User scope type %q is not registered.", condition))
	}
	return result, nil
}

func resolveDepartmentPeople(ctx context.Context, directory DepartmentDirectory, index int, members bool, params json.RawMessage, subject string, wrong func(string) error) (scopeAnswer, error) {
	var result scopeAnswer
	var input struct {
		DepartmentIDs []string        `json:"departmentIds"`
		From          json.RawMessage `json:"from"`
		Up            json.RawMessage `json:"up"`
		Include       *bool           `json:"includeDescendants"`
		OnVacant      *string         `json:"onVacant"`
	}
	if decodeFields(params, &input) != nil {
		return result, wrong("params")
	}
	if (members && input.OnVacant != nil) || (!members && input.Include != nil) {
		return result, wrong("params")
	}
	includeDescendants := input.Include != nil && *input.Include
	if input.From == nil {
		if !validStrings(input.DepartmentIDs, 2000) || input.Up != nil || input.OnVacant != nil {
			return result, wrong("params.departmentIds")
		}
		for i := range input.DepartmentIDs {
			id := strings.TrimSpace(input.DepartmentIDs[i])
			if id == "" || stringLength(id) > 64 {
				return result, wrong("params.departmentIds")
			}
			input.DepartmentIDs[i] = id
		}
		departments, err := directory.DepartmentsByID(ctx, input.DepartmentIDs)
		if err != nil {
			return result, err
		}
		for _, id := range input.DepartmentIDs {
			if _, ok := departments[id]; !ok {
				return result, scopeError(index, "USER_SCOPE_REFERENCE_NOT_FOUND", "params.departmentIds", "The selected department no longer exists.")
			}
		}
		if members {
			people, err := directory.MembersOf(ctx, input.DepartmentIDs, includeDescendants)
			result.ids = departmentPeople(people, false)
			return result, err
		}
		groups, err := directory.LeadersOf(ctx, input.DepartmentIDs)
		if err != nil {
			return result, err
		}
		for _, id := range input.DepartmentIDs {
			result.ids = append(result.ids, departmentPeople(groups[id], false)...)
		}
		return result, nil
	}
	var up int
	if string(input.From) != `"subject"` || input.DepartmentIDs != nil {
		return result, wrong("params.from")
	}
	if input.Up != nil && (string(input.Up) == "null" || json.Unmarshal(input.Up, &up) != nil || up < 0 || up > 100) {
		return result, wrong("params.up")
	}
	if input.OnVacant != nil && *input.OnVacant != "ascend" && *input.OnVacant != "stop" {
		return result, wrong("params.onVacant")
	}
	path, err := primaryPath(ctx, directory, subject)
	if err != nil {
		return result, err
	}
	steps, found := departmentLocation(path, up)
	result.trace = steps
	if !found {
		return result, nil
	}
	if members {
		people, err := directory.MembersOf(ctx, []string{path[up].ID}, includeDescendants)
		if err != nil {
			return result, err
		}
		step := scopeTraceStep{Label: departmentTrace(up, path[up])}
		if includeDescendants {
			step.Note = traceNote("below", "including subdepartments")
		}
		result.trace = append(steps, step)
		result.ids = departmentPeople(people, false)
		return result, nil
	}
	ids := make([]string, 0, len(path)-up)
	for _, item := range path[up:] {
		ids = append(ids, item.ID)
	}
	groups, err := directory.LeadersOf(ctx, ids)
	if err != nil {
		return result, err
	}
	for level := up; level < len(path); level++ {
		leaders := groups[path[level].ID]
		step := scopeTraceStep{Label: departmentTrace(level, path[level])}
		self := false
		for _, leader := range leaders {
			if leader.ID == subject {
				self = true
				break
			}
		}
		if self {
			step.Note = traceNote("self", "leads it in person")
			result.trace = append(result.trace, step)
			continue
		}
		result.ids = departmentPeople(leaders, true)
		if len(result.ids) > 0 {
			result.trace = append(result.trace, step)
			break
		}
		step.Note = traceNote("vacant", "no leader")
		result.trace = append(result.trace, step)
		if input.OnVacant != nil && *input.OnVacant == "stop" {
			break
		}
	}
	return result, nil
}
