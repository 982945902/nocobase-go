package approvals

import (
	"encoding/json"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

func (m workflow) apply(values, patch object, column string, required bool) error {
	permission := m.access(nil, column)
	for key, value := range patch {
		permission := permission[key]
		field := m.field(key)
		if field == nil || asBool(field["readOnly"]) || permission != "edit" && permission != "req" {
			return fieldError("FIELD_NOT_WRITABLE", key, "The field cannot be written here.")
		}
		if err := checkField(field, key, value); err != nil {
			return err
		}
		values[key] = value
	}
	for _, field := range m.Fields {
		key := asString(field["name"])
		value := values[key]
		if required && permission[key] == "req" && emptyField(value) {
			return fieldError("FIELD_REQUIRED", key, "The field is required.")
		}
		if column == "start" && (permission[key] == "req" || permission[key] == "edit") && value == nil && field["nullable"] == false {
			return fieldError("INVALID_ARGUMENT", key, "The field cannot be null.")
		}
	}
	return nil
}

func (m workflow) field(name string) object {
	for _, field := range m.Fields {
		if field["name"] == name {
			return field
		}
	}
	return nil
}

func (m workflow) withoutRemoved(values object) (object, []string) {
	pruned := make(object, len(values))
	lost := []string{}
	for key, value := range values {
		if m.field(key) != nil {
			pruned[key] = value
		} else if !strings.HasPrefix(key, "__approvalDraft") {
			lost = append(lost, key)
		}
	}
	slices.Sort(lost)
	return pruned, lost
}

func initDefaults(fields []object, values object, actor string, zone *time.Location) {
	for _, field := range fields {
		key := asString(field["name"])
		if _, exists := values[key]; exists || key == "" {
			continue
		}
		if value, defined := fieldDefault(field, actor, zone); defined {
			values[key] = value
		}
	}
}

func fieldDefault(field object, actor string, zone *time.Location) (any, bool) {
	value, defined := field["defaultValue"]
	if !defined {
		value, defined = field["default"]
	}
	if !defined {
		return nil, false
	}
	switch value {
	case "{{actor.id}}":
		if asString(field["target"]) == "users" {
			who := object{"id": actor}
			if relationMany(field) {
				return []any{who}, true
			}
			return who, true
		}
		return actor, true
	case "{{today}}":
		return now().In(zone).Format("2006-01-02"), true
	case "{{now}}":
		at := now()
		switch fieldType(field) {
		case "date":
			return at.In(zone).Format("2006-01-02"), true
		case "time":
			return at.In(zone).Format("15:04:05"), true
		case "datetime", "localDatetime":
			return at.In(zone).Format("2006-01-02T15:04:05.000"), true
		default:
			return timestamp(at), true
		}
	default:
		return value, true
	}
}

func checkField(field object, key string, value any) error {
	if value == nil {
		if field["nullable"] == false {
			return fieldError("INVALID_ARGUMENT", key, "The field cannot be null.")
		}
		return nil
	}
	kind := fieldType(field)
	text, textual := value.(string)
	var valid bool
	switch kind {
	case "string", "char", "text":
		valid = textual
	case "uuid":
		_, err := uuid.Parse(text)
		valid = textual && err == nil
	case "enum":
		valid = textual && slices.Contains(stringsOf(field["values"]), text)
	case "boolean":
		_, valid = value.(bool)
	case "smallInt", "integer", "number", "bigInt", "decimal", "float", "double":
		valid = numericValue(kind, value)
	case "date", "datetime", "localDatetime", "datetimeTz", "timestamp", "time":
		valid = textual && temporalValue(kind, text)
	case "belongsTo", "hasOne", "object":
		_, valid = value.(object)
	case "hasMany", "belongsToMany", "array":
		_, valid = value.([]any)
	case "json", "":
		valid = true
	}
	if !valid {
		return fieldError("INVALID_ARGUMENT", key, "The value has the wrong type.")
	}
	if textual {
		limits := asObject(field["validation"])
		length := utf8.RuneCountInString(text)
		maxLength := asInt(field["length"])
		if maxLength == 0 {
			maxLength = asInt(limits["maxLength"])
		}
		if maxLength > 0 && length > maxLength || length < asInt(limits["minLength"]) {
			return fieldError("INVALID_ARGUMENT", key, "The value has the wrong length.")
		}
		if pattern := asString(limits["pattern"]); pattern != "" {
			expression, err := regexp.Compile(pattern)
			if err != nil || !expression.MatchString(text) {
				return fieldError("INVALID_ARGUMENT", key, "The value does not match the expected pattern.")
			}
		}
	}
	return nil
}

func emptyField(value any) bool {
	if value == nil {
		return true
	}
	switch item := value.(type) {
	case string:
		return strings.TrimSpace(item) == ""
	case []any:
		return len(item) == 0
	}
	return false
}

func numericValue(kind string, value any) bool {
	var formatted string
	switch val := value.(type) {
	case json.Number:
		formatted = val.String()
	case float64:
		formatted = strconv.FormatFloat(val, 'g', -1, 64)
	case string:
		if kind != "bigInt" && kind != "decimal" {
			return false
		}
		formatted = val
	default:
		return false
	}
	if kind == "bigInt" || kind == "integer" || kind == "smallInt" {
		bits := 64
		if kind == "smallInt" {
			bits = 16
		}
		_, err := strconv.ParseInt(formatted, 10, bits)
		return err == nil
	}
	parsed, err := strconv.ParseFloat(formatted, 64)
	return err == nil && !math.IsInf(parsed, 0) && !math.IsNaN(parsed)
}

func temporalValue(kind, value string) bool {
	layout := time.RFC3339Nano
	switch kind {
	case "date":
		layout = "2006-01-02"
	case "time":
		layout = "15:04:05"
	case "datetime", "localDatetime":
		layout = "2006-01-02T15:04:05"
	}
	_, err := time.Parse(layout, value)
	return err == nil
}

func fieldType(field object) string {
	if kind := asString(field["type"]); kind != "" {
		return kind
	}
	for _, item := range asList(field["type"]) {
		if kind := asString(item); kind != "" && kind != "null" {
			return kind
		}
	}
	return ""
}

func relationMany(field object) bool {
	return slices.Contains([]string{"hasMany", "belongsToMany", "array"}, fieldType(field))
}

func businessRows(field object) bool {
	target := asString(field["target"])
	return relationMany(field) && target != "" && target != "users" && target != "files"
}
