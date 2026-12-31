package mcp

import (
	"maps"
	"slices"
	"strings"
)

const maxPageSize = 50

func pageField(name string) bool { return name == "pageSize" || name == "limit" || name == "perPage" }

type actionInput struct {
	schema       object
	fields       map[string]string
	pageSizes    []string
	wholeBody    bool
	operationKey bool
}

func inputOf(document, operation object, cmd command) actionInput {
	properties := object{}
	input := actionInput{schema: object{"type": "object", "properties": properties}, fields: map[string]string{}}
	var required []string
	add := func(name, location string, schema object, needed bool) {
		if pageField(name) {
			maximum := float64(maxPageSize)
			if documented, ok := schema["maximum"].(float64); ok {
				maximum = min(maximum, documented)
			}
			schema["maximum"] = maximum
			if fallback, ok := schema["default"].(float64); ok && fallback <= maxPageSize {
				schema["default"] = fallback
			} else {
				input.pageSizes = append(input.pageSizes, name)
				if ok {
					schema["default"] = maxPageSize
				}
			}
		}
		properties[name], input.fields[name] = schema, location
		if needed {
			required = append(required, name)
		}
	}
	parameters, _ := operation["parameters"].([]any)
	for _, value := range parameters {
		p := dereference(document, value)
		name, _ := p["name"].(string)
		location, _ := p["in"].(string)
		if location == "header" && strings.EqualFold(name, "Idempotency-Key") {
			input.operationKey = true
		}
		if location != "path" && location != "query" {
			continue
		}
		for _, offered := range cmd.Parameters {
			if offered.Field != name || offered.In != location {
				continue
			}
			schema := cleanSchema(document, p["schema"], nil, 0)
			if description, ok := p["description"].(string); ok && description != "" {
				schema["description"] = description
			}
			add(name, location, schema, location == "path" || p["required"] == true)
			break
		}
	}
	requestBody := dereference(document, operation["requestBody"])
	content, _ := requestBody["content"].(object)
	jsonType, _ := content["application/json"].(object)
	if raw, ok := jsonType["schema"]; ok {
		body := cleanSchema(document, raw, nil, 0)
		fields, _ := body["properties"].(object)
		input.wholeBody = len(fields) == 0 || body["type"] == "array"
		for name := range fields {
			if input.fields[name] != "" || name == "body" {
				input.wholeBody = true
			}
		}
		if input.wholeBody {
			properties["body"] = body
			if requestBody["required"] == true {
				required = append(required, "body")
			}
		} else {
			bodyRequired, _ := body["required"].([]any)
			for name, raw := range fields {
				schema, _ := raw.(object)
				needed := cmd.ReadBinding == nil || cmd.ReadBinding.BodyField != name
				if needed {
					needed = false
					for _, field := range bodyRequired {
						if field == name {
							needed = true
							break
						}
					}
				}
				add(name, "body", schema, needed)
			}
		}
	}
	if len(required) != 0 {
		slices.Sort(required)
		input.schema["required"] = required
	}
	return input
}

func target(document object, ref string) object {
	pointer, ok := strings.CutPrefix(ref, "#/")
	if !ok {
		return nil
	}
	current := document
	for part := range strings.SplitSeq(pointer, "/") {
		key := strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
		current, _ = current[key].(object)
	}
	return current
}

func dereference(document object, value any) object {
	node, _ := value.(object)
	for depth := 0; depth <= 12; depth++ {
		ref, ok := node["$ref"].(string)
		if !ok {
			return node
		}
		node = target(document, ref)
	}
	return nil
}

func cleanSchema(document object, value any, seen []string, depth int) object {
	result := object{}
	node, ok := value.(object)
	if !ok || depth > 12 {
		return result
	}
	if ref, ok := node["$ref"].(string); ok {
		if slices.Contains(seen, ref) {
			return result
		}
		resolved := target(document, ref)
		if resolved == nil {
			return result
		}
		merged := maps.Clone(resolved)
		for key, value := range node {
			if key != "$ref" {
				merged[key] = value
			}
		}
		return cleanSchema(document, merged, append(seen, ref), depth+1)
	}
	for key, value := range node {
		if strings.HasPrefix(key, "x-") {
			continue
		}
		switch key {
		case "nullable", "discriminator", "xml", "externalDocs", "example", "deprecated", "readOnly", "writeOnly", "$schema", "$id", "$anchor", "$comment", "$defs", "definitions", "contentMediaType", "contentEncoding", "contentSchema":
		case "type":
			switch types := value.(type) {
			case string:
				if types != "null" {
					result[key] = types
				}
			case []any:
				nonNull := nonNullTypes(types)
				if len(nonNull) == 1 {
					result[key] = nonNull[0]
				} else if len(nonNull) > 1 {
					result[key] = nonNull
				}
			}
		case "properties", "patternProperties":
			if fields, ok := value.(object); ok {
				clean := object{}
				for name, field := range fields {
					original, _ := field.(object)
					if key != "properties" || original["readOnly"] != true && dereference(document, field)["readOnly"] != true {
						clean[name] = cleanSchema(document, field, seen, depth+1)
					}
				}
				result[key] = clean
			}
		case "items", "additionalProperties", "not", "contains", "propertyNames", "unevaluatedProperties", "unevaluatedItems":
			if flag, ok := value.(bool); ok {
				result[key] = flag
			} else {
				result[key] = cleanSchema(document, value, seen, depth+1)
			}
		case "prefixItems", "anyOf", "oneOf", "allOf":
			if items, ok := value.([]any); ok {
				branches := make([]object, 0, len(items))
				for _, item := range items {
					if (key == "anyOf" || key == "oneOf") && nullSchema(dereference(document, item)) {
						continue
					}
					branches = append(branches, cleanSchema(document, item, seen, depth+1))
				}
				if len(branches) != 0 || key == "prefixItems" {
					result[key] = branches
				}
			}
		case "examples", "required":
			if list, ok := value.([]any); ok {
				result[key] = list
			}
		default:
			result[key] = value
		}
	}
	for _, key := range []string{"anyOf", "oneOf"} {
		if branches, ok := result[key].([]object); ok && len(branches) == 1 {
			delete(result, key)
			for field, value := range branches[0] {
				if _, exists := result[field]; !exists {
					result[field] = value
				}
			}
		}
	}
	if required, ok := result["required"].([]any); ok {
		fields, has := result["properties"].(object)
		keep := make([]any, 0, len(required))
		for _, name := range required {
			if name, ok := name.(string); ok && (!has || fields[name] != nil) {
				keep = append(keep, name)
			}
		}
		if len(keep) > 0 {
			result["required"] = keep
		} else {
			delete(result, "required")
		}
	}
	return result
}

func nonNullTypes(types []any) []string {
	result := make([]string, 0, len(types))
	for _, value := range types {
		if name, ok := value.(string); ok && name != "null" {
			result = append(result, name)
		}
	}
	return result
}

func nullSchema(node object) bool {
	if types, ok := node["type"].([]any); ok {
		return len(types) == 1 && len(nonNullTypes(types)) == 0
	}
	return node["type"] == "null"
}
