package templateprint

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"
	"unicode"
	"unicode/utf8"

	"github.com/shopspring/decimal"
	"golang.org/x/text/currency"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
	"golang.org/x/text/number"
)

func createFormatters(options RenderOptions) (map[string]Formatter, error) {
	timezone := options.Timezone
	if timezone == "" {
		timezone = "UTC"
	}
	formatters := engineFormatters(timezone)
	formatters["currency"] = optional(formatCurrency)
	formatters["rmbUpper"] = optional(formatRMB)
	formatters["date"] = optional(dateFormatter(timezone))
	for name, formatter := range options.Formatters {
		if !formatterName.MatchString(name) {
			return nil, fmt.Errorf("Invalid formatter name: %s", name)
		}
		if engineNames[name] {
			return nil, fmt.Errorf("Reserved formatter name: %s", name)
		}
		if formatter == nil {
			return nil, fmt.Errorf("Missing formatter: %s", name)
		}
		formatters[name] = checkedFormatter(name, formatter)
	}
	return formatters, nil
}

func checkedFormatter(name string, formatter Formatter) Formatter {
	return func(value any, args ...string) (any, error) {
		result, err := formatter(value, args...)
		if err != nil {
			return nil, err
		}
		// The callback must return a scalar, including named Go string and number types.
		switch reflect.ValueOf(result).Kind() {
		case reflect.String, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Float32, reflect.Float64:
			return result, nil
		default:
			return nil, fmt.Errorf("Expected text or a number from formatter: %s", name)
		}
	}
}

func arg(args []string, index int, fallback string) string {
	if index < len(args) {
		return args[index]
	}
	return fallback
}

func optional(formatter Formatter) Formatter {
	return func(value any, args ...string) (any, error) {
		v := valueOf(value)
		if !v.IsValid() || (v.Kind() == reflect.String && v.Len() == 0) {
			return "", nil
		}
		return formatter(value, args...)
	}
}

