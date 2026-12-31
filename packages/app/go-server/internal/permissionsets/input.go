package permissionsets

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
)

func badField(field, message string) error {
	var path []any
	if field != "" {
		path = []any{field}
	}
	return apierror.InvalidInput([]apierror.InputIssue{{Path: path, Message: message}})
}

func readInput(body io.Reader, target any) error {
	dec := json.NewDecoder(body)
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil || len(raw) == 0 || raw[0] != '{' {
		return badField("", "Expected a JSON object.")
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return badField("", "Expected a single JSON object.")
	}
	return strict(raw, target)
}

func strict(raw []byte, target any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(target); err != nil {
		return badField("", err.Error())
	}
	return nil
}

func nonempty(raw json.RawMessage, field string) (string, error) {
	var value string
	if json.Unmarshal(raw, &value) != nil || value == "" {
		return "", badField(field, "Expected a non-empty string.")
	}
	return value, nil
}

func titleInput(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return json.Marshal(text)
	}
	var localized struct {
		Key       string `json:"key"`
		Namespace string `json:"ns"`
	}
	if strict(raw, &localized) != nil || strings.TrimSpace(localized.Key) == "" || strings.TrimSpace(localized.Namespace) == "" {
		return nil, badField("title", "Expected a string or a translation descriptor with key and ns.")
	}
	localized.Key = strings.TrimSpace(localized.Key)
	localized.Namespace = strings.TrimSpace(localized.Namespace)
	return json.Marshal(localized)
}

type catalogueQuery interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func (h *handler) grants(ctx context.Context, q catalogueQuery, raw json.RawMessage) ([]authorization.Grant, error) {
	var grants []authorization.Grant
	if len(raw) == 0 || raw[0] != '[' {
		return nil, badField("grants", "Expected an array of grants.")
	}
	if err := strict(raw, &grants); err != nil {
		return nil, err
	}
	for index, grant := range grants {
		path := fmt.Sprintf("grants[%d]", index)
		if grant.Resource.Type == "" || grant.Resource.ID == "" || grant.Actions == nil {
			return nil, badField(path, "Expected a resource type, resource id and actions array.")
		}
		for n, action := range grant.Actions {
			field := fmt.Sprintf("%s.actions[%d]", path, n)
			if action.Action == "" {
				return nil, badField(field+".action", "Expected a non-empty string.")
			}
			check := authorization.Check{Resource: grant.Resource, Action: action.Action}
			if check.Resource.Type == "page" && check.Action == "access" && len(action.Policy) == 0 {
				continue
			}
			options, known := h.authz.LookupAction(check)
			if !known {
				if grant.Resource.Type == "resource" || grant.Resource.Type == "composite" {
					return nil, fault(apierror.InvalidArgument, "INVALID_AUTHORIZATION_INPUT", fmt.Sprintf("Unknown composite resource action: %s.%s", grant.Resource.ID, action.Action))
				}
				return nil, invalid(field+".action", fmt.Sprintf("Unknown authorization action: %s:%s.%s", grant.Resource.Type, grant.Resource.ID, action.Action))
			}
			if !authorization.ValidGrantPolicy(action.Policy, check, options) {
				return nil, invalid(field+".policy", "Invalid or inapplicable grant policy.")
			}
			if err := h.validateCustomFilter(ctx, q, check, options, action.Policy, field+".policy"); err != nil {
				return nil, err
			}
		}
	}
	return grants, nil
}

func (h *handler) validateCustomFilter(ctx context.Context, q catalogueQuery, check authorization.Check, options authorization.ActionOptions, policy json.RawMessage, field string) error {
	if len(policy) == 0 {
		return nil
	}
	var p struct {
		Scopes map[string]json.RawMessage `json:"scopes"`
	}
	if err := json.Unmarshal(policy, &p); err != nil {
		return err
	}
	scopes := options.RecordScopes()
	for slot, raw := range p.Scopes {
		var collection string
		for _, scope := range scopes {
			if slot == scope.Key || len(scopes) == 1 && slot == check.Resource.ID {
				collection = scope.Collection
				break
			}
		}
		if bytes.Equal(raw, []byte(`"customFilter"`)) {
			return invalid(field, "Custom Filter requires configured conditions.")
		}
		if len(raw) == 0 || raw[0] != '{' {
			continue
		}
		var selection struct {
			Type   string `json:"type"`
			Key    string `json:"key"`
			Params struct {
				Filter json.RawMessage `json:"filter"`
			} `json:"params"`
		}
		if err := json.Unmarshal(raw, &selection); err != nil {
			return invalid(field, "Invalid record selection.")
		}
		if selection.Type != "recordAccess" || selection.Key != "customFilter" {
			continue
		}
		filter := selection.Params.Filter
		if bytes.Equal(filter, []byte("true")) || bytes.Equal(filter, []byte("false")) {
			continue
		}
		fields, err := h.collectionFields(ctx, q, collection)
		if err != nil {
			return err
		}
		nodes := 0
		if !validFilter(filter, fields, 0, &nodes) {
			return invalid(field, "Invalid Custom Filter conditions.")
		}
	}
	return nil
}

func validFilter(raw json.RawMessage, fields []string, depth int, nodes *int) bool {
	*nodes = *nodes + 1
	if len(raw) == 0 || depth > 8 || *nodes > 100 {
		return false
	}
	var node struct {
		Kind     string            `json:"kind"`
		Logic    string            `json:"logic"`
		Items    []json.RawMessage `json:"items"`
		Path     []string          `json:"path"`
		Operator string            `json:"operator"`
		Value    json.RawMessage   `json:"value"`
	}
	if json.Unmarshal(raw, &node) != nil {
		return false
	}
	switch node.Kind {
	case "group":
		if node.Logic != "and" && node.Logic != "or" || len(node.Items) == 0 {
			return false
		}
		for _, item := range node.Items {
			if !validFilter(item, fields, depth+1, nodes) {
				return false
			}
		}
		return true
	case "condition":
		if len(node.Path) != 1 || !slices.Contains(fields, node.Path[0]) {
			return false
		}
		switch node.Operator {
		case "$empty", "$notEmpty", "$isTruly", "$isFalsy":
			return true
		case "$in":
			var values []any
			if json.Unmarshal(node.Value, &values) != nil || values == nil {
				return false
			}
			for _, value := range values {
				switch item := value.(type) {
				case string:
				case float64:
					if math.Abs(item) > 1<<53-1 || math.Trunc(item) != item {
						return false
					}
				default:
					return false
				}
			}
			return true
		case "$eq", "$ne", "$gt", "$gte", "$lt", "$lte", "$includes", "$notIncludes", "$startsWith", "$endsWith", "$dateOn", "$dateNotOn", "$dateBefore", "$dateAfter", "$dateNotBefore", "$dateNotAfter", "$dateBetween":
			return len(node.Value) != 0
		}
	}
	return false
}
