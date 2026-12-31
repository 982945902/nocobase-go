package runner

import (
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
)

const npmRegistry = "https://pkg-v3.nocobase.com/"

var (
	npmVariable       = regexp.MustCompile(`(\\*)\$\{([^$?{}:]+)(\?|:-([^}]*))?\}`)
	npmLines          = regexp.MustCompile(`[\r\n]+`)
	registryKey       = regexp.MustCompile(`(?i)^(?:@[^:\s]+:)?registry$`)
	npmMissingVersion = regexp.MustCompile(`(?i)No matching version found for (@nocobase/[a-z0-9][a-z0-9._-]*@\S+?)(?: while fetching it from (\S+))?\.?(?:\s|$)`)
	npmMissingFetch   = regexp.MustCompile(`(?:ERR_PNPM_FETCH_404\]?\s+GET|404 Not Found - GET)\s+(\S+?/)@nocobase(?:%2[fF]|/)([a-zA-Z0-9][a-zA-Z0-9._-]*)`)
	npmRefused        = regexp.MustCompile(`(?i)(?:ERR_PNPM_FETCH_40[13]\]?|\b40[13] (?:Unauthorized|Forbidden)|\bE40[13]\b)\s*(?:-\s*)?GET\s+(https?://[^\s"'<>]+)`)
	npmDebug          = regexp.MustCompile(`(?i)^\d+ http fetch GET 40[13] (https?://[^\s"'<>]+)`)
	npmAuthCode       = regexp.MustCompile(`\bE40[13]\b`)
)

func npmExpand(text string) string {
	return npmVariable.ReplaceAllStringFunc(text, func(s string) string {
		v := npmVariable.FindStringSubmatch(s)
		n := len(v[1])
		if n%2 != 0 {
			return s[(n+1)/2:]
		}
		value, ok := os.LookupEnv(v[2])
		switch {
		case value == "" && strings.HasPrefix(v[3], ":-"):
			value = v[4]
		case !ok && v[3] != "?":
			value = s[n:]
		}
		return s[:n/2] + value
	})
}

func npmPrefix(raw string) string {
	raw = strings.Trim(strings.TrimSpace(raw), `"'`)
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	host := strings.ToLower(u.Host)
	if u.Scheme == "https" && u.Port() == "443" || u.Scheme == "http" && u.Port() == "80" {
		host = strings.ToLower(u.Hostname())
	}
	return "//" + host + strings.TrimRight(u.EscapedPath(), "/") + "/"
}

func npmValue(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[0] == s[len(s)-1] {
		if v, err := strconv.Unquote(s); err == nil {
			return npmExpand(v)
		}
		return npmExpand(s[1 : len(s)-1])
	}
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '#', ';':
			return npmExpand(strings.TrimSpace(s[:i]))
		}
	}
	return npmExpand(s)
}

type npmProject struct{ declared, elsewhere bool }

func (p *npmProject) filter(text, registry string) (string, bool) {
	prefix := npmPrefix(registry)
	lines := npmLines.Split(text, -1)
	kept := lines[:0]
	for _, line := range lines {
		key, val, _ := strings.Cut(line, "=")
		key = strings.ToLower(strings.TrimSuffix(npmValue(key), "[]"))
		if registryKey.MatchString(key) {
			if strings.HasPrefix(npmPrefix(npmValue(val)), prefix) {
				p.declared = true
				continue
			}
			if key == "@nocobase:registry" {
				p.elsewhere = true
			}
		} else if strings.HasPrefix(key, prefix) || strings.HasPrefix(key, strings.TrimSuffix(prefix, "/")+":") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n"), len(kept) != len(lines)
}

func npmMissing(tail, registry string) string {
	prefix := npmPrefix(registry)
	for _, m := range npmMissingVersion.FindAllStringSubmatch(tail, -1) {
		if !strings.HasPrefix(npmPrefix(m[2]), prefix) {
			return m[1]
		}
	}
	for _, m := range npmMissingFetch.FindAllStringSubmatch(tail, -1) {
		if !strings.HasPrefix(npmPrefix(m[1]), prefix) {
			return "@nocobase/" + m[2]
		}
	}
	return ""
}

func npmDenied(text, registry string, pattern *regexp.Regexp) bool {
	prefix := npmPrefix(registry)
	for _, line := range npmLines.Split(text, -1) {
		if match := pattern.FindStringSubmatch(line); match != nil && strings.HasPrefix(npmPrefix(match[1]), prefix) {
			return true
		}
	}
	return false
}
