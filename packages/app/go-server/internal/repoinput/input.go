package repoinput

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
)

// Action identifies a standard repository HTTP operation.
type Action string

const (
	FindMany        Action = "findMany"
	FindOne         Action = "findOne"
	Count           Action = "count"
	Aggregate       Action = "aggregate"
	GroupBy         Action = "groupBy"
	Exists          Action = "exists"
	CreateOne       Action = "createOne"
	UpdateOne       Action = "updateOne"
	DeleteOne       Action = "deleteOne"
	DefaultMaxLimit int64  = 100
	MaxSafeInteger  int64  = 1<<53 - 1
)

type Object = map[string]any

var allowed = map[Action][]string{
	FindMany: {"filter", "select", "sort", "distinct", "limit", "offset", "cursor", "direction"},
	FindOne:  {"filter", "select", "sort"}, Count: {"filter"}, Exists: {"filter"},
	Aggregate: {"filter", "aggregate"}, GroupBy: {"by", "filter", "aggregate", "having", "sort"},
	CreateOne: {"values", "select"}, UpdateOne: {"filter", "values", "select", "ifVersion"},
	DeleteOne: {"filter", "select", "ifVersion"},
}

func (a Action) Valid() bool              { _, ok := allowed[a]; return ok }
func (a Action) AllowedOptions() []string { return slices.Clone(allowed[a]) }

// Decode validates the HTTP envelope and preserves JSON numbers as json.Number.
// A maxLimit of zero selects the standard exposure default.
func Decode(action Action, contentType string, body io.Reader, maxLimit int64) (Object, error) {
	mediaType, _, _ := strings.Cut(contentType, ";")
	if !strings.EqualFold(strings.TrimSpace(mediaType), "application/json") {
		return nil, inputError(415, "UNSUPPORTED_MEDIA_TYPE", "Repository requests require application/json.")
	}
	decoder := json.NewDecoder(body)
	decoder.UseNumber()
	first, err := decoder.Token()
	if err != nil {
		return nil, invalidJSON()
	}
	if first != json.Delim('{') {
		// Consume the rest of an array before classifying its envelope.
		if first == json.Delim('[') {
			for decoder.More() {
				var item any
				if decoder.Decode(&item) != nil {
					return nil, invalidJSON()
				}
			}
			if _, err := decoder.Token(); err != nil {
				return nil, invalidJSON()
			}
		}
		if _, err := decoder.Token(); err != io.EOF {
			return nil, invalidJSON()
		}
		return nil, inputError(400, "INVALID_REPOSITORY_INPUT", "Request body must be an object.")
	}
	input := Object{}
	var keys []string
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, invalidJSON()
		}
		key, ok := token.(string)
		if !ok {
			return nil, invalidJSON()
		}
		var value any
		if err := decoder.Decode(&value); err != nil {
			return nil, invalidJSON()
		}
		if _, found := input[key]; !found {
			keys = append(keys, key)
		}
		input[key] = value
	}
	if _, err := decoder.Token(); err != nil {
		return nil, invalidJSON()
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, invalidJSON()
	}
	if err := envelope(action, input, keys, maxLimit); err != nil {
		return nil, err
	}
	return input, nil
}

func invalidJSON() *InputError {
	return inputError(400, "INVALID_JSON", "Request body must contain valid JSON.")
}

