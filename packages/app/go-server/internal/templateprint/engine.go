package templateprint

import (
	"crypto/md5"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/shopspring/decimal"
	"golang.org/x/text/cases"
	"golang.org/x/text/currency"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
	"golang.org/x/text/number"
	"golang.org/x/text/unicode/norm"
)

var engineNames = func() map[string]bool {
	names := strings.Fields(`arrayJoin arrayMap count _isConditionalBlockEndMarker _isConditionalBlockBeginMarker
	ifContain ifEmpty ifEqual ifEM ifNEM ifEQ ifNE ifGT ifGTE ifLT ifLTE ifIN ifNIN
	hideBegin hideEnd showBegin showEnd show elseShow and or len formatD convDate addD subD
	startOfD endOfD formatN formatC convCurr round add sub mul div int toEN toFixed toFR
	lowerCase upperCase ucFirst ucWords convEnum convCRLF unaccent print substr slice padl padr md5 prepend`)
	reserved := make(map[string]bool, len(names))
	for _, name := range names {
		reserved[name] = true
	}
	return reserved
}()

func Reserved(name string) bool { return engineNames[name] }

func engineFormatters(timezone string) map[string]Formatter {
	formatters := map[string]Formatter{
		"lowerCase": textFormatter(func(text string, _ ...string) string { return cases.Lower(language.Und).String(text) }),
		"upperCase": textFormatter(func(text string, _ ...string) string { return cases.Upper(language.Und).String(text) }),
		"ucFirst": textFormatter(func(text string, _ ...string) string {
			_, width := utf8.DecodeRuneInString(text)
			return cases.Upper(language.Und).String(text[:width]) + text[width:]
		}),
		"ucWords": textFormatter(func(text string, _ ...string) string {
			start := true
			var output strings.Builder
			upper := cases.Upper(language.Und)
			for _, ch := range text {
				if start {
					output.WriteString(upper.String(string(ch)))
				} else {
					output.WriteRune(ch)
				}
				start = unicode.IsSpace(ch)
			}
			return output.String()
		}),
		"unaccent": textFormatter(func(text string, _ ...string) string {
			return strings.Map(func(ch rune) rune {
				if unicode.Is(unicode.Mn, ch) {
					return -1
				}
				return ch
			}, norm.NFD.String(text))
		}),
		"print": func(_ any, args ...string) (any, error) { return arg(args, 0, ""), nil },
		"prepend": func(value any, args ...string) (any, error) {
			return arg(args, 0, "undefined") + engineString(value), nil
		},
		"substr":   textFormatter(sliceText),
		"slice":    textFormatter(sliceText),
		"padl":     textFormatter(func(text string, args ...string) string { return padding(text, args) + text }),
		"padr":     textFormatter(func(text string, args ...string) string { return text + padding(text, args) }),
		"convEnum": func(value any, _ ...string) (any, error) { return value, nil },
		"convCRLF": textFormatter(func(text string, _ ...string) string { return strings.ReplaceAll(text, "\r\n", "\n") }),
		"md5": func(value any, _ ...string) (any, error) {
			return fmt.Sprintf("%x", md5.Sum([]byte(engineString(value)))), nil
		},
		"arrayJoin": formatArrayJoin,
		"arrayMap":  formatArrayMap,
		"convCurr":  convertCurrency,
		"count":     func(_ any, args ...string) (any, error) { return arg(args, 0, "1"), nil },
		"len":       formatLength,
		"toEN": func(value any, _ ...string) (any, error) {
			return strings.Replace(engineString(value), ",", ".", 1), nil
		},
		"toFR": func(value any, _ ...string) (any, error) {
			return strings.Replace(engineString(value), ".", ",", 1), nil
		},
	}
	for _, name := range []string{"formatN", "formatC", "round", "add", "sub", "mul", "div", "int", "toFixed"} {
		formatters[name] = engineNumber(name)
	}
	for _, name := range []string{"formatD", "convDate", "addD", "subD", "startOfD", "endOfD"} {
		formatters[name] = engineDate(name, timezone)
	}
	return formatters
}

func engineString(value any) string {
	if isNull(value) {
		return "null"
	}
	return stringValue(value)
}

func textFormatter(fn func(string, ...string) string) Formatter {
	return func(value any, args ...string) (any, error) {
		v := valueOf(value)
		if v.Kind() != reflect.String {
			return value, nil
		}
		return fn(v.String(), args...), nil
	}
}

func sliceText(text string, args ...string) string {
	chars := utf16.Encode([]rune(text))
	index := func(input string) int {
		value, _ := strconv.Atoi(input)
		if value < 0 {
			value += len(chars)
		}
		return min(max(value, 0), len(chars))
	}
	start := index(arg(args, 0, "0"))
	end := index(arg(args, 1, strconv.Itoa(len(chars))))
	return string(utf16.Decode(chars[start:max(start, end)]))
}

