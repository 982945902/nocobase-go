package repoinput

import (
	"io"
	"maps"
	"slices"
	"strconv"
)

// Collection and Field describe the metadata consulted during input normalization.
// A non-nil Fields map makes field and relation lookups authoritative.
// Unique lists logical primary and unique keys, including composite keys.
type Collection struct {
	Name           string
	Fields         map[string]Field
	Primary        []string
	Unique         [][]string
	OptimisticLock bool
	ReadOnly       bool
}

type Field struct {
	Type            string
	Nullable        bool
	Managed         bool
	EnumValues      []string
	CharLength      int
	CharLengthUTF16 bool
	Relation        *Relation
}

type Relation struct {
	Target      *Collection
	Many        bool
	Through     *Collection
	ThroughKeys []string // The foreign keys written by the relation executor.
	Required    bool     // A required belongs-to relation cannot be disconnected or deleted.
}

// Request is the normalized contract a repository adapter can execute. ASTs
// retain their versioned JSON structure. Numeric and relation writes use
// separate typed fields so JSON objects cannot execute as operations.
type Request struct {
	Action                                  Action
	Filter, Select, Sort, Aggregate, Having Object
	By, Distinct                            []string
	Limit, Offset                           *int64
	Cursor                                  Object
	Direction                               string
	IfVersion                               any
	HasVersion                              bool
	Mutation                                *Mutation
}

// DecodeRequest validates the route envelope and then normalizes operation input.
// Variables are resolved only against context supplied by the caller of this API.
func DecodeRequest(action Action, contentType string, body io.Reader, maxLimit int64, collection *Collection, context Object) (Request, error) {
	input, err := Decode(action, contentType, body, maxLimit)
	if err != nil {
		return Request{}, err
	}
	return normalize(action, input, collection, context)
}

// Normalize accepts repository options as native JSON-shaped Go values.
// Unlike the HTTP envelope it does not apply an exposure limit or default limit.
func Normalize(action Action, options Object, collection *Collection, context Object) (Request, error) {
	if !action.Valid() {
		return Request{}, problem("INVALID_AST", collection, nil, "Unknown Repository action %q.", action)
	}
	return normalize(action, options, collection, context)
}

// NormalizeFilter is the data-layer entry point for a standalone filter or policy scope.
func NormalizeFilter(input Object, collection *Collection, context Object) (Object, error) {
	return filterAST(input, collection, context)
}

func normalize(action Action, options Object, collection *Collection, context Object) (Request, error) {
	r := Request{Action: action}
	var err error
	writing := action == CreateOne || action == UpdateOne || action == DeleteOne
	if writing && collection != nil && collection.ReadOnly {
		return Request{}, problem("READ_ONLY_COLLECTION", collection, nil, "Collection %q is read-only.", collection.Name)
	}
	if action == CreateOne || action == UpdateOne {
		state := mutationState{context: context}
		r.Mutation, err = state.values(options["values"], collection, action == UpdateOne, []any{"values"}, 1)
		if err != nil {
			return Request{}, err
		}
	}
	if !writing {
		if input, ok := options["select"]; ok {
			r.Select, err = selectAST(input, collection, context)
			if err != nil {
				return Request{}, err
			}
		}
	}
	if action == GroupBy {
		r.By, err = fieldList(options["by"], collection, "INVALID_GROUP_BY", []any{"by"}, "GroupBy", false)
		if err != nil {
			return Request{}, err
		}
	}
	if action == Aggregate || action == GroupBy {
		r.Aggregate, err = aggregateAST(options["aggregate"], collection)
		if err != nil {
			return Request{}, err
		}
	}
	resultCollection := collection
	if action == GroupBy {
		resultCollection, err = groupResult(collection, r.By, r.Aggregate)
		if err != nil {
			return Request{}, err
		}
	}
	if input, ok := options["filter"]; ok {
		r.Filter, err = filterAST(input, collection, context)
		if err != nil {
			return Request{}, err
		}
	}
	if action == UpdateOne || action == DeleteOne {
		items, _ := object(r.Filter["root"])["items"].([]any)
		if len(items) == 0 {
			return Request{}, problem("INVALID_FILTER", collection, []any{"filter"}, "Single mutations require a non-empty filter.")
		}
		r.IfVersion, r.HasVersion = options["ifVersion"]
		if r.HasVersion && collection != nil && !collection.OptimisticLock {
			return Request{}, problem("INVALID_MUTATION", collection, []any{"ifVersion"}, "ifVersion requires Collection optimistic locking.")
		}
	}
	if writing {
		if input, ok := options["select"]; ok {
			r.Select, err = selectAST(input, collection, context)
			if err != nil {
				return Request{}, err
			}
		}
	}
	if action == GroupBy {
		if input, ok := options["having"]; ok {
			r.Having, err = filterAST(input, resultCollection, context)
			if err != nil {
				return Request{}, err
			}
		}
	}
	if input, ok := options["sort"]; ok {
		r.Sort, err = sortAST(input, resultCollection)
		if err != nil {
			return Request{}, err
		}
	}
	if action == FindOne && r.Filter == nil && len(sortItems(r.Sort)) == 0 {
		return Request{}, problem("INVALID_FILTER", collection, []any{"sort"}, "findOne() requires filter or non-empty sort.")
	}
	if r.Sort == nil && (action == FindMany || action == FindOne || action == GroupBy) {
		r.Sort = primarySort(resultCollection)
	}
	if action == FindMany {
		r.Limit, r.Offset, r.Cursor, r.Direction, r.Distinct, err = page(options, r.Sort, collection)
		if err != nil {
			return Request{}, err
		}
	}
	return r, nil
}

