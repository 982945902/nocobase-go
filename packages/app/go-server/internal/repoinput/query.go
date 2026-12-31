package repoinput

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
)

const aggregates = "count sum avg min max"
const sortable = "char increments integer bigInt decimal float double string uuid boolean date datetime datetimeTz time"
const numeric = "increments integer bigInt decimal float double"

func aggregateField(c *Collection, name, operation string, path []any) error {
	field, err := scalarField(c, name, path)
	if err != nil {
		return err
	}
	if field.Type == "" || operation == "count" {
		return nil
	}
	if oneOf(operation, "sum avg") && oneOf(field.Type, numeric) || oneOf(operation, "min max") && field.Type != "boolean" && oneOf(field.Type, sortable) {
		return nil
	}
	return capability(c, name, path, "Aggregate %q is not supported for Field %q of type %q.", operation, name, field.Type)
}

func aggregateAST(input any, c *Collection) (Object, error) {
	path := []any{"aggregate"}
	result, err := ast(input, "aggregate", "INVALID_AGGREGATE", c, path)
	if err != nil {
		return nil, err
	}
	items, ok := result["items"].([]any)
	if !ok {
		return nil, problem("INVALID_AGGREGATE", c, path, "Expected a Repository Aggregate AST version 1.")
	}
	if len(items) == 0 {
		return nil, problem("INVALID_AGGREGATE", c, at(path, "items"), "Aggregate must contain at least one selection.")
	}
	seen := make(map[string]bool, len(items))
	for i, raw := range items {
		item := object(raw)
		p := at(path, "items", i)
		if item == nil {
			return nil, problem("INVALID_AGGREGATE", c, p, "Expected an aggregate selection.")
		}
		kind := text(item["kind"])
		if !oneOf(kind, aggregates) {
			return nil, problem("INVALID_AGGREGATE", c, at(p, "kind"), "Unknown aggregate function.")
		}
		alias := text(item["alias"])
		if alias == "" {
			return nil, problem("INVALID_AGGREGATE", c, at(p, "alias"), "Aggregate alias must not be empty.")
		}
		if seen[alias] {
			return nil, problem("INVALID_AGGREGATE", c, at(p, "alias"), "Aggregate aliases must be unique.")
		}
		seen[alias] = true
		if field, exists := item["field"]; exists || kind != "count" {
			name, ok := field.(string)
			if !ok {
				return nil, problem("INVALID_AGGREGATE", c, at(p, "field"), "Value aggregates require a Field.")
			}
			if err := aggregateField(c, name, kind, at(p, "field")); err != nil {
				return nil, err
			}
		}
	}
	return result, nil
}

func groupResult(c *Collection, by []string, aggregate Object) (*Collection, error) {
	result := &Collection{Fields: make(map[string]Field), Primary: by}
	if c != nil {
		result.Name = c.Name
	}
	for _, name := range by {
		if c != nil {
			result.Fields[name] = c.Fields[name]
		} else {
			result.Fields[name] = Field{}
		}
	}
	for i, raw := range aggregate["items"].([]any) {
		item := object(raw)
		alias := text(item["alias"])
		if _, exists := result.Fields[alias]; exists {
			return nil, problem("INVALID_GROUP_BY", c, []any{"aggregate", "items", i, "alias"}, "Aggregate aliases must not conflict with GroupBy Fields.")
		}
		field := Field{Type: "decimal", Nullable: true}
		switch item["kind"] {
		case "count":
			field = Field{Type: "integer"}
		case "min", "max":
			if c != nil {
				field = c.Fields[text(item["field"])]
			} else {
				field = Field{}
			}
			field.Nullable = true
		}
		result.Fields[alias] = field
	}
	return result, nil
}

func sortItems(sort Object) []any { items, _ := sort["items"].([]any); return items }

// The private marker distinguishes automatically generated sorting from a JSON option.
type defaultSortMarker struct{}

func IsDefaultSort(sort Object) bool {
	_, ok := sort["default"].(defaultSortMarker)
	return ok
}

func primarySort(c *Collection) Object {
	if c == nil || len(c.Primary) == 0 {
		return nil
	}
	items := make([]any, len(c.Primary))
	for i, name := range c.Primary {
		items[i] = Object{"kind": "field", "path": []string{name}, "direction": "asc"}
	}
	return Object{"kind": "sort", "version": 1, "collection": c.Name, "items": items, "default": defaultSortMarker{}}
}

