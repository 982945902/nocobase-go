package approvals

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// Community schemas from the upstream approvals package.
//
//go:embed check_schemas.json
var checkSchemaSource []byte

var checkSchemas = func() map[string]object {
	var schemas map[string]object
	if err := json.Unmarshal(checkSchemaSource, &schemas); err != nil {
		panic(err)
	}
	return schemas
}()

type checkLocation struct{ key, value int }

type checkJSONSyntaxError struct {
	offset  int
	message string
}

func (e *checkJSONSyntaxError) Error() string { return e.message }

type checkDocument struct {
	source    string
	locations map[string]checkLocation
	order     map[string][]string
	bom       int
}

func checkObject(value any) object {
	result, _ := value.(object)
	return result
}

func pointerPart(key string) string {
	return strings.ReplaceAll(strings.ReplaceAll(key, "~", "~0"), "/", "~1")
}
func pointerChild(path, key string) string { return path + "/" + pointerPart(key) }

func (d checkDocument) decode(dec *json.Decoder, path string, key int) (any, error) {
	start := checkTokenStart(d.source, d.bom+int(dec.InputOffset()))
	tok, err := dec.Token()
	if err != nil {
		return nil, d.tokenError(start)
	}
	d.locations[path] = checkLocation{key, start}
	switch tok {
	case json.Delim('{'):
		result := object{}
		for {
			at := d.bom + int(dec.InputOffset())
			if len(result) == 0 && d.next(at) == '}' {
				break
			}
			if len(result) > 0 {
				separator := d.space(at)
				if d.next(separator) == '}' {
					break
				}
				if d.next(separator) != ',' {
					return nil, &checkJSONSyntaxError{separator, `Expected "," or "}"`}
				}
				at = separator + 1
			}
			start := d.space(at)
			if d.next(start) != '"' {
				return nil, &checkJSONSyntaxError{start, "Expected a property name in double quotes"}
			}
			token, err := dec.Token()
			if err != nil {
				return nil, d.tokenError(start)
			}
			name := token.(string)
			colon := d.space(d.bom + int(dec.InputOffset()))
			if d.next(colon) != ':' {
				return nil, &checkJSONSyntaxError{colon, `Expected ":" after a property name`}
			}
			if _, exists := result[name]; !exists {
				d.order[path] = append(d.order[path], name)
			}
			item, err := d.decode(dec, pointerChild(path, name), start)
			if err != nil {
				return nil, err
			}
			result[name] = item
		}
		_, err = dec.Token()
		return result, err
	case json.Delim('['):
		result := []any{}
		for {
			at := d.space(d.bom + int(dec.InputOffset()))
			if d.next(at) == ']' {
				break
			}
			if len(result) > 0 && d.next(at) != ',' {
				return nil, &checkJSONSyntaxError{at, `Expected "," or "]"`}
			}
			item, err := d.decode(dec, pointerChild(path, strconv.Itoa(len(result))), -1)
			if err != nil {
				return nil, err
			}
			result = append(result, item)
		}
		_, err = dec.Token()
		return result, err
	default:
		return tok, nil
	}
}

// The standard decoder supplies token values. The source cursor retains the
// package checker's key/value coordinates and delimiter diagnostics.
func (d checkDocument) next(offset int) byte {
	if offset >= len(d.source) {
		return 0
	}
	return d.source[offset]
}

func (d checkDocument) space(offset int) int {
	for offset < len(d.source) && strings.ContainsRune(" \r\n\t", rune(d.source[offset])) {
		offset++
	}
	return offset
}

func (d checkDocument) tokenError(start int) error {
	if start >= len(d.source) {
		return &checkJSONSyntaxError{start, "Unexpected end of file"}
	}
	if d.source[start] == '"' {
		if syntax := checkStringError(d.source, start); syntax != nil {
			return syntax
		}
	}
	return &checkJSONSyntaxError{start, "Unexpected token"}
}

func checkStringError(source string, start int) error {
	for i := start + 1; i < len(source); i++ {
		switch char := source[i]; {
		case char == '"':
			return nil
		case char < ' ':
			return &checkJSONSyntaxError{i, "Control character in string"}
		case char == '\\':
			if i+1 < len(source) {
				escape := source[i+1]
				if strings.ContainsRune(`"\\/bfnrt`, rune(escape)) {
					i++
					continue
				}
				if escape == 'u' && i+6 <= len(source) {
					if _, err := strconv.ParseUint(source[i+2:i+6], 16, 16); err == nil {
						i += 5
						continue
					}
				}
			}
			return &checkJSONSyntaxError{i, "Invalid escape in string"}
		}
	}
	return &checkJSONSyntaxError{start, "Unterminated string"}
}

func checkTokenStart(source string, offset int) int {
	for offset < len(source) && strings.ContainsRune(" \r\n\t,:", rune(source[offset])) {
		offset++
	}
	return offset
}

