package repoinput

import (
	"slices"
	"strconv"
)

// Mutation separates assignments from executable numeric and relation operations.
type Mutation struct {
	Values    Object
	Atomic    map[string]NumericMutation
	Relations map[string]RelationMutation
}

type NumericMutation struct {
	Operation string
	Value     any
}

// RelationMutation uses the repository's set, clear, patch, replace and modify
// actions. Each named operation has targets with its matching payload.
type RelationMutation struct {
	Action     string
	Operations map[string][]RelationTarget
}

type RelationTarget struct {
	By, Through, Filter Object
	Create, Update      *Mutation
	ClientKey           string
}

type mutationState struct {
	context    Object
	nodes      int
	clientKeys map[string]bool
}

func (s *mutationState) values(input any, c *Collection, update bool, path []any, depth int) (*Mutation, error) {
	obj := object(input)
	if obj == nil {
		return nil, problem("INVALID_MUTATION", c, path, "values must be a plain object.")
	}
	if update && len(obj) == 0 {
		return nil, problem("INVALID_MUTATION", c, path, "Update values must not be empty.")
	}
	result := &Mutation{Values: Object{}}
	for _, name := range keys(obj) {
		value := obj[name]
		p := at(path, name)
		field, exists := Field{}, false
		if c != nil {
			field, exists = c.Fields[name]
		}
		if c != nil && c.Fields != nil && !exists {
			_, err := scalarField(c, name, p)
			return nil, err
		}
		if field.Relation != nil {
			s.nodes++
			if depth > 3 || s.nodes > 100 {
				limit := "maxDepth"
				if s.nodes > 100 {
					limit = "maxNodes"
				}
				err := problem("MUTATION_LIMIT_EXCEEDED", c, p, "Relation mutation exceeds %s.", limit)
				err.Details = Object{"maxDepth": 3, "maxNodes": 100}
				return nil, err
			}
			relation, err := s.relation(value, field.Relation, c, name, update, p, depth)
			if err != nil {
				return nil, err
			}
			if result.Relations == nil {
				result.Relations = map[string]RelationMutation{}
			}
			result.Relations[name] = relation
			continue
		}
		if field.Managed || field.Type == "increments" {
			err := problem("FIELD_NOT_WRITABLE", c, p, "Field %q is managed by the database or Repository.", name)
			err.Field = name
			return nil, err
		}
		resolved, expression, err := mutationValue(value, s.context, p)
		if err != nil {
			return nil, err
		}
		if !expression && field.Type != "json" {
			obj := object(value)
			isNumeric := oneOf(field.Type, numeric)
			hasOperation := false
			for key := range obj {
				if oneOf(key, "increment decrement multiply divide") {
					hasOperation = true
					break
				}
			}
			if obj != nil && (isNumeric || hasOperation && field.Type != "") {
				if !update || !isNumeric {
					return nil, problem("INVALID_MUTATION", c, p, "Atomic updates require a writable numeric Field in an update operation.")
				}
				if slices.Contains(c.Primary, name) {
					return nil, problem("INVALID_MUTATION", c, p, "Atomic updates cannot modify primary or unique identity Fields.")
				}
				for _, identity := range c.Unique {
					if slices.Contains(identity, name) {
						return nil, problem("INVALID_MUTATION", c, p, "Atomic updates cannot modify primary or unique identity Fields.")
					}
				}
				operation, err := atomic(obj, field, c, s.context, p)
				if err != nil {
					return nil, err
				}
				if result.Atomic == nil {
					result.Atomic = map[string]NumericMutation{}
				}
				result.Atomic[name] = operation
				continue
			}
		}
		resolved, err = mutationScalar(resolved, field, expression, c, name, p)
		if err != nil {
			if object(value)["kind"] == "variable" {
				err.(*RepositoryError).Details = Object{"variable": object(value)["path"]}
			}
			return nil, err
		}
		result.Values[name] = resolved
	}
	return result, nil
}

