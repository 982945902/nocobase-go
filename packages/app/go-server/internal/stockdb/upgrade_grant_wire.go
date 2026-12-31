package stockdb

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

type grantResource struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

type grantOperation struct {
	grantResource
	action string
}

type wireAction map[string]json.RawMessage

func (action wireAction) text(field string) string {
	var value string
	_ = json.Unmarshal(action[field], &value)
	return value
}

func (action wireAction) with(field, value string) wireAction {
	next := maps.Clone(action)
	next[field] = grantRaw(value)
	return next
}

type wireGrant struct {
	Resource grantResource `json:"resource"`
	Actions  []wireAction  `json:"actions"`
	original json.RawMessage
}

func (grant *wireGrant) UnmarshalJSON(raw []byte) error {
	type wire wireGrant
	if err := json.Unmarshal(raw, (*wire)(grant)); err != nil {
		return err
	}
	if grant.Resource.Type == "" || grant.Actions == nil {
		return errors.New("invalid historical grant")
	}
	grant.original = append(grant.original[:0], raw...)
	return nil
}

func (grant wireGrant) MarshalJSON() ([]byte, error) {
	if grant.original != nil {
		return grant.original, nil
	}
	type wire wireGrant
	return json.Marshal(wire(grant))
}

type objectScope struct {
	resource string
	ids      []string
}

type wireObjects []objectScope

func (objects *wireObjects) UnmarshalJSON(raw []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	delimiter, err := decoder.Token()
	if err != nil || delimiter != json.Delim('{') {
		return errors.New("invalid historical object scopes")
	}
	*objects = make(wireObjects, 0)
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return err
		}
		var ids []string
		if err := decoder.Decode(&ids); err != nil {
			return err
		}
		*objects = append(*objects, objectScope{key.(string), ids})
	}
	_, err = decoder.Token()
	return err
}

func (objects wireObjects) MarshalJSON() ([]byte, error) {
	var result strings.Builder
	result.WriteByte('{')
	for i, scope := range objects {
		if i != 0 {
			result.WriteByte(',')
		}
		name, err := encodeGrantJSON(scope.resource)
		if err != nil {
			return nil, err
		}
		ids, err := encodeGrantJSON(scope.ids)
		if err != nil {
			return nil, err
		}
		result.WriteString(name)
		result.WriteByte(':')
		result.WriteString(ids)
	}
	result.WriteByte('}')
	return []byte(result.String()), nil
}

func (upgrade authorizationUpgrade) allowed(op grantOperation) bool {
	return op.Type != "page" && !upgrade.humanOnly[op]
}

func (upgrade authorizationUpgrade) targets(op grantOperation) []grantOperation {
	if targets := upgrade.mappings[op]; len(targets) > 0 {
		return targets
	}
	return []grantOperation{op}
}

func (upgrade authorizationUpgrade) grants(grants []wireGrant, objects wireObjects, credential, digest bool) ([]wireGrant, wireObjects, error) {
	if grants == nil {
		return nil, nil, errors.New("missing historical grants")
	}
	if upgrade.prepareGrants != nil {
		var err error
		grants, err = upgrade.prepareGrants(grants, digest)
		if err != nil {
			return nil, nil, err
		}
	}
	changed := false
	for _, grant := range grants {
		for _, entry := range grant.Actions {
			source := grantOperation{grant.Resource, entry.text("action")}
			if source.action == "" {
				return nil, nil, errors.New("missing historical grant action")
			}
			changed = changed || len(upgrade.mappings[source]) > 0 || (credential && !upgrade.allowed(source))
		}
	}
	if !changed {
		return grants, objects, nil
	}

	groupIndices := make(map[grantResource]int)
	groups := make([]wireGrant, 0)
	renamed := make(map[string][]string)
	for _, grant := range grants {
		for _, entry := range grant.Actions {
			source := grantOperation{grant.Resource, entry.text("action")}
			if credential && source.Type == "page" {
				continue
			}
			for _, target := range upgrade.targets(source) {
				if credential && !upgrade.allowed(target) {
					continue
				}
				index, has := groupIndices[target.grantResource]
				if !has {
					index = len(groups)
					groupIndices[target.grantResource] = index
					groups = append(groups, wireGrant{Resource: target.grantResource})
				}
				next := entry.with("action", target.action)
				if target.Type == "page" {
					next = wireAction{"action": grantRaw(target.action)}
				}
				if !slices.ContainsFunc(groups[index].Actions, func(action wireAction) bool { return grantActionEqual(action, next) }) {
					groups[index].Actions = append(groups[index].Actions, next)
				}
				if !slices.Contains(renamed[source.ID], target.ID) {
					renamed[source.ID] = append(renamed[source.ID], target.ID)
				}
			}
		}
	}
	if objects == nil {
		return groups, nil, nil
	}
	result := make(wireObjects, 0, len(objects))
	indices := make(map[string]int)
	for _, scope := range objects {
		ids := renamed[scope.resource]
		if len(ids) == 0 {
			ids = []string{scope.resource}
		}
		for _, id := range ids {
			if index, has := indices[id]; has {
				var intersection = make([]string, 0)
				for _, existing := range result[index].ids {
					if slices.Contains(scope.ids, existing) {
						intersection = append(intersection, existing)
					}
				}
				result[index].ids = intersection
			} else {
				indices[id] = len(result)
				result = append(result, objectScope{id, scope.ids})
			}
		}
	}
	return groups, result, nil
}

