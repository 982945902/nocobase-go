package templateprint

import (
	"encoding/json"
	"math"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
)

const propertySyntax = `[\p{L}_][\p{L}0-9_]*`
const formatterSyntax = `[a-zA-Z_]\w*`
const argumentSyntax = `(?:'[^']*'|[^'()])*`

var (
	inspectionMarker     = regexp.MustCompile(`\{\s*d\b[^{}]*\}?`)
	inspectionExpression = regexp.MustCompile(`^\{\s*(d(?:\.` + propertySyntax + `|\[(?:[ijk](?:\+1)?|[0-9]+)\])+)(?::` + formatterSyntax + `(?:\(` + argumentSyntax + `\))?)*\s*\}$`)
	renderMarker         = regexp.MustCompile(`\{\s*d\s*[.\[:(][^{}]*\}`)
	renderExpression     = regexp.MustCompile(`^\s*d((?:\.` + propertySyntax + `|\[(?:'[^']*'|[^'\]])*\])+)((?::` + formatterSyntax + `(?:\(` + argumentSyntax + `\))?)*)\s*$`)
	pathComponent        = regexp.MustCompile(`\.` + propertySyntax + `|\[(?:'[^']*'|[^'\]])*\]`)
	formatterCall        = regexp.MustCompile(`:(` + formatterSyntax + `)(?:\((` + argumentSyntax + `)\))?`)
	formatterName        = regexp.MustCompile(`^` + formatterSyntax + `$`)
	loopIndex            = regexp.MustCompile(`\[[ijk]\]`)
	nextIndex            = regexp.MustCompile(`\[([ijk])\+1\]`)
	iteratorSyntax       = regexp.MustCompile(`^([ijk])(\+1)?(?:\s*,\s*(.*))?$`)
	filterSyntax         = regexp.MustCompile(`^([\p{L}\d_.]+)\s*(>=|<=|!=|==|=|>|<)\s*(.+)$`)
)

type pathStep struct {
	key      string
	position int
	iterator byte
	next     bool
	filter   string
	indexed  bool
}

type call struct {
	name string
	args []string
}

func parseExpression(marker string) ([]pathStep, []call) {
	match := renderExpression.FindStringSubmatch(marker[1 : len(marker)-1])
	if match == nil {
		return nil, nil
	}
	var steps []pathStep
	for _, component := range pathComponent.FindAllString(match[1], -1) {
		if component[0] == '.' {
			steps = append(steps, pathStep{key: component[1:]})
			continue
		}
		index := strings.TrimSpace(component[1 : len(component)-1])
		if loop := iteratorSyntax.FindStringSubmatch(index); loop != nil {
			steps = append(steps, pathStep{indexed: true, iterator: loop[1][0], next: loop[2] != "", filter: loop[3]})
			continue
		}
		if position, err := strconv.Atoi(index); err == nil && position >= 0 {
			steps = append(steps, pathStep{indexed: true, position: position})
			continue
		}
		return nil, nil
	}
	var calls []call
	for _, formatter := range formatterCall.FindAllStringSubmatch(match[2], -1) {
		calls = append(calls, call{name: formatter[1], args: splitArguments(formatter[2])})
	}
	return steps, calls
}

func splitArguments(text string) []string {
	if text == "" {
		return nil
	}
	var result []string
	var quoted bool
	start := 0
	for index, ch := range text {
		switch {
		case ch == '\'':
			quoted = !quoted
		case ch == ',' && !quoted:
			result = append(result, unquoteArgument(text[start:index]))
			start = index + 1
		}
	}
	return append(result, unquoteArgument(text[start:]))
}

func unquoteArgument(argument string) string {
	argument = strings.TrimSpace(argument)
	if len(argument) >= 2 && argument[0] == '\'' && argument[len(argument)-1] == '\'' {
		return argument[1 : len(argument)-1]
	}
	return argument
}

func matchFilter(value any, expression string) bool {
	for _, predicate := range splitArguments(expression) {
		if !matchPredicate(value, predicate) {
			return false
		}
	}
	return true
}

