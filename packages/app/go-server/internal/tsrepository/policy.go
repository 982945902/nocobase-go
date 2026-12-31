package tsrepository

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/repoinput"
	"nocobase.local/server/internal/reporouter"
)

// ExecutePolicy runs a TypeScript repository call using its bound policy.
// The input contains repository options, with builders resolved to their ASTs.
func ExecutePolicy(ctx context.Context, repository *collection.Collection, action repoinput.Action, policy json.RawMessage, input json.RawMessage) (any, error) {
	bound, err := parsePolicy(policy, false)
	if err != nil {
		return nil, &repoinput.RepositoryError{Code: "INVALID_POLICY", Collection: repository.Name, Message: "The repository policy is invalid.", Cause: err}
	}
	var options repoinput.Object
	if len(bytes.TrimSpace(input)) != 0 {
		if !json.Valid(input) || decode(input, &options) != nil || options == nil {
			return nil, &repoinput.RepositoryError{Code: "INVALID_AST", Collection: repository.Name, Message: "Repository options must be a JSON object."}
		}
	}
	return reporouter.ExecutePolicy(ctx, repository, action, bound, options)
}

// ParsePolicy translates a JSON RepositoryPolicy or a partial narrowing policy.
// Omitted properties stay nil so a narrowing policy only changes explicit rules.
func ParsePolicy(raw json.RawMessage) (reporouter.Policy, error) {
	return parsePolicy(raw, true)
}

type policyNode map[string]json.RawMessage

func parsePolicy(raw json.RawMessage, partial bool) (reporouter.Policy, error) {
	var result reporouter.Policy
	if len(bytes.TrimSpace(raw)) == 0 {
		return result, nil
	}
	node, err := readPolicyNode(raw, "policy", "read", "create", "update", "delete")
	if err != nil {
		return result, err
	}
	if raw := node["read"]; raw != nil {
		result.Read, err = parseReadRule(raw, "read", partial, 0)
		if err != nil {
			return reporouter.Policy{}, err
		}
	}
	for _, rule := range []struct {
		name string
		out  **reporouter.WriteRule
	}{{"create", &result.Create}, {"update", &result.Update}, {"delete", &result.Delete}} {
		if raw := node[rule.name]; raw != nil {
			*rule.out, err = parseWriteRule(raw, rule.name, partial)
			if err != nil {
				return reporouter.Policy{}, err
			}
		}
	}
	return result, nil
}

func readPolicyNode(raw json.RawMessage, path string, allowed ...string) (policyNode, error) {
	var node policyNode
	if err := json.Unmarshal(raw, &node); err != nil || node == nil {
		return nil, fmt.Errorf("%s must be a policy object", path)
	}
	for _, name := range slices.Sorted(maps.Keys(node)) {
		if !slices.Contains(allowed, name) {
			return nil, fmt.Errorf("%s contains unsupported member %q", path, name)
		}
	}
	return node, nil
}

func policyScope(raw json.RawMessage, path string, required bool) (repoinput.Object, error) {
	if string(raw) == "true" || raw == nil && !required {
		return nil, nil
	}
	var scope repoinput.Object
	if err := decode(raw, &scope); err != nil || scope == nil {
		return nil, fmt.Errorf("%s.scope must be true or a repository filter", path)
	}
	return scope, nil
}

func policyFields(raw json.RawMessage, path string) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	if string(raw) == "false" {
		return []string{}, nil
	}
	var names []json.RawMessage
	if err := json.Unmarshal(raw, &names); err != nil || names == nil {
		return nil, fmt.Errorf("%s.fields must be false or a list of field names", path)
	}
	fields := make([]string, len(names))
	seen := make(map[string]struct{}, len(names))
	for i, name := range names {
		if err := json.Unmarshal(name, &fields[i]); err != nil || fields[i] == "" || strings.ContainsAny(fields[i], ".*") {
			return nil, fmt.Errorf("%s.fields[%d] must be a direct field name", path, i)
		}
		if _, exists := seen[fields[i]]; exists {
			return nil, fmt.Errorf("%s.fields[%d] repeats field %q", path, i, fields[i])
		}
		seen[fields[i]] = struct{}{}
	}
	return fields, nil
}

func policyRelations(raw json.RawMessage, path string) (policyNode, error) {
	if raw == nil {
		return nil, nil
	}
	if string(raw) == "false" {
		return policyNode{}, nil
	}
	var relations policyNode
	if err := json.Unmarshal(raw, &relations); err != nil || relations == nil {
		return nil, fmt.Errorf("%s.relations must be false or a relation map", path)
	}
	return relations, nil
}

func parseReadRule(raw json.RawMessage, path string, partial bool, depth int) (*reporouter.ReadRule, error) {
	if depth > 20 {
		return nil, fmt.Errorf("%s exceeds the policy relation depth limit", path)
	}
	switch string(raw) {
	case "true":
		return &reporouter.ReadRule{All: true}, nil
	case "false":
		return &reporouter.ReadRule{Deny: true}, nil
	}
	node, err := readPolicyNode(raw, path, "scope", "fields", "relations")
	if err != nil {
		return nil, err
	}
	scope, err := policyScope(node["scope"], path, !partial)
	if err != nil {
		return nil, err
	}
	fields, err := policyFields(node["fields"], path)
	if err != nil {
		return nil, err
	}
	relations, err := policyRelations(node["relations"], path)
	if err != nil {
		return nil, err
	}
	rule := &reporouter.ReadRule{Scope: scope, Fields: fields}
	if relations != nil {
		rule.Relations = make(map[string]*reporouter.ReadRule, len(relations))
	}
	for _, name := range slices.Sorted(maps.Keys(relations)) {
		child, err := parseReadRule(relations[name], path+".relations."+name, partial, depth+1)
		if err != nil {
			return nil, err
		}
		rule.Relations[name] = child
	}
	return rule, nil
}

