package accessrules

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/database"
)

type rule struct {
	id       string
	Key      string                  `json:"key"`
	Resource authorization.Resource  `json:"resource"`
	Actions  []ruleAction            `json:"actions"`
	Title    json.RawMessage         `json:"title,omitempty"`
	Subjects []authorization.Subject `json:"subjects,omitzero"`
	Reason   *string                 `json:"reason,omitempty"`
}

type ruleAction struct {
	Action    string          `json:"action"`
	ScopeKey  string          `json:"scopeKey,omitempty"`
	Selection json.RawMessage `json:"selection"`
}

type selection struct {
	Type   string          `json:"type"`
	IDs    []string        `json:"ids"`
	Key    string          `json:"key"`
	Params json.RawMessage `json:"params"`
}

type patch map[string]json.RawMessage

func (p patch) apply(current rule) rule {
	if raw := p["key"]; raw != nil {
		_ = json.Unmarshal(raw, &current.Key)
	}
	if raw := p["resource"]; raw != nil {
		_ = json.Unmarshal(raw, &current.Resource)
	}
	if raw := p["actions"]; raw != nil {
		_ = json.Unmarshal(raw, &current.Actions)
	}
	if raw := p["title"]; raw != nil {
		current.Title = raw
		if bytes.Equal(raw, []byte("null")) || bytes.Equal(raw, []byte(`""`)) {
			current.Title = nil
		}
	}
	if raw := p["subjects"]; raw != nil {
		var subjects []authorization.Subject
		_ = json.Unmarshal(raw, &subjects)
		current.Subjects = subjects
	}
	if raw := p["reason"]; raw != nil {
		_ = json.Unmarshal(raw, &current.Reason)
	}
	return current
}

func bad(field, message string) error {
	return apierror.InvalidInput([]apierror.InputIssue{{Path: []any{field}, Message: message}})
}

func invalid(field, message string) error {
	if field == "" {
		return fault(apierror.InvalidArgument, "INVALID_AUTHORIZATION_INPUT", message)
	}
	return apierror.New(apierror.Options{
		Status: apierror.InvalidArgument, Reason: "INVALID_AUTHORIZATION_INPUT", Domain: "authorization", Message: message,
		FieldViolations: []apierror.FieldViolation{{Field: field, Description: message}},
	})
}

