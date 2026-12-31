package apilimits

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type Limits struct {
	body            int64
	timeout, window time.Duration
	max             int64
}

var quantity = regexp.MustCompile(`^(\d+(?:\.\d+)?)\s*([a-z]*)$`)
var sizes = map[string]float64{"": 1, "b": 1, "kb": 1024, "mb": 1 << 20, "gb": 1 << 30}
var durations = map[string]float64{"": 1, "ms": 1, "s": 1000, "m": 60000, "h": 3600000}

func number(value any) float64 {
	switch n := value.(type) {
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case uint64:
		return float64(n)
	case float64:
		return n
	case json.Number:
		f, _ := n.Float64()
		return f
	}
	return 0
}
func parse(value any, key string, units map[string]float64, limit int64) (int64, error) {
	n := number(value)
	if s, ok := value.(string); ok {
		match := quantity.FindStringSubmatch(strings.ToLower(strings.TrimSpace(s)))
		if match != nil {
			n, _ = strconv.ParseFloat(match[1], 64)
			n *= units[match[2]]
		}
	}
	if n <= 0 || math.IsNaN(n) || n >= float64(limit) {
		return 0, fmt.Errorf("api.%s must be a positive quantity with a supported unit", key)
	}
	return int64(math.Ceil(n)), nil
}
func duration(raw any, key string) (time.Duration, error) {
	ms, err := parse(raw, key, durations, math.MaxInt64/int64(time.Millisecond))
	return time.Duration(ms) * time.Millisecond, err
}
func Resolve(raw any) (Limits, error) {
	var l Limits
	if raw == nil {
		return l, nil
	}
	cfg, ok := raw.(map[string]any)
	if !ok {
		return l, fmt.Errorf("api must be a mapping")
	}
	var err error
	if v := cfg["bodyLimit"]; v != nil {
		l.body, err = parse(v, "bodyLimit", sizes, math.MaxInt64)
		if err != nil {
			return l, err
		}
	}
	if v := cfg["timeout"]; v != nil {
		l.timeout, err = duration(v, "timeout")
		if err != nil {
			return l, err
		}
	}
	if v := cfg["rateLimit"]; v != nil {
		rate, ok := v.(map[string]any)
		if !ok {
			return l, fmt.Errorf("api.rateLimit must be a mapping with max and window")
		}
		max := number(rate["max"])
		if max <= 0 || max >= math.MaxInt64 || math.Trunc(max) != max {
			return l, fmt.Errorf("api.rateLimit.max must be a positive integer")
		}
		l.max = int64(max)
		l.window, err = duration(rate["window"], "rateLimit.window")
	}
	return l, err
}
