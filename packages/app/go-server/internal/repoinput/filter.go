package repoinput

import (
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	equality       = "$eq $ne $empty $notEmpty"
	ordered        = "$gt $gte $lt $lte " + equality
	textOperators  = "$includes $notIncludes $startsWith $endsWith " + equality
	dateOperators  = "$dateBefore $dateAfter $dateNotBefore $dateNotAfter $dateBetween " + equality
	jsonOperators  = "$jsonEq $jsonNe $jsonHas $jsonHasSome $jsonHasEvery $jsonEmpty $jsonNotEmpty $jsonDbNull $jsonNull $jsonAnyNull"
	unaryOperators = "$empty $notEmpty $isTruly $isFalsy $jsonEmpty $jsonNotEmpty $jsonDbNull $jsonNull $jsonAnyNull"
)

var operators = map[string]string{
	"enum": "$in " + equality, "char": "$in " + textOperators,
	"string": "$in " + textOperators, "uuid": "$in " + textOperators, "text": textOperators,
	"increments": "$in " + ordered, "integer": "$in " + ordered, "bigInt": "$in " + ordered,
	"decimal": ordered, "float": ordered, "double": ordered,
	"date": "$dateOn $dateNotOn " + dateOperators, "datetime": dateOperators, "datetimeTz": dateOperators,
	"time": equality, "boolean": "$isTruly $isFalsy $empty $notEmpty", "json": jsonOperators,
}

func oneOf(value, list string) bool {
	return value != "" && !strings.Contains(value, " ") && strings.Contains(" "+list+" ", " "+value+" ")
}

func shorthand(input Object, c *Collection) (Object, error) {
	items := make([]any, 0, len(input))
	for _, name := range keys(input) {
		value := input[name]
		path := []any{"filter", name}
		field, err := scalarField(c, name, path)
		if err != nil {
			return nil, err
		}
		if field.Type != "" && !oneOf(field.Type, "enum char string uuid text increments integer bigInt decimal float double time boolean") {
			return nil, capability(c, name, path, "Filter shorthand is not supported for Field %q of type %q.", name, field.Type)
		}
		node := Object{"kind": "condition", "path": []string{name}, "operator": "$eq", "value": value}
		if field.Type == "boolean" {
			boolean, ok := value.(bool)
			switch {
			case value == nil:
				node["operator"] = "$empty"
			case !ok:
				return nil, problem("INVALID_FILTER", c, path, "Filter value is invalid for Field %q of type \"boolean\".", name)
			case boolean:
				node["operator"] = "$isTruly"
			default:
				node["operator"] = "$isFalsy"
			}
			delete(node, "value")
		} else if !scalar(value) {
			return nil, problem("INVALID_FILTER", c, path, "Filter shorthand requires a string, number, boolean, or null value for Field %q.", name)
		}
		items = append(items, node)
	}
	return Object{"kind": "filter", "version": 1, "root": Object{"kind": "group", "logic": "and", "items": items}}, nil
}

func filterAST(input any, c *Collection, context Object) (Object, error) {
	obj := object(input)
	if obj == nil {
		return nil, problem("INVALID_FILTER", c, []any{"filter"}, "Expected a Repository Filter input.")
	}
	_, root := obj["root"]
	_, kind := obj["kind"]
	_, version := obj["version"]
	isAST := obj["kind"] == "filter" || root || (kind && version)
	if isAST && c != nil && len(obj) > 0 {
		allFields := true
		for key, value := range obj {
			if _, ok := c.Fields[key]; !ok || !scalar(value) {
				allFields = false
				break
			}
		}
		isAST = !allFields
	}
	if !isAST {
		if len(obj) == 0 {
			return nil, problem("INVALID_FILTER", c, []any{"filter"}, "Filter shorthand must not be empty.")
		}
		var err error
		obj, err = shorthand(obj, c)
		if err != nil {
			return nil, err
		}
	}
	result, err := ast(obj, "filter", "INVALID_FILTER", c, nil)
	if err != nil {
		return nil, err
	}
	if object(result["root"])["kind"] != "group" {
		return nil, problem("INVALID_FILTER", c, nil, "Expected a Repository Filter AST version 1.")
	}
	result["root"], err = filterGroup(result["root"], c, context, []any{"root"}, 0)
	if err != nil {
		return nil, err
	}
	return result, nil
}