func envelope(action Action, input Object, keys []string, maxLimit int64) error {
	if !action.Valid() {
		return fmt.Errorf("unknown repository action %q", action)
	}
	if input == nil {
		return inputError(400, "INVALID_REPOSITORY_INPUT", "Request body must be an object.")
	}
	if _, exists := input["idempotencyKey"]; exists {
		return inputError(400, "UNSUPPORTED_REPOSITORY_OPTION", "idempotencyKey is not supported by this adapter.")
	}
	for _, key := range keys {
		if !slices.Contains(allowed[action], key) {
			return inputError(400, "UNSUPPORTED_REPOSITORY_OPTION", "Unsupported Repository option: "+key+".")
		}
	}
	for _, key := range []string{"filter", "values", "select", "sort", "cursor", "aggregate", "having"} {
		if value, exists := input[key]; exists && object(value) == nil {
			return inputError(400, "INVALID_REPOSITORY_INPUT", key+" must be an object.")
		}
	}
	var required []string
	switch action {
	case FindOne, DeleteOne:
		required = []string{"filter"}
	case UpdateOne:
		required = []string{"filter", "values"}
	case CreateOne:
		required = []string{"values"}
	case Aggregate, GroupBy:
		required = []string{"aggregate"}
	}
	for _, key := range required {
		if _, exists := input[key]; !exists {
			return inputError(400, "INVALID_REPOSITORY_INPUT", key+" is required.")
		}
	}
	if action == GroupBy {
		if by, ok := names(input["by"]); !ok || len(by) == 0 {
			return inputError(400, "INVALID_REPOSITORY_INPUT", "by must be a non-empty array of field names.")
		}
	}
	if action == FindMany {
		if maxLimit == 0 {
			maxLimit = DefaultMaxLimit
		}
		if maxLimit < 0 || maxLimit > MaxSafeInteger {
			return fmt.Errorf("Repository API maxLimit must be a positive safe integer")
		}
		limit := maxLimit
		if value, exists := input["limit"]; exists {
			parsed, ok := safeInteger(value)
			if !ok || parsed < 0 || parsed > maxLimit {
				return inputError(400, "INVALID_PAGINATION", fmt.Sprintf("limit must be an integer between 0 and %d.", maxLimit))
			}
			limit = parsed
		}
		input["limit"] = limit
	}
	return nil
}

func object(value any) Object { result, _ := value.(Object); return result }
func text(value any) string   { result, _ := value.(string); return result }

func names(input any) ([]string, bool) {
	if values, ok := input.([]string); ok {
		for _, value := range values {
			if value == "" {
				return nil, false
			}
		}
		return slices.Clone(values), true
	}
	values, ok := input.([]any)
	if !ok {
		return nil, false
	}
	result := make([]string, len(values))
	for i, value := range values {
		if result[i] = text(value); result[i] == "" {
			return nil, false
		}
	}
	return result, true
}

func number(value any) (float64, bool) {
	var n float64
	switch value := value.(type) {
	case json.Number:
		var err error
		n, err = strconv.ParseFloat(string(value), 64)
		if err != nil {
			return 0, false
		}
	case int:
		n = float64(value)
	case int64:
		n = float64(value)
	case float64:
		n = value
	default:
		return 0, false
	}
	return n, !math.IsNaN(n) && !math.IsInf(n, 0)
}

func safeInteger(value any) (int64, bool) {
	n, ok := number(value)
	if !ok || math.Trunc(n) != n || math.Abs(n) > float64(MaxSafeInteger) {
		return 0, false
	}
	return int64(n), true
}

func exactInteger(value any) bool {
	if s, ok := value.(string); ok {
		if len(s) != 0 && (s[0] == '+' || s[0] == '-') {
			s = s[1:]
		}
		return len(s) != 0 && strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' }) < 0
	}
	_, ok := safeInteger(value)
	return ok
}

func scalar(value any) bool {
	switch value.(type) {
	case nil, bool, string:
		return true
	default:
		_, ok := number(value)
		return ok
	}
}

func jsonValue(value any, depth int) bool {
	if depth > 10000 {
		return false
	}
	switch value := value.(type) {
	case Object:
		for _, item := range value {
			if !jsonValue(item, depth+1) {
				return false
			}
		}
		return true
	case []any:
		for _, item := range value {
			if !jsonValue(item, depth+1) {
				return false
			}
		}
		return true
	case []string:
		return true
	default:
		return scalar(value)
	}
}