func mutationValue(input any, context Object, path []any) (value any, expression bool, err error) {
	obj := object(input)
	switch obj["kind"] {
	case "literal":
		value, exists := obj["value"]
		if len(obj) != 2 || !exists {
			return nil, false, problem("INVALID_MUTATION", nil, path, "Expected { kind: literal, value }.")
		}
		return value, true, nil
	case "variable":
		name := text(obj["path"])
		if len(obj) != 2 || len(name) <= 1 || name[0] != '$' || slices.Contains(splitVariable(name[1:]), "") {
			return nil, false, problem("INVALID_CONTEXT", nil, path, "Variable paths must start with $ and contain non-empty segments.")
		}
		value, err := variable(input, context, path)
		if e, ok := err.(*RepositoryError); ok {
			e.Message = "Filter or values variable " + strconv.Quote(name) + " could not be resolved."
		}
		return value, true, err
	default:
		return input, false, nil
	}
}

func mutationScalar(value any, field Field, expression bool, c *Collection, name string, path []any) (any, error) {
	if value == nil && (field.Nullable || field.Type == "" || !expression && !oneOf(field.Type, "integer bigInt enum char boolean date datetime datetimeTz time")) {
		return nil, nil
	}
	var valid bool
	s, isString := value.(string)
	if value != nil {
		switch field.Type {
		case "boolean":
			_, valid = value.(bool)
		case "date", "datetime", "datetimeTz", "time":
			value, valid = NormalizeTemporal(field.Type, s)
			valid = valid && isString
		case "integer", "increments":
			_, valid = safeInteger(value)
		case "bigInt":
			valid = exactInteger(value)
		case "enum":
			valid = isString && (field.EnumValues == nil || slices.Contains(field.EnumValues, s))
		case "char", "decimal", "float", "double", "string", "uuid", "text":
			if !expression && field.Type != "char" {
				return value, nil
			}
			var err error
			value, err = filterScalar(value, field, "$eq", c, name, path)
			valid = err == nil
		case "blob":
			_, valid = value.([]byte)
			valid = valid || !expression
		default:
			valid = jsonValue(value, 0)
		}
	}
	if valid {
		return value, nil
	}
	err := problem("INVALID_MUTATION", c, path, "Resolved value is invalid for Field %q.", name)
	err.Field = name
	return nil, err
}

func atomic(input Object, field Field, c *Collection, context Object, path []any) (NumericMutation, error) {
	var operation string
	for key := range input {
		operation = key
	}
	if len(input) != 1 || !oneOf(operation, "increment decrement multiply divide") {
		return NumericMutation{}, problem("INVALID_MUTATION", c, path, "Expected exactly one numeric update operation.")
	}
	value, _, err := mutationValue(input[operation], context, at(path, operation))
	if err != nil {
		return NumericMutation{}, err
	}
	n, valid := number(value)
	if text, ok := value.(string); ok && decimalPattern.MatchString(text) {
		parsed, err := strconv.ParseFloat(text, 64)
		n, valid = parsed, err == nil
	}
	var message string
	switch {
	case !valid:
		message = "Numeric update operands must be finite numbers, bigint values, or decimal strings."
	case oneOf(field.Type, "integer bigInt") && !exactInteger(value):
		message = "Integer update operands must be exact integers."
	case operation == "divide" && n == 0:
		message = "Numeric update division by zero is not allowed."
	}
	if message != "" {
		err := problem("INVALID_MUTATION", c, path, "%s", message)
		if variable := object(input[operation]); variable["kind"] == "variable" {
			err.Details = Object{"variable": variable["path"]}
		}
		return NumericMutation{}, err
	}
	return NumericMutation{Operation: operation, Value: value}, nil
}