func parseWriteRule(raw json.RawMessage, action string, partial bool) (*reporouter.WriteRule, error) {
	switch string(raw) {
	case "true":
		return &reporouter.WriteRule{All: true}, nil
	case "false":
		return &reporouter.WriteRule{Deny: true}, nil
	}
	allowed := []string{"scope"}
	if action != "delete" {
		allowed = append(allowed, "fields", "relations")
	}
	if action == "create" {
		allowed = append(allowed, "defaults")
	}
	node, err := readPolicyNode(raw, action, allowed...)
	if err != nil {
		return nil, err
	}
	scope, err := policyScope(node["scope"], action, !partial)
	if err != nil {
		return nil, err
	}
	shape, err := parseWriteShape(node, action, action == "create", 0)
	if err != nil {
		return nil, err
	}
	rule := &reporouter.WriteRule{Scope: scope, Shape: shape}
	if raw := node["defaults"]; raw != nil {
		if err := decode(raw, &rule.Defaults); err != nil || rule.Defaults == nil {
			return nil, fmt.Errorf("%s.defaults must be an object", action)
		}
	}
	return rule, nil
}

func parseWriteShape(node policyNode, path string, createOnly bool, depth int) (reporouter.WriteShape, error) {
	if depth > 20 {
		return reporouter.WriteShape{}, fmt.Errorf("%s exceeds the policy relation depth limit", path)
	}
	fields, err := policyFields(node["fields"], path)
	if err != nil {
		return reporouter.WriteShape{}, err
	}
	relations, err := policyRelations(node["relations"], path)
	if err != nil {
		return reporouter.WriteShape{}, err
	}
	shape := reporouter.WriteShape{Fields: fields}
	if relations != nil {
		shape.Relations = make(map[string]reporouter.RelationWriteRule, len(relations))
	}
	for _, name := range slices.Sorted(maps.Keys(relations)) {
		rule, err := parseRelationWrites(relations[name], path+".relations."+name, createOnly, depth+1)
		if err != nil {
			return reporouter.WriteShape{}, err
		}
		shape.Relations[name] = rule
	}
	return shape, nil
}

func parseRelationWrites(raw json.RawMessage, path string, createOnly bool, depth int) (reporouter.RelationWriteRule, error) {
	allowed := []string{"scope", "create", "connect"}
	if !createOnly {
		allowed = append(allowed, "update", "upsert", "disconnect", "set", "delete")
	}
	node, err := readPolicyNode(raw, path, allowed...)
	if err != nil {
		return reporouter.RelationWriteRule{}, err
	}
	scope, err := policyScope(node["scope"], path, false)
	if err != nil {
		return reporouter.RelationWriteRule{}, err
	}
	rule := reporouter.RelationWriteRule{Scope: scope, Operations: make(map[string]reporouter.RelationWriteOperation)}
	for _, name := range slices.Sorted(maps.Keys(node)) {
		if name == "scope" {
			continue
		}
		operation, err := parseRelationOperation(node[name], path+"."+name, name, createOnly, depth)
		if err != nil {
			return reporouter.RelationWriteRule{}, err
		}
		rule.Operations[name] = operation
	}
	return rule, nil
}

func parseRelationOperation(raw json.RawMessage, path, action string, createOnly bool, depth int) (reporouter.RelationWriteOperation, error) {
	var result reporouter.RelationWriteOperation
	var err error
	switch action {
	case "create", "update":
		var shape *reporouter.WriteShape
		shape, result.Through, err = parseRelationShape(raw, path, createOnly, action == "create", depth)
		if action == "create" {
			result.Create = shape
		} else {
			result.Update = shape
		}
	case "upsert":
		var node policyNode
		node, err = readPolicyNode(raw, path, "create", "update")
		if err != nil {
			break
		}
		result.Create, _, err = parseRelationShape(node["create"], path+".create", createOnly, false, depth)
		if err == nil {
			result.Update, _, err = parseRelationShape(node["update"], path+".update", createOnly, false, depth)
		}
	case "connect", "set":
		if string(raw) != "false" {
			var node policyNode
			node, err = readPolicyNode(raw, path, "through")
			if err == nil {
				result.Through, err = parseThroughFields(node["through"], path+".through")
			}
		}
	default:
		_, err = readPolicyNode(raw, path)
	}
	return result, err
}

func parseRelationShape(raw json.RawMessage, path string, createOnly, allowThrough bool, depth int) (*reporouter.WriteShape, []string, error) {
	allowed := []string{"fields", "relations"}
	if allowThrough {
		allowed = append(allowed, "through")
	}
	node, err := readPolicyNode(raw, path, allowed...)
	if err != nil {
		return nil, nil, err
	}
	shape, err := parseWriteShape(node, path, createOnly, depth)
	if err != nil {
		return nil, nil, err
	}
	through, err := parseThroughFields(node["through"], path+".through")
	return &shape, through, err
}

func parseThroughFields(raw json.RawMessage, path string) ([]string, error) {
	if raw == nil || string(raw) == "false" {
		return nil, nil
	}
	node, err := readPolicyNode(raw, path, "fields")
	if err != nil {
		return nil, err
	}
	if node["fields"] == nil {
		return []string{}, nil
	}
	return policyFields(node["fields"], path)
}
