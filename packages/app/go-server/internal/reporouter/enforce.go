package reporouter

import (
	"fmt"
	"maps"
	"slices"

	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/repoinput"
)

func applyPolicy(c *collection.Collection, policy Policy, action repoinput.Action, input object) (repoinput.Request, collection.MutationScope, error) {
	var scope collection.MutationScope
	writing := isWrite(action)
	rule := writeRule(policy, action)
	if writing && (rule == nil || rule.Deny) {
		return repoinput.Request{}, scope, repositoryError(c, "WRITE_FORBIDDEN", fmt.Sprintf("%s is forbidden by Policy.", action), nil)
	}
	_, selected := input["select"]
	reads := !writing || action != repoinput.DeleteOne || selected
	if reads && (policy.Read == nil || policy.Read.Deny) {
		return repoinput.Request{}, scope, repositoryError(c, "READ_FORBIDDEN", "Reading from this Repository is forbidden by Policy.", nil)
	}
	var protected object
	options := input
	if action == repoinput.CreateOne && len(rule.Defaults) != 0 {
		options = maps.Clone(input)
		values := maps.Clone(rule.Defaults)
		caller := obj(input["values"])
		maps.Copy(values, caller)
		options["values"] = values
		protected = maps.Clone(rule.Defaults)
		for field := range caller {
			delete(protected, field)
		}
	}
	req, err := repoinput.Normalize(action, options, c.Input(), nil)
	if err != nil {
		return req, scope, err
	}
	if writing {
		scope, err = checkMutation(c, rule.Shape, req.Mutation, protected, []any{"values"})
		if err != nil {
			return req, scope, err
		}
		if action != repoinput.CreateOne {
			req.Filter = andFilters(req.Filter, rule.Scope)
		}
		scope.Filter = rule.Scope
	} else {
		req.Filter, err = readFilter(c, policy.Read, req.Filter, []any{"root"})
		if err != nil {
			return req, scope, err
		}
		if err := readFields(c, policy.Read, req.By, []any{"by"}); err != nil {
			return req, scope, err
		}
		if err := readAggregate(c, policy.Read, req.Aggregate); err != nil {
			return req, scope, err
		}
		if err := readFields(c, policy.Read, req.Distinct, []any{"distinct"}); err != nil {
			return req, scope, err
		}
		// A grouped sort names only group keys and already-checked aggregate aliases.
		if action != repoinput.GroupBy && (!repoinput.IsDefaultSort(req.Sort) || req.Cursor != nil) {
			if err := readSort(c, policy.Read, req.Sort); err != nil {
				return req, scope, err
			}
		}
	}
	if action == repoinput.FindMany || action == repoinput.FindOne || writing && reads {
		if req.Select == nil && policy.Read.Fields != nil {
			req.Select = object{"kind": "select", "version": 1, "root": object{"kind": "selection"}}
		}
		if err := readSelection(c, policy.Read, obj(req.Select["root"]), []any{"root"}); err != nil {
			return req, scope, err
		}
	}
	return req, scope, nil
}

func writeRule(policy Policy, action repoinput.Action) *WriteRule {
	switch action {
	case repoinput.CreateOne:
		return policy.Create
	case repoinput.UpdateOne:
		return policy.Update
	case repoinput.DeleteOne:
		return policy.Delete
	default:
		return nil
	}
}

func repositoryError(c *collection.Collection, code, message string, path []any) *repoinput.RepositoryError {
	return &repoinput.RepositoryError{Code: code, Message: message, Path: path, Collection: c.Name}
}

func nested(path []any, parts ...any) []any { return append(path[:len(path):len(path)], parts...) }

func readField(c *collection.Collection, rule *ReadRule, name string, path []any) error {
	if name == "" || rule.Fields == nil || slices.Contains(rule.Fields, name) {
		return nil
	}
	for field, r := range c.Relations {
		child := rule.Relations[field]
		if r.Type == "belongsTo" && r.ForeignKey == name && (rule.Relations == nil || child != nil && !child.Deny && (child.Fields == nil || slices.Contains(child.Fields, r.TargetKey))) {
			return nil
		}
	}
	err := repositoryError(c, "FIELD_READ_FORBIDDEN", fmt.Sprintf("Field %q is not readable by Policy.", name), path)
	err.Field = name
	return err
}

func readFields(c *collection.Collection, rule *ReadRule, fields []string, path []any) error {
	for i, name := range fields {
		if err := readField(c, rule, name, nested(path, i)); err != nil {
			return err
		}
	}
	return nil
}

