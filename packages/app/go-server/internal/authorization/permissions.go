package authorization

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"nocobase.local/server/internal/apierror"
)

type Effect string

const (
	Permit      Effect = "permit"
	Conditional Effect = "conditional"
	Deny        Effect = "deny"
)

type Reason struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Plugin  string         `json:"plugin,omitempty"`
	Details map[string]any `json:"details,omitempty"`
}

type Decision struct {
	Effect     Effect                  `json:"effect"`
	Conditions *RecordPolicy           `json:"conditions,omitempty"`
	Slots      map[string]RecordPolicy `json:"slots,omitempty"`
	Reasons    []Reason                `json:"reasons"`
}

func (p *Permissions) IsUnrestricted() bool { return p.unrestricted && p.credential == nil }

func (p *Permissions) PermissionSets() []string { return slices.Clone(p.sets) }

// Can reports whether an action is available. It is suitable for navigation
// and action discovery. Use Require or Policy to authorize the operation.
func (p *Permissions) Can(ctx context.Context, check Check) bool {
	if ctx.Err() != nil {
		return false
	}
	p.service.mu.RLock()
	defer p.service.mu.RUnlock()
	_, _, decision := p.evaluate(check, nil)
	return decision.Effect == Permit
}

func (p *Permissions) Require(ctx context.Context, checks ...Check) error {
	decision := denied("EMPTY_CHECK", "Authorization denied")
	for _, check := range checks {
		decision = p.Authorize(ctx, check)
		if decision.Effect == Permit {
			return nil
		}
	}
	return decisionError(decision)
}

func (p *Permissions) Authorize(ctx context.Context, check Check) Decision {
	return p.authorize(ctx, check, nil)
}

// ExplainAuthorization evaluates access with the identities of contributing record rules.
func (p *Permissions) ExplainAuthorization(ctx context.Context, check Check) Decision {
	var contributions []Reason
	return p.authorize(ctx, check, &contributions)
}

func (p *Permissions) authorize(ctx context.Context, check Check, contributions *[]Reason) Decision {
	if ctx.Err() != nil {
		return denied("AUTHORIZATION_HANDLER_FAILED", "Authorization denied")
	}
	p.service.mu.RLock()
	entry, matches, decision := p.evaluate(check, nil)
	check = p.service.normalize(check)
	p.service.mu.RUnlock()
	scopes := entry.RecordScopes()
	if decision.Effect != Permit || len(scopes) == 0 {
		return decision
	}
	if len(scopes) > 1 {
		decision.Slots = make(map[string]RecordPolicy, len(scopes))
	}
	for _, scope := range scopes {
		policy, err := p.resolvePolicy(ctx, check, scope, entry, matches, contributions)
		if err != nil {
			return denied("AUTHORIZATION_HANDLER_FAILED", "Authorization denied")
		}
		if policy == nil {
			if len(scopes) == 1 {
				decision = denied("NO_RECORD_ACCESS", "Authorization denied")
				break
			}
			continue
		}
		if contributions != nil && !policy.All && len(policy.IDs) == 0 {
			*contributions = append(*contributions, Reason{Code: "EMPTY_RECORD_ACCESS", Message: "Record Access matches no records", Plugin: "database"})
		}
		decision.Effect = Conditional
		if len(scopes) == 1 {
			decision.Conditions = policy
		} else {
			decision.Slots[scope.Key] = *policy
		}
	}
	if len(scopes) > 1 && len(decision.Slots) == 0 {
		decision = denied("NO_RECORD_ACCESS", "Authorization denied")
	}
	if contributions != nil {
		decision.Reasons = append(decision.Reasons, (*contributions)...)
	}
	return decision
}

func (p *Permissions) Policy(ctx context.Context, check Check) (RecordPolicy, error) {
	decision := p.Authorize(ctx, check)
	if decision.Effect == Conditional && decision.Conditions != nil {
		return *decision.Conditions, nil
	}
	if decision.Effect != Deny {
		decision = denied("SINGLE_COLLECTION_REQUIRED", "Authorization denied")
	}
	return RecordPolicy{}, decisionError(decision)
}

// SlotPolicy retrieves a specific collection policy without substituting another slot's records.
func (p *Permissions) SlotPolicy(ctx context.Context, check Check, slot string) (RecordPolicy, error) {
	decision := p.Authorize(ctx, check)
	if decision.Effect == Deny {
		return RecordPolicy{}, decisionError(decision)
	}
	if policy, ok := decision.Slots[slot]; ok {
		return policy, nil
	}
	if decision.Conditions != nil {
		options, _ := p.service.LookupAction(check)
		if scopes := options.RecordScopes(); len(scopes) == 1 && scopes[0].Key == slot {
			return *decision.Conditions, nil
		}
	}
	return RecordPolicy{}, decisionError(denied("UNKNOWN_RECORD_SCOPE", "Authorization denied"))
}

