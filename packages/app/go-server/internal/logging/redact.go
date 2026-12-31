package logging

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxLine   = 32 * 1024
	redacted  = "[REDACTED]"
	truncated = "[TRUNCATED]"
)

var (
	sensitiveParameter = regexp.MustCompile(`(?i)password|passwd|passphrase|token|secret|authorization|cookie|api[-_ ]?key|private[-_ ]?key|credential|signature|session|ticket|otp|nonce|^key$|^code$|^state$|auth[-_ ]?code|verify[-_ ]?code|verification[-_ ]?code|sms[-_ ]?code|mfa[-_ ]?code|oauth[-_ ]?state|^pin$|[-_ ]pin$|^cvv$|^cvc$|^ssn$|^jwt$`)
	sensitiveField     = regexp.MustCompile(`(?i)password|passwd|passphrase|secret|authorization|cookie|credential|api.?key|access.?key|private.?key|token(?:[^a-z]|$)`)
	keyValue           = regexp.MustCompile(`(?i)\b([\w.-]+)(?:\\?["'])?[ \t]*[=:][ \t]*`)
	pem                = regexp.MustCompile(`(?s)-----BEGIN [^-\n]*PRIVATE KEY-----.*?(?:-----END [^-\n]*PRIVATE KEY-----|$)`)
	credentials        = regexp.MustCompile(`(?i)\b((?:Bearer|Basic)[\t ]+)[^\s"'\\,;]+`)
	urlCredentials     = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]{0,31}://)[^\s/:@]+:[^\s/@]+(?:@|$)`)
	accessToken        = regexp.MustCompile(`\b(?:sk-[a-zA-Z0-9_-]+|gh[pousr]_[a-zA-Z0-9_]+|github_pat_[a-zA-Z0-9_]+|glpat-[a-zA-Z0-9_-]+|xox[baprs]-[a-zA-Z0-9-]+|npm_[a-zA-Z0-9_]+|fg(?:[kro]|reg|dl)_[a-zA-Z0-9_-]+|eyJ[\w-]+\.eyJ[\w-]+\.[\w-]+)`)
	bracketPath        = regexp.MustCompile(`\[(?:"([^"]+)"|'([^']+)'|(\*|[0-9]+))\]`)
)

type redaction struct {
	paths  [][]string
	censor any
	remove bool
}

func parseRedaction(raw json.RawMessage) (redaction, error) {
	rules := redaction{censor: redacted}
	if bytes.Equal(raw, []byte("false")) || bytes.Equal(raw, []byte("null")) {
		return rules, nil
	}
	var paths []string
	if err := json.Unmarshal(raw, &paths); err != nil {
		var config struct {
			Paths  []string        `json:"paths"`
			Censor json.RawMessage `json:"censor"`
			Remove bool            `json:"remove"`
		}
		if err := json.Unmarshal(raw, &config); err != nil {
			return redaction{}, fmt.Errorf("invalid logging redaction configuration")
		}
		paths, rules.remove = config.Paths, config.Remove
		if len(config.Censor) != 0 {
			if err := json.Unmarshal(config.Censor, &rules.censor); err != nil {
				return redaction{}, fmt.Errorf("invalid logging redaction censor")
			}
		}
	}
	for _, path := range paths {
		// Quoted bracket keys remain a single segment even when they contain a dot.
		path = bracketPath.ReplaceAllStringFunc(path, func(match string) string {
			return "." + strings.ReplaceAll(strings.Trim(match[1:len(match)-1], `"'`), ".", "\x00")
		})
		parts := strings.Split(strings.TrimPrefix(path, "."), ".")
		for index, part := range parts {
			if part == "" || strings.ContainsAny(part, "[]") {
				return redaction{}, fmt.Errorf("invalid logging redaction path")
			}
			parts[index] = strings.ReplaceAll(part, "\x00", ".")
		}
		rules.paths = append(rules.paths, parts)
	}
	return rules, nil
}

