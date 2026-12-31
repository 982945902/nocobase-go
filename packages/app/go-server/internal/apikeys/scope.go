package apikeys

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"nocobase.local/server/internal/authorization"
)

type keyPermissions struct {
	Grants  []authorization.Grant `json:"grants"`
	Objects map[string][]string   `json:"objects,omitempty"`
}

type storedScope struct {
	Version string `json:"$v"`
	keyPermissions
	Legacy json.RawMessage `json:"legacy,omitempty"`
}

var emptyScope = &keyPermissions{Grants: []authorization.Grant{}}

func decodePermissions(value sql.NullString) *keyPermissions {
	if !value.Valid {
		return nil
	}
	var stored struct {
		Version string                `json:"$v"`
		Grants  []authorization.Grant `json:"grants"`
		Objects json.RawMessage       `json:"objects"`
	}
	if readJSON(value.String, &stored) != nil || stored.Version != "2" {
		return emptyScope
	}
	var objects map[string][]string
	if len(stored.Objects) != 0 && (json.Unmarshal(stored.Objects, &objects) != nil || objects == nil) {
		return emptyScope
	}
	if stored.Grants == nil {
		stored.Grants = []authorization.Grant{}
	}
	return &keyPermissions{Grants: stored.Grants, Objects: objects}
}

func encodedPermissions(scope *keyPermissions) (any, error) {
	if scope == nil {
		return nil, nil
	}
	raw, err := json.Marshal(storedScope{Version: "2", keyPermissions: *scope})
	return string(raw), err
}

type recordScope struct {
	Type   string                     `json:"type"`
	Scopes map[string]json.RawMessage `json:"scopes"`
}

type recordSelection struct {
	Type string   `json:"type"`
	Key  string   `json:"key,omitempty"`
	IDs  []string `json:"ids,omitempty"`
}

func recordLimit(raw json.RawMessage, collection, owner string, personless bool) (authorization.RecordLimit, error) {
	if len(raw) == 0 {
		return authorization.RecordLimit{All: true}, nil
	}
	var selected recordSelection
	if raw[0] == '"' {
		selected.Type = "recordAccess"
		if json.Unmarshal(raw, &selected.Key) != nil {
			return authorization.RecordLimit{}, unsupportedScope()
		}
	} else {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&selected) != nil {
			return authorization.RecordLimit{}, unsupportedScope()
		}
	}
	switch {
	case selected.Type == "all" && selected.Key == "" && selected.IDs == nil,
		selected.Type == "recordAccess" && selected.Key == "allRecords" && selected.IDs == nil:
		return authorization.RecordLimit{All: true}, nil
	case bytes.Equal(raw, []byte(`""`)):
		return authorization.RecordLimit{}, nil
	case selected.Type == "records" && selected.Key == "" && !slices.Contains(selected.IDs, ""):
		return authorization.RecordLimit{IDs: selected.IDs}, nil
	case selected.Type == "recordAccess" && selected.Key == "users.self" && selected.IDs == nil && collection == "user" && !personless:
		return authorization.RecordLimit{IDs: []string{owner}}, nil
	default:
		return authorization.RecordLimit{}, unsupportedScope()
	}
}

func unsupportedScope() error { return errors.New("unsupported API key data scope") }

func scopeSelections(raw json.RawMessage, check authorization.Check, action authorization.ActionOptions) (map[string]json.RawMessage, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var policy recordScope
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&policy) != nil || policy.Type != "composite" || policy.Scopes == nil {
		return nil, unsupportedScope()
	}
	scopes := action.RecordScopes()
	for key, value := range policy.Scopes {
		index := slices.IndexFunc(scopes, func(scope authorization.DataScope) bool { return scope.Key == key })
		if index == -1 && len(scopes) == 1 && check.Resource.Type == "resource" && key == check.Resource.ID {
			if _, duplicate := policy.Scopes[scopes[0].Key]; duplicate {
				return nil, unsupportedScope()
			}
			index = 0
		}
		if index == -1 || scopes[index].Operation == "create" {
			return nil, unsupportedScope()
		}
		if slot := scopes[index].Key; slot != key {
			delete(policy.Scopes, key)
			policy.Scopes[slot] = bytes.TrimSpace(value)
		} else {
			policy.Scopes[key] = bytes.TrimSpace(value)
		}
	}
	return policy.Scopes, nil
}

