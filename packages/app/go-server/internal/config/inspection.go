package config

import (
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
)

const Redacted = "[redacted]"

// Inspection has only display-safe values. Sensitive map keys and credential copies
// are removed before the snapshot leaves the loader.
type Inspection struct {
	Sensitive                             func(path string) bool
	Defaults, Deployment, Base, Effective map[string]any
	Environment                           map[string]bool
	Variables                             map[string]string
	References                            []string
	Store                                 string
	concealed                             map[string]bool
	variantEntries                        map[string]bool
	fields                                map[string][]string
}

func (i *Inspection) FieldOrder(path, field string) int {
	for index, name := range i.fields[path] {
		if name == field {
			return index
		}
	}
	return len(i.fields[path])
}

func (i *Inspection) capture(defaults, deployed, base, effective map[string]any, env map[string]string, mappings []variable) {
	i.Environment = make(map[string]bool, len(env))
	for name, value := range env {
		i.Environment[name] = value != ""
	}
	i.Variables = make(map[string]string)
	for _, mapping := range mappings {
		if _, ok := env[mapping.name]; ok {
			i.Variables[mapping.path] = mapping.name
		}
	}
	i.Store, _ = at(effective, "config.store.type").(string)
	if i.Store == "" {
		i.Store = "database"
	}
	i.concealed = make(map[string]bool)
	for _, values := range []map[string]any{defaults, deployed, effective} {
		i.collect("", values, false)
	}
	i.Defaults, _ = i.Mask("", defaults).(map[string]any)
	i.Deployment, _ = i.Mask("", deployed).(map[string]any)
	i.Base, _ = i.Mask("", base).(map[string]any)
	i.Effective, _ = i.Mask("", effective).(map[string]any)
}

var secretPart = regexp.MustCompile(`(?i)(password|passphrase|secret|token|credential|private.?key|access.?key|api.?key|client.?key|connection.?string|(^|[._-])dsn($|[._-]))`)
var reference = regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z0-9_]*\}`)
var displaySegment = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func (i *Inspection) IsSensitive(path string) bool {
	for prefix := path; prefix != ""; {
		part := prefix[strings.LastIndexByte(prefix, '.')+1:]
		if i.Sensitive != nil && i.Sensitive(prefix) || secretPart.MatchString(part) && !i.variantEntries[prefix] && !publicSettingName(part) && prefix != "apiKeys" && prefix != "secrets" || prefix == "secrets.keys" {
			return true
		}
		end := strings.LastIndexByte(prefix, '.')
		if end < 0 {
			break
		}
		prefix = prefix[:end]
	}
	return false
}

func publicSettingName(part string) bool {
	part = strings.ToLower(part)
	return part == "emailandpassword" || part == "requirepassword" || strings.HasPrefix(part, "minpassword") || strings.HasPrefix(part, "maxpassword") || strings.HasSuffix(part, "enabled") || strings.HasSuffix(part, "length") || strings.HasSuffix(part, "lifetime") || strings.HasSuffix(part, "expiry") || strings.HasSuffix(part, "expiresin")
}

func (i *Inspection) PublicPath(path string) string {
	var prefix string
	for part := range strings.SplitSeq(path, ".") {
		if !displaySegment.MatchString(part) || i.concealed[part] || opaqueKey(part) {
			return prefix
		}
		prefix = joinSetting(prefix, part)
		if i.IsSensitive(prefix) {
			return prefix
		}
	}
	return path
}

func opaqueKey(key string) bool {
	return len(key) > 12 && (strings.HasPrefix(key, "sk-") || strings.HasPrefix(key, "sk_") || strings.HasPrefix(key, "ghp_") || strings.HasPrefix(key, "xoxb-"))
}

// Conceal prevents a sensitive value discovered in the store from appearing as a copy elsewhere in output.
func (i *Inspection) Conceal(value any) {
	if i.concealed == nil {
		i.concealed = make(map[string]bool)
	}
	i.collect("", value, true)
}

func joinSetting(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

func (i *Inspection) collect(path string, value any, secret bool) {
	secret = secret || i.IsSensitive(path)
	switch value := value.(type) {
	case map[string]any:
		for name, child := range value {
			i.collect(joinSetting(path, name), child, secret)
		}
	case []any:
		for _, child := range value {
			i.collect(path, child, secret)
		}
	case []SecretKey:
		for _, child := range value {
			i.collect(path, child.Key, true)
		}
	case string:
		if secret && value != "" {
			i.concealed[value] = true
		}
		if reference.MatchString(value) && path != "" {
			i.References = append(i.References, path)
		}
	}
}

// Mask applies the snapshot's redaction policy to a configuration value.
func (i *Inspection) Mask(path string, value any) any {
	if i.IsSensitive(path) && value != nil {
		return Redacted
	}
	switch value := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(value))
		for key, child := range value {
			if i.concealed[key] || opaqueKey(key) {
				continue
			}
			out[key] = i.Mask(joinSetting(path, key), child)
		}
		return out
	case []any:
		out := make([]any, len(value))
		for index, child := range value {
			out[index] = i.Mask(path, child)
		}
		return out
	case string:
		for secret := range i.concealed {
			if value == secret || len(secret) >= 8 && strings.Contains(value, secret) {
				return Redacted
			}
		}
		if address, err := url.Parse(value); err == nil && address.Scheme != "" && address.Host != "" && (address.User != nil || address.RawQuery != "" || address.Fragment != "") {
			return Redacted
		}
		if strings.Contains(strings.ToLower(value), "password=") {
			return Redacted
		}
	}
	return value
}

// ConfigEnvironment returns explicitly requested values with the loader's dotenv precedence.
func ConfigEnvironment(options Options, names []string) (map[string]string, error) {
	root, err := filepath.Abs(options.Root)
	if err != nil {
		return nil, err
	}
	env, err := loadEnvironment(Paths{Root: root, Code: resolvePath(root, options.CodeDir, "dist")}, options)
	if err != nil {
		return nil, err
	}
	selected := make(map[string]string, len(names))
	for _, name := range names {
		if value, ok := env[name]; ok {
			selected[name] = value
		}
	}
	return selected, nil
}