func padding(text string, args []string) string {
	width, _ := strconv.Atoi(arg(args, 0, "0"))
	size := width - utf16Length(text)
	pad := utf16.Encode([]rune(arg(args, 1, " ")))
	if size <= 0 || len(pad) == 0 {
		return ""
	}
	result := make([]uint16, size)
	for i := range result {
		result[i] = pad[i%len(pad)]
	}
	return string(utf16.Decode(result))
}

func formatArrayJoin(value any, args ...string) (any, error) {
	rows := array(value)
	if !rows.IsValid() {
		return value, nil
	}
	separator := strings.NewReplacer(`\r`, "\r", `\n`, "\n").Replace(arg(args, 0, ", "))
	var text strings.Builder
	for i := range rows.Len() {
		if i > 0 {
			text.WriteString(separator)
		}
		text.WriteString(stringValue(rows.Index(i).Interface()))
	}
	return text.String(), nil
}

func formatArrayMap(value any, args ...string) (any, error) {
	rows := array(value)
	if !rows.IsValid() {
		return value, nil
	}
	var text strings.Builder
	for i := range rows.Len() {
		if i > 0 {
			text.WriteString(arg(args, 0, ", "))
		}
		item := rows.Index(i).Interface()
		var attributes []string
		if len(args) > 2 {
			for _, name := range args[2:] {
				attributes = append(attributes, stringValue(property(item, name)))
			}
		} else {
			v := valueOf(item)
			switch v.Kind() {
			case reflect.Map:
				keys := v.MapKeys()
				sort.Slice(keys, func(i, j int) bool { return keys[i].String() < keys[j].String() })
				for _, key := range keys {
					val := v.MapIndex(key).Interface()
					if isScalar(val) {
						attributes = append(attributes, stringValue(val))
					}
				}
			case reflect.Struct:
				for i := range v.NumField() {
					if v.Field(i).CanInterface() && isScalar(v.Field(i).Interface()) {
						attributes = append(attributes, stringValue(v.Field(i).Interface()))
					}
				}
			default:
				attributes = []string{stringValue(item)}
			}
		}
		text.WriteString(strings.Join(attributes, arg(args, 1, ":")))
	}
	return text.String(), nil
}

func isScalar(value any) bool {
	switch valueOf(value).Kind() {
	case reflect.Array, reflect.Map, reflect.Slice, reflect.Struct:
		return false
	default:
		return true
	}
}

func formatLength(value any, _ ...string) (any, error) {
	v := valueOf(value)
	switch v.Kind() {
	case reflect.String:
		return utf16Length(v.String()), nil
	case reflect.Array, reflect.Slice:
		return v.Len(), nil
	default:
		return 0, nil
	}
}

// These are the fixed default rates used by the reference renderer.
var exchangeRates = map[string]float64{
	"USD": 1.1403, "JPY": 123.20, "BGN": 1.9558, "CZK": 25.653, "DKK": 7.4679,
	"GBP": 0.854701, "HUF": 321.45, "PLN": 4.2957, "RON": 4.6656, "SEK": 10.2460,
	"CHF": 1.1256, "ISK": 134.00, "NOK": 9.8648, "HRK": 7.4335, "RUB": 77.6790,
	"TRY": 6.1707, "AUD": 1.6189, "BRL": 4.2889, "CAD": 1.5328, "CNY": 7.8280,
	"HKD": 8.9325, "IDR": 16241.35, "ILS": 4.2320, "INR": 79.4315, "KRW": 1279.13,
	"MXN": 22.3080, "MYR": 4.7106, "NZD": 1.7045, "PHP": 59.809, "SGD": 1.5525,
	"THB": 36.587, "ZAR": 16.1175,
}

func convertCurrency(value any, args ...string) (any, error) {
	amount, err := numericValue(value)
	if err != nil {
		return "NaN", nil
	}
	rate := func(code string) float64 {
		if rate, ok := exchangeRates[code]; ok {
			return rate
		}
		return 1
	}
	return amount / rate(arg(args, 1, "EUR")) * rate(arg(args, 0, "EUR")), nil
}

var floatPrefix = regexp.MustCompile(`^[+-]?(?:[0-9]+\.?[0-9]*|\.[0-9]+)(?:[eE][+-]?[0-9]+)?`)
var integerPrefix = regexp.MustCompile(`^[+-]?[0-9]+`)