func boundText(text string, maxBytes int) string {
	if len(text) <= maxBytes {
		return text
	}
	for maxBytes > 0 && !utf8.RuneStart(text[maxBytes]) {
		maxBytes--
	}
	return text[:maxBytes]
}

func sanitizeText(text string, depth int) string {
	text = boundText(text, maxLine)
	if trimmed := strings.TrimSpace(text); depth < 8 && len(trimmed) > 0 && (trimmed[0] == '[' || trimmed[0] == '{') {
		if value, ok := decodeJSON(text); ok {
			budget := maxLine * 3
			data, _ := json.Marshal(sanitizeNode(value, redaction{}, nil, depth+1, &budget))
			return string(data)
		}
	}
	text = pem.ReplaceAllString(text, redacted)
	text = credentials.ReplaceAllString(text, "${1}"+redacted)
	text = urlCredentials.ReplaceAllString(text, "${1}"+redacted+"@")
	text = accessToken.ReplaceAllString(text, redacted)
	return sanitizeKeyValues(text)
}

func sanitizeKeyValues(text string) string {
	matches := keyValue.FindAllStringSubmatchIndex(text, -1)
	var result strings.Builder
	copied := 0
	for i, match := range matches {
		start := match[1]
		key := text[match[2]:match[3]]
		if match[0] < copied || start == len(text) || !sensitiveField.MatchString(key) {
			continue
		}
		end := len(text)
		switch quote := text[start]; quote {
		case '"', '\'':
			for cursor := start + 1; cursor < len(text); cursor++ {
				if text[cursor] == '\\' {
					cursor++
				} else if text[cursor] == quote {
					end = cursor + 1
					break
				}
			}
		default:
			delimiters := "\r\n,;&}"
			lower := strings.ToLower(key)
			if strings.Contains(lower, "cookie") || strings.Contains(lower, "authorization") {
				delimiters = "\r\n" // credentials can contain nested key-value pairs
			} else if i+1 < len(matches) {
				next := matches[i+1][0]
				if next > start && (text[next-1] == ' ' || text[next-1] == '\t') {
					end = next
					for end > start && (text[end-1] == ' ' || text[end-1] == '\t') {
						end--
					}
				}
			}
			if offset := strings.IndexAny(text[start:end], delimiters); offset >= 0 {
				end = start + offset
			}
		}
		if end > start {
			result.WriteString(text[copied:start])
			result.WriteString(redacted)
			copied = end
		}
	}
	if copied == 0 {
		return text
	}
	result.WriteString(text[copied:])
	return result.String()
}

func decodeJSON(text string) (any, bool) {
	if !json.Valid([]byte(text)) {
		return nil, false
	}
	var out any
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	if err := decoder.Decode(&out); err != nil {
		return nil, false
	}
	return out, true
}

var correlationFields = []string{"logger", "service", "appId", "deploymentId", "runtimeId", "requestId", "workflowId", "executionId", "nodeId", "nodeKey", "phase", "sequence"}

func sanitizeEntry(entry map[string]any, rules redaction) map[string]any {
	budget := maxLine * 3
	result := make(map[string]any, len(entry))
	priority := append([]string{"time", "level", "msg", "err"}, correlationFields...)
	for _, key := range priority {
		if value, ok := entry[key]; ok {
			if clean, keep := sanitizeField(key, value, rules, nil, 0, &budget); keep {
				result[key] = clean
			}
			delete(entry, key)
		}
	}
	for key, value := range entry {
		if len(result) >= 100 || budget <= 0 {
			result["truncated"] = true
			break
		}
		if clean, keep := sanitizeField(key, value, rules, nil, 0, &budget); keep {
			result[sanitizeText(key, 0)] = clean
		}
	}
	return result
}

