package routeplan

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

type segment struct {
	literal string
	name    string
	rest    bool
}

type pattern struct {
	method   string
	path     string
	native   string
	bare     string
	key      string
	segments []segment
	catchAll bool
}

func parsePattern(raw, prefix, mount string) (pattern, error) {
	p := pattern{method: "ALL"}
	path := raw
	if split := strings.IndexAny(raw, " \t"); split >= 0 {
		p.method, path = raw[:split], strings.TrimSpace(raw[split:])
	}
	if path == "*" {
		path = "/*"
	}
	if !strings.HasPrefix(path, "/") {
		return p, fmt.Errorf("invalid route pattern %q: expected an absolute path", raw)
	}
	if path == prefix || strings.HasPrefix(path, prefix+"/") {
		path = strings.TrimPrefix(path, prefix)
	}
	if path == "/" && mount != "" {
		path = ""
	}
	p.path = mount + path
	fullPath := prefix + p.path
	if fullPath == "" {
		fullPath = "/"
	}
	parts := strings.Split(strings.TrimPrefix(fullPath, "/"), "/")
	keys := make([]string, len(parts))
	for i, part := range parts {
		if part == "*" && i == len(parts)-1 {
			name := "routeRemainder"
			for strings.Contains(fullPath, "{"+name+"}") || strings.Contains(fullPath, ":"+name) {
				name += "_"
			}
			part = "{" + name + "...}"
		} else if strings.HasPrefix(part, ":") {
			part = "{" + part[1:] + "}"
		}
		parts[i] = part
		switch {
		case part == "{$}":
			p.segments = append(p.segments, segment{})
			keys[i] = "segment:"
		case part == "" && i == len(parts)-1:
			p.segments = append(p.segments, segment{rest: true})
			p.catchAll = true
			keys[i] = "subtree:"
		case strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}"):
			name := part[1 : len(part)-1]
			name, rest := strings.CutSuffix(name, "...")
			p.segments = append(p.segments, segment{name: name, rest: rest})
			p.catchAll = rest
			if rest {
				keys[i] = "rest:"
				if i > 0 {
					// A Hono catch-all also matches its base path without a trailing slash.
					p.bare = "/" + strings.Join(parts[:i], "/")
				}
			} else {
				keys[i] = ":"
			}
		default:
			literal, err := url.PathUnescape(part)
			if err != nil {
				literal = part
			}
			p.segments = append(p.segments, segment{literal: literal})
			keys[i] = "segment:" + url.PathEscape(literal)
		}
	}
	p.key = "/" + strings.Join(keys, "/")
	p.native = "/" + strings.Join(parts, "/")
	if p.method != "ALL" {
		p.native = p.method + " " + p.native
		if p.bare != "" {
			p.bare = p.method + " " + p.bare
		}
	}
	return p, nil
}

// RegisterEndpoint exposes the same paths on an outer mux as the planned route.
func RegisterEndpoint(mux *http.ServeMux, raw, base string, handler http.Handler) error {
	p, err := parsePattern(raw, "", base)
	if err != nil {
		return err
	}
	if err := register(mux, p.native, handler); err != nil {
		return err
	}
	if p.bare != "" {
		return register(mux, p.bare, handler)
	}
	return nil
}

func (p pattern) sample() []string {
	parts := make([]string, len(p.segments))
	for i, s := range p.segments {
		parts[i] = s.literal
		if s.name != "" || s.rest {
			parts[i] = "1"
		}
	}
	return parts
}

func (p pattern) matches(parts []string) bool {
	for i, s := range p.segments {
		if i == len(parts) {
			return s.rest && p.bare != ""
		}
		if s.rest {
			return true
		}
		if (s.name != "" && parts[i] == "") || (s.name == "" && s.literal != parts[i]) {
			return false
		}
	}
	return len(p.segments) == len(parts)
}

func requestParts(r *http.Request) []string {
	parts := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/")
	for i, part := range parts {
		parts[i], _ = url.PathUnescape(part)
	}
	return parts
}

func methodsOverlap(a, b string) bool {
	return a == b || a == "ALL" || b == "ALL"
}

// patternsOverlap only compares methods with the explicit routing semantics.
// The ServeMux's implicit HEAD handling is considered at dispatch time.
func patternsOverlap(a, b pattern) bool {
	if !methodsOverlap(a.method, b.method) {
		return false
	}
	for i, left := range a.segments {
		if i == len(b.segments) {
			return left.rest && a.bare != ""
		}
		right := b.segments[i]
		if left.rest || right.rest {
			return true
		}
		if left.name == "" && right.name == "" && left.literal != right.literal {
			return false
		}
		if (left.name != "" && right.name == "" && right.literal == "") ||
			(right.name != "" && left.name == "" && left.literal == "") {
			return false
		}
	}
	length := len(a.segments)
	return length == len(b.segments) || (b.segments[length].rest && b.bare != "")
}
