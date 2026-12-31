package inspector

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/database"
)

type evaluatedSubject struct {
	permissions *authorization.Permissions
	denial      *authorization.Decision
}

func (h *handler) contextFor(ctx context.Context, subject authorization.Subject) (evaluatedSubject, error) {
	key, err := h.key(ctx, subject)
	if err != nil {
		return evaluatedSubject{}, err
	}
	if key == nil {
		permissions, err := h.authz.ResolveInspection(ctx, subject)
		return evaluatedSubject{permissions: permissions}, err
	}
	switch key.State {
	case "disabled", "expired":
		reason := authorization.Reason{Code: "KEY_DISABLED", Message: "The key is disabled."}
		if key.State == "expired" {
			reason = authorization.Reason{Code: "KEY_EXPIRED", Message: "The key has expired."}
		}
		return evaluatedSubject{denial: &authorization.Decision{Effect: authorization.Deny, Reasons: []authorization.Reason{reason}}}, nil
	default:
		permissions, err := h.keys.InspectionPermissions(ctx, key)
		return evaluatedSubject{permissions: permissions}, err
	}
}

func (s evaluatedSubject) authorize(ctx context.Context, check authorization.Check) authorization.Decision {
	if s.denial != nil {
		return *s.denial
	}
	return s.permissions.Authorize(ctx, check)
}

type decisionResult struct {
	Effect     authorization.Effect   `json:"effect"`
	Reasons    []authorization.Reason `json:"reasons"`
	Conditions any                    `json:"conditions,omitempty"`
	Checks     *[]inspectedCheck      `json:"checks,omitempty"`
}

type inspectedCheck struct {
	authorization.Check
	Decision decisionResult `json:"decision"`
}

func (h *handler) decision(ctx context.Context, s evaluatedSubject, check authorization.Check, catalog func() (*collection.Catalog, error)) (decisionResult, error) {
	decision := authorization.Decision{}
	if s.denial != nil {
		decision = *s.denial
	} else {
		decision = s.permissions.ExplainAuthorization(ctx, check)
	}
	result := decisionResult{Effect: decision.Effect, Reasons: decision.Reasons}
	if decision.Conditions != nil {
		result.Conditions = decision.Conditions
	}
	kind := check.Resource.Type
	if kind != "resource" && kind != "composite" {
		return result, nil
	}
	checks := []inspectedCheck{}
	if policy := decision.Conditions; policy != nil {
		collections, err := catalog()
		if err != nil {
			return decisionResult{}, err
		}
		target, _ := collections.Lookup(policy.Collection)
		conditions, repository := databaseConditions(policy, target)
		checks = append(checks, inspectedCheck{
			Check:    authorization.Check{Resource: authorization.Resource{Type: "database.collection", ID: policy.Collection}, Action: policy.Operation},
			Decision: decisionResult{Effect: decision.Effect, Reasons: decision.Reasons, Conditions: conditions},
		})
		policiesKey := "policies"
		if kind == "composite" {
			policiesKey = "database"
		}
		entry, _ := h.authz.LookupAction(check)
		scopeKey := policy.Collection
		if kind == "resource" {
			scopeKey = entry.RecordScopeKey()
		}
		result.Conditions = map[string]any{"type": kind, "checks": checks, policiesKey: map[string]any{scopeKey: repository}}
	}
	result.Checks = &checks
	return result, nil
}

func databaseConditions(policy *authorization.RecordPolicy, target *collection.Collection) (map[string]any, map[string]any) {
	var scope any = true
	fields := []string{}
	input := []string{}
	primary := "id"
	if target != nil {
		if len(target.PrimaryKey) == 1 {
			primary = target.PrimaryKey[0]
		}
		fields = slices.Sorted(maps.Keys(target.Fields))
		for _, name := range fields {
			if !target.Fields[name].Managed {
				input = append(input, name)
			}
		}
	}
	if !policy.All {
		path := []string{primary}
		items := []map[string]any{{"kind": "condition", "path": path, "operator": "$in", "value": policy.IDs}}
		if len(policy.IDs) == 0 {
			items = []map[string]any{
				{"kind": "condition", "path": path, "operator": "$empty"},
				{"kind": "condition", "path": path, "operator": "$notEmpty"},
			}
		}
		scope = map[string]any{"kind": "filter", "version": 1, "collection": policy.Collection, "root": map[string]any{"kind": "group", "logic": "and", "items": items}}
	}
	readFields := fields
	if policy.Operation == "create" || policy.Operation == "update" {
		fields = input
	}
	conditions := map[string]any{"type": "database", "collection": policy.Collection, "action": policy.Operation, "scope": scope, "fields": fields, "readFields": readFields, "allFields": target != nil}
	node := map[string]any{"scope": scope}
	if policy.Operation != "delete" {
		node["fields"], node["relations"] = fields, false
	}
	repository := map[string]any{policy.Operation: node}
	if policy.Operation == "update" || policy.Operation == "delete" {
		repository["read"] = map[string]any{"scope": scope, "fields": readFields, "relations": false}
	}
	return conditions, repository
}

type decideInput struct {
	Subject authorization.Subject `json:"subject"`
	authorization.Check
}

