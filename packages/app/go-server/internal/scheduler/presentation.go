package scheduler

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
)

type object = map[string]any

// Label identifies a server locale entry supplied by the registering plugin.
type Label struct {
	Key       string `json:"key"`
	Namespace string `json:"ns"`
}

const (
	schedulerScope = "@nocobase/app-plugin-scheduler"
	agentsScope    = "@nocobase/app-plugin-agents"
	knowledgeScope = "@nocobase/app-plugin-knowledge"
	apiKeysScope   = "@nocobase/app-plugin-api-keys"
	receiptsLocale = "@nocobase/i18n/application"
)

func label(encoded, fallback, locale string) string {
	var key Label
	if json.Unmarshal([]byte(encoded), &key) != nil {
		return fallback
	}
	return firstNonempty(translations[locale][key], translations["en-US"][key], fallback)
}

var (
	authSecret = regexp.MustCompile(`(?i)(bearer|basic)\s+[\w.~+/=-]+`)
	keySecret  = regexp.MustCompile(`(?i)((?:password|passwd|pwd|secret|token|api[_-]?key|access[_-]?key|authorization|cookie)\s*[=:]\s*)("[^"]*"|'[^']*'|[^\s,;&]+)`)
	urlSecret  = regexp.MustCompile(`(//)[^/\s:@]+:[^/\s@]+@`)
	camelCase  = regexp.MustCompile(`([a-z0-9])([A-Z])`)
	keyWords   = regexp.MustCompile(`[\s_.-]+`)
)

const redacted = "[redacted]"

func scrub(text string) string {
	text = authSecret.ReplaceAllString(text, `${1} `+redacted)
	text = keySecret.ReplaceAllString(text, `${1}`+redacted)
	return urlSecret.ReplaceAllString(text, `${1}`+redacted+`@`)
}

func redactReason(reason string) string {
	text := scrub(strings.Join(strings.Fields(reason), " "))
	if runes := []rune(text); len(runes) > 255 {
		return string(runes[:254]) + "…"
	}
	return text
}

func redactValue(value any, depth int) any {
	switch v := value.(type) {
	case string:
		return scrub(v)
	case []any:
		if depth >= 8 {
			return "[truncated]"
		}
		v = v[:min(100, len(v))]
		for i := range v {
			v[i] = redactValue(v[i], depth+1)
		}
		return v
	case object:
		if depth >= 8 {
			return "[truncated]"
		}
		for key, child := range v {
			words := keyWords.Split(camelCase.ReplaceAllString(key, `${1} ${2}`), -1)
			sensitive := false
			for _, word := range words {
				switch strings.ToLower(word) {
				case "password", "passwd", "secret", "token", "key", "authorization", "cookie":
					sensitive = true
				}
			}
			if sensitive {
				v[key] = redacted
			} else {
				v[key] = redactValue(child, depth+1)
			}
		}
		return v
	default:
		return v
	}
}

func encodeSummary(summary object) *string {
	if summary == nil {
		return nil
	}
	// Round-trip callback results to redact typed structs and maps without
	// mutating data owned by the callback.
	encoded, err := json.Marshal(summary)
	if err != nil {
		return nil
	}
	var normalized object
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	if decoder.Decode(&normalized) != nil {
		return nil
	}
	encoded, err = json.Marshal(redactValue(normalized, 0))
	if err != nil {
		return nil
	}
	const limit = 16384
	if len(encoded) > limit {
		encoded, _ = json.Marshal(object{"truncated": true, "bytes": len(encoded), "limit": limit})
	}
	value := string(encoded)
	return &value
}