func (s *mutationState) relation(input any, relation *Relation, c *Collection, name string, update bool, path []any, depth int) (RelationMutation, error) {
	obj := object(input)
	result := RelationMutation{Operations: map[string][]RelationTarget{}}
	fail := func(path []any, message string, args ...any) (RelationMutation, error) {
		err := problem("INVALID_MUTATION", c, path, message, args...)
		err.Relation = name
		return RelationMutation{}, err
	}
	if obj == nil {
		return fail(path, "Relation Field %q requires a Builder callback or operation object.", name)
	}
	for _, operation := range keys(obj) {
		if !oneOf(operation, "create connect disconnect set update upsert delete") {
			return fail(at(path, operation), "Unknown relation operation %q.", operation)
		}
	}
	_, hasSet := obj["set"]
	_, hasDisconnect := obj["disconnect"]
	clear := obj["disconnect"] == true
	if hasSet {
		if _, ok := obj["set"].([]any); !ok {
			return fail(at(path, "set"), "set requires an array of target selectors.")
		}
	}
	targets := make(map[string][]Object, len(obj))
	active := 0
	for _, operation := range []string{"create", "connect", "disconnect", "set", "update", "upsert", "delete"} {
		value, exists := obj[operation]
		if !exists {
			continue
		}
		if operation == "disconnect" && clear {
			active++
			continue
		}
		if operation == "delete" && value == true {
			value = Object{}
		}
		list, err := records(value, at(path, operation))
		if err != nil {
			return RelationMutation{}, err
		}
		targets[operation] = list
		if operation != "set" {
			active += len(list)
		}
	}
	if hasSet && (active != 0 || hasDisconnect) {
		return fail(path, "set cannot be combined with incremental relation operations.")
	}
	if !update && (hasSet || hasDisconnect || len(targets["update"])+len(targets["upsert"])+len(targets["delete"]) != 0) {
		err := problem("RELATION_ACTION_NOT_ALLOWED", c, path, "Only create and connect are allowed in relation values while creating a record.")
		err.Relation = name
		err.Details = Object{"allowed": []string{"create", "connect"}}
		return RelationMutation{}, err
	}
	if relation.Required && (clear || len(targets["delete"]) != 0) {
		op := "disconnect"
		if len(targets["delete"]) != 0 {
			op = "delete"
		}
		return RelationMutation{}, problem("RELATION_ACTION_NOT_ALLOWED", c, at(path, op), "%s is not allowed through a required belongsTo relation.", op)
	}
	if relation.Many {
		switch {
		case clear:
			return fail(path, "To-many disconnect requires one or more target selectors.")
		case hasSet:
			result.Action = "replace"
		case active == 0 && !hasDisconnect:
			return fail(path, "Relation mutation must not be empty.")
		default:
			result.Action = "patch"
		}
	} else {
		switch {
		case hasSet:
			return RelationMutation{}, problem("RELATION_ACTION_NOT_ALLOWED", c, at(path, "set"), "set is only available for to-many relations.")
		case clear && active != 1:
			return fail(path, "disconnect cannot be combined with create or connect for a to-one relation.")
		case clear:
			result.Action = "clear"
		case hasDisconnect:
			return fail(path, "To-one disconnect does not accept a target selector.")
		case len(targets["update"])+len(targets["upsert"])+len(targets["delete"]) > 0:
			if active != 1 {
				return fail(path, "To-one relation mutation requires exactly one operation.")
			}
			result.Action = "modify"
		case active != 1:
			return fail(path, "To-one relation mutation requires exactly one create or connect target.")
		default:
			result.Action = "set"
		}
	}
	for _, operation := range keys(obj) {
		if operation == "disconnect" && clear {
			continue
		}
		list := targets[operation]
		out := make([]RelationTarget, len(list))
		for i, input := range list {
			p := at(path, operation, i)
			var err error
			out[i], err = s.relationTarget(operation, input, relation, p, depth)
			if err != nil {
				return RelationMutation{}, err
			}
		}
		result.Operations[operation] = out
	}
	return result, nil
}

func records(input any, path []any) ([]Object, error) {
	if value := object(input); value != nil {
		return []Object{value}, nil
	}
	items, ok := input.([]any)
	if !ok {
		return nil, problem("INVALID_MUTATION", nil, path, "Expected a plain object.")
	}
	result := make([]Object, len(items))
	for i, value := range items {
		result[i] = object(value)
		if result[i] == nil {
			return nil, problem("INVALID_MUTATION", nil, at(path, i), "Expected a plain object.")
		}
	}
	return result, nil
}

