package authsettings

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"nocobase.local/server/internal/config"
)

type field struct {
	path, kind, label          string
	required, secret, advanced bool
	fallback                   any
	options                    []string
	readonly                   bool
	custom                     map[string]any
	choices                    []any
}

type definition struct {
	id, label string
	multiple  bool
	fields    []field
	identity  []string
	extension *extensionType
}

func textField(path, label string) field { return field{path: path, kind: "string", label: label} }

var socialNames = map[string]string{"github": "GitHub", "google": "Google", "microsoft": "Microsoft", "apple": "Apple", "gitlab": "GitLab", "discord": "Discord", "slack": "Slack", "wechat": "WeChat", "line": "LINE"}
var definitions = []definition{
	{id: "username", label: "Username sign-in"},
	{id: "device-authorization", label: "Command line sign-in", fields: []field{
		{path: "verificationUri", kind: "string", label: "Approval page", fallback: "/device"},
		{path: "expiresIn", kind: "string", label: "Code lifetime", fallback: "10m"},
		{path: "interval", kind: "string", label: "Polling interval", fallback: "5s"},
		{path: "clientIds", kind: "array", label: "Allowed clients"},
	}},
	{id: "bearer", label: "Bearer token"},
	{id: "two-factor", label: "Two-factor authentication", fields: []field{
		{path: "issuer", kind: "string", label: "Name in the authenticator app", fallback: "NocoBase"},
		{path: "trustDeviceDays", kind: "number", label: "Trust devices for (days)", fallback: 30},
	}},
	{id: "social", label: "Social sign-in", multiple: true, identity: []string{"provider", "clientId"}, fields: []field{
		{path: "provider", kind: "string", label: "Provider", required: true, options: []string{"github", "google", "microsoft", "apple", "gitlab", "discord", "slack", "wechat", "line"}},
		textField("label", "Button label"), {path: "clientId", kind: "string", label: "Client ID", required: true}, {path: "clientSecret", kind: "string", label: "Client secret", required: true, secret: true}, textField("tenantId", "Tenant ID"),
		{path: "signUp", kind: "string", label: "Sign-up", fallback: "create", options: []string{"create", "existing"}},
	}},
	{id: "oidc", label: "Single sign-on (OIDC)", multiple: true, identity: []string{"discoveryUrl", "authorizationUrl", "clientId"}, fields: []field{
		textField("label", "Button label"), textField("discoveryUrl", "Discovery URL"),
		{path: "clientId", kind: "string", label: "Client ID", required: true}, {path: "clientSecret", kind: "string", label: "Client secret", required: true, secret: true},
		{path: "signUp", kind: "string", label: "Sign-up", fallback: "create", options: []string{"create", "existing"}},
		{path: "authorizationUrl", kind: "string", label: "Authorization URL", advanced: true},
		{path: "tokenUrl", kind: "string", label: "Token URL", advanced: true},
		{path: "userInfoUrl", kind: "string", label: "User info URL", advanced: true},
		{path: "scopes", kind: "array", label: "Scopes", advanced: true},
		{path: "pkce", kind: "boolean", label: "PKCE", advanced: true, fallback: true},
	}},
	{id: "api-key", label: "API key"},
}

var namePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
var durationPattern = regexp.MustCompile(`(?i)^([0-9]+(?:\.[0-9]+)?) ?(?:s|secs?|seconds?|m|mins?|minutes?|h|hrs?|hours?|d|days?|w|weeks?|mo|months?|y|yrs?|years?)$`)
var endpointFields = []string{"discoveryUrl", "authorizationUrl", "tokenUrl", "userInfoUrl"}

func typeOf(id string) *definition {
	for index := range definitions {
		if definitions[index].id == id {
			return &definitions[index]
		}
	}
	return nil
}

func (d *definition) field(path string) *field {
	for index := range d.fields {
		if d.fields[index].path == path {
			return &d.fields[index]
		}
	}
	return nil
}

func text(value any) string { return strings.TrimSpace(valueString(value)) }

func valueString(value any) string {
	result, _ := value.(string)
	return result
}
func number(value any) (int, bool) {
	switch value := value.(type) {
	case int:
		return value, true
	case float64:
		if value >= -1<<53 && value <= 1<<53 && float64(int(value)) == value {
			return int(value), true
		}
	}
	return 0, false
}

func endpoint(value string) (*url.URL, bool) {
	parsed, err := url.Parse(value)
	return parsed, err == nil && parsed.Hostname() != "" && parsed.User == nil && parsed.Fragment == "" && (parsed.Scheme == "http" || parsed.Scheme == "https")
}