func parseNumberPrefix(value any, pattern *regexp.Regexp) (float64, error) {
	return strconv.ParseFloat(pattern.FindString(trimSpace(stringValue(value))), 64)
}

func legacyCurrencyInfo(code, format string, n float64, printer *message.Printer) (int, string, error) {
	unit, err := currency.ParseISO(code)
	if err != nil {
		return 0, "", err
	}
	digits, _ := currency.Standard.Rounding(unit)
	symbol := printer.Sprint(currency.Symbol(unit))
	if format == "M" || format == "LL" {
		names := map[string]string{"EUR": "euro", "USD": "dollar", "GBP": "pound", "JPY": "yen", "CNY": "yuan"}
		if name, ok := names[code]; ok {
			symbol = name
			if n != 1 {
				symbol += "s"
			}
		}
	}
	return digits, symbol, nil
}

func engineNumber(name string) Formatter {
	return func(value any, args ...string) (any, error) {
		n, err := numericValue(value)
		parameter := arg(args, 0, "")
		p, parameterErr := strconv.ParseFloat(parameter, 64)
		switch name {
		case "add", "sub", "mul", "div":
			p, parameterErr = parseNumberPrefix(parameter, floatPrefix)
			if isNull(value) || (name == "div" && parameterErr == nil && p == 0) {
				return value, nil
			}
			n, err = parseNumberPrefix(value, floatPrefix)
			if err != nil || parameterErr != nil {
				return "NaN", nil
			}
			switch name {
			case "add":
				return n + p, nil
			case "sub":
				return n - p, nil
			case "mul":
				return n * p, nil
			default:
				return n / p, nil
			}
		case "formatN", "formatC":
			if isNull(value) {
				return "", nil
			}
			printer := message.NewPrinter(language.AmericanEnglish)
			digits := 3
			suffix := ""
			if name == "formatC" {
				var symbol string
				var currencyErr error
				digits, symbol, currencyErr = legacyCurrencyInfo(arg(args, 1, "EUR"), parameter, n, printer)
				if currencyErr != nil {
					return nil, currencyErr
				}
				if parameter == "M" {
					return symbol, nil
				}
				suffix = " " + symbol
			}
			if parameterErr == nil && p >= 0 && p <= 100 {
				digits = int(p)
			}
			if err != nil {
				return "NaN" + suffix, nil
			}
			rounded, _ := decimal.NewFromFloat(n).Round(int32(digits)).Float64()
			return printer.Sprint(number.Decimal(rounded, number.MinFractionDigits(digits), number.MaxFractionDigits(digits))) + suffix, nil
		case "round":
			if err != nil || parameterErr != nil || p < -308 || p > 308 {
				return "NaN", nil
			}
			result, _ := decimal.NewFromFloat(n).Round(int32(p)).Float64()
			return result, nil
		case "int":
			if n, err := parseNumberPrefix(value, integerPrefix); err == nil {
				return n, nil
			}
			return "NaN", nil
		case "toFixed":
			n, err := parseNumberPrefix(value, floatPrefix)
			if err != nil {
				return "NaN", nil
			}
			if p < 0 || p > 100 {
				return nil, fmt.Errorf("precision out of range")
			}
			return strconv.FormatFloat(n, 'f', int(p), 64), nil
		}
		return value, nil
	}
}

func engineDate(name, timezone string) Formatter {
	return optional(func(value any, args ...string) (any, error) {
		patternIn := arg(args, 1, "")
		if name == "convDate" {
			patternIn = arg(args, 0, "")
		}
		if name == "addD" || name == "subD" {
			patternIn = arg(args, 2, "")
		}
		date, err := parseDate(value)
		if patternIn != "" {
			date, err = time.Parse(datePattern.Replace(patternIn), stringValue(value))
		}
		if err != nil {
			if name == "formatD" || name == "convDate" {
				return "Invalid Date", nil
			}
			return "NaN", nil
		}
		location, err := time.LoadLocation(timezone)
		if err != nil {
			return nil, err
		}
		date = date.In(location)
		switch name {
		case "formatD":
			return formatDate(date, arg(args, 0, "YYYY-MM-DDTHH:mm:ssZ")), nil
		case "convDate":
			return formatDate(date, arg(args, 1, "YYYY-MM-DDTHH:mm:ssZ")), nil
		case "addD", "subD":
			quantity, _ := strconv.Atoi(arg(args, 0, "0"))
			if name == "subD" {
				quantity = -quantity
			}
			return shiftDate(date, quantity, arg(args, 1, "millisecond")).UnixMilli(), nil
		default:
			unit := arg(args, 0, "millisecond")
			start := startDate(date, unit)
			if name == "endOfD" {
				start = shiftDate(start, 1, unit).Add(-time.Millisecond)
			}
			return start.UnixMilli(), nil
		}
	})
}

