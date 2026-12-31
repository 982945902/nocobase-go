package reporouter

import (
	"fmt"
	"maps"
	"slices"

	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/repoinput"
)

type object = repoinput.Object

// Policy is owned by the host. A nil rule denies the corresponding operation.
// In a request constraint a nil rule keeps the exposure's permission as-is.
type Policy struct {
	Read   *ReadRule
	Create *WriteRule
	Update *WriteRule
	Delete *WriteRule
}

// ReadRule limits row visibility, field references and relation traversal. All
// grants all fields and relations. Deny explicitly withdraws a permission.
type ReadRule struct {
	All, Deny bool
	Scope     repoinput.Object
	Fields    []string
	Relations map[string]*ReadRule
}

// WriteRule grants an operation and optionally limits its rows or values.
// Delete uses only the scope. Defaults apply to createOne.
type WriteRule struct {
	All, Deny bool
	Scope     repoinput.Object
	Shape     WriteShape
	Defaults  repoinput.Object
}

type WriteShape struct {
	Fields    []string
	Relations map[string]RelationWriteRule
}

type RelationWriteRule struct {
	Scope      repoinput.Object
	Operations map[string]RelationWriteOperation
}

// RelationWriteOperation grants one normalized relation operation. Create and
// update payloads use their corresponding shape, including both for upsert.
// A nil Through forbids join payloads. A non-nil Through lists writable fields.
type RelationWriteOperation struct {
	Create, Update *WriteShape
	Through        []string
}

func bindPolicy(c *collection.Collection, p Policy, patch bool) (Policy, error) {
	read, err := bindRead(c, p.Read, patch, 0)
	if err != nil {
		return Policy{}, err
	}
	create, err := bindWrite(c, p.Create, repoinput.CreateOne, patch)
	if err != nil {
		return Policy{}, err
	}
	update, err := bindWrite(c, p.Update, repoinput.UpdateOne, patch)
	if err != nil {
		return Policy{}, err
	}
	remove, err := bindWrite(c, p.Delete, repoinput.DeleteOne, patch)
	return Policy{read, create, update, remove}, err
}

func bindScope(c *collection.Collection, scope object) (object, error) {
	if scope == nil {
		return nil, nil
	}
	filter, err := repoinput.NormalizeFilter(scope, c.Input(), nil)
	if err != nil {
		return nil, err
	}
	root, err := bindScopeNode(c.Name, obj(filter["root"]))
	if err != nil {
		return nil, err
	}
	return object{"kind": "filter", "version": 1, "collection": c.Name, "root": root}, nil
}

func bindScopeNode(name string, node object) (object, error) {
	if node["kind"] == "relation" {
		return nil, fmt.Errorf("collection %q policy scope cannot traverse relations", name)
	}
	if node["kind"] == "group" {
		// NormalizeFilter has already allocated the group and items slice.
		items := list(node["items"])
		for i, raw := range items {
			child, err := bindScopeNode(name, obj(raw))
			if err != nil {
				return nil, err
			}
			items[i] = child
		}
		return node, nil
	}
	result := object{"kind": "condition", "path": node["path"], "operator": node["operator"]}
	for _, key := range []string{"mode", "jsonPath", "value"} {
		if value, ok := node[key]; ok {
			result[key] = cloneJSON(value)
		}
	}
	return result, nil
}

func cloneJSON(value any) any {
	switch v := value.(type) {
	case object:
		result := make(object, len(v))
		for key, item := range v {
			result[key] = cloneJSON(item)
		}
		return result
	case []any:
		result := make([]any, len(v))
		for i, item := range v {
			result[i] = cloneJSON(item)
		}
		return result
	case []string:
		return slices.Clone(v)
	default:
		return v
	}
}

func bindFields(c *collection.Collection, fields []string) ([]string, error) {
	seen := make(map[string]bool, len(fields))
	for _, name := range fields {
		if _, ok := c.Fields[name]; !ok || seen[name] {
			return nil, fmt.Errorf("collection %q policy contains invalid or repeated scalar field %q", c.Name, name)
		}
		seen[name] = true
	}
	return slices.Clone(fields), nil
}