func filterGroup(value any, c *Collection, context Object, path []any, depth int) (Object, error) {
	if depth > 1024 {
		return nil, problem("INVALID_FILTER", c, path, "Filter exceeds the depth limit.")
	}
	group := object(value)
	items, ok := group["items"].([]any)
	if group["kind"] != "group" || !ok {
		return nil, problem("INVALID_FILTER", c, path, "Expected a Filter group with an items array.")
	}
	if group["logic"] != "and" && group["logic"] != "or" {
		return nil, problem("INVALID_FILTER", c, at(path, "logic"), "Filter group logic must be and or or.")
	}
	normalized := make([]any, len(items))
	for i, raw := range items {
		itemPath := at(path, "items", i)
		node := object(raw)
		var err error
		switch node["kind"] {
		case "group":
			normalized[i], err = filterGroup(node, c, context, itemPath, depth+1)
		case "condition", "relation":
			normalized[i], err = filterLeaf(node, c, context, itemPath, depth+1)
		default:
			err = problem("INVALID_FILTER", c, itemPath, "Expected a Filter group, condition or relation node.")
		}
		if err != nil {
			return nil, err
		}
	}
	return Object{"kind": "group", "logic": group["logic"], "items": normalized}, nil
}

func filterLeaf(node Object, c *Collection, context Object, path []any, depth int) (Object, error) {
	segments, ok := names(node["path"])
	if !ok || len(segments) == 0 {
		return nil, problem("INVALID_FILTER", c, at(path, "path"), "Filter paths must contain non-empty string segments.")
	}
	result := maps.Clone(node)
	result["path"] = segments
	if node["kind"] == "relation" {
		quantifier := text(node["quantifier"])
		if !oneOf(quantifier, "exists notExists some none empty notEmpty") {
			return nil, problem("INVALID_FILTER", c, at(path, "quantifier"), "Unknown relation Filter quantifier.")
		}
		if len(segments) != 1 {
			return nil, problem("INVALID_FILTER", c, at(path, "path"), "Relation quantifier path must name one relation.")
		}
		relation, err := relationField(c, segments[0], at(path, "path", 0))
		if err != nil {
			return nil, err
		}
		nested, hasFilter := node["filter"]
		if oneOf(quantifier, "some none") {
			if !hasFilter || nested == nil {
				return nil, problem("INVALID_FILTER", c, at(path, "filter"), "%s requires a nested filter.", quantifier)
			}
			result["filter"], err = filterGroup(nested, target(relation), context, at(path, "filter"), depth)
			if err != nil {
				return nil, err
			}
		} else if nested != nil {
			return nil, problem("INVALID_FILTER", c, at(path, "filter"), "%s does not accept a filter.", quantifier)
		}
		return result, nil
	}
	if len(segments) > 1 {
		relation, err := relationField(c, segments[0], at(path, "path", 0))
		if err != nil {
			return nil, err
		}
		if relation != nil && relation.Many {
			return nil, problem("INVALID_FILTER", c, at(path, "path"), "Direct relation paths may traverse to-one relations only.")
		}
		if depth > 1024 {
			return nil, problem("INVALID_FILTER", c, path, "Filter exceeds the depth limit.")
		}
		result["path"] = segments[1:]
		nested, err := filterLeaf(result, target(relation), context, path, depth+1)
		if err != nil {
			return nil, err
		}
		return Object{"kind": "relation", "path": []string{segments[0]}, "quantifier": "exists", "filter": Object{"kind": "group", "logic": "and", "items": []any{nested}}}, nil
	}
	field, err := scalarField(c, segments[0], at(path, "path", 0))
	if err != nil {
		return nil, err
	}
	return condition(result, field, segments[0], c, context, path)
}

