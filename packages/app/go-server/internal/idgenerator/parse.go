package idgenerator

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
)

var (
	errInvalidID = errors.New("Snowflake ID must be a non-negative JavaScript safe integer.")
	decimalID    = regexp.MustCompile(`^[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?$`)
)

// Parts describes how an ID decomposes using the generator's configured epoch.
type Parts struct {
	ID        int64
	Timestamp float64 // Unix seconds, using the same numeric range as the epoch.
	WorkerID  int64
	Sequence  int64
}

// Parse decodes a generated integer or its string representation.
func (g *Generator) Parse(id any) (Parts, error) {
	number, ok := numericValue(id)
	if text, isString := id.(string); isString {
		number, ok = parseNumber(text)
	}
	if !ok || number < 0 || !safeInteger(number) {
		return Parts{}, errInvalidID
	}

	integer := int64(number)
	return Parts{
		ID:        integer,
		Timestamp: float64(integer/idsPerSecond) + g.epoch,
		WorkerID:  integer / sequenceCount % (maxWorkerID + 1),
		Sequence:  integer % sequenceCount,
	}, nil
}

func parseNumber(text string) (float64, bool) {
	// Match String.prototype.trim, including the byte order mark.
	text = strings.Trim(text, "\t\n\v\f\r \u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000\ufeff")
	if len(text) >= 2 && text[0] == '0' {
		var base int
		switch text[1] {
		case 'b', 'B':
			base = 2
		case 'o', 'O':
			base = 8
		case 'x', 'X':
			base = 16
		}
		if base != 0 {
			number, err := strconv.ParseUint(text[2:], base, 64)
			return float64(number), err == nil
		}
	}
	if !decimalID.MatchString(text) {
		return 0, false
	}
	number, err := strconv.ParseFloat(text, 64)
	return number, err == nil
}
