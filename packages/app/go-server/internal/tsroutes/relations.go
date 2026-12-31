package tsroutes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/collection"
)

type relationBinding struct {
	path   []string
	target *collection.Collection
	access []relationAccess
}

type relationAccess struct {
	Key    string
	Params json.RawMessage
}

func (a *relationAccess) UnmarshalJSON(data []byte) error {
	if data[0] == '"' {
		return json.Unmarshal(data, &a.Key)
	}
	type object relationAccess
	return json.Unmarshal(data, (*object)(a))
}

func relationFields(target *collection.Collection, shape map[string]any) error {
	value, exists := shape["fields"]
	if !exists {
		shape["fields"] = []string{}
		return nil
	}
	if value == "*" {
		shape["fields"] = slices.Sorted(maps.Keys(target.Fields))
		return nil
	}
	fields, ok := value.([]any)
	if !ok {
		return errors.New("invalid relation fields")
	}
	names := make([]string, 0, len(fields))
	for _, raw := range fields {
		name, _ := raw.(string)
		if _, ok := target.Fields[name]; !ok {
			return fmt.Errorf("unknown field %s.%s", target.Name, name)
		}
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	shape["fields"] = names
	return nil
}

func (b *AuthorizationBinding) bindRelationShape(scope *actionScope, target *collection.Collection, shape map[string]any, path []string) error {
	if err := relationFields(target, shape); err != nil {
		return err
	}
	if children, ok := shape["relations"].(map[string]any); ok {
		return b.bindRelations(scope, target, children, append(path, "relations"))
	}
	return nil
}

func (b *AuthorizationBinding) permitsRelation(target *collection.Collection) bool {
	return target != nil && (slices.Contains(b.Collections, target.Name) || slices.Contains(b.RelationTargets, target.Name))
}

func (b *AuthorizationBinding) bindRelations(scope *actionScope, source *collection.Collection, relations map[string]any, parent []string) error {
	for _, name := range slices.Sorted(maps.Keys(relations)) {
		relation := source.Relations[name]
		node, ok := relations[name].(map[string]any)
		if !ok || !b.permitsRelation(relation.Target) || relation.Through != nil && !b.permitsRelation(relation.Through) {
			return fmt.Errorf("unsupported scope relation %s.%s", source.Name, name)
		}
		if _, ok := node["scope"]; ok {
			return errors.New("relation scope must be derived from record access")
		}
		path := append(slices.Clip(parent), name)
		if access, exists := node["recordAccess"]; exists {
			binding := relationBinding{path: path, target: relation.Target}
			raw, err := json.Marshal(access)
			if err != nil || json.Unmarshal(raw, &binding.access) != nil || binding.access == nil {
				return errors.New("invalid relation record access")
			}
			for _, item := range binding.access {
				if err := b.Service.ValidateRecordAccess(relation.Target, item.Key, item.Params); err != nil {
					return err
				}
			}
			scope.bindings = append(scope.bindings, binding)
			delete(node, "recordAccess")
		}
		node["scope"] = true
		if scope.On == "read" {
			if err := b.bindRelationShape(scope, relation.Target, node, path); err != nil {
				return err
			}
			continue
		}
		for _, op := range []string{"create", "update", "connect", "set", "disconnect", "delete", "upsert"} {
			if node[op] == false {
				delete(node, op)
			}
		}
		for _, op := range []string{"create", "update", "connect", "set"} {
			shape, ok := node[op].(map[string]any)
			if !ok {
				continue
			}
			if through, ok := shape["through"].(map[string]any); ok {
				if relation.Through == nil {
					return errors.New("through permissions require a many-to-many relation")
				}
				if err := relationFields(relation.Through, through); err != nil {
					return err
				}
			}
			if op == "create" || op == "update" {
				if err := b.bindRelationShape(scope, relation.Target, shape, append(path, op)); err != nil {
					return err
				}
			}
		}
		if upsert, ok := node["upsert"].(map[string]any); ok {
			for _, op := range []string{"create", "update"} {
				if shape, ok := upsert[op].(map[string]any); ok {
					if err := b.bindRelationShape(scope, relation.Target, shape, append(path, "upsert", op)); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func (b relationBinding) filter(ctx context.Context, p *authorization.Permissions, operation string) (any, error) {
	var filters []any
	all := false
	for _, access := range b.access {
		filter, err := p.RelationFilter(ctx, b.target, operation, access.Key, access.Params)
		if err != nil {
			return nil, err
		}
		if filter == true {
			all = true
		} else if filter != false && !all {
			filters = append(filters, filter)
		}
	}
	if all {
		return true, nil
	}
	switch len(filters) {
	case 0:
		return false, nil
	case 1:
		return filters[0], nil
	}
	for i, filter := range filters {
		filters[i] = filter.(map[string]any)["root"]
	}
	return map[string]any{"kind": "filter", "version": 1, "collection": b.target.Name, "root": map[string]any{"kind": "group", "logic": "or", "items": filters}}, nil
}

func (s *actionScope) resolveRelations(ctx context.Context, p *authorization.Permissions) (map[string]any, error) {
	if len(s.bindings) == 0 {
		return s.Relations, nil
	}
	// Bindings are in parent-first order. Copy only the paths with request-specific filters.
	result := maps.Clone(s.Relations)
	for _, binding := range s.bindings {
		parent := result
		for _, key := range binding.path[:len(binding.path)-1] {
			child, ok := parent[key].(map[string]any)
			if !ok {
				parent = nil
				break
			}
			copy := maps.Clone(child)
			parent[key] = copy
			parent = copy
		}
		if parent == nil {
			continue
		}
		filter, err := binding.filter(ctx, p, s.On)
		if err != nil {
			return nil, err
		}
		name := binding.path[len(binding.path)-1]
		if filter == false {
			delete(parent, name)
		} else if filter != true {
			node := maps.Clone(parent[name].(map[string]any))
			node["scope"] = filter
			parent[name] = node
		}
	}
	return result, nil
}