func condition(node Object, field Field, name string, c *Collection, context Object, path []any) (Object, error) {
	op := text(node["operator"])
	if field.Type != "" && !oneOf(op, operators[field.Type]) {
		return nil, capability(c, name, at(path, "operator"), "Operator %q is not supported for Field %q of type %q.", op, name, field.Type)
	}
	if !oneOf(op, jsonOperators+" "+textOperators+" "+ordered+" "+dateOperators+" $dateOn $dateNotOn $in $isTruly $isFalsy") {
		return nil, problem("INVALID_FILTER", c, at(path, "operator"), "Unknown Filter operator.")
	}
	jsonOp := oneOf(op, jsonOperators)
	if raw, exists := node["jsonPath"]; exists {
		if !jsonOp {
			return nil, problem("INVALID_FILTER", c, path, "JSON paths require a JSON Field.")
		}
		parts, ok := raw.([]any)
		if !ok || len(parts) == 0 {
			return nil, problem("INVALID_FILTER", c, path, "JSON paths require non-empty keys or non-negative array indexes.")
		}
		for _, part := range parts {
			key, isKey := part.(string)
			index, isIndex := safeInteger(part)
			if !(isKey && key != "" && !strings.ContainsAny(key, "\"\\\x00")) && !(isIndex && index >= 0) {
				return nil, problem("INVALID_FILTER", c, path, "JSON paths require non-empty keys or non-negative array indexes.")
			}
		}
		if op == "$jsonDbNull" {
			return nil, problem("INVALID_FILTER", c, path, "Database NULL applies to the whole JSON column only.")
		}
	}
	if mode, present := node["mode"]; present && ((mode != "default" && mode != "insensitive") ||
		(field.Type != "" && !oneOf(field.Type, "string char text uuid")) || !oneOf(op, "$eq $ne $includes $notIncludes $startsWith $endsWith")) {
		return nil, problem("INVALID_FILTER", c, at(path, "mode"), "String comparison mode requires a supported textual operator.")
	}
	value, hasValue := node["value"]
	valuePath := at(path, "value")
	if oneOf(op, unaryOperators) {
		if hasValue {
			if jsonOp {
				return nil, problem("INVALID_FILTER", c, path, "This JSON operator does not accept a value.")
			}
			return nil, problem("INVALID_FILTER", c, valuePath, "Operator %q does not accept a value.", op)
		}
		return node, nil
	}
	if !hasValue {
		if jsonOp {
			return nil, problem("INVALID_FILTER", c, path, "JSON filters require finite, serializable JSON values.")
		}
		return nil, problem("INVALID_FILTER", c, valuePath, "Operator %q requires a value.", op)
	}
	var err error
	if list, ok := value.([]any); ok {
		resolved := make([]any, len(list))
		for i, item := range list {
			resolved[i], err = variable(item, context, at(valuePath, i))
			if err != nil {
				return nil, err
			}
		}
		value = resolved
	} else {
		value, err = variable(value, context, valuePath)
		if err != nil {
			return nil, err
		}
	}
	switch op {
	case "$in":
		members, ok := value.([]any)
		if !ok {
			return nil, problem("INVALID_FILTER", c, valuePath, "$in requires an array of non-null values.")
		}
		seenStrings, seenNumbers := map[string]bool{}, map[float64]bool{}
		unique := make([]any, 0, len(members))
		for i, member := range members {
			s, isString := member.(string)
			n, isNumber := number(member)
			if !isString && !isNumber {
				return nil, problem("INVALID_FILTER", c, at(valuePath, i), "$in requires non-null scalar members.")
			}
			if _, err := filterScalar(member, field, "$eq", c, name, at(valuePath, i)); err != nil {
				return nil, err
			}
			if isString && !seenStrings[s] || isNumber && !seenNumbers[n] {
				unique = append(unique, member)
			}
			if isString {
				seenStrings[s] = true
			} else {
				seenNumbers[n] = true
			}
		}
		value = unique
	case "$dateBetween":
		pair, ok := value.([]any)
		if !ok || len(pair) != 2 {
			return nil, problem("INVALID_FILTER", c, valuePath, "$dateBetween requires two valid ISO values.")
		}
		normalized := make([]any, 2)
		for i, item := range pair {
			if item == nil {
				return nil, problem("INVALID_FILTER", c, at(valuePath, i), "$dateBetween requires two valid ISO values.")
			}
			normalized[i], err = filterScalar(item, field, "$dateBefore", c, name, at(valuePath, i))
			if err != nil {
				return nil, err
			}
		}
		value = normalized
	default:
		if jsonOp {
			if !jsonValue(value, 0) {
				return nil, problem("INVALID_FILTER", c, path, "JSON filters require finite, serializable JSON values.")
			}
			if op == "$jsonHas" && !scalar(value) {
				return nil, problem("INVALID_FILTER", c, path, "JSON array membership accepts scalar elements only.")
			}
			if oneOf(op, "$jsonHasSome $jsonHasEvery") {
				list, ok := value.([]any)
				if !ok || slices.ContainsFunc(list, func(item any) bool { return !scalar(item) }) {
					return nil, problem("INVALID_FILTER", c, path, "JSON array membership requires a scalar array.")
				}
			}
		} else {
			value, err = filterScalar(value, field, op, c, name, valuePath)
			if err != nil {
				return nil, err
			}
		}
	}
	node["value"] = value
	return node, nil
}

