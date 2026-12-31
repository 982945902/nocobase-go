package skills

import (
	"context"
	"database/sql"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
)

type ScopeDescription struct{ Name, Href string }

// Options lets an application protect skills and describe visible attachments.
// Policy callbacks should decide from the supplied skill and scope while the
// mutation transaction is open. Describe receives the caller's verified grants.
type Options struct {
	CanEdit   func(context.Context, Skill) bool
	CanDelete func(context.Context, Skill) bool
	CanAttach func(context.Context, Skill, Target) bool
	Describe  func(context.Context, *authorization.Permissions, string, []string) (map[string]ScopeDescription, error)
}

func protected(what string) error {
	return problem(apierror.PermissionDenied, "SKILL_PROTECTED", "This skill is protected by the application: it may not be "+what+".", nil)
}

func (s service) enforcePolicy(ctx context.Context, q queryer, row skillRow, check func(context.Context, Skill) bool, action string) error {
	if check == nil {
		return nil
	}
	skills, err := list(ctx, q, []string{row.id})
	if err != nil {
		return err
	}
	if len(skills) == 0 {
		return missing("Skill")
	}
	if !check(ctx, skills[0]) {
		return protected(action)
	}
	return nil
}

func (s service) enforceAttachmentPolicy(ctx context.Context, tx *sql.Tx, target Target, ids []string) error {
	if s.options.CanAttach == nil {
		return nil
	}
	existing, err := attached(ctx, tx, target)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, id := range existing {
		seen[id] = true
	}
	newIDs := []string{}
	for _, id := range ids {
		if !seen[id] {
			newIDs = append(newIDs, id)
			seen[id] = true
		}
	}
	skills, err := list(ctx, tx, newIDs)
	if err != nil {
		return err
	}
	for _, skill := range skills {
		if !s.options.CanAttach(ctx, skill, target) {
			return protected("attached here (" + skill.Slug + ")")
		}
	}
	return nil
}

func (s service) describeAttachments(ctx context.Context, p *authorization.Permissions, attachments []attachment) error {
	if s.options.Describe == nil {
		return nil
	}
	byScope := map[string][]string{}
	for _, item := range attachments {
		byScope[item.Scope] = append(byScope[item.Scope], item.ScopeID)
	}
	descriptions := map[string]map[string]ScopeDescription{}
	for scope, ids := range byScope {
		result, err := s.options.Describe(ctx, p, scope, ids)
		if err != nil {
			return err
		}
		descriptions[scope] = result
	}
	for i, item := range attachments {
		if value, ok := descriptions[item.Scope][item.ScopeID]; ok {
			attachments[i].Name = &value.Name
			attachments[i].Href = value.Href
		}
	}
	return nil
}