func sortAST(input any, c *Collection) (Object, error) {
	result, err := ast(input, "sort", "INVALID_SORT", c, nil)
	if err != nil {
		return nil, err
	}
	items, ok := result["items"].([]any)
	if !ok {
		return nil, problem("INVALID_SORT", c, nil, "Expected a Repository Sort AST version 1.")
	}
	seen := make(map[string]bool, len(items))
	normalized := make([]any, len(items))
	for i, raw := range items {
		item := object(raw)
		p := []any{"items", i}
		kind := text(item["kind"])
		if !oneOf(kind, "field aggregate") {
			return nil, problem("INVALID_SORT", c, at(p, "kind"), "Unknown Sort node kind.")
		}
		pathKey := "path"
		if kind == "aggregate" {
			pathKey = "relation"
		}
		segments, ok := names(item[pathKey])
		if !ok || len(segments) == 0 {
			return nil, problem("INVALID_SORT", c, at(p, pathKey), "Sort paths must contain non-empty strings.")
		}
		op := text(item["aggregate"])
		field := text(item["field"])
		if kind == "aggregate" {
			if !oneOf(op, aggregates) {
				return nil, problem("INVALID_SORT", c, at(p, "aggregate"), "Unknown sort aggregate.")
			}
			_, hasField := item["field"]
			if op == "count" && hasField {
				return nil, problem("INVALID_SORT", c, at(p, "field"), "Count sort does not accept a Field.")
			}
			if op != "count" && field == "" {
				return nil, problem("INVALID_SORT", c, at(p, "field"), "Value aggregate sorts require a Field.")
			}
		}
		if !oneOf(text(item["direction"]), "asc desc") {
			return nil, problem("INVALID_SORT", c, at(p, "direction"), "Sort direction must be asc or desc.")
		}
		if value, exists := item["nulls"]; exists && !oneOf(text(value), "first last") {
			return nil, problem("INVALID_SORT", c, at(p, "nulls"), "Sort nulls must be first or last.")
		}
		identity, _ := json.Marshal([]any{kind, segments, op, field})
		if kind == "field" {
			identity, _ = json.Marshal([]any{kind, segments})
		}
		if seen[string(identity)] {
			return nil, problem("INVALID_SORT", c, p, "Sort targets must not be repeated.")
		}
		seen[string(identity)] = true
		current := c
		for j, segment := range segments {
			last := j == len(segments)-1
			segPath := at(p, pathKey, j)
			if last && kind == "field" {
				f, err := scalarField(current, segment, segPath)
				if err != nil {
					return nil, err
				}
				if f.Type != "" && !oneOf(f.Type, sortable) {
					return nil, capability(current, segment, segPath, "Field %q of type %q cannot be sorted.", segment, f.Type)
				}
				break
			}
			r, err := relationField(current, segment, segPath)
			if err != nil {
				return nil, err
			}
			if r != nil && r.Many != (last && kind == "aggregate") {
				return nil, problem("INVALID_SORT", current, segPath, "Sort paths may traverse to-one relations with a to-many relation as the terminal aggregate target.")
			}
			current = target(r)
		}
		if kind == "aggregate" && op != "count" {
			if err := aggregateField(current, field, op, at(p, "field")); err != nil {
				return nil, err
			}
		}
		clone := maps.Clone(item)
		clone[pathKey] = segments
		normalized[i] = clone
	}
	result["items"] = normalized
	return result, nil
}

func fieldList(data any, c *Collection, code string, path []any, label string, distinct bool) ([]string, error) {
	list, ok := names(data)
	if !ok || len(list) == 0 {
		return nil, problem(code, c, path, "%s must contain at least one Field.", label)
	}
	seen := make(map[string]bool, len(list))
	for i, name := range list {
		p := at(path, i)
		field, err := scalarField(c, name, p)
		if err != nil {
			return nil, err
		}
		if field.Type != "" && !oneOf(field.Type, sortable) && (distinct || field.Type != "enum") {
			return nil, capability(c, name, p, "Field %q of type %q cannot be used for %s.", name, field.Type, label)
		}
		if seen[name] {
			err := problem(code, c, p, "%s Fields must be unique.", label)
			err.Field = name
			return nil, err
		}
		seen[name] = true
	}
	return list, nil
}