func (upgrade authorizationUpgrade) rule(resource grantResource, actions []wireAction) (grantResource, []wireAction, error) {
	if actions == nil {
		return resource, nil, errors.New("missing historical rule actions")
	}
	if upgrade.prepareRule != nil {
		var err error
		resource, actions, err = upgrade.prepareRule(resource, actions)
		if err != nil {
			return resource, nil, err
		}
	}
	next := make([]wireAction, 0, len(actions))
	var targetResource grantResource
	seen := make(map[[2]string]bool, len(actions))
	for _, action := range actions {
		start := len(next)
		for _, op := range upgrade.targets(grantOperation{resource, action.text("action")}) {
			if op.Type == "page" {
				continue
			}
			if targetResource.Type != "" && targetResource != op.grantResource {
				return resource, nil, errors.New("split the data rule before migrating its resource")
			}
			targetResource = op.grantResource
			scope := string(action["scopeKey"])
			if scope == "" {
				scope = "null"
			}
			key := [2]string{op.action, scope}
			if seen[key] {
				return resource, nil, errors.New("resolve overlapping data rule actions before migration")
			}
			seen[key] = true
			next = append(next, action.with("action", op.action))
		}
		if len(next) == start {
			return resource, nil, errors.New("a data rule requires an operation")
		}
	}
	if targetResource.Type != "" {
		resource = targetResource
	}
	return resource, next, nil
}

func (upgrade authorizationUpgrade) agentActionTargets() map[string][]string {
	targets := make(map[string][]string)
	for from, operations := range upgrade.mappings {
		id := from.ID
		if alternate, ok := upgrade.agentIDs[from]; ok {
			id = alternate
		}
		key := id + "/" + from.action
		targets[key] = nil
		if from.Type != "page" {
			for _, target := range operations {
				if upgrade.allowed(target) {
					targets[key] = append(targets[key], target.ID+"/"+target.action)
				}
			}
		}
	}
	for op := range upgrade.humanOnly {
		targets[op.ID+"/"+op.action] = nil
	}
	return targets
}

func migrateAgentActions(actions []string, targets map[string][]string) []string {
	next := make([]string, 0, len(actions))
	seen := make(map[string]bool, len(actions))
	for _, action := range actions {
		values, replace := targets[action]
		if !replace {
			values = []string{action}
		}
		for _, value := range values {
			if !seen[value] {
				next = append(next, value)
				seen[value] = true
			}
		}
	}
	return next
}

