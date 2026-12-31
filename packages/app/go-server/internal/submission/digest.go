package submission

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"
)

// Digest hashes a Go value using the canonical JSON of the TypeScript receipt
// writer. Normalize the Go wire representation before applying JavaScript's
// object ordering, string escapes, and Number formatting.
func Digest(value any) (string, error) {
	wire, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	decoder := json.NewDecoder(bytes.NewReader(wire))
	decoder.UseNumber()
	canonical := readValue(decoder, wire)
	sum := sha256.Sum256(appendValue(make([]byte, 0, len(wire)), canonical))
	return hex.EncodeToString(sum[:]), nil
}

type objectField struct {
	key   []uint16
	index uint64
	value any
}

type object map[string]objectField

type quotedString string

// json.Marshal has already validated the token stream. Read the quoted source
// alongside decoded tokens because Go's decoder replaces lone surrogates.
func readValue(decoder *json.Decoder, wire []byte) any {
	start := decoder.InputOffset()
	token, _ := decoder.Token()
	switch token := token.(type) {
	case string:
		source := wire[start:decoder.InputOffset()]
		units := stringUnits(source[bytes.IndexByte(source, '"')+1 : len(source)-1])
		return quotedString(appendString(nil, units))
	case json.Delim:
		if token == '[' {
			var items []any
			for decoder.More() {
				items = append(items, readValue(decoder, wire))
			}
			decoder.Token()
			return items
		}
		fields := make(object)
		for decoder.More() {
			start := decoder.InputOffset()
			decoder.Token()
			source := wire[start:decoder.InputOffset()]
			key := stringUnits(source[bytes.IndexByte(source, '"')+1 : len(source)-1])
			quoted := string(appendString(nil, key))
			fields[quoted] = objectField{key: key, index: propertyIndex(quoted), value: readValue(decoder, wire)}
		}
		decoder.Token()
		return fields
	default:
		return token
	}
}

func stringUnits(source []byte) []uint16 {
	units := make([]uint16, 0, len(source))
	for len(source) != 0 {
		if source[0] == '\\' {
			source = source[1:]
			var unit uint16
			switch source[0] {
			case 'u':
				code, _ := strconv.ParseUint(string(source[1:5]), 16, 16)
				unit = uint16(code)
				source = source[4:]
			case 'b':
				unit = '\b'
			case 'f':
				unit = '\f'
			case 'n':
				unit = '\n'
			case 'r':
				unit = '\r'
			case 't':
				unit = '\t'
			default:
				unit = uint16(source[0])
			}
			units = append(units, unit)
			source = source[1:]
			continue
		}
		char, width := utf8.DecodeRune(source)
		if char <= 0xffff {
			units = append(units, uint16(char))
		} else {
			high, low := utf16.EncodeRune(char)
			units = append(units, uint16(high), uint16(low))
		}
		source = source[width:]
	}
	return units
}

func appendString(out []byte, units []uint16) []byte {
	const hexDigits = "0123456789abcdef"
	out = append(out, '"')
	for i := 0; i < len(units); i++ {
		unit := units[i]
		switch unit {
		case '"', '\\':
			out = append(out, '\\', byte(unit))
		case '\b':
			out = append(out, '\\', 'b')
		case '\t':
			out = append(out, '\\', 't')
		case '\n':
			out = append(out, '\\', 'n')
		case '\f':
			out = append(out, '\\', 'f')
		case '\r':
			out = append(out, '\\', 'r')
		default:
			if unit >= 0xd800 && unit <= 0xdbff && i+1 < len(units) && units[i+1] >= 0xdc00 && units[i+1] <= 0xdfff {
				out = utf8.AppendRune(out, utf16.DecodeRune(rune(unit), rune(units[i+1])))
				i++
			} else if unit < 0x20 || (unit >= 0xd800 && unit <= 0xdfff) {
				out = append(out, '\\', 'u', hexDigits[unit>>12], hexDigits[unit>>8&15], hexDigits[unit>>4&15], hexDigits[unit&15])
			} else {
				out = utf8.AppendRune(out, rune(unit))
			}
		}
	}
	return append(out, '"')
}

// JavaScript enumerates canonical array indices before other object keys.
func propertyIndex(quoted string) uint64 {
	key := quoted[1 : len(quoted)-1]
	if len(key) == 0 || len(key) > 10 || (len(key) > 1 && key[0] == '0') {
		return math.MaxUint32
	}
	var index uint64
	for i := range len(key) {
		digit := key[i] - '0'
		if digit > 9 {
			return math.MaxUint32
		}
		index = 10*index + uint64(digit)
	}
	return min(index, math.MaxUint32)
}

func appendValue(out []byte, value any) []byte {
	switch value := value.(type) {
	case object:
		keys := make([]string, 0, len(value))
		for key := range value {
			keys = append(keys, key)
		}
		slices.SortFunc(keys, func(a, b string) int {
			left, right := value[a], value[b]
			if left.index < right.index {
				return -1
			}
			if left.index > right.index {
				return 1
			}
			return slices.Compare(left.key, right.key)
		})
		out = append(out, '{')
		for i, key := range keys {
			if i != 0 {
				out = append(out, ',')
			}
			out = append(out, key...)
			out = appendValue(append(out, ':'), value[key].value)
		}
		return append(out, '}')
	case []any:
		out = append(out, '[')
		for i, item := range value {
			if i != 0 {
				out = append(out, ',')
			}
			out = appendValue(out, item)
		}
		return append(out, ']')
	case quotedString:
		return append(out, value...)
	case json.Number:
		number, _ := value.Float64()
		if math.IsInf(number, 0) {
			return append(out, "null"...)
		}
		if number == 0 {
			return append(out, '0')
		}
		if absolute := math.Abs(number); absolute >= 1e-6 && absolute < 1e21 {
			return strconv.AppendFloat(out, number, 'f', -1, 64)
		}
		out = strconv.AppendFloat(out, number, 'e', -1, 64)
		if end := len(out); out[end-4] == 'e' && out[end-2] == '0' {
			out[end-2] = out[end-1]
			out = out[:end-1]
		}
		return out
	case bool:
		return strconv.AppendBool(out, value)
	default:
		return append(out, "null"...)
	}
}
