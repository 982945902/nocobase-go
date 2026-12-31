package models

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"

	"nocobase.local/server/internal/apierror"
)

type serviceFields struct {
	Title         *string
	Provider      string
	BaseURL       optional[string]
	APIKey        optional[string]
	Enabled       *bool
	Models        []modelInput
	AddModels     []modelInput
	AddChatAgents bool
}

func readServiceFields(w http.ResponseWriter, r *http.Request, creating bool) (serviceFields, error) {
	var fields serviceFields
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 12<<20))
	var raw json.RawMessage
	if err := d.Decode(&raw); err != nil || d.Decode(new(json.RawMessage)) != io.EOF {
		return fields, apierror.InvalidInput(nil)
	}
	var issues inputIssues
	obj := issues.object(raw, nil)
	if obj.values == nil {
		return fields, apierror.InvalidInput(issues)
	}
	fields.Title = issues.text(obj.take("title"), []any{"title"}, creating, true, 1, 100)
	if creating {
		path := []any{"provider"}
		if provider := issues.text(obj.take("provider"), path, true, false, 1, 64); provider != nil {
			fields.Provider = *provider
			if providerOf(*provider).Name == "" {
				issues.add(path, "custom", "No model provider of this type is registered.")
			}
		}
	}
	baseURL := obj.take("baseUrl")
	fields.BaseURL.Set = baseURL != nil
	if inputKind(baseURL) != "null" {
		fields.BaseURL.Value = issues.text(baseURL, []any{"baseUrl"}, false, true, 0, 500)
	}
	key := obj.take("apiKey")
	fields.APIKey.Set = key != nil
	if inputKind(key) != "null" {
		fields.APIKey.Value = issues.text(key, []any{"apiKey"}, false, false, 0, 4000)
	}
	fields.Models = issues.models(obj.take("models"), "models")
	if !creating {
		fields.AddModels = issues.models(obj.take("addModels"), "addModels")
	}
	fields.Enabled = readOptionalBool(&issues, obj.take("enabled"), "enabled")
	if add := readOptionalBool(&issues, obj.take("addChatAgents"), "addChatAgents"); add != nil {
		fields.AddChatAgents = *add
	}
	issues.unknown(obj, nil)
	if len(issues) > 0 {
		return fields, apierror.InvalidInput(issues)
	}
	return fields, nil
}

func validateServiceName(name string) error {
	var issues inputIssues
	issues.length([]any{"serviceName"}, "string", name, 1, 200)
	if len(issues) != 0 {
		return apierror.InvalidInput(issues)
	}
	return nil
}

type inputIssues []apierror.InputIssue

func (issues *inputIssues) add(path []any, code, message string) {
	*issues = append(*issues, apierror.InputIssue{Path: path, Code: code, Message: message})
}

func (issues *inputIssues) accepts(raw json.RawMessage, path []any, expected string) bool {
	received := inputKind(raw)
	if received == expected {
		return true
	}
	issues.add(path, "invalid_type", "Invalid input: expected "+expected+", received "+received)
	return false
}

func inputKind(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "undefined"
	}
	switch raw[0] {
	case '{':
		return "object"
	case '[':
		return "array"
	case '"':
		return "string"
	case 't', 'f':
		return "boolean"
	case 'n':
		return "null"
	default:
		return "number"
	}
}

type inputObject struct {
	values map[string]json.RawMessage
	keys   []string
}

func (issues *inputIssues) object(raw json.RawMessage, path []any) inputObject {
	if !issues.accepts(raw, path, "object") {
		return inputObject{}
	}
	// The enclosing decoder validated the JSON. Retain key order for strict-object errors.
	d := json.NewDecoder(bytes.NewReader(raw))
	_, _ = d.Token()
	obj := inputObject{values: make(map[string]json.RawMessage)}
	for d.More() {
		key, _ := d.Token()
		name := key.(string)
		if _, seen := obj.values[name]; !seen {
			obj.keys = append(obj.keys, name)
		}
		var value json.RawMessage
		_ = d.Decode(&value)
		obj.values[name] = value
	}
	return obj
}