func page(input, sort Object, c *Collection) (limit, offset *int64, cursor Object, direction string, distinct []string, err error) {
	limit, err = pageInteger(input, "limit")
	if err != nil {
		return
	}
	offset, err = pageInteger(input, "offset")
	if err != nil {
		return
	}
	items := sortItems(sort)
	rawCursor, hasCursor := input["cursor"]
	if offset != nil && len(items) == 0 {
		err = problem("INVALID_PAGINATION", nil, []any{"offset"}, "offset requires a non-empty Sort AST.")
		return
	}
	if offset != nil && hasCursor {
		err = problem("INVALID_PAGINATION", nil, []any{"cursor"}, "cursor and offset are mutually exclusive.")
		return
	}
	if value, present := input["direction"]; present {
		direction = text(value)
		if !oneOf(direction, "forward backward") {
			err = problem("INVALID_PAGINATION", nil, []any{"direction"}, "direction must be forward or backward.")
			return
		}
		if !hasCursor {
			err = problem("INVALID_PAGINATION", nil, []any{"direction"}, "direction requires a cursor.")
			return
		}
	}
	if raw, present := input["distinct"]; present {
		distinct, err = fieldList(raw, c, "INVALID_DISTINCT", []any{"distinct"}, "distinct", true)
		if err != nil {
			return
		}
		fields := make(map[string]bool, len(items))
		for _, raw := range items {
			item := object(raw)
			segments, _ := item["path"].([]string)
			if item["kind"] != "field" || len(segments) != 1 {
				err = problem("INVALID_DISTINCT", c, []any{"sort"}, "Distinct V1 supports direct scalar Field sort only.")
				return
			}
			fields[segments[0]] = true
		}
		if len(items) == 0 {
			err = problem("INVALID_DISTINCT", c, []any{"sort"}, "distinct requires a stable direct scalar Field sort.")
			return
		}
		if !hasUnique(c, fields) {
			err = problem("INVALID_DISTINCT", c, []any{"sort"}, "distinct sort must include a primary or unique tie-breaker.")
			return
		}
	}
	if hasCursor {
		if _, explicit := input["sort"]; !explicit {
			items = nil
		}
		cursor, err = cursorValues(rawCursor, items, c)
	}
	return
}

func pageInteger(input Object, field string) (*int64, error) {
	v, ok := input[field]
	if !ok {
		return nil, nil
	}
	n, valid := safeInteger(v)
	if !valid || n < 0 {
		return nil, problem("INVALID_PAGINATION", nil, []any{field}, "%s must be a non-negative safe integer.", field)
	}
	return &n, nil
}

func hasUnique(c *Collection, fields map[string]bool) bool {
	if c == nil || c.Fields == nil {
		return true
	}
	if len(c.Primary) > 0 && !slices.ContainsFunc(c.Primary, func(name string) bool { return !fields[name] }) {
		return true
	}
	for _, key := range c.Unique {
		if len(key) != 0 && !slices.ContainsFunc(key, func(name string) bool { return !fields[name] }) {
			return true
		}
	}
	return false
}

func cursorValues(raw any, items []any, c *Collection) (Object, error) {
	input := object(raw)
	if len(input) == 0 {
		return nil, problem("INVALID_PAGINATION", c, []any{"cursor"}, "cursor must be a non-empty object.")
	}
	if len(items) == 0 {
		return nil, problem("INVALID_PAGINATION", c, []any{"sort"}, "cursor requires an explicit stable sort.")
	}
	result := make(Object, len(items))
	fields := make(map[string]bool, len(items))
	for i, raw := range items {
		item := object(raw)
		segments, _ := item["path"].([]string)
		if item["kind"] != "field" || len(segments) != 1 {
			return nil, problem("INVALID_PAGINATION", c, []any{"sort", i}, "Cursor V1 supports direct scalar Field sort only.")
		}
		name := segments[0]
		field, err := scalarField(c, name, []any{"sort", i, "path", 0})
		if err != nil {
			return nil, err
		}
		if field.Nullable {
			return nil, problem("INVALID_PAGINATION", c, []any{"sort", i}, "Cursor Field %q must be non-nullable.", name)
		}
		value, exists := input[name]
		if !exists {
			return nil, problem("INVALID_PAGINATION", c, []any{"cursor", name}, "cursor must include sort Field %q.", name)
		}
		if value == nil {
			return nil, problem("INVALID_PAGINATION", c, []any{"cursor", name}, "Cursor value for Field %q must not be null.", name)
		}
		s, isString := value.(string)
		_, isNumber := number(value)
		_, isBool := value.(bool)
		valid := isString
		switch field.Type {
		case "":
			valid = scalar(value)
		case "increments", "integer":
			valid = isNumber
		case "bigInt", "decimal", "float", "double":
			valid = isNumber || isString
		case "boolean":
			valid = isBool
		case "date", "datetime", "datetimeTz", "time":
			value, valid = NormalizeTemporal(field.Type, s)
		}
		if !valid {
			return nil, problem("INVALID_PAGINATION", c, []any{"cursor", name}, "Cursor value is invalid for Field %q of type %q.", name, field.Type)
		}
		result[name], fields[name] = value, true
	}
	for _, name := range keys(input) {
		if !fields[name] {
			return nil, problem("INVALID_PAGINATION", c, []any{"cursor", name}, "cursor Field %q is not part of sort.", name)
		}
	}
	if !hasUnique(c, fields) {
		return nil, problem("INVALID_PAGINATION", c, []any{"sort"}, "cursor sort must include a primary or unique tie-breaker.")
	}
	return result, nil
}

func splitVariable(s string) []string { return strings.Split(s, ".") }