func (s *Service) credentialScope(scope *keyPermissions, personless bool, owner, keyID string) authorization.CredentialScope {
	result := authorization.CredentialScope{KeyID: keyID, Personless: personless}
	if scope == nil {
		result.FollowsPerson = !personless
		result.Allows = func(check authorization.Check) bool { return check.Resource.Type != "page" }
		result.Records = func(authorization.Check, string) (authorization.RecordLimit, error) {
			return authorization.RecordLimit{All: true}, nil
		}
		return result
	}
	// Object permissions are plugin-defined and may govern relationships outside a collection. Without their mapping,
	// a key that named one has no application access. The key can still authenticate to the documentation endpoint.
	actions := s.acl.RegisteredActions()
	type savedScope struct {
		policy  json.RawMessage
		records map[string]json.RawMessage
		valid   bool
	}
	byCheck := make(map[authorization.Check]savedScope)
	if len(scope.Objects) == 0 {
		for _, grant := range scope.Grants {
			for _, entry := range grant.Actions {
				input := authorization.Check{Resource: grant.Resource, Action: entry.Action}
				check, options, known := knownAction(actions, input)
				if !known || check.Resource.Type == "page" || personless && strings.HasSuffix(check.Action, ".related") {
					continue
				}
				if previous, duplicate := byCheck[check]; duplicate {
					if !bytes.Equal(previous.policy, entry.Policy) {
						previous.valid = false
						byCheck[check] = previous
					}
					continue
				}
				records, err := scopeSelections(entry.Policy, check, options)
				if err == nil {
					for _, slot := range options.RecordScopes() {
						if _, err = recordLimit(records[slot.Key], slot.Collection, owner, personless); err != nil {
							break
						}
					}
				}
				byCheck[check] = savedScope{policy: entry.Policy, records: records, valid: err == nil}
			}
		}
	}
	result.Allows = func(check authorization.Check) bool { return byCheck[check].valid }
	result.Explicit = result.Allows
	result.RecordsBySlot = func(check authorization.Check, slot, collection string) (authorization.RecordLimit, error) {
		scope := byCheck[check]
		if !scope.valid {
			return authorization.RecordLimit{}, nil
		}
		return recordLimit(scope.records[slot], collection, owner, personless)
	}
	return result
}

func knownAction(actions map[authorization.Check]authorization.ActionOptions, requested authorization.Check) (authorization.Check, authorization.ActionOptions, bool) {
	if options, ok := actions[requested]; ok {
		return requested, options, true
	}
	for check, options := range actions {
		if slices.Contains(options.Aliases, requested) {
			return check, options, true
		}
	}
	return requested, authorization.ActionOptions{}, false
}

