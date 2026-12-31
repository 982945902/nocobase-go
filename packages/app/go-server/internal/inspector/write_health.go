package inspector

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"nocobase.local/server/internal/collection"
)

func writeProblems(target *collection.Collection, node map[string]json.RawMessage, path string) []storedIssue {
	issues := fieldProblems(target, node["fields"], path, nil)
	if len(node["relations"]) == 0 || string(node["relations"]) == "false" {
		return issues
	}
	relations, valid := policyObject(node["relations"])
	if !valid {
		return append(issues, invalidPolicyField(path+".relations", "Expected false or relation permissions by name."))
	}
	for _, name := range slices.Sorted(maps.Keys(relations)) {
		rulePath := path + ".relations." + name
		rule, valid := policyObject(relations[name])
		if !valid {
			issues = append(issues, invalidPolicyField(rulePath, "Expected a relation permission."))
			continue
		}
		relation, found := target.Relations[name]
		if !found {
			issues = append(issues, storedIssue{Field: rulePath, Reason: fmt.Sprintf("Relation %q does not exist on %q.", name, target.Name), Problem: map[string]string{"code": "RELATION_NOT_FOUND", "relation": name, "collection": target.Name}})
			continue
		}
		for _, operation := range []string{"create", "update"} {
			if nested, ok := policyObject(rule[operation]); ok {
				issues = append(issues, writeProblems(relation.Target, nested, rulePath+"."+operation)...)
			}
		}
		if upsert, ok := policyObject(rule["upsert"]); ok {
			create, createOK := policyObject(upsert["create"])
			update, updateOK := policyObject(upsert["update"])
			if createOK && updateOK {
				issues = append(issues, writeProblems(relation.Target, create, rulePath+".upsert.create")...)
				issues = append(issues, writeProblems(relation.Target, update, rulePath+".upsert.update")...)
			}
		}
		for _, operation := range []string{"create", "connect", "set"} {
			nested, _ := policyObject(rule[operation])
			through, ok := policyObject(nested["through"])
			if !ok {
				continue
			}
			throughPath := rulePath + "." + operation + ".through"
			if relation.Through == nil {
				issues = append(issues, storedIssue{Field: throughPath, Reason: "through requires a belongsToMany relation.", Problem: map[string]string{"code": "THROUGH_NOT_SUPPORTED", "relation": name}})
				continue
			}
			managed := []string{relation.ForeignKey, relation.OtherKey}
			managed = append(managed, relation.Through.PrimaryKey...)
			issues = append(issues, fieldProblems(relation.Through, through["fields"], throughPath, managed)...)
		}
	}
	return issues
}

func fieldProblems(target *collection.Collection, raw json.RawMessage, path string, managed []string) []storedIssue {
	if len(raw) == 0 || string(raw) == `"*"` {
		return nil
	}
	var fields []*string
	if json.Unmarshal(raw, &fields) != nil || fields == nil || slices.Contains(fields, nil) {
		return []storedIssue{invalidPolicyField(path+".fields", "Expected '*' or a list of field names.")}
	}
	var issues []storedIssue
	for index, name := range fields {
		field, found := target.Fields[*name]
		if !found || field.Managed || slices.Contains(managed, *name) {
			issues = append(issues, storedIssue{Field: fmt.Sprintf("%s.fields.%d", path, index), Reason: fmt.Sprintf("Field %q is not a writable scalar field of %q.", *name, target.Name), Problem: map[string]string{"code": "FIELD_NOT_WRITABLE", "field": *name, "collection": target.Name}})
		}
	}
	return issues
}

func policyObject(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	var object map[string]json.RawMessage
	err := json.Unmarshal(raw, &object)
	return object, err == nil && object != nil
}

func invalidPolicyField(path, message string) storedIssue {
	return storedIssue{Field: path, Reason: message, Problem: map[string]string{"code": "INVALID_POLICY"}}
}