func (obj inputObject) take(key string) json.RawMessage {
	raw := obj.values[key]
	delete(obj.values, key)
	return raw
}

func (issues *inputIssues) unknown(obj inputObject, path []any) {
	if len(obj.values) == 0 {
		return
	}
	var keys []string
	for _, key := range obj.keys {
		if _, exists := obj.values[key]; exists {
			keys = append(keys, `"`+key+`"`)
		}
	}
	label := "Unrecognized key: "
	if len(keys) > 1 {
		label = "Unrecognized keys: "
	}
	issues.add(path, "unrecognized_keys", label+strings.Join(keys, ", "))
}

func (issues *inputIssues) length(path []any, kind, value string, minLength, maxLength int) {
	if value == "" && minLength > 0 {
		issues.add(path, "too_small", fmt.Sprintf("Too small: expected %s to have >=%d characters", kind, minLength))
	}
	if !limit(value, maxLength) {
		issues.add(path, "too_big", fmt.Sprintf("Too big: expected %s to have <=%d characters", kind, maxLength))
	}
}

func (issues *inputIssues) text(raw json.RawMessage, path []any, required, trim bool, minLength, maxLength int) *string {
	if raw == nil && !required || !issues.accepts(raw, path, "string") {
		return nil
	}
	var value string
	_ = json.Unmarshal(raw, &value)
	if trim {
		value = strings.TrimSpace(value)
	}
	issues.length(path, "string", value, minLength, maxLength)
	return &value
}

func readOptionalBool(issues *inputIssues, raw json.RawMessage, field string) *bool {
	if raw == nil || !issues.accepts(raw, []any{field}, "boolean") {
		return nil
	}
	return new(raw[0] == 't')
}

func (issues *inputIssues) models(raw json.RawMessage, field string) []modelInput {
	if raw == nil || !issues.accepts(raw, []any{field}, "array") {
		return nil
	}
	var entries []json.RawMessage
	_ = json.Unmarshal(raw, &entries)
	models := make([]modelInput, 0, len(entries))
	for i, entry := range entries {
		obj := issues.object(entry, []any{field, i})
		if obj.values == nil {
			continue
		}
		start := len(*issues)
		var m modelInput
		if value := issues.text(obj.take("value"), []any{field, i, "value"}, true, true, 1, 200); value != nil {
			m.Value = *value
		}
		if label := issues.text(obj.take("label"), []any{field, i, "label"}, false, true, 0, 200); label != nil {
			m.Label = *label
		}
		if kind := obj.take("kind"); kind != nil {
			_ = json.Unmarshal(kind, &m.Kind)
			if !kindValid(m.Kind) {
				issues.add([]any{field, i, "kind"}, "invalid_value", `Invalid option: expected one of "chat"|"embedding"|"rerank"`)
			}
		}
		m.Dimensions = issues.dimensions(obj.take("dimensions"), []any{field, i, "dimensions"})
		issues.unknown(obj, []any{field, i})
		if len(*issues) == start && m.Dimensions != nil && m.Kind != embedding {
			issues.add([]any{field, i}, "custom", "Only an embedding model has dimensions.")
		}
		models = append(models, m)
	}
	if len(entries) > 500 {
		issues.add([]any{field}, "too_big", "Too big: expected array to have <=500 items")
	}
	return models
}

func (issues *inputIssues) dimensions(raw json.RawMessage, path []any) *int {
	if raw == nil || inputKind(raw) == "null" || !issues.accepts(raw, path, "number") {
		return nil
	}
	var value float64
	if err := json.Unmarshal(raw, &value); err != nil || math.Trunc(value) != value {
		issues.add(path, "invalid_type", "Invalid input: expected int, received number")
	} else if value < 1 {
		issues.add(path, "too_small", "Too small: expected number to be >=1")
	} else if value > 8192 {
		issues.add(path, "too_big", "Too big: expected number to be <=8192")
	} else {
		return new(int(value))
	}
	return nil
}