func (upgrade authorizationUpgrade) credentialJSON(text string, metadata bool) (string, error) {
	if !json.Valid([]byte(text)) {
		return "", errors.New("invalid historical credential JSON")
	}
	if !strings.HasPrefix(strings.TrimSpace(text), "{") {
		return text, nil
	}
	outer, err := decodeGrantJSON[map[string]json.RawMessage]([]byte(text))
	if err != nil {
		return "", err
	}
	permissions := outer
	if metadata {
		raw := bytes.TrimSpace(outer["permissions"])
		if len(raw) == 0 || raw[0] != '{' {
			return text, nil
		}
		permissions, err = decodeGrantJSON[map[string]json.RawMessage](raw)
		if err != nil {
			return "", err
		}
	} else {
		version, _ := decodeGrantJSON[string](permissions["$v"])
		if version != "2" {
			return text, nil
		}
	}
	raw := bytes.TrimSpace(permissions["grants"])
	if len(raw) == 0 || raw[0] != '[' {
		return text, nil
	}
	grants, err := decodeGrantJSON[[]wireGrant](raw)
	if err != nil {
		return "", err
	}
	var objects wireObjects
	if raw := permissions["objects"]; len(raw) > 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if err := json.Unmarshal(raw, &objects); err != nil {
			return "", err
		}
	}
	nextGrants, nextObjects, err := upgrade.grants(grants, objects, true, false)
	if err != nil {
		return "", err
	}
	if grantJSONEqual(permissions["grants"], grantRaw(nextGrants)) && grantJSONEqual(grantRaw(objects), grantRaw(nextObjects)) {
		return text, nil
	}
	permissions["grants"] = grantRaw(nextGrants)
	if nextObjects != nil {
		permissions["objects"] = grantRaw(nextObjects)
	}
	if metadata {
		outer["permissions"] = grantRaw(permissions)
	}
	return encodeGrantJSON(outer)
}

func (upgrade authorizationUpgrade) digest(text string) (string, error) {
	input, err := decodeGrantJSON[struct {
		Grants  []string    `json:"grants"`
		Objects wireObjects `json:"objects"`
	}]([]byte(text))
	if err != nil || input.Grants == nil {
		return "", errors.New("invalid historical system-key import request")
	}
	grants := make([]wireGrant, 0, len(input.Grants))
	for _, entry := range input.Grants {
		parts, err := decodeGrantJSON[[]json.RawMessage]([]byte(entry))
		if err != nil || len(parts) != 4 {
			return "", errors.New("invalid historical system-key import grant")
		}
		kind, err1 := decodeGrantJSON[string](parts[0])
		id, err2 := decodeGrantJSON[string](parts[1])
		if err1 != nil || err2 != nil {
			return "", errors.New("invalid historical system-key import resource")
		}
		grants = append(grants, wireGrant{Resource: grantResource{kind, id}, Actions: []wireAction{{"action": parts[2], "policy": parts[3]}}})
	}
	next, objects, err := upgrade.grants(grants, input.Objects, true, true)
	if err != nil {
		return "", err
	}
	entries := make([]string, 0, len(input.Grants))
	for _, grant := range next {
		for _, action := range grant.Actions {
			policy := action["policy"]
			if len(policy) == 0 {
				policy = json.RawMessage("null")
			}
			entry, err := encodeGrantJSON([]any{grant.Resource.Type, grant.Resource.ID, action.text("action"), policy})
			if err != nil {
				return "", err
			}
			entries = append(entries, entry)
		}
	}
	slices.Sort(entries)
	ordering := collate.New(language.English)
	slices.SortFunc(objects, func(a, b objectScope) int { return ordering.CompareString(a.resource, b.resource) })
	return encodeGrantJSON(struct {
		Grants  []string    `json:"grants"`
		Objects wireObjects `json:"objects"`
	}{slices.Compact(entries), objects})
}

// QueryAdapter decodes the JSON column once, and migration-v1 parses a
// remaining string. The seeded SQLite role grants use both layers.
func unwrapGrantJSON(text string) string {
	if strings.HasPrefix(strings.TrimSpace(text), `"`) {
		var raw string
		if json.Unmarshal([]byte(text), &raw) == nil {
			return raw
		}
	}
	return text
}

func decodeGrantJSON[T any](data []byte) (T, error) {
	var value T
	if err := json.Unmarshal(data, &value); err != nil {
		return value, errors.New("invalid historical authorization JSON")
	}
	return value, nil
}

func encodeGrantJSON(value any) (string, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return "", fmt.Errorf("encode historical authorization JSON: %w", err)
	}
	return strings.TrimSuffix(buffer.String(), "\n"), nil
}

func grantRaw(value any) json.RawMessage {
	encoded, err := encodeGrantJSON(value)
	if err != nil {
		panic(err)
	}
	return json.RawMessage(encoded)
}

func grantJSONEqual(a, b []byte) bool {
	if bytes.Equal(a, b) {
		return true
	}
	left, err1 := decodeGrantJSON[any](a)
	right, err2 := decodeGrantJSON[any](b)
	return err1 == nil && err2 == nil && reflect.DeepEqual(left, right)
}

func grantActionEqual(a, b wireAction) bool {
	if len(a) != len(b) {
		return false
	}
	for key, value := range a {
		if !grantJSONEqual(value, b[key]) {
			return false
		}
	}
	return true
}