func bindRead(c *collection.Collection, rule *ReadRule, patch bool, depth int) (*ReadRule, error) {
	if rule == nil {
		return nil, nil
	}
	if rule.Deny {
		return &ReadRule{Deny: true}, nil
	}
	if depth > 20 {
		return nil, fmt.Errorf("collection %q read policy exceeds the relation depth limit", c.Name)
	}
	result := *rule
	var err error
	if result.Scope, err = bindScope(c, rule.Scope); err != nil {
		return nil, err
	}
	if result.Fields, err = bindFields(c, rule.Fields); err != nil {
		return nil, err
	}
	if !patch && !rule.All && result.Fields == nil {
		result.Fields = []string{}
	}
	if rule.Relations != nil || !patch && !rule.All {
		result.Relations = make(map[string]*ReadRule, len(rule.Relations))
	}
	for name, child := range rule.Relations {
		relation, ok := c.Relations[name]
		if !ok || child == nil {
			return nil, fmt.Errorf("collection %q has invalid read policy for relation %q", c.Name, name)
		}
		node, err := bindRead(relation.Target, child, patch, depth+1)
		if err != nil {
			return nil, err
		}
		result.Relations[name] = node
	}
	return &result, nil
}

func bindWrite(c *collection.Collection, rule *WriteRule, action repoinput.Action, patch bool) (*WriteRule, error) {
	if rule == nil {
		return nil, nil
	}
	if rule.Deny {
		return &WriteRule{Deny: true}, nil
	}
	result := *rule
	var err error
	if result.Scope, err = bindScope(c, rule.Scope); err != nil {
		return nil, err
	}
	if action == repoinput.DeleteOne && (rule.Shape.Fields != nil || rule.Shape.Relations != nil) {
		return nil, fmt.Errorf("collection %q delete policy accepts only a scope", c.Name)
	}
	if result.Shape, err = bindShape(c, rule.Shape, !patch && !rule.All, 0); err != nil {
		return nil, err
	}
	if rule.Defaults != nil {
		if action != repoinput.CreateOne {
			return nil, fmt.Errorf("collection %q only create policy accepts defaults", c.Name)
		}
		result.Defaults = maps.Clone(rule.Defaults)
		for name, value := range result.Defaults {
			if _, ok := c.Fields[name]; !ok {
				return nil, fmt.Errorf("collection %q policy default names unknown scalar field %q", c.Name, name)
			}
			switch value.(type) {
			case object, []any, []string:
				return nil, fmt.Errorf("collection %q policy default for %q must be scalar", c.Name, name)
			}
		}
		if len(result.Defaults) != 0 {
			if _, err := repoinput.Normalize(repoinput.CreateOne, object{"values": result.Defaults}, c.Input(), nil); err != nil {
				return nil, err
			}
		}
	}
	return &result, nil
}

func bindShape(c *collection.Collection, shape WriteShape, restricted bool, depth int) (WriteShape, error) {
	if depth > 20 {
		return WriteShape{}, fmt.Errorf("collection %q write policy exceeds the relation depth limit", c.Name)
	}
	fields, err := bindFields(c, shape.Fields)
	if err != nil {
		return WriteShape{}, err
	}
	if restricted && fields == nil {
		fields = []string{}
	}
	result := WriteShape{Fields: fields}
	if restricted || shape.Relations != nil {
		result.Relations = make(map[string]RelationWriteRule, len(shape.Relations))
	}
	for name, rule := range shape.Relations {
		r, ok := c.Relations[name]
		if !ok {
			return WriteShape{}, fmt.Errorf("collection %q has invalid write policy for relation %q", c.Name, name)
		}
		scope, err := bindScope(r.Target, rule.Scope)
		if err != nil {
			return WriteShape{}, err
		}
		operations := make(map[string]RelationWriteOperation, len(rule.Operations))
		for op, permit := range rule.Operations {
			switch op {
			case "create", "update", "upsert", "connect", "disconnect", "set", "delete":
			default:
				return WriteShape{}, fmt.Errorf("collection %q relation %q has invalid write operation %q", c.Name, name, op)
			}
			for _, part := range []**WriteShape{&permit.Create, &permit.Update} {
				if *part != nil {
					bound, err := bindShape(r.Target, **part, true, depth+1)
					if err != nil {
						return WriteShape{}, err
					}
					*part = &bound
				}
			}
			if permit.Through != nil && r.Through == nil {
				return WriteShape{}, fmt.Errorf("collection %q relation %q has no through collection", c.Name, name)
			}
			if r.Through != nil {
				if permit.Through, err = bindFields(r.Through, permit.Through); err != nil {
					return WriteShape{}, err
				}
			}
			operations[op] = permit
		}
		result.Relations[name] = RelationWriteRule{scope, operations}
	}
	return result, nil
}