// evaluate checks action-level access with the caller holding a registry read lock.
func (p *Permissions) evaluate(input Check, visiting []Check) (ActionOptions, []resolvedGrant, Decision) {
	check := p.service.normalize(input)
	entry, known := p.service.actions[check]
	// The original page type has one action and no per-ID registry.
	if check.Resource.Type == "page" && check.Resource.ID != "" && check.Action == "access" {
		known = true
	}
	if !known || slices.Contains(visiting, check) {
		return entry, nil, denied("UNKNOWN_RESOURCE_ACTION", "Authorization denied")
	}
	if scope := p.credential; scope != nil {
		if entry.HumanOnly || check.Resource.Type == "page" {
			if scope.KeyID == "" {
				return entry, nil, denied("HUMAN_ONLY", "This action requires a person")
			}
			var reason any = "This action requires a person"
			switch {
			case check.Resource.Type == "page":
				reason = "Page access requires a person"
			case entry.HumanOnlyReason.Key != "":
				reason = entry.HumanOnlyReason
			case entry.HumanOnlyReason.DefaultValue != "":
				reason = entry.HumanOnlyReason.DefaultValue
			}
			decision := denied("KEY_HUMAN_ONLY", fmt.Sprintf("%s:%s.%s is a person's only; the credential %s may not take it", input.Resource.Type, input.Resource.ID, input.Action, scope.KeyID))
			decision.Reasons[0].Details = map[string]any{"keyId": scope.KeyID, "reason": reason}
			return entry, nil, decision
		}
		requiresExplicit := entry.HighRisk && (!scope.FollowsPerson || scope.Personless)
		if !entry.CredentialAllowed || !scope.Allows(check) ||
			((entry.Collection != "" || len(entry.DataScopes) > 0) && scope.Records == nil && scope.RecordsBySlot == nil) ||
			(requiresExplicit && (scope.Explicit == nil || !scope.Explicit(check))) {
			if scope.KeyID != "" {
				return entry, nil, denied("KEY_SCOPE", fmt.Sprintf("The credential %s is not scoped to %s:%s.%s", scope.KeyID, input.Resource.Type, input.Resource.ID, input.Action))
			}
			return entry, nil, denied("KEY_SCOPE_DENIED", "The credential does not authorize this action")
		}
	}
	for _, name := range entry.Requires {
		dependency := Check{Resource: check.Resource, Action: name}
		_, _, decision := p.evaluate(dependency, append(visiting, check))
		if decision.Effect != Permit {
			return entry, nil, decision
		}
	}
	if p.unrestricted {
		return entry, nil, Decision{Effect: Permit, Reasons: []Reason{{
			Code: "UNRESTRICTED_ACCESS", Message: "Unrestricted access allows " + check.Resource.Type + "." + check.Action,
			Details: operationDetails(check),
		}}}
	}
	resource := check.Resource.ID
	if check.Resource.Type != "resource" && check.Resource.Type != "composite" {
		resource = check.Resource.Type + ":" + resource
	}
	var matches []resolvedGrant
	var reasons []Reason
	for _, grant := range p.grants {
		if !matchesCheck(grant.check, check, entry.Aliases) {
			continue
		}
		if !ValidGrantPolicy(grant.policy, check, entry) {
			continue
		}
		matches = append(matches, grant)
		details := operationDetails(check)
		details["source"] = map[string]string{"plugin": "permission-sets", "id": grant.set}
		if len(grant.policy) != 0 {
			details["policy"] = grant.policy
		}
		reasons = append(reasons, Reason{
			Code: "GRANT_MATCHED", Message: fmt.Sprintf("permission-sets:%s allows %s.%s", grant.set, resource, check.Action),
			Details: details,
		})
	}
	if len(matches) == 0 {
		decision := denied("NO_MATCHING_GRANT", "No grant allows "+resource+"."+check.Action)
		decision.Reasons[0].Details = operationDetails(check)
		return entry, nil, decision
	}
	return entry, matches, Decision{Effect: Permit, Reasons: reasons}
}

func (s *Service) normalize(check Check) Check {
	if target, ok := s.aliases[check]; ok {
		return target
	}
	return check
}

func matchesCheck(grant, check Check, aliases []Check) bool {
	matches := func(target Check) bool {
		return grant.Resource.Type == target.Resource.Type && grant.Action == target.Action &&
			(grant.Resource.ID == "*" || grant.Resource.ID == target.Resource.ID)
	}
	return matches(check) || slices.ContainsFunc(aliases, matches)
}

func operationDetails(check Check) map[string]any {
	return map[string]any{"resource": check.Resource, "action": check.Action}
}

func denied(code, message string) Decision {
	return Decision{Effect: Deny, Reasons: []Reason{{Code: code, Message: message}}}
}

func decisionError(decision Decision) error {
	message := "Authorization denied"
	if decision.Effect == Deny && len(decision.Reasons) != 0 {
		message = decision.Reasons[len(decision.Reasons)-1].Message
	}
	return apierror.New(apierror.Options{Status: apierror.PermissionDenied, Reason: "AUTHORIZATION_DENIED", Domain: "authorization", Message: message})
}