var unrestrictedRead = &ReadRule{All: true}

func readRelation(c *collection.Collection, rule *ReadRule, name string, path []any) (*collection.Collection, *ReadRule, error) {
	r := c.Relations[name]
	if rule.Relations == nil {
		return r.Target, unrestrictedRead, nil
	}
	child := rule.Relations[name]
	if child == nil || child.Deny {
		err := repositoryError(c, "RELATION_READ_FORBIDDEN", fmt.Sprintf("Relation %q is not readable by Policy.", name), path)
		err.Relation = name
		return nil, nil, err
	}
	return r.Target, child, nil
}

func readFilter(c *collection.Collection, rule *ReadRule, ast object, path []any) (object, error) {
	if ast == nil {
		return rule.Scope, nil
	}
	root, err := readFilterNode(c, rule, obj(ast["root"]), path)
	if err != nil {
		return nil, err
	}
	filter := maps.Clone(ast)
	filter["root"] = root
	return andFilters(filter, rule.Scope), nil
}

func readFilterNode(c *collection.Collection, rule *ReadRule, node object, path []any) (object, error) {
	if node == nil || openRead(rule) {
		return node, nil
	}
	switch node["kind"] {
	case "group":
		items := list(node["items"])
		result := make([]any, len(items))
		for i, item := range items {
			next, err := readFilterNode(c, rule, obj(item), nested(path, "items", i))
			if err != nil {
				return nil, err
			}
			result[i] = next
		}
		node = maps.Clone(node)
		node["items"] = result
	case "relation":
		name := stringsList(node["path"])[0]
		target, child, err := readRelation(c, rule, name, nested(path, "path"))
		if err != nil {
			return nil, err
		}
		filter, err := readFilterNode(target, child, obj(node["filter"]), nested(path, "filter"))
		if err != nil {
			return nil, err
		}
		node = maps.Clone(node)
		if combined := andGroups(filter, obj(child.Scope["root"])); combined != nil {
			node["filter"] = combined
		}
	case "condition":
		return node, readField(c, rule, stringsList(node["path"])[0], nested(path, "path"))
	}
	return node, nil
}

func readSort(c *collection.Collection, rule *ReadRule, ast object) error {
	if openRead(rule) {
		return nil
	}
	for i, item := range list(ast["items"]) {
		node := obj(item)
		path := []any{"items", i}
		target, child := c, rule
		parts := stringsList(node["path"])
		field := str(node["field"])
		if node["kind"] == "aggregate" {
			parts = stringsList(node["relation"])
		} else {
			field, parts = parts[len(parts)-1], parts[:len(parts)-1]
		}
		var scopes []object
		if len(parts) != 0 {
			scopes = make([]object, 0, len(parts))
		}
		for _, name := range parts {
			var err error
			target, child, err = readRelation(target, child, name, path)
			if err != nil {
				return err
			}
			scopes = append(scopes, child.Scope)
		}
		if err := readField(target, child, field, path); err != nil {
			return err
		}
		node["policyScopes"] = scopes
	}
	return nil
}

func readAggregate(c *collection.Collection, rule *ReadRule, ast object) error {
	for i, item := range list(ast["items"]) {
		if err := readField(c, rule, str(obj(item)["field"]), []any{"items", i, "field"}); err != nil {
			return err
		}
	}
	return nil
}

func readSelection(c *collection.Collection, rule *ReadRule, node object, path []any) error {
	if node == nil {
		return nil
	}
	if fields, explicit := node["fields"]; explicit {
		if err := readFields(c, rule, stringsList(fields), nested(path, "fields")); err != nil {
			return err
		}
	} else if rule.Fields != nil {
		fields := make([]any, len(rule.Fields))
		for i, name := range rule.Fields {
			fields[i] = name
		}
		node["fields"] = fields
	}
	for i, raw := range list(node["includes"]) {
		item := obj(raw)
		p := nested(path, "includes", i)
		target, child, err := readRelation(c, rule, str(item["relation"]), nested(p, "relation"))
		if err != nil {
			return err
		}
		if err := readBranch(target, child, item, p); err != nil {
			return err
		}
	}
	return nil
}