func shiftDate(date time.Time, quantity int, unit string) time.Time {
	switch strings.TrimSuffix(unit, "s") {
	case "year", "y":
		return date.AddDate(quantity, 0, 0)
	case "month", "M":
		return date.AddDate(0, quantity, 0)
	case "week", "w":
		return date.AddDate(0, 0, 7*quantity)
	case "day", "d":
		return date.AddDate(0, 0, quantity)
	case "hour", "h":
		return date.Add(time.Duration(quantity) * time.Hour)
	case "minute", "m":
		return date.Add(time.Duration(quantity) * time.Minute)
	case "second":
		return date.Add(time.Duration(quantity) * time.Second)
	default:
		return date.Add(time.Duration(quantity) * time.Millisecond)
	}
}

func startDate(date time.Time, unit string) time.Time {
	local := date.Location()
	switch strings.TrimSuffix(unit, "s") {
	case "year", "y":
		return time.Date(date.Year(), 1, 1, 0, 0, 0, 0, local)
	case "month", "M":
		return time.Date(date.Year(), date.Month(), 1, 0, 0, 0, 0, local)
	case "week", "w":
		return time.Date(date.Year(), date.Month(), date.Day()-int(date.Weekday()), 0, 0, 0, 0, local)
	case "day", "d":
		return time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, local)
	case "hour", "h":
		return time.Date(date.Year(), date.Month(), date.Day(), date.Hour(), 0, 0, 0, local)
	case "minute", "m":
		return date.Truncate(time.Minute)
	case "second":
		return date.Truncate(time.Second)
	default:
		return date.Truncate(time.Millisecond)
	}
}

var conditionalNames = []string{"ifContain", "ifEmpty", "ifEqual", "ifEM", "ifNEM", "ifEQ", "ifNE", "ifGT", "ifGTE", "ifLT", "ifLTE", "ifIN", "ifNIN", "show", "elseShow", "and", "or"}

type conditionalValue struct {
	value                     any
	active, passed, and, stop bool
}

func (c conditionalValue) visible() bool {
	if c.active {
		return c.passed
	}
	return truthy(c.value)
}

func applyCondition(name string, condition conditionalValue, args []string) conditionalValue {
	value := condition.value
	argument := arg(args, 0, "")
	switch name {
	case "and", "or":
		condition.and = name == "and"
		if len(args) != 0 {
			condition.value = argument
		}
	case "show", "elseShow":
		if condition.visible() == (name == "show") {
			condition.value, condition.stop = argument, true
		}
	case "ifEmpty", "ifEqual", "ifContain":
		if name == "ifEmpty" && emptyValue(value) {
			condition.value, condition.stop = argument, arg(args, 1, "") != "true"
		} else if name == "ifEqual" && engineString(value) == argument || name == "ifContain" && containsValue(value, argument) {
			condition.value, condition.stop = arg(args, 1, ""), arg(args, 2, "") != "true"
		}
	default:
		matches := compareCondition(name, value, argument)
		if condition.and {
			condition.passed = condition.passed && matches
		} else {
			condition.passed = condition.passed || matches
		}
		condition.active = true
	}
	return condition
}

func compareCondition(name string, value any, argument string) bool {
	switch name {
	case "ifEM":
		return emptyValue(value)
	case "ifNEM":
		return !emptyValue(value)
	case "ifEQ":
		return engineString(value) == argument
	case "ifNE":
		return engineString(value) != argument
	case "ifIN":
		return containsValue(value, argument)
	case "ifNIN":
		return !containsValue(value, argument)
	}
	left, err := numericValue(value)
	right, other := numericValue(argument)
	if err != nil || other != nil {
		return false
	}
	switch name {
	case "ifGT":
		return left > right
	case "ifGTE":
		return left >= right
	case "ifLT":
		return left < right
	default:
		return left <= right
	}
}

func emptyValue(value any) bool {
	v := valueOf(value)
	switch v.Kind() {
	case reflect.Invalid:
		return true
	case reflect.String, reflect.Array, reflect.Slice, reflect.Map:
		return v.Len() == 0
	case reflect.Struct:
		return v.NumField() == 0
	case reflect.Float32, reflect.Float64:
		return math.IsNaN(v.Float())
	default:
		return false
	}
}

func containsValue(value any, argument string) bool {
	if rows := array(value); rows.IsValid() {
		for i := range rows.Len() {
			if stringValue(rows.Index(i).Interface()) == argument {
				return true
			}
		}
		return false
	}
	v := valueOf(value)
	return v.Kind() == reflect.String && strings.Contains(v.String(), argument)
}