func matchPredicate(value any, predicate string) bool {
	match := filterSyntax.FindStringSubmatch(strings.TrimSpace(predicate))
	if match == nil {
		return false
	}
	for _, key := range strings.Split(match[1], ".") {
		value = property(value, key)
	}
	argument := unquoteArgument(match[3])
	comparison := strings.Compare(stringValue(value), argument)
	left, leftErr := numericValue(value)
	right, rightErr := numericValue(argument)
	if leftErr == nil && rightErr == nil && (!isNull(value) || argument == "") {
		switch {
		case left < right:
			comparison = -1
		case left > right:
			comparison = 1
		default:
			comparison = 0
		}
	}
	switch match[2] {
	case "=", "==":
		return comparison == 0
	case "!=":
		return comparison != 0
	case ">":
		return comparison > 0
	case ">=":
		return comparison >= 0
	case "<":
		return comparison < 0
	default:
		return comparison <= 0
	}
}

// ExplicitNull distinguishes a present null from an absent path for callers
// whose formatter protocol represents those values separately.
type ExplicitNull struct{}

func (ExplicitNull) MarshalJSON() ([]byte, error) { return []byte("null"), nil }

func isNull(value any) bool {
	_, explicit := value.(ExplicitNull)
	return value == nil || explicit
}

func valueOf(value any) reflect.Value {
	if isNull(value) {
		return reflect.Value{}
	}
	v := reflect.ValueOf(value)
	for v.Kind() == reflect.Interface || v.Kind() == reflect.Pointer {
		v = v.Elem()
	}
	if (v.Kind() == reflect.Map || v.Kind() == reflect.Slice) && v.IsNil() {
		return reflect.Value{}
	}
	return v
}

func property(value any, key string) any {
	v := valueOf(value)
	switch v.Kind() {
	case reflect.Map:
		if v.Type().Key().Kind() == reflect.String {
			entry := v.MapIndex(reflect.ValueOf(key).Convert(v.Type().Key()))
			if entry.IsValid() {
				return entry.Interface()
			}
		}
	case reflect.Struct:
		t := v.Type()
		for i := range t.NumField() {
			f := t.Field(i)
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if f.IsExported() && (name == key || (name == "" && f.Name == key)) {
				return v.Field(i).Interface()
			}
		}
	case reflect.String:
		if key == "length" {
			return utf16Length(v.String())
		}
	case reflect.Slice, reflect.Array:
		if key == "length" {
			return v.Len()
		}
	}
	return nil
}

func array(value any) reflect.Value {
	v := valueOf(value)
	if v.Kind() == reflect.Array || v.Kind() == reflect.Slice {
		return v
	}
	return reflect.Value{}
}

func indexedValue(value any, step pathStep, index int) any {
	if a := array(value); a.IsValid() {
		if step.filter == "" {
			if index < a.Len() {
				return a.Index(index).Interface()
			}
		} else {
			for i := range a.Len() {
				value := a.Index(i).Interface()
				if matchFilter(value, step.filter) {
					if index == 0 {
						return value
					}
					index--
				}
			}
		}
	}
	return property(value, strconv.Itoa(index))
}

func stringValue(value any) string {
	if number, ok := value.(json.Number); ok {
		return string(number)
	}
	if condition, ok := value.(conditionalValue); ok {
		return stringValue(condition.value)
	}
	v := valueOf(value)
	switch v.Kind() {
	case reflect.Invalid:
		return ""
	case reflect.String:
		return v.String()
	case reflect.Bool:
		return strconv.FormatBool(v.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(v.Int(), 10)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return strconv.FormatUint(v.Uint(), 10)
	case reflect.Float32, reflect.Float64:
		switch f := v.Float(); {
		case math.IsInf(f, 1):
			return "Infinity"
		case math.IsInf(f, -1):
			return "-Infinity"
		case math.IsNaN(f):
			return "NaN"
		}
		data, _ := json.Marshal(v.Interface())
		return string(data)
	case reflect.Array, reflect.Slice:
		values := make([]string, v.Len())
		for i := range values {
			values[i] = stringValue(v.Index(i).Interface())
		}
		return strings.Join(values, ",")
	default:
		return "[object Object]"
	}
}

func utf16Length(text string) int {
	length := 0
	for _, ch := range text {
		length += utf16.RuneLen(ch)
	}
	return length
}

func trimSpace(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return unicode.IsSpace(r) || r == '\uFEFF' })
}