func (input *decideInput) validate() error {
	if err := validateReference("subject", &input.Subject.Type, &input.Subject.ID); err != nil {
		return err
	}
	return validateCheck(&input.Check, "")
}

func (h *handler) decide(w http.ResponseWriter, r *http.Request) error {
	var input decideInput
	if err := parseBody(w, r, &input); err != nil {
		return err
	}
	if err := input.validate(); err != nil {
		return err
	}
	ctx := r.Context()
	inspected, err := h.contextFor(ctx, input.Subject)
	if err != nil {
		return err
	}
	decision, err := h.decision(ctx, inspected, input.Check, func() (*collection.Catalog, error) {
		return h.authz.RecordCollections(ctx)
	})
	if err != nil {
		return err
	}
	return respond(w, decision)
}

func (h *handler) batchDecide(w http.ResponseWriter, r *http.Request) error {
	var input struct {
		Subject authorization.Subject `json:"subject"`
		Checks  []authorization.Check `json:"checks"`
	}
	if err := parseBody(w, r, &input); err != nil {
		return err
	}
	if err := validateReference("subject", &input.Subject.Type, &input.Subject.ID); err != nil {
		return err
	}
	if len(input.Checks) == 0 || len(input.Checks) > 100 {
		return invalid("checks", "Expected an array of 1 to 100 checks.")
	}
	for i := range input.Checks {
		if err := validateCheck(&input.Checks[i], fmt.Sprintf("checks.%d.", i)); err != nil {
			return err
		}
	}
	ctx := r.Context()
	inspected, err := h.contextFor(ctx, input.Subject)
	if err != nil {
		return err
	}
	results := make([]inspectedCheck, len(input.Checks))
	catalog := sync.OnceValues(func() (*collection.Catalog, error) {
		return h.authz.RecordCollections(ctx)
	})
	for i, check := range input.Checks {
		decision, err := h.decision(ctx, inspected, check, catalog)
		if err != nil {
			return err
		}
		results[i] = inspectedCheck{Check: check, Decision: decision}
	}
	return respond(w, results)
}

func (h *handler) records(w http.ResponseWriter, r *http.Request) error {
	var input struct {
		decideInput
		Scope string   `json:"scope"`
		IDs   []string `json:"ids"`
	}
	if err := parseBody(w, r, &input); err != nil {
		return err
	}
	if err := input.validate(); err != nil {
		return err
	}
	if input.Scope == "" {
		return invalid("scope", "Expected a non-empty scope.")
	}
	if input.IDs == nil || len(input.IDs) > 100 {
		return invalid("ids", "Expected an array of up to 100 ids.")
	}
	for i, id := range input.IDs {
		if id == "" {
			return invalid(fmt.Sprintf("ids.%d", i), "Expected a non-empty id.")
		}
	}
	ctx := r.Context()
	inspected, err := h.contextFor(ctx, input.Subject)
	if err != nil {
		return err
	}
	reached, err := h.reachedRecords(ctx, inspected, input.Check, input.Scope, input.IDs)
	if err != nil {
		return err
	}
	return respond(w, map[string][]string{"reached": reached})
}

func (h *handler) reachedRecords(ctx context.Context, inspected evaluatedSubject, check authorization.Check, scope string, ids []string) ([]string, error) {
	reached := []string{}
	if len(ids) == 0 || (check.Resource.Type != "resource" && check.Resource.Type != "composite") {
		return reached, nil
	}
	entry, known := h.authz.RecordScope(check, scope)
	if !known {
		return reached, nil
	}
	decision := inspected.authorize(ctx, check)
	policy := decision.Conditions
	if decision.Effect == authorization.Deny || policy == nil || policy.Collection != entry.Collection {
		return reached, nil
	}
	args := make([]any, 0, len(ids))
	for _, id := range ids {
		if policy.Allows(id) {
			args = append(args, id)
		}
	}
	if len(args) == 0 {
		return reached, nil
	}
	catalog, err := h.authz.RecordCollections(ctx)
	if err != nil {
		return nil, err
	}
	collection, found := catalog.Lookup(entry.Collection)
	if !found || len(collection.PrimaryKey) != 1 {
		return reached, nil
	}
	field := collection.Fields[collection.PrimaryKey[0]]
	column := quote(field.Column)
	textType := "text"
	if database.IsMySQL(h.db) {
		textType = "char"
	} else if database.IsOracle(h.db) {
		textType = "VARCHAR2(4000)"
	}
	idColumn := "CAST(" + column + " AS " + textType + ")"
	filterColumn := idColumn
	switch field.Type {
	case "string", "char", "text":
		filterColumn = column
	}
	if textType == "char" {
		filterColumn = "CAST(" + filterColumn + " AS BINARY)"
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")
	rows, err := h.db.QueryContext(ctx, `SELECT `+idColumn+` FROM `+quote(collection.Table)+` WHERE `+filterColumn+` IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		reached = append(reached, id)
	}
	return reached, rows.Err()
}

func quote(identifier string) string { return `"` + strings.ReplaceAll(identifier, `"`, `""`) + `"` }
