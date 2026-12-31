package organization

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"nocobase.local/server/internal/apierror"
)

type problem struct {
	Category string `json:"category"`
	Key      string `json:"key"`
	Severity string `json:"severity"`
	Reason   string `json:"reason,omitempty"`
	Message  string `json:"message"`
}

func (d *directory) problems() []problem {
	var problems []problem
	add := func(category, reason, message string, signature ...any) {
		key, _ := json.Marshal(signature)
		problems = append(problems, problem{category, string(key), "error", reason, message})
	}
	type named struct{ scope, name string }
	depNames, posNames := map[named]int{}, map[named]int{}
	var roots []Department
	for _, dep := range d.departments {
		if dep.Status != "active" {
			continue
		}
		if dep.ParentID == nil {
			roots = append(roots, dep)
		} else if d.departments[*dep.ParentID].Status != "active" {
			add("structure", "", "An active department needs an active parent.", "inactiveParent", dep.ID)
		}
		depNames[named{parentKey(dep.ParentID), dep.Name}]++
	}
	slices.SortFunc(roots, func(a, b Department) int { return strings.Compare(a.ID, b.ID) })
	for i := 1; i < len(roots); i++ {
		root := roots[i]
		add("structure", "MULTIPLE_ROOT_DEPARTMENTS", fmt.Sprintf("%q is one of several active root departments.", root.Name), "MULTIPLE_ROOT_DEPARTMENTS", root.ID)
	}
	headPositions := map[string]int{}
	for _, pos := range d.positions {
		if pos.status != "active" {
			continue
		}
		posNames[named{pos.department, pos.name}]++
		if d.departments[pos.department].Status != "active" {
			add("structure", "", "An active position needs an active department.", "inactiveDepartment", pos.id)
		}
		if pos.head {
			headPositions[pos.department]++
			if len(d.byPosition[pos.id]) > 1 {
				add("structure", "", "A head position has multiple active assignments.", "multipleHeads", pos.id)
			}
		}
	}
	for id, count := range headPositions {
		if count > 1 {
			add("structure", "", "A department has multiple active head positions.", "multipleHeadPositions", id)
		}
	}
	duplicates := func(counts map[named]int, reason, message string) {
		for name, count := range counts {
			var scope any = name.scope
			if name.scope == "" {
				scope = nil
			}
			for index := 1; index < count; index++ {
				add("structure", reason, fmt.Sprintf(message, name.name), reason, scope, name.name, index)
			}
		}
	}
	duplicates(depNames, "DEPARTMENT_NAME_TAKEN", "Active departments named %q share the same parent.")
	duplicates(posNames, "POSITION_NAME_TAKEN", "Active positions named %q share the same department.")
	for id, rows := range d.byUser {
		if len(rows) == 0 {
			continue
		}
		seen := make(map[string]bool, len(rows))
		primaries := 0
		for _, row := range rows {
			pos := d.positions[row.position]
			if row.primary {
				primaries++
			}
			if pos.status != "active" || d.departments[pos.department].Status != "active" {
				add("primary", "", "An active assignment needs an active position and department.", "inactiveAssignmentTarget", row.id)
			}
			if seen[row.position] {
				add("structure", "", "A user has multiple active assignments to one position.", "duplicateAssignment", row.id)
			}
			seen[row.position] = true
		}
		if primaries == 0 {
			add("primary", "", "A user with active assignments needs a primary assignment.", "missingPrimary", id)
		}
		if primaries > 1 {
			add("primary", "", "A user has multiple primary assignments.", "multiplePrimary", id)
		}
	}
	return problems
}

func validateChange(before, after []problem) error {
	seen := make(map[string]bool, len(before))
	for _, p := range before {
		seen[p.Category+p.Key] = true
	}
	introduced := slices.DeleteFunc(after, func(p problem) bool { return seen[p.Category+p.Key] })
	if len(introduced) == 0 {
		return nil
	}
	slices.SortFunc(introduced, func(a, b problem) int { return strings.Compare(a.Key, b.Key) })
	reason, message := "VALIDATION_FAILED", "The organization change introduces validation errors."
	for _, p := range introduced {
		if p.Reason != "" {
			reason, message = p.Reason, p.Message
			break
		}
	}
	return apierror.New(apierror.Options{Status: apierror.InvalidArgument, Domain: "organization", Reason: reason, Message: message, Metadata: object{"problems": introduced}})
}