func intersectFields(base, patch []string) []string {
	if patch == nil {
		return base
	}
	if base == nil {
		return patch
	}
	result := make([]string, 0, min(len(base), len(patch)))
	for _, name := range base {
		if slices.Contains(patch, name) {
			result = append(result, name)
		}
	}
	return result
}

func intersectRelations[T any](base, patch map[string]T, combine func(T, T) T) map[string]T {
	if patch == nil {
		return base
	}
	if base == nil {
		return patch
	}
	result := make(map[string]T)
	for name, earlier := range base {
		if later, ok := patch[name]; ok {
			result[name] = combine(earlier, later)
		}
	}
	return result
}

func narrowRead(base, patch *ReadRule) *ReadRule {
	if base == nil || base.Deny || patch == nil {
		return base
	}
	if patch.Deny {
		return patch
	}
	return &ReadRule{
		All:   base.All && patch.Scope == nil && patch.Fields == nil && patch.Relations == nil,
		Scope: andFilters(base.Scope, patch.Scope), Fields: intersectFields(base.Fields, patch.Fields),
		Relations: intersectRelations(base.Relations, patch.Relations, narrowRead),
	}
}

func narrowShape(base, patch WriteShape) WriteShape {
	return WriteShape{
		Fields: intersectFields(base.Fields, patch.Fields),
		Relations: intersectRelations(base.Relations, patch.Relations, func(a, b RelationWriteRule) RelationWriteRule {
			return RelationWriteRule{andFilters(a.Scope, b.Scope), intersectRelations(a.Operations, b.Operations, func(a, b RelationWriteOperation) RelationWriteOperation {
				var through []string
				if a.Through != nil && b.Through != nil {
					through = intersectFields(a.Through, b.Through)
				}
				return RelationWriteOperation{
					Create: narrowOperationShape(a.Create, b.Create), Update: narrowOperationShape(a.Update, b.Update),
					Through: through,
				}
			})}
		}),
	}
}

func narrowOperationShape(a, b *WriteShape) *WriteShape {
	if a == nil || b == nil {
		return nil
	}
	result := narrowShape(*a, *b)
	return &result
}

func narrowWrite(base, patch *WriteRule) *WriteRule {
	if base == nil || base.Deny || patch == nil {
		return base
	}
	if patch.Deny {
		return patch
	}
	result := &WriteRule{Scope: andFilters(base.Scope, patch.Scope), Shape: narrowShape(base.Shape, patch.Shape), Defaults: maps.Clone(base.Defaults)}
	if patch.Defaults != nil {
		if result.Defaults == nil {
			result.Defaults = object{}
		}
		maps.Copy(result.Defaults, patch.Defaults)
	}
	return result
}

func andFilters(a, b object) object {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return object{"kind": "filter", "version": 1, "root": andGroups(obj(a["root"]), obj(b["root"]))}
}

func andGroups(a, b object) object {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return object{"kind": "group", "logic": "and", "items": []any{a, b}}
}

func obj(value any) object { result, _ := value.(object); return result }
func list(value any) []any { result, _ := value.([]any); return result }
func str(value any) string { result, _ := value.(string); return result }
func stringsList(value any) []string {
	if result, ok := value.([]string); ok {
		return result
	}
	items := list(value)
	result := make([]string, len(items))
	for i, item := range items {
		result[i] = str(item)
	}
	return result
}
