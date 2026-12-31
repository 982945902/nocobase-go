package tsroutes

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/repoinput"
	"nocobase.local/server/internal/reporouter"
	"nocobase.local/server/internal/tsrepository"
)

type actionScope struct {
	Slot, On   string
	Fields     []string
	Relations  map[string]any
	bindings   []relationBinding
	collection string
	readFields []string
}

type LinkedRead struct {
	Parent, ForeignKey string
	Fields             []string
}

type frameKey struct{}
type permissionFrame struct {
	route      *repositoryRoute
	constraint *reporouter.Constraint
	issued     []issuedPolicy
	roles      json.RawMessage
	visible    map[string][]string
	selectors  map[string]authorization.RecordLimit
	document   documentRequest
}

type issuedPolicy struct {
	table      string
	policy     map[string]any
	projection any
}

func allowed(value any) (json.RawMessage, error) {
	return json.Marshal(map[string]any{"allowed": value})
}
func unrestricted(ctx context.Context) bool {
	p, _ := ctx.Value(permissionsKey{}).(*authorization.Permissions)
	return p != nil && p.IsUnrestricted()
}

func (f *permissionFrame) assignments(ctx context.Context, p *authorization.Permissions) (json.RawMessage, error) {
	if f.roles != nil {
		return f.roles, nil
	}
	entries, err := p.EffectiveAssignments(ctx)
	if err != nil {
		return nil, err
	}
	sets := []map[string]any{}
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if !seen[entry.PermissionSet] {
			sets = append(sets, map[string]any{"key": entry.PermissionSet, "title": entry.Title})
			seen[entry.PermissionSet] = true
		}
	}
	slices.SortFunc(entries, func(a, b authorization.EffectiveAssignment) int { return cmp.Compare(a.ID, b.ID) })
	f.roles, err = allowed(map[string]any{"sets": sets, "assignments": entries})
	return f.roles, err
}

func (b *AuthorizationBinding) bindScopes(check authorization.Check, resource resourceDefinition, scopes []actionScope, options *authorization.ActionOptions) error {
	if resource.Collection != "" {
		if len(scopes) != 1 || scopes[0].Slot != resource.Collection || len(resource.Collections) != 0 {
			return errors.New("invalid collection action")
		}
		scopes[0].collection = resource.Collection
	}
	for i := range scopes {
		scope := &scopes[i]
		if scope.collection == "" {
			scope.collection = resource.Collections[scope.Slot]
		}
		if !databaseOperation(scope.On) || b.Catalog == nil || !slices.Contains(b.Collections, scope.collection) {
			return fmt.Errorf("unsupported action scope %q", scope.Slot)
		}
		target, ok := b.Catalog.Lookup(scope.collection)
		if !ok || len(target.PrimaryKey) != 1 {
			return errors.New("unsupported action scope collection")
		}
		if scope.Fields == nil {
			scope.readFields = slices.Sorted(maps.Keys(target.Fields))
			scope.Fields = scope.readFields
			if scope.On == "create" || scope.On == "update" {
				scope.Fields = make([]string, 0, len(scope.readFields))
				for _, name := range scope.readFields {
					field := target.Fields[name]
					if !field.Managed && !(scope.On == "create" && name == target.PrimaryKey[0] && field.Default != nil) {
						scope.Fields = append(scope.Fields, name)
					}
				}
			}
		} else {
			scope.readFields = scope.Fields
		}
		for _, name := range scope.Fields {
			if _, ok := target.Fields[name]; !ok {
				return fmt.Errorf("unsupported scope field %q", name)
			}
		}
		if len(scope.Relations) != 0 {
			if err := b.bindRelations(scope, target, scope.Relations, nil); err != nil {
				return err
			}
			raw, err := json.Marshal(map[string]any{scope.On: map[string]any{"scope": true, "fields": scope.Fields, "relations": scope.Relations}})
			if err != nil {
				return err
			}
			if _, err := tsrepository.ParsePolicy(raw); err != nil {
				return err
			}
		}
		options.DataScopes = append(options.DataScopes, authorization.DataScope{Key: scope.Slot, Collection: scope.collection, Operation: scope.On})
	}
	if len(scopes) > 0 {
		if b.scopes == nil {
			b.scopes = make(map[authorization.Check][]actionScope)
		}
		b.scopes[check] = scopes
	}
	return nil
}

func recordScope(key string, policy authorization.RecordPolicy) any {
	if policy.All {
		return true
	}
	ids := policy.IDs
	if ids == nil {
		ids = []string{}
	}
	return map[string]any{"kind": "filter", "version": 1, "root": map[string]any{"kind": "group", "logic": "and", "items": []any{map[string]any{"kind": "condition", "path": []string{key}, "operator": "$in", "value": ids}}}}
}