func checkField(f field, value any) string {
	if value == nil {
		return ""
	}
	if f.custom != nil {
		var valid bool
		switch f.kind {
		case "boolean":
			_, valid = value.(bool)
		case "number":
			switch value.(type) {
			case float64, int, int64:
				valid = true
			}
		case "string":
			_, valid = value.(string)
		case "array":
			_, valid = value.([]any)
		}
		if valid && (len(f.choices) == 0 || slices.ContainsFunc(f.choices, func(item any) bool { return reflect.DeepEqual(item, value) })) {
			return ""
		}
		return f.path + " has an invalid value."
	}
	valid := false
	switch f.kind {
	case "string":
		str, ok := value.(string)
		valid = ok && (len(f.options) == 0 || slices.Contains(f.options, str))
		if valid && str != "" && slices.Contains(endpointFields, f.path) {
			_, valid = endpoint(str)
		}
		if valid && (f.path == "expiresIn" || f.path == "interval") {
			parts := durationPattern.FindStringSubmatch(str)
			valid = false
			if len(parts) == 2 {
				duration, err := strconv.ParseFloat(parts[1], 64)
				valid = err == nil && duration > 0
			}
		}
	case "boolean":
		_, valid = value.(bool)
	case "number":
		n, ok := number(value)
		if f.path == "trustDeviceDays" && (!ok || n < 0 || n > 365) {
			return "trustDeviceDays must be a whole number from 0 to 365."
		}
		valid = ok && n >= 0 && n <= 365
	case "array":
		switch values := value.(type) {
		case []any:
			valid = true
			for _, item := range values {
				if text(item) == "" {
					valid = false
					break
				}
			}
		case []string:
			valid = true
			for _, item := range values {
				if text(item) == "" {
					valid = false
					break
				}
			}
		}
	}
	if !valid {
		return fmt.Sprintf("%s has an invalid value.", f.path)
	}
	return ""
}

func validateEntry(name string, values map[string]any, def *definition) string {
	if !namePattern.MatchString(name) || name == "credential" {
		return "The authenticator name is invalid."
	}
	if def == nil {
		return fmt.Sprintf(`No plugin of this application provides the authenticator type "%s". Install and register the plugin that does.`, text(values["type"]))
	}
	if enabled, exists := values["enabled"]; exists {
		if _, ok := enabled.(bool); !ok {
			return "enabled must be a boolean."
		}
	}
	for _, f := range def.fields {
		value := values[f.path]
		if problem := checkField(f, value); problem != "" {
			return problem
		}
		if values["enabled"] != false && f.required && (value == nil || f.kind == "string" && text(value) == "") {
			return f.path + " is required."
		}
	}
	if def.id == "oidc" && values["enabled"] != false && text(values["discoveryUrl"]) == "" && (text(values["authorizationUrl"]) == "" || text(values["tokenUrl"]) == "") {
		return "Set discoveryUrl, or both authorizationUrl and tokenUrl."
	}
	return ""
}

type authenticator struct {
	name, kind, id, label, status, problem string
	values                                 map[string]any
	built                                  *extensionBuild
}

func (s *service) compile(state snapshot) []authenticator {
	names := s.names(state)
	entries := make([]authenticator, 0, len(names))
	owners := map[string]string{}
	accepted := map[string][][2]any{}
	for _, name := range names {
		values := s.entry(state, name)
		if len(values) == 0 {
			continue
		}
		kind := text(values["type"])
		a := authenticator{name: name, kind: kind, id: name, label: text(values["label"]), values: values, status: "active"}
		if kind == "social" {
			a.id = text(values["provider"])
		}
		if a.label == "" {
			a.label = socialNames[a.id]
			if kind != "social" || a.label == "" {
				a.label = title(name)
			}
		}
		def := state.definition(kind)
		if values["enabled"] == false {
			a.status = "disabled"
		} else if a.problem = validateEntry(name, values, def); a.problem != "" {
			a.status = "error"
		} else if def.extension != nil {
			if a.problem = s.buildType(def, &a, accepted, owners); a.problem != "" {
				a.status = "error"
			}
		}
		if isProvider(kind) && strings.Contains(a.label, valueString(values["clientSecret"])) && valueString(values["clientSecret"]) != "" {
			a.label = title(name)
		}
		if isProvider(kind) && a.status == "active" && reservedProvider(s.cfg, a.id) {
			a.status, a.problem = "error", "The provider ID belongs to another sign-in method."
		}
		if typeOf(kind) != nil && a.status == "active" {
			key := kind
			if isProvider(kind) {
				key = "provider/" + a.id
			}
			if other := owners[key]; other != "" {
				a.status = "error"
				a.problem = "Conflicts with authenticator " + other + "."
			} else {
				owners[key] = name
			}
		}
		entries = append(entries, a)
	}
	return entries
}