func keys(value Object) []string { return slices.Sorted(maps.Keys(value)) }

func ast(input any, kind, code string, c *Collection, path []any) (Object, error) {
	value := object(input)
	version, _ := safeInteger(value["version"])
	if value["kind"] != kind || version != 1 {
		return nil, problem(code, c, path, "Expected a Repository %s AST version 1.", title(kind))
	}
	if name, exists := value["collection"]; exists && c != nil && name != c.Name {
		return nil, problem(code, c, at(path, "collection"), "%s Collection does not match Repository.", title(kind))
	}
	result := maps.Clone(value)
	if c != nil && c.Name != "" {
		result["collection"] = c.Name
	}
	return result, nil
}

func title(s string) string { return string(s[0]-'a'+'A') + s[1:] }

func scalarField(c *Collection, name string, path []any) (Field, error) {
	if c == nil || c.Fields == nil {
		return Field{}, nil
	}
	field, exists := c.Fields[name]
	if !exists {
		err := problem("FIELD_NOT_FOUND", c, path, "Field %q was not found.", name)
		err.Field = name
		return Field{}, err
	}
	if field.Relation != nil {
		return Field{}, capability(c, name, path, "Field %q is a relation.", name)
	}
	return field, nil
}

func capability(c *Collection, name string, path []any, format string, args ...any) *RepositoryError {
	err := problem("FIELD_CAPABILITY_NOT_SUPPORTED", c, path, format, args...)
	err.Field = name
	return err
}

func relationField(c *Collection, name string, path []any) (*Relation, error) {
	if c == nil || c.Fields == nil {
		return nil, nil
	}
	if relation := c.Fields[name].Relation; relation != nil {
		return relation, nil
	}
	err := problem("RELATION_NOT_FOUND", c, path, "Relation %q was not found.", name)
	err.Relation = name
	return nil, err
}

func target(r *Relation) *Collection {
	if r != nil {
		return r.Target
	}
	return nil
}

func variable(value any, context Object, path []any) (any, error) {
	obj := object(value)
	if obj["kind"] != "variable" {
		return value, nil
	}
	name := text(obj["path"])
	if len(name) <= 1 || name[0] != '$' {
		return nil, problem("INVALID_CONTEXT", nil, path, "Variable paths must start with $.")
	}
	var current any = context
	for _, segment := range splitVariable(name[1:]) {
		var present bool
		switch item := current.(type) {
		case Object:
			current, present = item[segment]
		case []any:
			i, err := strconv.Atoi(segment)
			if err == nil && i >= 0 && i < len(item) && strconv.Itoa(i) == segment {
				current, present = item[i], true
			}
		}
		if !present {
			err := problem("VARIABLE_NOT_FOUND", nil, path, "Filter variable %q could not be resolved.", name)
			err.Details = Object{"variable": name}
			return nil, err
		}
	}
	return current, nil
}