func numericValue(value any) (float64, error) {
	v := valueOf(value)
	var converted float64
	var err error
	switch v.Kind() {
	case reflect.Invalid:
	case reflect.Bool:
		if v.Bool() {
			converted = 1
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		converted = float64(v.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		converted = float64(v.Uint())
	case reflect.Float32, reflect.Float64:
		converted = v.Float()
	default:
		text := trimSpace(stringValue(value))
		if text != "" {
			if len(text) > 2 && text[0] == '0' && strings.ContainsRune("xXbBoO", rune(text[1])) {
				var integer uint64
				integer, err = strconv.ParseUint(text, 0, 64)
				converted = float64(integer)
			} else {
				converted, err = strconv.ParseFloat(text, 64)
			}
		}
	}
	if err != nil || math.IsNaN(converted) || math.IsInf(converted, 0) {
		return 0, errors.New("Expected a monetary amount")
	}
	return converted, nil
}

func FormatNumber(value float64, code, locale string) (any, error) {
	if code == "" {
		return decimal.NewFromFloat(value).StringFixed(2), nil
	}
	return formatCurrency(value, code, locale)
}

func formatCurrency(value any, args ...string) (any, error) {
	amount, err := numericValue(value)
	if err != nil {
		return nil, err
	}
	code := strings.ToUpper(arg(args, 0, "CNY"))
	tag, err := language.Parse(arg(args, 1, "zh-CN"))
	if err != nil && !errors.As(err, new(language.ValueError)) {
		return nil, err
	}
	unit, isoErr := currency.ParseISO(code)
	if isoErr != nil && !currencyCodeSyntax.MatchString(code) {
		return nil, isoErr
	}
	printer := message.NewPrinter(tag)
	scale, symbol := 2, code
	if isoErr == nil {
		scale, _ = currency.Standard.Rounding(unit)
		symbol = printer.Sprint(currency.Symbol(unit))
	}
	base, _ := tag.Base()
	region, _ := tag.Region()
	lang, country := base.String(), region.String()
	if lang == "zh" && (country == "CN" || country == "SG") {
		switch code {
		case "CNY":
			symbol = "¥"
		case "JPY":
			symbol = "JP¥"
		}
	}
	rounded, _ := decimal.NewFromFloat(math.Abs(amount)).Round(int32(scale)).Float64()
	digits := []number.Option{number.MinFractionDigits(scale), number.MaxFractionDigits(scale)}
	if rounded < 10000 && (lang == "es" && country == "ES" || lang == "pt" && country == "PT" || lang == "it" && country == "CH") {
		digits = append(digits, number.NoSeparator())
	}
	amountText := printer.Sprint(number.Decimal(rounded, digits...))
	const space = "\u00a0"
	switch lang {
	case "bg", "cs", "da", "el", "et", "fi", "fr", "hr", "hu", "lt", "lv", "nb", "pl", "ro", "ru", "sk", "sv", "uk":
		return signed(amount, amountText+space+symbol), nil
	case "de", "it":
		if country == "CH" {
			return signed(amount, symbol+space+amountText), nil
		}
		return signed(amount, amountText+space+symbol), nil
	case "es", "pt":
		if country == "ES" || country == "PT" {
			return signed(amount, amountText+space+symbol), nil
		}
	case "ar":
		if math.Signbit(amount) {
			return "\u061c-\u200f" + amountText + space + symbol, nil
		}
		return "\u200f" + amountText + space + symbol, nil
	case "nl":
		return symbol + space + signed(amount, amountText), nil
	}
	last, _ := utf8.DecodeLastRuneInString(symbol)
	if unicode.IsLetter(last) || lang == "pt" {
		return signed(amount, symbol+space+amountText), nil
	}
	return signed(amount, symbol+amountText), nil
}

var currencyCodeSyntax = regexp.MustCompile(`^[A-Z]{3}$`)

func signed(amount float64, text string) string {
	if math.Signbit(amount) {
		return "-" + text
	}
	return text
}

var rmbDigits = []rune("零壹贰叁肆伍陆柒捌玖")
var rmbPlaces = []string{"", "拾", "佰", "仟"}
var rmbGroups = []string{"", "万", "亿", "兆"}

func formatRMB(value any, _ ...string) (any, error) {
	amount, err := numericValue(value)
	if err != nil {
		return nil, err
	}
	integer, fraction, _ := strings.Cut(decimal.NewFromFloat(math.Abs(amount)).StringFixed(2), ".")
	if len(integer) > 16 {
		return nil, errors.New("RMB amount exceeds 16 integer digits")
	}
	var text strings.Builder
	if amount < 0 && (integer != "0" || fraction != "00") {
		text.WriteString("负")
	}
	pendingZero, wroteDigit, group := false, false, false
	for i, character := range integer {
		power := len(integer) - i - 1
		if digit := character - '0'; digit != 0 {
			if pendingZero {
				text.WriteRune(rmbDigits[0])
			}
			text.WriteRune(rmbDigits[digit])
			text.WriteString(rmbPlaces[power%4])
			pendingZero, wroteDigit, group = false, true, true
		} else if wroteDigit {
			pendingZero = true
		}
		if power%4 == 0 && group {
			text.WriteString(rmbGroups[power/4])
			group = false
		}
	}
	if !wroteDigit {
		text.WriteRune(rmbDigits[0])
	}
	text.WriteString("元")
	if jiao := fraction[0] - '0'; jiao != 0 {
		text.WriteRune(rmbDigits[jiao])
		text.WriteString("角")
	}
	if fen := fraction[1] - '0'; fen != 0 {
		if fraction[0] == '0' && integer != "0" {
			text.WriteRune(rmbDigits[0])
		}
		text.WriteRune(rmbDigits[fen])
		text.WriteString("分")
	} else {
		text.WriteString("整")
	}
	return text.String(), nil
}

var datePattern = strings.NewReplacer("YYYY", "2006", "MM", "01", "DD", "02", "HH", "15", "mm", "04", "ss", "05")

func dateFormatter(timezone string) Formatter {
	var location *time.Location
	return func(value any, args ...string) (any, error) {
		if location == nil {
			var err error
			location, err = time.LoadLocation(timezone)
			if err != nil {
				return nil, err
			}
		}
		date, err := parseDate(value)
		if err != nil {
			return nil, err
		}
		return formatDate(date.In(location), arg(args, 0, "YYYY-MM-DD")), nil
	}
}

var dateToken = regexp.MustCompile(`YYYY|MM|DD|HH|mm|ss`)

func formatDate(date time.Time, pattern string) string {
	return dateToken.ReplaceAllStringFunc(pattern, func(token string) string {
		return date.Format(datePattern.Replace(token))
	})
}

func parseDate(value any) (time.Time, error) {
	if date, ok := value.(time.Time); ok {
		return date, nil
	}
	if number, ok := value.(json.Number); ok {
		milliseconds, err := number.Float64()
		if err != nil {
			return time.Time{}, errors.New("Invalid time value")
		}
		value = milliseconds
	}
	switch representation := valueOf(value); representation.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		milliseconds, err := numericValue(value)
		if err == nil && math.Abs(milliseconds) <= 8.64e15 {
			return time.UnixMilli(int64(milliseconds)), nil
		}
	case reflect.String:
		text := trimSpace(stringValue(value))
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02T15:04", "2006-01-02 15:04:05.999999999", "2006-01-02", "2006-01", "2006", "2006/01/02", time.RFC1123, time.RFC1123Z} {
			if date, err := time.Parse(layout, text); err == nil {
				return date, nil
			}
		}
	}
	return time.Time{}, errors.New("Invalid time value")
}
