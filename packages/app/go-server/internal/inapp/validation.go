package inapp

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Target is either an application route or an external HTTP(S) URL.
type Target struct {
	Type string `json:"type"`
	Path string `json:"path,omitempty"`
	URL  string `json:"url,omitempty"`
}

func normalizeTarget(target *Target) (*Target, error) {
	if target == nil {
		return nil, nil
	}
	switch target.Type {
	case "route":
		if strings.HasPrefix(target.Path, "/") && !strings.HasPrefix(target.Path, "//") && !unsafeTargetCharacters(target.Path) {
			return &Target{Type: "route", Path: target.Path}, nil
		}
	case "url":
		lower := strings.ToLower(target.URL)
		if (strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://")) && !unsafeTargetCharacters(target.URL) {
			parsed, err := url.Parse(target.URL)
			if err == nil && parsed.Hostname() != "" && (parsed.User == nil || parsed.User.String() == "" || parsed.User.String() == ":") {
				port := parsed.Port()
				if port == "" {
					return &Target{Type: "url", URL: target.URL}, nil
				}
				if _, err := strconv.ParseUint(port, 10, 16); err == nil {
					return &Target{Type: "url", URL: target.URL}, nil
				}
			}
		}
	}
	return nil, errors.New("Invalid notification target: use an internal route path or a complete HTTP(S) URL.")
}

func unsafeTargetCharacters(value string) bool {
	return strings.IndexFunc(value, func(ch rune) bool { return ch <= 32 || ch == 127 || ch == '\\' }) >= 0
}

func validateDelivery(input Delivery) error {
	if input.UserID == "" || strings.TrimSpace(input.UserID) != input.UserID {
		return errors.New("In-app to must contain application user IDs.")
	}
	if input.Title == nil || strings.TrimSpace(*input.Title) == "" || strings.TrimSpace(input.Body) == "" {
		return errors.New("In-app title and body are required.")
	}
	for _, field := range []struct {
		name, value string
		max         int
	}{
		{"kind", input.Kind, 200}, {"category", input.Category, 100},
		{"source type", input.SourceType, 100}, {"source id", input.SourceID, 191},
	} {
		if field.value != "" && (strings.TrimSpace(field.value) == "" || utf16Length(field.value) > field.max) {
			return fmt.Errorf("In-app %s must be a non-empty string.", field.name)
		}
	}
	if input.SourceID != "" && input.SourceType == "" {
		return errors.New("In-app source must have a type.")
	}
	return nil
}

var decimalNumber = regexp.MustCompile(`^[+-]?(?:\d+\.?\d*|\.\d+)(?:[eE][+-]?\d+)?$`)

// The original query schema coerces strings to JavaScript numbers before
// checking the integer and page-size constraints.
func parsePageSize(input string) (int, string, string) {
	value := strings.TrimSpace(input)
	number := math.NaN()
	switch {
	case value == "":
		number = 0
	case decimalNumber.MatchString(value):
		number, _ = strconv.ParseFloat(value, 64)
	case value == "Infinity" || value == "+Infinity" || value == "-Infinity":
		number = math.Inf(1)
	case len(value) >= 3:
		prefix := strings.ToLower(value[:2])
		base := map[string]int{"0x": 16, "0b": 2, "0o": 8}[prefix]
		if base != 0 {
			parsed, err := strconv.ParseUint(value[2:], base, 64)
			if err == nil {
				number = float64(parsed)
			}
		}
	}
	switch {
	case math.IsNaN(number):
		return 0, "invalid_type", "Invalid input: expected number, received NaN"
	case math.IsInf(number, 0):
		return 0, "invalid_type", "Invalid input: expected number, received number"
	case number != math.Trunc(number):
		return 0, "invalid_type", "Invalid input: expected int, received number"
	case number < -9007199254740991:
		return 0, "too_small", "Too small: expected int to be >=-9007199254740991"
	case number > 9007199254740991:
		return 0, "too_big", "Too big: expected int to be <=9007199254740991"
	case number < 1:
		return 0, "too_small", "Too small: expected number to be >=1"
	case number > 100:
		return 0, "too_big", "Too big: expected number to be <=100"
	default:
		return int(number), "", ""
	}
}