func (p *Permissions) Snapshot(ctx context.Context) (Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	snapshot := Snapshot{Unrestricted: p.IsUnrestricted(), Permissions: []Permission{}}
	if snapshot.Unrestricted {
		return snapshot, nil
	}
	p.service.mu.RLock()
	defer p.service.mu.RUnlock()
	candidates := make(map[Check]struct{})
	if p.unrestricted {
		for check, entry := range p.service.actions {
			if entry.CredentialAllowed {
				candidates[check] = struct{}{}
			}
		}
	}
	for _, grant := range p.grants {
		check := p.service.normalize(grant.check)
		if check.Resource == (Resource{"resource", "*"}) {
			for registered := range p.service.actions {
				if registered.Resource.Type == "resource" && registered.Action == check.Action {
					candidates[registered] = struct{}{}
				}
			}
			continue
		}
		candidates[check] = struct{}{}
	}
	grouped := make(map[Resource][]string)
	for check := range candidates {
		_, _, decision := p.evaluate(check, nil)
		if decision.Effect == Permit {
			grouped[check.Resource] = append(grouped[check.Resource], check.Action)
		}
	}
	for resource, actions := range grouped {
		slices.Sort(actions)
		snapshot.Permissions = append(snapshot.Permissions, Permission{Resource: resource, Actions: actions})
	}
	slices.SortFunc(snapshot.Permissions, func(a, b Permission) int {
		if a.Resource.Type != b.Resource.Type {
			return strings.Compare(a.Resource.Type, b.Resource.Type)
		}
		return strings.Compare(a.Resource.ID, b.Resource.ID)
	})
	return snapshot, nil
}

// HeldDataScopes describes the selections the caller has in their assigned permission sets.
// The catalogue can use them without disclosing the records a dynamic selection matched.
func (p *Permissions) HeldDataScopes(check Check) (map[string]json.RawMessage, map[string][]string) {
	p.service.mu.RLock()
	entry, grants, decision := p.evaluate(check, nil)
	check = p.service.normalize(check)
	p.service.mu.RUnlock()
	if decision.Effect != Permit || len(grants) == 0 {
		return nil, nil
	}
	var values map[string]json.RawMessage
	var keys map[string][]string
	for _, scope := range entry.RecordScopes() {
		if scope.Operation == "create" {
			continue
		}
		if values == nil {
			values = map[string]json.RawMessage{}
			keys = map[string][]string{}
		}
		keys[scope.Key] = []string{}
		values[scope.Key] = json.RawMessage(`""`)
		for _, grant := range grants {
			var policy struct {
				Scopes map[string]json.RawMessage `json:"scopes"`
			}
			if len(grant.policy) != 0 {
				_ = json.Unmarshal(grant.policy, &policy)
			}
			raw, exists := policy.Scopes[scope.Key]
			if !exists && check.Resource.Type == "resource" && len(entry.RecordScopes()) == 1 {
				raw = policy.Scopes[check.Resource.ID]
			}
			if len(raw) == 0 && scope.DefaultValue != "" {
				raw, _ = json.Marshal(scope.DefaultValue)
			}
			chosen, valid := parseSelection(raw, true)
			if !valid || chosen.Type == "" {
				continue
			}
			key := chosen.Key
			if chosen.Type == "all" {
				key = "allRecords"
			}
			if key != "" && !slices.Contains(keys[scope.Key], key) {
				keys[scope.Key] = append(keys[scope.Key], key)
			}
			if string(values[scope.Key]) == `""` || key == "allRecords" && len(chosen.Params) == 0 {
				values[scope.Key] = raw
			}
		}
		slices.Sort(keys[scope.Key])
	}
	return values, keys
}

// A resource grant can open an operation without providing any record access.
func grantSelections(raw json.RawMessage, check Check, action ActionOptions) (map[string]selection, bool) {
	if len(raw) == 0 {
		return nil, true
	}
	if check.Resource.Type != "resource" && check.Resource.Type != "composite" {
		return nil, false
	}
	var policy struct {
		Type   string                     `json:"type"`
		Scopes map[string]json.RawMessage `json:"scopes"`
	}
	if json.Unmarshal(raw, &policy) != nil || policy.Type != "composite" || policy.Scopes == nil {
		return nil, false
	}
	if len(policy.Scopes) == 0 {
		return nil, true
	}
	scopes := action.RecordScopes()
	picked := make(map[string]selection, len(policy.Scopes))
	for slot, value := range policy.Scopes {
		index := slices.IndexFunc(scopes, func(scope DataScope) bool { return scope.Key == slot })
		if index == -1 && len(scopes) == 1 && check.Resource.Type == "resource" && slot == check.Resource.ID {
			index = 0
		}
		if index == -1 || scopes[index].Operation == "create" {
			return nil, false
		}
		scope := scopes[index]
		chosen, ok := parseSelection(value, true)
		if _, duplicate := picked[scope.Key]; duplicate || !ok || chosen.Type == "recordAccess" && (action.Collection != "" || scope.RecordAccess != nil) && !slices.Contains(scope.RecordAccess, chosen.Key) {
			return nil, false
		}
		picked[scope.Key] = chosen
	}
	return picked, true
}