func (s *mutationState) relationTarget(op string, input Object, relation *Relation, path []any, depth int) (RelationTarget, error) {
	var result RelationTarget
	c := relation.Target
	switch op {
	case "connect", "disconnect", "set":
		selector := input
		_, hasThrough := input["through"]
		_, hasWhere := input["where"]
		if op != "disconnect" && hasThrough && hasWhere {
			result.Through, selector = object(input["through"]), object(input["where"])
			if len(input) != 2 || result.Through == nil || selector == nil {
				return result, problem("INVALID_MUTATION", nil, nil, "Through connect requires { where, through }.")
			}
		}
		var err error
		result.By, err = s.selector(selector, c, at(path, "by"))
		if err != nil {
			return result, err
		}
	case "create":
		values := input
		version, _ := safeInteger(input["version"])
		_, hasThrough := input["through"]
		_, hasValues := input["values"]
		if input["kind"] == "relationCreate" && version == 1 {
			values = object(input["values"])
			result.Through = object(input["through"])
			key, hasKey := input["clientKey"]
			var validKey bool
			result.ClientKey, validKey = key.(string)
			if values == nil || hasKey && !validKey || hasThrough && result.Through == nil || slices.ContainsFunc(keys(input), func(key string) bool { return !oneOf(key, "kind version values clientKey through") }) {
				return result, problem("INVALID_MUTATION", nil, nil, "Expected a relationCreate version 1 envelope.")
			}
			if hasKey && (result.ClientKey == "" || s.clientKeys[result.ClientKey]) {
				return result, problem("INVALID_MUTATION", c, at(path, "clientKey"), "Create target clientKey must be non-empty and unique.")
			}
			if hasKey {
				if s.clientKeys == nil {
					s.clientKeys = make(map[string]bool)
				}
				s.clientKeys[result.ClientKey] = true
			}
		} else if hasThrough && hasValues {
			values, result.Through = object(input["values"]), object(input["through"])
			if len(input) != 2 || values == nil || result.Through == nil {
				return result, problem("INVALID_MUTATION", nil, nil, "Through create requires { values, through }.")
			}
		}
		var err error
		result.Create, err = s.values(values, c, false, at(path, "values"), depth+1)
		if err != nil {
			return result, err
		}
	case "update", "upsert", "delete":
		if op == "update" && object(input["values"]) == nil {
			return result, problem("INVALID_MUTATION", c, path, "Relation update requires values.")
		}
		if op == "upsert" && (object(input["create"]) == nil || object(input["update"]) == nil) {
			return result, problem("INVALID_MUTATION", c, path, "Relation upsert requires create and update values.")
		}
		var err error
		if raw := input["filter"]; raw != nil {
			result.Filter, err = filterAST(raw, c, s.context)
			if err != nil {
				return result, err
			}
			if len(object(result.Filter["root"])["items"].([]any)) == 0 {
				return result, problem("INVALID_FILTER", c, at(path, "filter"), "Relation target filter must not be empty.")
			}
		} else if relation.Many {
			return result, problem("INVALID_FILTER", c, at(path, "filter"), "To-many relation target operations require a filter.")
		}
		if op == "update" {
			result.Update, err = s.values(input["values"], c, true, at(path, "values"), depth+1)
			if err != nil {
				return result, err
			}
		}
		if op == "upsert" {
			if result.Filter != nil {
				result.By, err = s.upsertSelector(result.Filter, c, at(path, "filter"))
				if err != nil {
					return result, err
				}
			}
			result.Create, err = s.values(input["create"], c, false, at(path, "create"), depth+1)
			if err != nil {
				return result, err
			}
			for name, value := range result.By {
				if !sameScalar(result.Create.Values[name], value) {
					return result, problem("INVALID_MUTATION", c, at(path, "create"), "Relation upsert create values must contain the same unique selector values as filter.")
				}
			}
			result.Update, err = s.values(input["update"], c, true, at(path, "update"), depth+1)
			if err != nil {
				return result, err
			}
		}
	}
	if result.Through != nil {
		through := relation.Through
		if through == nil {
			return result, problem("INVALID_MUTATION", nil, path, "Through payload requires a belongsToMany relation.")
		}
		p := at(path, "through")
		for _, name := range keys(result.Through) {
			fieldPath := at(p, name)
			if slices.Contains(through.Primary, name) || slices.Contains(relation.ThroughKeys, name) {
				err := problem("INVALID_MUTATION", nil, fieldPath, "Through relationship and primary keys are managed by Repository.")
				err.Field = name
				return result, err
			}
			field, err := scalarField(through, name, fieldPath)
			if err != nil {
				return result, err
			}
			if through.Fields != nil && result.Through[name] == nil && !field.Nullable {
				err := problem("INVALID_MUTATION", nil, fieldPath, "Through payload contains an undefined or non-nullable null value.")
				err.Field = name
				return result, err
			}
		}
		normalized, err := s.values(result.Through, through, false, p, depth+1)
		if err != nil {
			return result, err
		}
		result.Through = normalized.Values
	}
	return result, nil
}

