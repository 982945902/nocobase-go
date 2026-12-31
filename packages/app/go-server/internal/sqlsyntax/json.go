package sqlsyntax

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ErrJSONFilteringUnsupported signals that the repository driver has no JSON
// predicate compiler. A database NULL check works on every dialect.
var ErrJSONFilteringUnsupported = errors.New("JSON filtering is not supported by the configured database driver")

// JSONFilter compiles a normalized repository JSON filter. Path segments are
// strings or non-negative integer indexes. Membership lists use []any.
func (d Dialect) JSONFilter(column Fragment, op string, path []any, value any) (Fragment, error) {
	if column.Empty() {
		return Fragment{}, errors.New("JSON filtering requires a column expression")
	}
	dbNull := Join("", column, Raw(" IS NULL"))
	switch op {
	case "$jsonDbNull":
		if len(path) != 0 {
			return Fragment{}, errors.New("database NULL applies to the whole JSON column")
		}
		return dbNull, nil
	case "$jsonEq", "$jsonNe", "$jsonHas", "$jsonHasSome", "$jsonHasEvery", "$jsonEmpty", "$jsonNotEmpty", "$jsonNull", "$jsonAnyNull":
	default:
		return Fragment{}, fmt.Errorf("unknown JSON filter operator %q", op)
	}
	if d != SQLite && d != PostgreSQL && d != MySQL {
		return Fragment{}, ErrJSONFilteringUnsupported
	}
	segments, err := jsonPathSegments(path)
	if err != nil {
		return Fragment{}, err
	}
	var node jsonNode
	switch d {
	case PostgreSQL:
		node.value = Join("", Wrap(column), Raw("::jsonb"))
		if len(path) != 0 {
			node.value = Wrap(Join("", node.value, Raw(" #> "), Bind(segments), Raw("::text[]")))
		}
		node.kind = call("jsonb_typeof", node.value)
	case SQLite:
		p := Bind(jsonPath(path, segments))
		node.value = call("json_extract", column, p)
		node.kind = call("json_type", column, p)
	case MySQL:
		node = mysqlJSONNode(column, path, segments)
	}
	isNull := Join(" = ", node.kind, Raw("'null'"))
	isArray := Join(" = ", node.kind, Raw("'array'"))
	switch op {
	case "$jsonNull":
		return isNull, nil
	case "$jsonAnyNull":
		return Wrap(Join(" OR ", dbNull, isNull)), nil
	case "$jsonEmpty", "$jsonNotEmpty":
		var length Fragment
		switch d {
		case SQLite:
			length = call("json_array_length", node.asArray(isArray, Raw("'[]'")))
		case PostgreSQL:
			length = call("jsonb_array_length", node.asArray(isArray, Raw("'[]'::jsonb")))
		case MySQL:
			length = call("json_length", node.value)
		}
		cmp := " = 0"
		if op == "$jsonNotEmpty" {
			cmp = " > 0"
		}
		return conjunction(isArray, Join("", length, Raw(cmp))), nil
	case "$jsonEq", "$jsonNe":
		data, err := json.Marshal(value)
		if err != nil {
			return Fragment{}, err
		}
		equal := d.jsonEqual(node, data)
		if op == "$jsonNe" {
			equal = Join("", Raw("NOT "), Wrap(equal))
		}
		return conjunction(Join("", node.kind, Raw(" IS NOT NULL")), equal), nil
	}
	values, ok := value.([]any)
	if op == "$jsonHas" {
		values = []any{value}
	} else if !ok {
		return Fragment{}, errors.New("JSON array membership requires a scalar array")
	}
	if len(values) == 0 {
		if op == "$jsonHasEvery" {
			return isArray, nil
		}
		return Raw("1 = 0"), nil
	}
	found := make([]Fragment, len(values))
	for i, item := range values {
		data, err := json.Marshal(item)
		if err != nil {
			return Fragment{}, err
		}
		if data[0] == '[' || data[0] == '{' {
			return Fragment{}, errors.New("JSON array membership accepts scalar elements only")
		}
		found[i] = d.jsonHas(node, isArray, data)
	}
	logic := " OR "
	if op == "$jsonHasEvery" {
		logic = " AND "
	}
	return conjunction(isArray, Wrap(Join(logic, found...))), nil
}

type jsonNode struct {
	kind, value Fragment
}

func mysqlJSONNode(column Fragment, path []any, segments []string) jsonNode {
	extract := func(length int) Fragment {
		return call("json_extract", column, Bind(jsonPath(path[:length], segments[:length])))
	}
	value := extract(len(path))
	var arrays []Fragment
	for i, segment := range path {
		if _, key := segment.(string); key {
			continue
		}
		// MySQL and MariaDB can match index 0 against a non-array value.
		parent := column
		if i != 0 {
			parent = extract(i)
		}
		arrays = append(arrays, Join(" = ", call("json_type", parent), Raw("'ARRAY'")))
	}
	if len(arrays) != 0 {
		value = Join(" ", Raw("CASE WHEN"), Join(" AND ", arrays...), Raw("THEN"), value, Raw("END"))
	}
	return jsonNode{kind: call("lower", call("json_type", value)), value: value}
}

