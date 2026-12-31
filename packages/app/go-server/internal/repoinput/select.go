package repoinput

import "maps"

func selectAST(input any, c *Collection, context Object) (Object, error) {
	result, err := ast(input, "select", "INVALID_SELECT", c, nil)
	if err != nil {
		return nil, err
	}
	if object(result["root"])["kind"] != "selection" {
		return nil, problem("INVALID_SELECT", c, nil, "Expected a Repository Select AST version 1.")
	}
	state := selectionState{context: context}
	result["root"], err = state.selection(result["root"], c, []any{"root"}, 0)
	if err != nil {
		return nil, err
	}
	return result, nil
}

type selectionState struct {
	context Object
	nodes   int
}

func (s *selectionState) selection(input any, c *Collection, path []any, depth int) (Object, error) {
	s.nodes++
	if depth > 20 || s.nodes > 200 {
		return nil, problem("INVALID_SELECT", nil, nil, "Selection exceeds the node or depth limit.")
	}
	node := object(input)
	if node["kind"] != "selection" {
		return nil, problem("INVALID_SELECT", c, path, "Expected a selection node.")
	}
	result := maps.Clone(node)
	if raw, exists := node["fields"]; exists {
		fields, ok := projectionNames(raw)
		if !ok {
			return nil, problem("INVALID_SELECT", c, at(path, "fields"), "Select fields must be an array.")
		}
		seen := make(map[string]bool, len(fields))
		for i, raw := range fields {
			p := at(path, "fields", i)
			name, ok := raw.(string)
			if !ok {
				return nil, problem("INVALID_SELECT", c, p, "Selected field names must be strings.")
			}
			if _, err := scalarField(c, name, p); err != nil {
				return nil, err
			}
			if seen[name] {
				err := problem("INVALID_SELECT", c, p, "Field %q is selected more than once.", name)
				err.Field = name
				return nil, err
			}
			seen[name] = true
		}
		result["fields"] = fields
	}
	if raw, exists := node["includes"]; exists {
		includes, ok := raw.([]any)
		if !ok {
			return nil, problem("INVALID_SELECT", c, at(path, "includes"), "Select includes must be an array.")
		}
		seen := make(map[string]bool, len(includes))
		normalized := make([]any, len(includes))
		for i, raw := range includes {
			item := object(raw)
			p := at(path, "includes", i)
			name, ok := item["relation"].(string)
			if item["kind"] != "include" || !ok {
				return nil, problem("INVALID_SELECT", c, p, "Expected an include selection node.")
			}
			if seen[name] {
				err := problem("INVALID_SELECT", c, p, "Relation %q is included more than once.", name)
				err.Relation = name
				return nil, err
			}
			seen[name] = true
			relation, err := relationField(c, name, at(p, "relation"))
			if err != nil {
				return nil, err
			}
			normalized[i], err = s.branch(item, relation, c, name, nil, p, depth+1)
			if err != nil {
				return nil, err
			}
		}
		result["includes"] = normalized
	}
	return result, nil
}

func projectionNames(input any) ([]any, bool) {
	switch names := input.(type) {
	case []any:
		return names, true
	case []string:
		result := make([]any, len(names))
		for i, name := range names {
			result[i] = name
		}
		return result, true
	default:
		return nil, false
	}
}