func (b *AuthorizationBinding) policies(ctx context.Context, p *authorization.Permissions, f *permissionFrame, check authorization.Check, native bool) (json.RawMessage, error) {
	scopes := b.scopes[check]
	if source := b.ReadActions[check]; source != nil {
		scopes = source.scopes[check]
		if native || source.Catalog != b.Catalog || source.Service != b.Service || len(scopes) != 1 || scopes[0].On != "read" {
			return nil, errors.New("invalid shared read action")
		}
	}
	if len(scopes) == 0 || native && (f.route == nil || f.route.Check != check || len(scopes) != 1 || f.route.Collection != scopes[0].collection) {
		return nil, errors.New("unbound resource action")
	}
	decision := p.Authorize(ctx, check)
	if decision.Effect == authorization.Deny {
		return json.Marshal(map[string]any{"decision": decision})
	}
	pending := f.issued
	policies := make(map[string]any, len(scopes))
	for _, scope := range scopes {
		rows, ok := decision.Slots[scope.Slot]
		if len(scopes) == 1 && decision.Conditions != nil {
			rows, ok = *decision.Conditions, true
		}
		if decision.Effect != authorization.Conditional || !ok || rows.Collection != scope.collection || rows.Operation != scope.On {
			return json.Marshal(map[string]any{"decision": authorization.Decision{Effect: authorization.Deny,
				Reasons: []authorization.Reason{{Code: "NO_RECORD_ACCESS", Message: "Authorization denied"}},
			}})
		}
		target, _ := b.Catalog.Lookup(rows.Collection)
		filter := recordScope(target.PrimaryKey[0], rows)
		policy := map[string]any{"read": false, "create": false, "delete": false, "update": false}
		if scope.On == "update" || scope.On == "delete" {
			policy["read"] = map[string]any{"scope": filter, "fields": scope.readFields, "relations": false}
		}
		node := map[string]any{"scope": filter}
		relations, err := scope.resolveRelations(ctx, p)
		if err != nil {
			return nil, err
		}
		if scope.On != "delete" {
			node["fields"], node["relations"] = scope.Fields, false
			if len(relations) != 0 {
				node["relations"] = relations
			}
		}
		policy[scope.On] = node
		if native {
			return f.bind(check, scope, policy)
		}
		policies[scope.Slot] = policy
		issued := issuedPolicy{table: rows.Collection, policy: policy}
		if scope.On == "update" {
			issued.projection = filter
			for name, value := range relations {
				node := value.(map[string]any)
				if node["scope"] != nil && (node["connect"] != nil || node["set"] != nil) {
					relation := target.Relations[name]
					pending = append(pending, issuedPolicy{table: relation.Target.Name, projection: node["scope"]})
				}
			}
		}
		pending = append(pending, issued)
	}
	result, err := allowed(policies)
	if err == nil {
		f.issued = pending
	}
	return result, err
}

type repositoryCall struct {
	Table         string
	Action        repoinput.Action
	Policy, Input json.RawMessage
}

func equalJSON(a any, b json.RawMessage) bool {
	raw, err := json.Marshal(a)
	if err != nil {
		return false
	}
	var left, right any
	return json.Unmarshal(raw, &left) == nil && json.Unmarshal(b, &right) == nil && reflect.DeepEqual(left, right)
}

func (c repositoryCall) projection(fields []string, scope any) bool {
	if len(fields) == 0 || (c.Action != repoinput.FindOne && c.Action != repoinput.FindMany) {
		return false
	}
	policy, err := tsrepository.ParsePolicy(c.Policy)
	if err != nil || policy.Read == nil || policy.Read.All || policy.Read.Deny || !slices.Equal(policy.Read.Fields, fields) || len(policy.Read.Relations) != 0 {
		return false
	}
	if scope == nil {
		return policy.Read.Scope != nil
	}
	var raw struct {
		Read struct{ Scope json.RawMessage }
	}
	return json.Unmarshal(c.Policy, &raw) == nil && equalJSON(scope, raw.Read.Scope)
}

func (b *AuthorizationBinding) execute(ctx context.Context, payload json.RawMessage) (json.RawMessage, error) {
	f, _ := ctx.Value(frameKey{}).(*permissionFrame)
	var call repositoryCall
	if f == nil || json.Unmarshal(payload, &call) != nil {
		return nil, errors.New("unbound repository request")
	}
	if link, ok := b.LinkedReads[call.Table]; ok && call.Action == repoinput.FindMany && len(call.Policy) == 0 {
		ids := f.visible[link.Parent]
		if len(ids) == 0 {
			return nil, errors.New("no authorized parent records")
		}
		filter := recordScope(link.ForeignKey, authorization.RecordPolicy{IDs: ids})
		policy, err := json.Marshal(map[string]any{"read": map[string]any{"scope": filter, "fields": link.Fields, "relations": false}})
		if err != nil {
			return nil, err
		}
		call.Policy = policy
		return b.runRepository(ctx, call)
	}
	for _, issued := range f.issued {
		if issued.table != call.Table {
			continue
		}
		if issued.policy != nil && equalJSON(issued.policy, call.Policy) || issued.projection != nil && call.projection(b.Projections[call.Table], issued.projection) {
			return b.runRepository(ctx, call)
		}
	}
	return nil, errors.New("repository policy was not granted to this request")
}

func (b *AuthorizationBinding) runRepository(ctx context.Context, call repositoryCall) (json.RawMessage, error) {
	target, ok := b.Catalog.Lookup(call.Table)
	if !ok {
		return nil, errors.New("unknown repository")
	}
	value, err := tsrepository.ExecutePolicy(ctx, target, call.Action, call.Policy, call.Input)
	if err != nil {
		problem := apierror.Recognize(err)
		if problem == nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"problem": problem.Payload("")})
	}
	if call.Action == repoinput.FindMany && len(b.LinkedReads) > 0 {
		for _, link := range b.LinkedReads {
			if link.Parent != call.Table {
				continue
			}
			frame := ctx.Value(frameKey{}).(*permissionFrame)
			rows, ok := value.([]repoinput.Object)
			if !ok || len(target.PrimaryKey) != 1 {
				return nil, errors.New("invalid linked read")
			}
			if frame.visible == nil {
				frame.visible = make(map[string][]string)
			}
			ids := make([]string, 0, len(rows))
			for _, row := range rows {
				if id, ok := row[target.PrimaryKey[0]].(string); ok {
					ids = append(ids, id)
				}
			}
			frame.visible[call.Table] = ids
			break
		}
	}
	return json.Marshal(map[string]any{"value": value})
}