func (s *mutationState) selector(input Object, c *Collection, path []any) (Object, error) {
	matches := c == nil || c.Fields == nil
	if !matches {
		matches = matchesSelector(input, c.Primary) || slices.ContainsFunc(c.Unique, func(key []string) bool { return matchesSelector(input, key) })
	}
	if len(input) == 0 || !matches {
		return nil, problem("INVALID_UNIQUE_SELECTOR", c, path, "Selector Field set does not match a primary or unique constraint.")
	}
	result := make(Object, len(input))
	for _, name := range keys(input) {
		p := at(path, "values", name)
		field, err := scalarField(c, name, p)
		if err != nil {
			return nil, err
		}
		value, _, err := mutationValue(input[name], s.context, p)
		if err != nil {
			return nil, err
		}
		if value == nil || !scalar(value) {
			return nil, problem("INVALID_UNIQUE_SELECTOR", c, p, "Unique selector values must be non-null scalars.")
		}
		result[name], err = mutationScalar(value, field, true, c, name, p)
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

func matchesSelector(input Object, key []string) bool {
	return len(input) == len(key) && !slices.ContainsFunc(key, func(name string) bool { _, exists := input[name]; return !exists })
}

func (s *mutationState) upsertSelector(filter Object, c *Collection, path []any) (Object, error) {
	root := object(filter["root"])
	if root["logic"] != "and" {
		return nil, invalidUpsert(c, path)
	}
	values := Object{}
	for _, raw := range root["items"].([]any) {
		node := object(raw)
		segments, _ := node["path"].([]string)
		if node["kind"] != "condition" || len(segments) != 1 {
			return nil, invalidUpsert(c, path)
		}
		value := node["value"]
		switch node["operator"] {
		case "$eq":
		case "$isTruly":
			value = true
		case "$isFalsy":
			value = false
		default:
			return nil, invalidUpsert(c, path)
		}
		if value == nil || !scalar(value) {
			return nil, invalidUpsert(c, path)
		}
		if _, exists := values[segments[0]]; exists {
			return nil, invalidUpsert(c, path)
		}
		values[segments[0]] = value
	}
	return s.selector(values, c, path)
}

func invalidUpsert(c *Collection, path []any) error {
	return problem("INVALID_UNIQUE_SELECTOR", c, path, "Upsert filter must equal one primary or unique Field set.")
}

func sameScalar(a, b any) bool {
	switch a := a.(type) {
	case string:
		return a == b
	case bool:
		return a == b
	default:
		x, xOK := number(a)
		y, yOK := number(b)
		return xOK && yOK && x == y
	}
}

// Literal wraps a scalar or JSON payload that contains reserved expression keys.
func Literal(value any) Object { return Object{"kind": "literal", "value": value} }

// Variable refers to a value in server-owned context.
func Variable(path string) Object { return Object{"kind": "variable", "path": path} }