// validateGrants checks the requester's current action and record ceiling, and pins the resulting scope to that ceiling.
func (s *Service) validateGrants(ctx context.Context, who *actor, input *keyPermissions, system, rotating bool) (*keyPermissions, error) {
	if input == nil {
		if system {
			return nil, bad("INVALID_PERMISSIONS", "Provide key permissions.")
		}
		if who.credential != nil && !who.credential.PickerAllowed() {
			return nil, exceedsScope()
		}
		return nil, nil
	}
	if input.Grants == nil || len(input.Objects) != 0 {
		return nil, bad("INVALID_PERMISSIONS", "Use explicit grants and supported collection record scopes.")
	}
	result := &keyPermissions{Grants: make([]authorization.Grant, 0, len(input.Grants))}
	actions := s.acl.RegisteredActions()
	seen := make(map[authorization.Check]bool)
	groups := make(map[authorization.Resource]int)
	for _, grant := range input.Grants {
		for _, entry := range grant.Actions {
			check, options, known := knownAction(actions, authorization.Check{Resource: grant.Resource, Action: entry.Action})
			if !known || !options.CredentialAllowed || options.HumanOnly || check.Resource.Type == "page" {
				return nil, bad("KEY_ACTION_HUMAN_ONLY", "The API key action is unavailable to credentials.")
			}
			if seen[check] {
				return nil, bad("INVALID_PERMISSIONS", "List each key action once.")
			}
			seen[check] = true
			if system && strings.HasSuffix(check.Action, ".related") {
				return nil, bad("SYSTEM_KEY_SCOPE", "A system key has no person for related access.")
			}
			decision := who.permissions.Authorize(ctx, check)
			if decision.Effect == authorization.Deny {
				return nil, exceedsScope()
			}
			selected, err := scopeSelections(entry.Policy, check, options)
			if err != nil {
				return nil, bad("INVALID_PERMISSIONS", "The action has an unsupported record scope.")
			}
			pinned := map[string]any{}
			for _, slot := range options.RecordScopes() {
				if slot.Operation == "create" {
					continue
				}
				holder := decision.Conditions
				if holder == nil {
					bound, exists := decision.Slots[slot.Key]
					if !exists {
						if raw := selected[slot.Key]; len(raw) != 0 && !bytes.Equal(raw, []byte(`""`)) {
							return nil, exceedsScope()
						}
						pinned[slot.Key] = ""
						continue
					}
					holder = &bound
				}
				raw := selected[slot.Key]
				limit, err := recordLimit(raw, slot.Collection, who.principal.ID, system)
				if err != nil {
					return nil, bad("INVALID_PERMISSIONS", "The action has an unsupported record selector.")
				}
				switch {
				case len(raw) == 0:
					if rotating && !holder.All {
						return nil, exceedsScope()
					}
					limit = authorization.RecordLimit{All: holder.All, IDs: holder.IDs}
				case limit.All && !holder.All:
					return nil, exceedsScope()
				case !limit.All && !holder.All:
					for _, id := range limit.IDs {
						if !holder.Allows(id) {
							return nil, exceedsScope()
						}
					}
				}
				if !rotating && len(raw) != 0 && !bytes.Equal(raw, []byte(`""`)) && !limit.All {
					ids := slices.Compact(slices.Sorted(slices.Values(limit.IDs)))
					if len(ids) == 0 || len(ids) > 100 {
						return nil, bad("INVALID_PERMISSIONS", "Choose between one and 100 records.")
					}
					records, _, err := s.recordPage(ctx, *holder, ids, "", 1)
					if err != nil {
						return nil, err
					}
					if len(records) != len(ids) {
						return nil, exceedsScope()
					}
					limit.IDs = ids
				}
				switch {
				case len(raw) != 0:
					pinned[slot.Key] = raw
				case !limit.All:
					pinned[slot.Key] = map[string]any{"type": "records", "ids": append([]string{}, limit.IDs...)}
				case len(entry.Policy) == 0 && check == authorization.ActionAccess("users", "view") && options.Collection == slot.Key && who.permissions.IsUnrestricted():
					pinned[slot.Key] = "allRecords"
				default:
					pinned[slot.Key] = map[string]any{"type": "all"}
				}
			}
			if len(pinned) > 0 {
				entry.Policy, err = json.Marshal(map[string]any{"type": "composite", "scopes": pinned})
				if err != nil {
					return nil, err
				}
			}
			entry.Action = check.Action
			index, exists := groups[check.Resource]
			if !exists {
				index = len(result.Grants)
				groups[check.Resource] = index
				result.Grants = append(result.Grants, authorization.Grant{Resource: check.Resource})
			}
			result.Grants[index].Actions = append(result.Grants[index].Actions, entry)
		}
	}
	return result, nil
}

func exceedsScope() error {
	return forbidden("KEY_SCOPE_EXCEEDS_YOURS", "A key may only get permissions and records the caller holds.")
}