var decimalPattern = regexp.MustCompile(`^[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?$`)
var timePattern = regexp.MustCompile(`^[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]{1,3})?$`)
var timestampPattern = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}[T ][0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]{1,3})?(Z|[+-][0-9]{2}:[0-9]{2})?$`)

func filterScalar(value any, field Field, op string, c *Collection, name string, path []any) (any, error) {
	if value == nil && oneOf(op, "$eq $ne") {
		return nil, nil
	}
	s, isString := value.(string)
	var valid bool
	switch field.Type {
	case "char":
		valid = isString
		if isString && oneOf(op, "$eq $ne") {
			valid = utf8.ValidString(s) && !strings.ContainsRune(s, 0)
			if valid && field.CharLength > 0 {
				length := utf8.RuneCountInString(s)
				if field.CharLengthUTF16 {
					for _, r := range s {
						if r > 0xFFFF {
							length++
						}
					}
				}
				valid = length <= field.CharLength
			}
		}
	case "enum":
		valid = isString && (field.EnumValues == nil || slices.Contains(field.EnumValues, s))
	case "string", "uuid", "text":
		valid = isString
	case "increments", "integer":
		_, valid = safeInteger(value)
	case "bigInt":
		valid = exactInteger(value)
	case "decimal":
		_, valid = number(value)
		valid = valid || isString && decimalPattern.MatchString(s)
	case "float", "double":
		_, valid = number(value)
	case "date", "datetime", "datetimeTz", "time":
		if normalized, ok := NormalizeTemporal(field.Type, s); isString && ok {
			return normalized, nil
		}
	case "":
		valid = scalar(value)
	}
	if valid {
		return value, nil
	}
	err := problem("INVALID_FILTER", nil, path, "Filter value is invalid for Field %q of type %q.", name, field.Type)
	err.Field = name
	return nil, err
}

func NormalizeTemporal(kind, value string) (string, bool) {
	const datetime = "2006-01-02T15:04:05.000"
	const clock = "15:04:05.000"
	switch kind {
	case "date":
		parsed, err := time.Parse(time.DateOnly, value)
		return value, err == nil && parsed.Year() >= 1000 && parsed.Format(time.DateOnly) == value
	case "datetime", "datetimeTz":
		match := timestampPattern.FindStringSubmatch(value)
		if match == nil || value[:4] < "1000" {
			return "", false
		}
		value = strings.Replace(value, " ", "T", 1)
		if match[1] == "" {
			if kind == "datetimeTz" {
				return "", false
			}
			parsed, err := time.Parse("2006-01-02T15:04:05", value)
			return parsed.Format(datetime), err == nil
		}
		offset := match[1]
		if offset == "-00:00" || offset != "Z" && (offset[1:3] > "14" || offset[4:] > "59" || offset[1:3] == "14" && offset[4:] != "00") {
			return "", false
		}
		parsed, err := time.Parse(time.RFC3339Nano, value)
		if err != nil {
			return "", false
		}
		if kind == "datetimeTz" {
			parsed = parsed.UTC()
			return parsed.Format(datetime + "Z"), parsed.Year() >= 1000 && parsed.Year() <= 9999
		}
		parsed = parsed.Local()
		return parsed.Format(datetime), parsed.Year() >= 1000 && parsed.Year() <= 9999
	case "time":
		if !timePattern.MatchString(value) {
			return "", false
		}
		parsed, err := time.Parse("15:04:05", value)
		return parsed.Format(clock), err == nil
	}
	return "", false
}