func strict(raw json.RawMessage, shape byte, dest any) bool {
	if len(raw) == 0 || raw[0] != shape {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(dest) == nil
}

func normalizedReference(raw json.RawMessage) (authorization.Resource, bool) {
	var resource authorization.Resource
	ok := strict(raw, '{', &resource)
	resource.Type, resource.ID = strings.TrimSpace(resource.Type), strings.TrimSpace(resource.ID)
	return resource, ok && resource.Type != "" && resource.ID != ""
}

func normalizedSelection(raw json.RawMessage) bool {
	var s selection
	var fields map[string]json.RawMessage
	if !strict(raw, '{', &s) || json.Unmarshal(raw, &fields) != nil {
		return false
	}
	switch s.Type {
	case "all":
		return len(fields) == 1
	case "records":
		return len(fields) == 2 && s.IDs != nil && !slices.Contains(s.IDs, "")
	case "recordAccess":
		return s.Key != "" && fields["ids"] == nil
	default:
		return false
	}
}

func normalizedActions(raw json.RawMessage) ([]ruleAction, error) {
	var items []json.RawMessage
	if !strict(raw, '[', &items) {
		return nil, bad("actions", "Expected an array of actions.")
	}
	actions := make([]ruleAction, len(items))
	for index, raw := range items {
		field := fmt.Sprintf("actions.%d", index)
		var input struct {
			Action    string          `json:"action"`
			ScopeKey  json.RawMessage `json:"scopeKey"`
			Selection json.RawMessage `json:"selection"`
		}
		if !strict(raw, '{', &input) {
			return nil, bad(field, "Expected an action and record selection.")
		}
		var scope string
		if len(input.ScopeKey) != 0 && (json.Unmarshal(input.ScopeKey, &scope) != nil || strings.TrimSpace(scope) == "") {
			return nil, bad(field+".scopeKey", "Expected a non-empty scope key.")
		}
		if strings.TrimSpace(input.Action) == "" {
			return nil, bad(field+".action", "Expected a non-empty action.")
		}
		if !normalizedSelection(input.Selection) {
			return nil, bad(field+".selection", "Expected a valid record selection.")
		}
		actions[index] = ruleAction{Action: strings.TrimSpace(input.Action), ScopeKey: strings.TrimSpace(scope), Selection: input.Selection}
	}
	return actions, nil
}

func (k ruleKind) readInput(body io.Reader, creating bool) (patch, error) {
	decoder := json.NewDecoder(body)
	var input patch
	if err := decoder.Decode(&input); err != nil || input == nil {
		return nil, bad("", "Expected a JSON object.")
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, bad("", "Expected a single JSON object.")
	}
	if creating {
		for _, field := range []string{"key", "resource", "actions"} {
			if input[field] == nil {
				return nil, bad(field, "This field is required.")
			}
		}
	}
	if input["subjects"] == nil && (k.name == "sharingRules" || creating && k.assignments != "") {
		return nil, apierror.InvalidInput([]apierror.InputIssue{{Path: []any{"subjects"}, Message: "Invalid input: expected array, received undefined", Code: "invalid_type"}})
	}
	for key, raw := range input {
		var normalized any
		switch key {
		case "key":
			var id string
			if err := json.Unmarshal(raw, &id); err != nil || strings.TrimSpace(id) == "" {
				return nil, bad(key, "Expected a non-empty key.")
			}
			id = strings.TrimSpace(id)
			if slices.Contains([]string{"options", "subjects", "records"}, id) {
				return nil, apierror.InvalidInput([]apierror.InputIssue{{Path: []any{key}, Message: "Must not be one of the reserved keys: options, subjects, records.", Code: "custom"}})
			}
			normalized = id
		case "resource":
			resource, ok := normalizedReference(raw)
			if !ok {
				return nil, bad(key, "Expected a resource type and ID.")
			}
			normalized = resource
		case "actions":
			actions, err := normalizedActions(raw)
			if err != nil {
				return nil, err
			}
			normalized = actions
		case "title":
			if k.assignments == "" {
				return nil, bad(key, "Unknown field.")
			}
			var title *string
			if json.Unmarshal(raw, &title) == nil {
				normalized = title
				break
			}
			var titleRef struct {
				Key string `json:"key"`
				NS  string `json:"ns"`
			}
			ok := strict(raw, '{', &titleRef)
			titleRef.Key, titleRef.NS = strings.TrimSpace(titleRef.Key), strings.TrimSpace(titleRef.NS)
			if !ok || titleRef.Key == "" || titleRef.NS == "" {
				return nil, bad(key, "Expected a string or a translation descriptor with key and ns.")
			}
			normalized = titleRef
		case "reason":
			if k.assignments == "" {
				return nil, bad(key, "Unknown field.")
			}
			var reason *string
			if json.Unmarshal(raw, &reason) != nil {
				return nil, bad(key, "Expected a string or null.")
			}
			if reason != nil {
				trimmed := strings.TrimSpace(*reason)
				if *reason == "" {
					reason = nil
				} else if trimmed == "" {
					return nil, invalid("", "reason must be a non-empty string")
				} else {
					reason = &trimmed
				}
			}
			normalized = reason
		case "subjects":
			if k.assignments == "" {
				return nil, bad(key, "Unknown field.")
			}
			var refs []json.RawMessage
			if !strict(raw, '[', &refs) {
				return nil, bad(key, "Expected an array of eligible subjects.")
			}
			if len(refs) == 0 && k.name == "sharingRules" {
				return nil, apierror.InvalidInput([]apierror.InputIssue{{Path: []any{key}, Message: "Choose at least one recipient.", Code: "too_small"}})
			}
			seen := make(map[authorization.Subject]bool, len(refs))
			subjects := make([]authorization.Subject, len(refs))
			var duplicates []apierror.InputIssue
			for index, ref := range refs {
				field := fmt.Sprintf("subjects.%d", index)
				value, ok := normalizedReference(ref)
				if !ok {
					return nil, bad(field, "Expected a subject type and ID.")
				}
				subject := authorization.Subject{Type: value.Type, ID: value.ID}
				if seen[subject] {
					duplicates = append(duplicates, apierror.InputIssue{Path: []any{key, index}, Message: fmt.Sprintf("Subject %s:%s is listed more than once.", subject.Type, subject.ID), Code: "custom"})
				}
				seen[subject] = true
				subjects[index] = subject
			}
			if len(duplicates) != 0 {
				return nil, apierror.InvalidInput(duplicates)
			}
			normalized = subjects
		default:
			return nil, bad(key, "Unknown field.")
		}
		canonical, err := json.Marshal(normalized)
		if err != nil {
			return nil, err
		}
		input[key] = canonical
	}
	return input, nil
}

func (h *handler) validate(ctx context.Context, conn queryer, catalog *collection.Catalog, current rule) error {
	resource := current.Resource
	var registered map[authorization.Check]authorization.ActionOptions
	switch resource.Type {
	case "database.collection":
		if _, ok := catalog.Lookup(resource.ID); !ok || !h.authz.IsRuleCollection(resource.ID) {
			return invalid("resource.id", "Unknown data rule collection")
		}
	case "resource", "composite":
		registered = h.authz.RegisteredActions()
		known := false
		for check := range registered {
			if check.Resource == resource {
				known = true
				break
			}
		}
		if !known {
			if resource.Type == "composite" {
				return invalid("resource.id", "Unknown composite")
			}
			return invalid("resource.type", "Unsupported rule resource")
		}
	default:
		return invalid("resource.type", "Unsupported rule resource")
	}
	seen := make(map[[2]string]bool, len(current.Actions))
	for _, action := range current.Actions {
		pair := [2]string{action.Action, action.ScopeKey}
		if seen[pair] {
			return invalid("actions", "Duplicate rule actions")
		}
		seen[pair] = true
	}
	selectsAll := false
	for index, action := range current.Actions {
		field := fmt.Sprintf("actions.%d", index)
		check := authorization.Check{Resource: resource, Action: action.Action}
		name := resource.ID
		var scope authorization.ActionOptions
		if resource.Type == "database.collection" {
			if !slices.Contains([]string{"read", "update", "delete"}, action.Action) {
				return invalid(field+".action", "Unsupported data rule action")
			}
			if action.ScopeKey != "" {
				return invalid(field+".scopeKey", "Collection rules do not accept scopeKey")
			}
		} else {
			if _, ok := registered[check]; !ok {
				return invalid(field+".action", "Unsupported data rule action")
			}
			var ok bool
			scope, ok = h.authz.RecordScope(check, action.ScopeKey)
			if !ok {
				return invalid(field+".scopeKey", "Unknown composite resource data scope")
			}
			name = scope.Collection
		}
		target, ok := catalog.Lookup(name)
		if !ok {
			return invalid(field+".scopeKey", "Unknown composite resource data scope")
		}
		var selected selection
		if !normalizedSelection(action.Selection) || json.Unmarshal(action.Selection, &selected) != nil {
			return invalid("", "Invalid record selection")
		}
		selectsAll = selectsAll || selected.Type == "all"
		if selected.Type != "recordAccess" {
			continue
		}
		selectorField := field + ".selection.key"
		switch selected.Key {
		case "allRecords", "users.self", "users.myDepartment", "users.nonProtected", "recordsIOwn", "recordsICreated", "customFilter":
		default:
			if !slices.Contains(h.authz.RegisteredRecordSelectors(), selected.Key) {
				return invalid(selectorField, "Unknown record access")
			}
		}
		if scope.RecordAccess != nil && !slices.Contains(scope.RecordAccess, selected.Key) {
			return invalid(selectorField, "Record access does not apply to this data scope")
		}
		if err := h.authz.ValidateRecordAccess(target, selected.Key, selected.Params); err != nil {
			return invalid(field+".selection.key", err.Error())
		}
	}
	if h.kind.name == "sharingRules" {
		if err := h.shareable(ctx, conn, current.Subjects); err != nil {
			return err
		}
		if selectsAll {
			return invalid("", "A sharing-rules rule cannot select all records")
		}
	}
	return nil
}

func (h *handler) shareable(ctx context.Context, conn queryer, subjects []authorization.Subject) error {
	var ids []string
	for _, subject := range subjects {
		if subject.Type == authorization.UserPrincipal {
			ids = append(ids, subject.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	argument, idColumn := `SELECT value FROM json_each(?)`, `"id"`
	if database.IsMySQL(h.db) {
		argument = `SELECT CAST(value AS BINARY) FROM JSON_TABLE(?, '$[*]' COLUMNS (value VARCHAR(255) PATH '$')) AS entries`
		idColumn = `CAST("id" AS BINARY)`
	} else if database.IsPostgres(h.db) {
		argument = `SELECT value FROM jsonb_array_elements_text(CAST(? AS jsonb))`
	} else if database.IsOracle(h.db) {
		argument = `SELECT value FROM JSON_TABLE(?, '$[*]' COLUMNS (value VARCHAR2(255) PATH '$'))`
	}
	rows, err := conn.QueryContext(ctx, `SELECT "id" FROM "user" WHERE "kind" = 'person' AND "deleted_at" IS NULL AND `+idColumn+` IN (`+argument+`)`, string(encoded))
	if err != nil {
		return err
	}
	defer rows.Close()
	found := make(map[string]bool, len(ids))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		found[id] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var refused []string
	for _, id := range ids {
		if !found[id] {
			refused = append(refused, id)
		}
	}
	if len(refused) != 0 {
		return invalid("", fmt.Sprintf("A sharing rule cannot name user %s: only people can be shared with.", strings.Join(refused, ", ")))
	}
	return nil
}
