package runners

import (
	"regexp"
	"slices"
	"strings"
	"time"
)

var (
	schemePrefix = regexp.MustCompile(`(?i)^[a-z][a-z0-9+.-]*://`)
	scpRemote    = regexp.MustCompile(`^(?:[^@/\s]+@)?([^:/\s]+):([^/].*)$`)
	drivePath    = regexp.MustCompile(`^[A-Za-z]:\\`)
	portSuffix   = regexp.MustCompile(`:[0-9]+$`)
)

func repoKey(address string) string {
	raw := strings.TrimRight(strings.TrimSpace(address), "/")
	var host, path string
	if prefix := schemePrefix.FindString(raw); prefix != "" {
		host, path, _ = strings.Cut(raw[len(prefix):], "/")
		host = portSuffix.ReplaceAllString(host[strings.LastIndexByte(host, '@')+1:], "")
	} else if m := scpRemote.FindStringSubmatch(raw); m != nil && !drivePath.MatchString(raw) {
		host, path = m[1], m[2]
	}
	if host != "" {
		raw = strings.ToLower(host) + "/" + strings.TrimLeft(path, "/")
	}
	return strings.TrimSuffix(raw, ".git")
}

func PolicyAllowsRepo(patterns any, address string) bool {
	if patterns == nil {
		return true
	}
	key := repoKey(address)
	for _, pattern := range array(patterns) {
		if matchesPattern(repoKey(text(pattern)), key) {
			return true
		}
	}
	return false
}

func PolicyMatches(patterns any, values ...string) bool {
	if patterns == nil {
		return true
	}
	for _, pattern := range array(patterns) {
		if matchesPattern(text(pattern), values...) {
			return true
		}
	}
	return false
}

func matchesPattern(pattern string, values ...string) bool {
	if !strings.Contains(pattern, "*") {
		return slices.Contains(values, pattern)
	}
	re := regexp.MustCompile("^" + strings.ReplaceAll(regexp.QuoteMeta(pattern), `\*`, ".*") + "$")
	for _, value := range values {
		if re.MatchString(value) {
			return true
		}
	}
	return false
}

// ToolReport is the portion of a runner report used for model selection.
type ToolReport struct {
	Enabled                   any
	Tools, Unavailable, Usage []any
	Limits                    map[string]any
}

func (r ToolReport) Match(tool, model string, now time.Time) map[string]any {
	if !slices.Contains(selected(r.Enabled), tool) {
		return nil
	}
	model = normalizeModel(tool, model)
	for _, v := range r.Tools {
		item := mapping(v)
		if item["kind"] != tool || item["authenticated"] != true || item["status"] != nil && item["status"] != "ready" {
			continue
		}
		if model != "" {
			if !slices.Contains(nativeTools, tool) && item["modelsDetectionStatus"] == "unsupported" {
				continue
			}
			if !slices.ContainsFunc(array(item["models"]), func(v any) bool { return normalizeModel(tool, text(mapping(v)["id"])) == model }) {
				continue
			}
		}
		if r.blocked(tool, model, now) {
			return nil
		}
		return item
	}
	return nil
}