func checkPosition(source string, offset int) (int, int) {
	prior := source[:min(max(offset, 0), len(source))]
	start := strings.LastIndexByte(prior, '\n') + 1
	return strings.Count(prior, "\n") + 1, len(utf16.Encode([]rune(prior[start:]))) + 1
}

func (d checkDocument) position(path string, atKey bool) (int, int) {
	for {
		if location, exists := d.locations[path]; exists {
			if atKey && location.key >= 0 {
				return checkPosition(d.source, location.key)
			}
			return checkPosition(d.source, location.value)
		}
		end := strings.LastIndexByte(path, '/')
		if end < 0 {
			return 1, 1
		}
		path, atKey = path[:end], false
	}
}

func checkJSON(source string) (checkDocument, any, int, string) {
	doc := checkDocument{source: source, locations: map[string]checkLocation{}, order: map[string][]string{}}
	if strings.HasPrefix(source, "\uFEFF") {
		doc.bom = len("\uFEFF")
	}
	dec := json.NewDecoder(strings.NewReader(source[doc.bom:]))
	value, err := doc.decode(dec, "", -1)
	offset := doc.space(doc.bom + int(dec.InputOffset()))
	if err == nil {
		if offset == len(source) {
			return doc, value, 0, ""
		}
		return doc, nil, offset, "Unexpected content after the JSON value"
	}
	var syntax *checkJSONSyntaxError
	if errors.As(err, &syntax) {
		return doc, nil, syntax.offset, syntax.message
	}
	return doc, nil, offset, "Unexpected token"
}

type checkViolation struct {
	path, message, feature string
	atKey                  bool
}

func schemaViolations(doc checkDocument, file string, value any) []checkViolation {
	root := checkSchemas[file]
	if root == nil {
		return nil
	}
	validator := checkSchemaValidator{root, doc, file}
	return validator.validate(root, value, "", "")
}

type checkSchemaValidator struct {
	root object
	doc  checkDocument
	file string
}

