package agentprotocol

import (
	"strings"
	"unicode/utf16"
)

func validReportLength(value string) bool { return WithinUnits(value, 200) }
func WithinUnits(value string, limit int) bool {
	units := 0
	for _, r := range value {
		units += utf16.RuneLen(r)
		if units > limit {
			return false
		}
	}
	return true
}

// Usage is decoded JSON. Counts must be exact JavaScript integers.
func ValidUsage(u map[string]any) bool {
	if v, exists := u["model"]; exists {
		if model, ok := v.(string); !ok || !validReportLength(model) {
			return false
		}
	}
	for i, key := range [...]string{"inputTokens", "outputTokens", "cacheReadTokens", "cacheWriteTokens", "reasoningTokens"} {
		v, exists := u[key]
		if !exists && i >= 2 {
			continue
		}
		n, ok := v.(float64)
		if !ok || n < 0 || n > 1<<53-1 || float64(int64(n)) != n {
			return false
		}
	}
	return true
}

func Effort(report map[string]any) (effort any, source string, ok bool) {
	source, _ = report["source"].(string)
	source = strings.TrimSpace(source)
	effort, ok = report["effort"]
	if !ok || source == "" || !validReportLength(source) {
		return nil, "", false
	}
	if effort != nil {
		name, _ := effort.(string)
		name = strings.TrimSpace(name)
		if name == "" || !validReportLength(name) {
			return nil, "", false
		}
		effort = name
	}
	return effort, source, true
}
