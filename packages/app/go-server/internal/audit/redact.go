package audit

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const (
	rawLimit      = 256 * 1024
	snapshotLimit = 16 * 1024
	masked        = "******"
)

type RedactRules struct {
	Fields []string `json:"fields,omitempty"`
	Paths  []string `json:"paths,omitempty"`
}

func (r RedactRules) validate() error {
	for name, rules := range map[string][]string{"fields": r.Fields, "paths": r.Paths} {
		for _, rule := range rules {
			if strings.TrimSpace(rule) == "" {
				return fmt.Errorf("audit.redact.%s must contain only non-blank strings", name)
			}
		}
	}
	return nil
}

func mergeRules(levels ...RedactRules) RedactRules {
	var combined RedactRules
	for _, level := range levels {
		combined.Fields = append(combined.Fields, level.Fields...)
		combined.Paths = append(combined.Paths, level.Paths...)
	}
	return combined
}

var (
	sensitiveField    = regexp.MustCompile(`(?i)password|passwd|passphrase|token|secret|authorization|cookie|api[-_ ]?key|private[-_ ]?key|credential|signature|session|ticket|otp|nonce|^code$|auth[-_ ]?code|verify[-_ ]?code|verification[-_ ]?code|sms[-_ ]?code|mfa[-_ ]?code|oauth[-_ ]?state|^pin$|[-_ ]pin$|^cvv$|^cvc$|^ssn$|^jwt$|(?:access|signing)[-_ ]?key`)
	credentialPrefix  = regexp.MustCompile(`(?i)\b(?:bearer|basic)\s+\S`)
	jsonWebToken      = regexp.MustCompile(`eyJ[\w-]+\.eyJ[\w-]+\.[\w-]+`)
	urlPattern        = regexp.MustCompile("(?i)\\bhttps?://[^\\s\"'`<>()[\\]{}]+")
	urlUser           = regexp.MustCompile(`(?i)^(https?://)[^/?#]*@`)
	webhookSegment    = regexp.MustCompile(`(?i)/(hooks?|webhooks?)/[^/?#]+`)
	arrayIndexSegment = regexp.MustCompile(`^(?:0|[1-9]\d*)(?:\.|$)`)
)

func RedactString(value string) string {
	if credentialPrefix.MatchString(value) || jsonWebToken.MatchString(value) {
		return masked
	}
	return urlPattern.ReplaceAllStringFunc(value, func(url string) string {
		url = urlUser.ReplaceAllString(url, "$1")
		url = webhookSegment.ReplaceAllString(url, "/$1/[redacted]")
		if index := strings.IndexAny(url, "?#"); index >= 0 {
			return url[:index] + "?[redacted]"
		}
		return url
	})
}

func truncated(size int) map[string]any {
	result := map[string]any{"$auditTruncated": true}
	if size > 0 {
		result["size"] = size
	}
	return result
}

func jsonValue(data []byte) any {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if !json.Valid(data) || decoder.Decode(&value) != nil {
		return nil
	}
	return value
}

// Snapshot copies and redacts JSON data before applying the size limit.
func Snapshot(value any, rules RedactRules) any { return snapshot(value, rules, "") }

func snapshot(value any, rules RedactRules, trusted string) any {
	if value == nil {
		return nil
	}
	fields := make(map[string]bool, len(rules.Fields))
	for _, name := range rules.Fields {
		fields[strings.ToLower(name)] = true
	}
	paths := make([]string, len(rules.Paths))
	for i, path := range rules.Paths {
		paths[i] = strings.ToLower(path)
	}
	budget := snapshotLimit
	copy := redactNode(value, fields, paths, trusted, 0, &budget)
	data, err := json.Marshal(copy)
	if err != nil {
		return truncated(0)
	}
	if len(data) > snapshotLimit {
		return truncated(len(data))
	}
	if budget <= 0 {
		return truncated(0)
	}
	return copy
}

func below(paths []string, segment string) []string {
	var children []string
	for _, path := range paths {
		if rest, ok := strings.CutPrefix(path, segment+"."); ok {
			children = append(children, rest)
		}
	}
	return children
}

func redactNode(value any, fields map[string]bool, paths []string, trusted string, depth int, budget *int) any {
	if depth > 32 || *budget <= 0 {
		return truncated(0)
	}
	switch entry := value.(type) {
	case string:
		entry = RedactString(entry)
		*budget -= len(entry)
		return entry
	case map[string]any:
		out := make(map[string]any)
		for name, item := range entry {
			*budget -= len(name) + 1
			if *budget <= 0 {
				break
			}
			lower := strings.ToLower(name)
			if fields[lower] || listed(paths, lower) || (trusted != lower && sensitiveField.MatchString(name)) {
				out[name] = masked
				continue
			}
			child, _ := strings.CutPrefix(trusted, lower+".")
			if child == trusted {
				child = ""
			}
			out[name] = redactNode(item, fields, below(paths, lower), child, depth+1, budget)
		}
		return out
	case []any:
		var generic []string
		for _, path := range paths {
			if !arrayIndexSegment.MatchString(path) {
				generic = append(generic, path)
			}
		}
		out := make([]any, 0, min(len(entry), *budget))
		for i, item := range entry {
			*budget--
			if *budget <= 0 {
				break
			}
			index := strconv.Itoa(i)
			if listed(paths, index) {
				out = append(out, masked)
				continue
			}
			children := below(paths, index)
			children = append(children, generic...)
			out = append(out, redactNode(item, fields, children, "", depth+1, budget))
		}
		return out
	case nil, bool, json.Number, float64:
		return entry
	default:
		// In-process metadata and compound keys may contain typed JSON values.
		data, err := json.Marshal(entry)
		if err != nil || len(data) > rawLimit {
			return truncated(0)
		}
		return redactNode(jsonValue(data), fields, paths, trusted, depth, budget)
	}
}

func listed(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}