func (s *selectionState) branch(input Object, relation *Relation, source *Collection, name string, inheritedFilter Object, path []any, depth int) (Object, error) {
	c := target(relation)
	result := maps.Clone(input)
	hasResult := false
	if _, hasResult = input["result"]; hasResult && relation != nil && !relation.Many {
		return nil, problem("INVALID_SELECT", nil, path, "Relation aggregates require a to-many relation.")
	}
	selection, err := s.selection(input["select"], c, at(path, "select"), depth)
	if err != nil {
		return nil, err
	}
	result["select"] = selection
	var filter, sort Object
	if raw, exists := input["filter"]; exists {
		filter, err = filterAST(raw, c, s.context)
		if err != nil {
			return nil, err
		}
	}
	if inheritedFilter != nil {
		if filter == nil {
			filter = inheritedFilter
		} else {
			filter = Object{"kind": "filter", "version": 1, "root": Object{"kind": "group", "logic": "and", "items": []any{inheritedFilter["root"], filter["root"]}}}
			if c != nil {
				filter["collection"] = c.Name
			}
		}
	}
	if filter != nil {
		result["filter"] = filter
	}
	if raw, exists := input["sort"]; exists {
		sort, err = sortAST(raw, c)
		if err != nil {
			return nil, err
		}
		if relation != nil && !relation.Many && len(sortItems(sort)) != 0 {
			return nil, problem("INVALID_SORT", c, at(path, "sort"), "Relation-local sort is only available for to-many relations.")
		}
		result["sort"] = sort
	}
	if sort == nil && relation != nil && relation.Many {
		sort = primarySort(c)
		if sort != nil {
			result["sort"] = sort
		}
	}
	_, hasLimit := input["limit"]
	_, hasCursor := input["cursor"]
	if relation != nil && !relation.Many && (hasLimit || hasCursor) {
		return nil, problem("INVALID_PAGINATION", c, path, "Relation-local pagination is only available for to-many relations.")
	}
	limit, _, cursor, _, distinct, err := page(input, sort, c)
	if err != nil {
		return nil, err
	}
	if limit != nil {
		result["limit"] = *limit
	}
	if cursor != nil {
		result["cursor"] = cursor
	}
	if distinct != nil {
		result["distinct"] = distinct
	}
	if !hasResult {
		return result, nil
	}
	mode := object(input["result"])
	kind := text(mode["kind"])
	invalidResult := func(path []any, message string) *RepositoryError {
		err := problem("INVALID_SELECT", source, path, "%s", message)
		err.Relation = name
		return err
	}
	if kind == "" {
		return nil, invalidResult([]any{"result"}, "Expected a relation selection result node.")
	}
	if kind != "combine" {
		_, fields := selection["fields"]
		includes, _ := selection["includes"].([]any)
		if fields || len(includes) > 0 {
			return nil, problem("INVALID_SELECT", nil, nil, "Aggregate branches cannot select records or include relations.")
		}
		item := maps.Clone(mode)
		item["alias"] = "value"
		if _, err := aggregateAST(Object{"kind": "aggregate", "version": 1, "items": []any{item}}, c); err != nil {
			return nil, err
		}
		if limit != nil {
			for _, raw := range sortItems(sort) {
				item := object(raw)
				segments, _ := item["path"].([]string)
				if item["kind"] != "field" || len(segments) != 1 {
					return nil, problem("INVALID_SELECT", nil, nil, "Paginated relation aggregates require direct scalar Field sort.")
				}
			}
		}
		return result, nil
	}
	branches := object(mode["branches"])
	if branches == nil {
		return nil, invalidResult([]any{"result", "branches"}, "combine branches must be an object.")
	}
	if len(branches) == 0 || len(branches) > 32 {
		return nil, problem("INVALID_SELECT", nil, nil, "combine requires between 1 and 32 branches.")
	}
	normalized := make(Object, len(branches))
	for _, branchName := range keys(branches) {
		if branchName == "" || oneOf(branchName, "__proto__ constructor prototype") {
			return nil, problem("INVALID_SELECT", nil, nil, "Invalid combine branch name.")
		}
		child := object(branches[branchName])
		p := at(path, "result", "branches", branchName)
		if object(child["select"]) == nil {
			return nil, invalidResult([]any{"result", "branches", branchName}, "Expected a combine branch selection.")
		}
		merged := maps.Clone(child)
		for _, option := range []string{"sort", "limit", "cursor", "direction", "distinct"} {
			if merged[option] == nil {
				if value, exists := input[option]; exists {
					merged[option] = value
				}
			}
		}
		normalized[branchName], err = s.branch(merged, relation, source, name, filter, p, depth+1)
		if err != nil {
			return nil, err
		}
	}
	result["result"] = Object{"kind": "combine", "branches": normalized}
	return result, nil
}