func title(value string) string {
	parts := strings.Split(value, "-")
	for index, part := range parts {
		if len(part) > 0 {
			parts[index] = strings.ToUpper(part[:1]) + part[1:]
		}
	}
	return strings.Join(parts, " ")
}

func isProvider(kind string) bool { return kind == "oidc" || kind == "social" }

func reservedProvider(cfg config.Config, id string) bool {
	if id == "credential" {
		return true
	}
	if cfg.HasPlugin("auth-ldap") {
		ldap := text(cfg.Setting("ldap.providerId").Value)
		if ldap == "" {
			ldap = "ldap"
		}
		return id == ldap
	}
	return false
}

type provider struct {
	id, name, kind string
	managed        *authenticator
	values         map[string]any
	missing        []string
}

func providers(cfg config.Config, entries []authenticator) []provider {
	byID := map[string]provider{}
	if plugins, ok := cfg.Auth.Settings["plugins"].([]any); ok {
		for _, value := range plugins {
			plugin, _ := value.(map[string]any)
			if plugin["id"] != "generic-oauth" {
				continue
			}
			options, _ := plugin["options"].(map[string]any)
			list, _ := options["config"].([]any)
			for _, raw := range list {
				values, _ := raw.(map[string]any)
				id := text(values["providerId"])
				if id == "" {
					continue
				}
				name := text(values["name"])
				if name == "" {
					name = id
				}
				byID[id] = provider{id: id, name: name, kind: "oidc", values: values, missing: missingProvider(id, "oidc", values)}
			}
		}
	}
	if social, ok := cfg.Auth.Settings["socialProviders"].(map[string]any); ok {
		for id, raw := range social {
			values, _ := raw.(map[string]any)
			if values == nil || values["enabled"] == false || byID[id].id != "" {
				continue
			}
			name := socialNames[id]
			if name == "" {
				name = id
			}
			byID[id] = provider{id: id, name: name, kind: "social", values: values, missing: missingProvider(id, "social", values)}
		}
	}
	for index := range entries {
		a := &entries[index]
		if a.built != nil {
			for _, p := range a.built.bound {
				if _, ok := byID[p.id]; !ok {
					p.managed = a
					byID[p.id] = p
				}
			}
			continue
		}
		if a.status != "active" || !isProvider(a.kind) || byID[a.id].id != "" {
			continue
		}
		byID[a.id] = provider{id: a.id, name: a.label, kind: a.kind, managed: a, values: a.values}
	}
	result := make([]provider, 0, len(byID))
	for _, value := range byID {
		if !reservedProvider(cfg, value.id) {
			result = append(result, value)
		}
	}
	slices.SortFunc(result, func(a, b provider) int { return strings.Compare(a.id, b.id) })
	return result
}

func missingProvider(id, kind string, values map[string]any) []string {
	missing := []string{}
	clientID := "clientId"
	if id == "tiktok" {
		clientID = "clientKey"
	}
	if text(values[clientID]) == "" {
		missing = append(missing, clientID)
	}
	auth, _ := values["tokenEndpointAuth"].(map[string]any)
	method := text(auth["method"])
	if method == "" {
		method = text(values["tokenEndpointAuthMethod"])
	}
	if method == "private_key_jwt" {
		missing = append(missing, "tokenEndpointAuth.getClientAssertion")
	} else if method != "none" && text(values["clientSecret"]) == "" {
		missing = append(missing, "clientSecret")
	}
	if kind == "oidc" && text(values["discoveryUrl"]) == "" {
		if text(values["authorizationUrl"]) == "" {
			missing = append(missing, "discoveryUrl")
		} else if text(values["tokenUrl"]) == "" {
			missing = append(missing, "tokenUrl")
		}
	}
	return missing
}

// SignIn returns public sign-in entries available from the effective configuration.
func SignIn(ctx context.Context, db *sql.DB, cfg config.Config, locale string, hooks ...Hooks) ([]map[string]any, error) {
	d, err := newService(db, cfg, hooks).directory(ctx, locale, false)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(d.Public, func(item map[string]any) bool {
		id := text(item["provider"])
		if id == "" {
			id = text(item["name"])
		}
		return slices.Contains(d.Hidden, id)
	}), nil
}