func readBranch(c *collection.Collection, rule *ReadRule, item object, path []any) error {
	mode := obj(item["result"])
	if mode["kind"] == "combine" {
		for name, branch := range obj(mode["branches"]) {
			if err := readBranch(c, rule, obj(branch), nested(path, "result", "branches", name)); err != nil {
				return err
			}
		}
		return nil
	}
	if err := readField(c, rule, str(mode["field"]), nested(path, "result", "field")); err != nil {
		return err
	}
	filter, err := readFilter(c, rule, obj(item["filter"]), nested(path, "filter"))
	if err != nil {
		return err
	}
	if filter != nil {
		item["filter"] = filter
	}
	if sort := obj(item["sort"]); sort != nil && (!repoinput.IsDefaultSort(sort) || item["cursor"] != nil) {
		if err := readSort(c, rule, sort); err != nil {
			return err
		}
	}
	if err := readFields(c, rule, stringsList(item["distinct"]), nested(path, "distinct")); err != nil {
		return err
	}
	return readSelection(c, rule, obj(item["select"]), nested(path, "select"))
}

func writeField(c *collection.Collection, fields []string, name string, path []any) error {
	if fields == nil || slices.Contains(fields, name) {
		return nil
	}
	err := repositoryError(c, "FIELD_WRITE_FORBIDDEN", fmt.Sprintf("Field %q is not writable by Policy.", name), path)
	err.Field = name
	err.Details = object{"field": name, "allowedFields": fields}
	return err
}

func checkMutation(c *collection.Collection, shape WriteShape, m *repoinput.Mutation, protected object, path []any) (collection.MutationScope, error) {
	var scope collection.MutationScope
	if m == nil {
		return scope, nil
	}
	for _, name := range slices.Sorted(maps.Keys(m.Values)) {
		if _, defaulted := protected[name]; !defaulted {
			if err := writeField(c, shape.Fields, name, nested(path, name)); err != nil {
				return scope, err
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(m.Atomic)) {
		if err := writeField(c, shape.Fields, name, nested(path, name)); err != nil {
			return scope, err
		}
	}
	if shape.Relations == nil || len(m.Relations) == 0 {
		return scope, nil
	}
	scope.Relations = make(map[string]collection.MutationScope, len(m.Relations))
	for _, name := range slices.Sorted(maps.Keys(m.Relations)) {
		relation := c.Relations[name]
		rule, allowed := shape.Relations[name]
		mutation := m.Relations[name]
		p := nested(path, name)
		forbidden := func(op string) error {
			err := repositoryError(c, "RELATION_WRITE_FORBIDDEN", fmt.Sprintf("Relation %q operation %q is not writable by Policy.", name, op), nested(p, op))
			err.Relation = name
			return err
		}
		if !allowed {
			return scope, forbidden(mutation.Action)
		}
		if mutation.Action == "clear" {
			if _, ok := rule.Operations["disconnect"]; !ok {
				return scope, forbidden("disconnect")
			}
		}
		childScope := collection.MutationScope{Filter: rule.Scope}
		for _, op := range slices.Sorted(maps.Keys(mutation.Operations)) {
			permit, ok := rule.Operations[op]
			if !ok {
				return scope, forbidden(op)
			}
			for i, target := range mutation.Operations[op] {
				if target.Through != nil && permit.Through == nil {
					err := repositoryError(c, "FIELD_WRITE_FORBIDDEN", "Through payload is not allowed.", nested(p, op, i, "through"))
					err.Relation = name
					err.Details = object{"allowedFields": []string{}}
					return scope, err
				}
				for _, name := range slices.Sorted(maps.Keys(target.Through)) {
					if err := writeField(relation.Through, permit.Through, name, nested(p, op, i, "through", name)); err != nil {
						return scope, err
					}
				}
				for _, part := range []struct {
					name   string
					values *repoinput.Mutation
					shape  *WriteShape
				}{{"create", target.Create, permit.Create}, {"update", target.Update, permit.Update}} {
					if part.values == nil {
						continue
					}
					if part.shape == nil {
						return scope, forbidden(op)
					}
					next, err := checkMutation(relation.Target, *part.shape, part.values, nil, nested(p, op, i, part.name))
					if err != nil {
						return scope, err
					}
					childScope = combineMutationScope(childScope, next)
				}
			}
		}
		scope.Relations[name] = childScope
	}
	return scope, nil
}

func combineMutationScope(a, b collection.MutationScope) collection.MutationScope {
	a.Filter = andFilters(a.Filter, b.Filter)
	if len(b.Relations) == 0 {
		return a
	}
	if a.Relations == nil {
		a.Relations = make(map[string]collection.MutationScope, len(b.Relations))
	}
	for name, child := range b.Relations {
		a.Relations[name] = combineMutationScope(a.Relations[name], child)
	}
	return a
}