func sanitizeField(key string, value any, rules redaction, parent []string, depth int, budget *int) (any, bool) {
	*budget -= len(key) + 1
	path := parent
	if len(rules.paths) != 0 {
		path = append(parent, key)
	}
	for _, pattern := range rules.paths {
		if len(pattern) != len(path) {
			continue
		}
		matched := true
		for index, segment := range pattern {
			if segment != "*" && segment != path[index] {
				matched = false
				break
			}
		}
		if matched {
			if rules.remove {
				return nil, false
			}
			return sanitizeNode(rules.censor, redaction{}, nil, depth+1, budget), true
		}
	}
	if sensitiveField.MatchString(key) {
		return redacted, true
	}
	return sanitizeNode(value, rules, path, depth+1, budget), true
}

func sanitizeNode(value any, rules redaction, path []string, depth int, budget *int) any {
	if depth > 8 || *budget <= 0 {
		return truncated
	}
	*budget -= 8
	switch value := value.(type) {
	case nil, bool, json.Number, int, int64, uint64, time.Time:
		return value
	case string:
		clean := sanitizeText(value, depth)
		*budget -= len(clean)
		return clean
	case error:
		details := map[string]any{"type": fmt.Sprintf("%T", value), "message": value.Error()}
		switch wrapped := value.(type) {
		case interface{ Unwrap() []error }:
			details["errors"] = wrapped.Unwrap()
		case interface{ Unwrap() error }:
			if cause := wrapped.Unwrap(); cause != nil {
				details["cause"] = cause
			}
		}
		return sanitizeNode(details, rules, path, depth+1, budget)
	case map[string]string:
		mapped := make(map[string]any, min(len(value), 100))
		for key, item := range value {
			if len(mapped) >= 100 {
				break
			}
			mapped[key] = item
		}
		return sanitizeNode(mapped, rules, path, depth, budget)
	case map[string]any:
		result := make(map[string]any, min(len(value), 100))
		for key, item := range value {
			if len(result) >= 100 || *budget <= 0 {
				break
			}
			if clean, keep := sanitizeField(key, item, rules, path, depth, budget); keep {
				result[sanitizeText(key, depth)] = clean
			}
		}
		return result
	case []any:
		result := make([]any, 0, min(len(value), 100))
		for index, item := range value {
			if len(result) >= 100 || *budget <= 0 {
				break
			}
			clean, _ := sanitizeField(strconv.Itoa(index), item, rules, path, depth, budget)
			result = append(result, clean)
		}
		return result
	default:
		data, err := json.Marshal(value)
		if err != nil || len(data) > maxLine*3 {
			return truncated
		}
		decoded, _ := decodeJSON(string(data))
		return sanitizeNode(decoded, rules, path, depth, budget)
	}
}

func serializeEntry(entry map[string]any) []byte {
	data, err := json.Marshal(entry)
	if err == nil && len(data)+1 <= maxLine {
		return append(data, '\n')
	}
	compact := map[string]any{"truncated": true}
	for _, key := range correlationFields {
		if value := compactValue(entry[key], 128); value != nil {
			compact[key] = value
		}
	}
	for _, key := range []string{"time", "level", "msg"} {
		compact[key] = compactValue(entry[key], 1024)
	}
	if value := compactError(entry["err"], 0); value != nil {
		compact["err"] = value
	}
	data, _ = json.Marshal(compact)
	return append(data, '\n')
}

func compactValue(value any, length int) any {
	switch value := value.(type) {
	case string:
		return boundText(value, length)
	case json.Number, int, int64, uint64, bool:
		return value
	}
	return nil
}

func compactError(value any, depth int) any {
	if value, ok := value.(map[string]any); ok && depth < 3 {
		result := make(map[string]any)
		for _, key := range []string{"type", "code", "message", "stack"} {
			if item := compactValue(value[key], 256); item != nil {
				result[key] = item
			}
		}
		if cause := compactError(value["cause"], depth+1); cause != nil {
			result["cause"] = cause
		}
		return result
	}
	return compactValue(value, 256)
}