func (v checkSchemaValidator) validate(schema object, value any, path, schemaPath string) []checkViolation {
	var issues []checkViolation
	add := func(message string) { issues = append(issues, checkViolation{path: path, message: message}) }
	validate := func(next any, at string) { issues = append(issues, v.validate(checkObject(next), value, path, at)...) }
	if ref := asString(schema["$ref"]); ref != "" {
		target := v.root
		for _, key := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
			target = checkObject(target[key])
		}
		issues = append(issues, v.validate(target, value, path, ref[1:])...)
	}
	if kind := schema["type"]; kind != nil && !checkSchemaType(kind, value) {
		names := asString(kind)
		if names == "" {
			names = strings.Join(stringsOf(kind), ",")
		}
		add("Must be " + names)
	}
	if expected, ok := schema["const"]; ok && !reflect.DeepEqual(expected, value) {
		add("Must be " + jsonText(expected))
	}
	if choices := asList(schema["enum"]); choices != nil && !slices.ContainsFunc(choices, func(candidate any) bool { return reflect.DeepEqual(candidate, value) }) {
		options := make([]string, len(choices))
		for i, choice := range choices {
			options[i] = jsonText(choice)
		}
		if feature := asString(value); feature != "" && v.extensionPoint(schemaPath) {
			issues = append(issues, checkViolation{path, checkUnavailable(feature), feature, false})
		} else {
			add("Must be one of " + strings.Join(options, ", "))
		}
	}
	for _, name := range []string{"anyOf", "oneOf"} {
		alternatives := asList(schema[name])
		if len(alternatives) == 0 {
			continue
		}
		matches := 0
		var picked, alternativesIssues []checkViolation
		descriptions := make([]string, len(alternatives))
		for i, candidate := range alternatives {
			candidate := checkObject(candidate)
			violations := v.validate(candidate, value, path, fmt.Sprintf("%s/%s/%d", schemaPath, name, i))
			if len(violations) == 0 {
				matches++
			}
			descriptions[i] = schemaAlternative(candidate)
			if kind := asString(checkObject(checkObject(candidate["properties"])["type"])["const"]); kind != "" && kind == asString(checkObject(value)["type"]) {
				picked = violations
			}
			if name == "anyOf" {
				alternativesIssues = append(alternativesIssues, violations...)
			}
		}
		if name == "anyOf" {
			if matches == 0 {
				issues = append(issues, alternativesIssues...)
				add("Must match a schema in anyOf")
			}
		} else if matches != 1 {
			if picked != nil {
				issues = append(issues, picked...)
			} else if matches > 1 {
				add("Matches more than one of " + strings.Join(descriptions, ", "))
			} else {
				add("Must be one of " + strings.Join(descriptions, ", "))
			}
		}
	}
	for i, branch := range asList(schema["allOf"]) {
		validate(branch, fmt.Sprintf("%s/allOf/%d", schemaPath, i))
	}
	if rule := checkObject(schema["if"]); rule != nil {
		alternative := "then"
		if len(v.validate(rule, value, path, schemaPath+"/if")) != 0 {
			alternative = "else"
		}
		validate(schema[alternative], schemaPath+"/"+alternative)
	}
	if rule := checkObject(schema["not"]); rule != nil && len(v.validate(rule, value, path, schemaPath+"/not")) == 0 {
		add("Must NOT be valid")
	}
	limits := func(length int, unit, minName, maxName string) {
		if limit := asInt(schema[minName]); limit > length {
			add(fmt.Sprintf("Must NOT have fewer than %d %s", limit, unit))
		}
		if limit := asInt(schema[maxName]); limit > 0 && length > limit {
			add(fmt.Sprintf("Must NOT have more than %d %s", limit, unit))
		}
	}
	switch val := value.(type) {
	case string:
		limits(utf8.RuneCountInString(val), "characters", "minLength", "maxLength")
		if pattern := asString(schema["pattern"]); pattern != "" && !regexp.MustCompile(pattern).MatchString(val) {
			add(fmt.Sprintf("Must match pattern %q", pattern))
		}
	case []any:
		limits(len(val), "items", "minItems", "maxItems")
		if itemSchema := checkObject(schema["items"]); itemSchema != nil {
			for i, item := range val {
				issues = append(issues, v.validate(itemSchema, item, pointerChild(path, strconv.Itoa(i)), schemaPath+"/items")...)
			}
		}
		if schema["uniqueItems"] == true {
			seen := map[string]int{}
			for i, item := range val {
				key := jsonText(item)
				if previous, found := seen[key]; found {
					add(fmt.Sprintf("Must NOT have duplicate items (items ## %d and %d are identical)", i, previous))
					break
				}
				seen[key] = i
			}
		}
	case object:
		properties := checkObject(schema["properties"])
		for _, key := range stringsOf(schema["required"]) {
			if _, found := val[key]; !found {
				add(fmt.Sprintf("Missing property %q", key))
			}
		}
		keys := v.doc.order[path]
		if len(keys) != len(val) {
			keys = slices.Sorted(maps.Keys(val))
		}
		for _, key := range keys {
			child := pointerChild(path, key)
			if names := checkObject(schema["propertyNames"]); names != nil && len(v.validate(names, key, child, "")) > 0 {
				issues = append(issues, checkViolation{child, fmt.Sprintf("Property name %q is not valid", key), "", true})
			}
			if _, ok := properties[key]; ok {
				continue
			}
			switch extra := schema["additionalProperties"].(type) {
			case bool:
				if extra {
					continue
				}
				problem := checkViolation{child, fmt.Sprintf("Property %q is not allowed", key), "", true}
				if v.extensionPoint(schemaPath) {
					problem.feature, problem.message = key, checkUnavailable(key)
				}
				issues = append(issues, problem)
			case object:
				issues = append(issues, v.validate(extra, val[key], child, schemaPath+"/additionalProperties")...)
			}
		}
		for _, key := range keys {
			if definition := checkObject(properties[key]); definition != nil {
				issues = append(issues, v.validate(definition, val[key], pointerChild(path, key), schemaPath+"/properties/"+pointerPart(key))...)
			}
		}
	}
	return issues
}

func checkSchemaType(kind, value any) bool {
	if kinds := asList(kind); kinds != nil {
		return slices.ContainsFunc(kinds, func(k any) bool { return checkSchemaType(k, value) })
	}
	switch kind {
	case "object":
		_, ok := value.(object)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	case "string":
		_, ok := value.(string)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "number":
		_, ok := value.(float64)
		return ok
	case "integer":
		n, ok := value.(float64)
		return ok && n == float64(int64(n))
	case "null":
		return value == nil
	}
	return true
}

func schemaAlternative(schema object) string {
	if kind := checkObject(checkObject(schema["properties"])["type"])["const"]; kind != nil {
		return "type " + jsonText(kind)
	}
	if constant, ok := schema["const"]; ok {
		return jsonText(constant)
	}
	if keys := stringsOf(schema["required"]); len(keys) > 0 {
		return `"` + strings.Join(keys, `", "`) + `"`
	}
	if kind := asString(schema["type"]); kind != "" {
		if strings.ContainsRune("aeiou", rune(kind[0])) {
			return "an " + kind
		}
		return "a " + kind
	}
	return "a value"
}

func (v checkSchemaValidator) extensionPoint(path string) bool {
	if v.file == "env.json" {
		return path == ""
	}
	return v.file == "flow.json" && slices.Contains([]string{"/properties/settings", "/properties/settings/properties/onEmpty", "/$defs/person/properties/type", "/$defs/approve", "/$defs/handle", "/$defs/cc", "/$defs/approve/properties/mode", "/$defs/approve/properties/actions", "/$defs/handle/properties/actions"}, path)
}

func checkUnavailable(feature string) string {
	return fmt.Sprintf(`%q is unknown or not provided by the installed plugins.`, feature)
}