func (n jsonNode) asArray(isArray, fallback Fragment) Fragment {
	return Join(" ", Raw("CASE WHEN"), isArray, Raw("THEN"), n.value, Raw("ELSE"), fallback, Raw("END"))
}

func conjunction(parts ...Fragment) Fragment { return Wrap(Join(" AND ", parts...)) }

func jsonPathSegments(path []any) ([]string, error) {
	if len(path) == 0 {
		return nil, nil
	}
	parts := make([]string, len(path))
	for i, segment := range path {
		var index int64
		switch segment := segment.(type) {
		case string:
			if segment == "" || !utf8.ValidString(segment) || strings.ContainsAny(segment, "\"\\\x00") {
				return nil, fmt.Errorf("invalid JSON key at path segment %d", i)
			}
			parts[i] = segment
			continue
		case int:
			index = int64(segment)
		case int64:
			index = segment
		case float64:
			if math.Trunc(segment) != segment || !(segment >= 0 && segment <= 9007199254740991) {
				return nil, fmt.Errorf("invalid JSON index at path segment %d", i)
			}
			index = int64(segment)
		default:
			return nil, fmt.Errorf("invalid JSON path segment %d", i)
		}
		if index < 0 || index > 9007199254740991 {
			return nil, fmt.Errorf("invalid JSON index at path segment %d", i)
		}
		parts[i] = strconv.FormatInt(index, 10)
	}
	return parts, nil
}

func jsonPath(path []any, parts []string) string {
	var out strings.Builder
	out.WriteByte('$')
	for i, part := range parts {
		if _, key := path[i].(string); key {
			out.WriteByte('.')
			// Do not introduce HTML escapes in a path quoted for SQL JSON functions.
			if strings.IndexFunc(part, func(r rune) bool { return r < ' ' }) < 0 {
				out.WriteByte('"')
				out.WriteString(part)
				out.WriteByte('"')
			} else {
				var encoded strings.Builder
				encoder := json.NewEncoder(&encoded)
				encoder.SetEscapeHTML(false)
				_ = encoder.Encode(part) // A string written to strings.Builder cannot fail.
				out.WriteString(strings.TrimSuffix(encoded.String(), "\n"))
			}
		} else {
			out.WriteByte('[')
			out.WriteString(part)
			out.WriteByte(']')
		}
	}
	return out.String()
}

func (d Dialect) jsonEqual(node jsonNode, data []byte) Fragment {
	switch d {
	case PostgreSQL:
		return Join(" = ", node.value, Join("", Bind(string(data)), Raw("::jsonb")))
	case MySQL:
		actual := call("json_array", node.value)
		expected := Bind("[" + string(data) + "]")
		// MariaDB's nested array comparison can match a prefix in one direction.
		// Check both directions to implement repository structural equality.
		return conjunction(call("json_overlaps", actual, expected), call("json_overlaps", expected, actual))
	default:
		if data[0] == '[' || data[0] == '{' {
			container := node.asArray(Join("", node.kind, Raw(" IN ('array', 'object')")), Raw("'null'"))
			tree := func(input Fragment) Fragment {
				return Join(" ", Raw("SELECT fullkey, CASE WHEN type IN ('integer', 'real') THEN 'number' ELSE type END, atom FROM"), call("json_tree", input))
			}
			a, b := tree(container), tree(Bind(string(data)))
			return conjunction(jsonNoDifference(a, b), jsonNoDifference(b, a))
		}
		kind := sqliteJSONKind(node.kind, data)
		if data[0] == 'n' {
			return kind
		}
		return conjunction(kind, Join(" = ", node.value, sqliteJSONLiteral(data)))
	}
}

func (d Dialect) jsonHas(node jsonNode, isArray Fragment, data []byte) Fragment {
	switch d {
	case PostgreSQL:
		return Join("", node.value, Raw(" @> "), Bind("["+string(data)+"]"), Raw("::jsonb"))
	case MySQL:
		return call("json_overlaps", node.value, Bind("["+string(data)+"]"))
	default:
		array := node.asArray(isArray, Raw("'[]'"))
		predicate := conjunction(sqliteJSONKind(Raw("j.type"), data), Join(" IS ", Raw("j.atom"), sqliteJSONLiteral(data)))
		return Join("", Raw("EXISTS (SELECT 1 FROM "), call("json_each", array), Raw(" AS j WHERE "), predicate, Raw(")"))
	}
}

func sqliteJSONKind(kind Fragment, data []byte) Fragment {
	switch data[0] {
	case 'n':
		return Join("", kind, Raw(" = 'null'"))
	case 't':
		return Join("", kind, Raw(" = 'true'"))
	case 'f':
		return Join("", kind, Raw(" = 'false'"))
	case '"':
		return Join("", kind, Raw(" = 'text'"))
	default:
		return Join("", kind, Raw(" IN ('integer', 'real')"))
	}
}

func sqliteJSONLiteral(data []byte) Fragment {
	return call("json_extract", Bind(string(data)), Raw("'$'"))
}

func jsonNoDifference(a, b Fragment) Fragment {
	return Join("", Raw("NOT EXISTS "), Wrap(Join(" EXCEPT ", a, b)))
}
