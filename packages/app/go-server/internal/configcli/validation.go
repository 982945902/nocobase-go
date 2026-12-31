package configcli

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strings"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/notifyproviders"
	"nocobase.local/server/internal/tsvariants"
)

type configIssue struct {
	level, path, message, fix string
}

func validationIssues(cfg config.Config, rules rules, inspection *config.Inspection) []configIssue {
	issues := namedIssues(cfg, rules, inspection)
	if hasPlaceholderKey(cfg) {
		issues = append(issues, configIssue{"error", "secrets", "[redacted] is still the placeholder from config.example.yml.", "Generate a [redacted] with: openssl rand -hex 32, and put it first in secrets.keys with a version above every other."})
	}
	return issues
}

func pluginIssues(ctx context.Context, cfg config.Config, snapshot config.StoreSnapshot, changes map[string]config.StoreChange, previous *config.Config) []configIssue {
	var issues []configIssue
	var known map[[2]string]bool
	for _, issue := range tsvariants.Validate(ctx, cfg, snapshot, changes) {
		if previous != nil && issue.Isolated && issue.Level == "error" {
			if known == nil {
				known = make(map[[2]string]bool)
				for _, prior := range tsvariants.Validate(ctx, *previous, snapshot, nil) {
					if prior.Isolated {
						known[[2]string{prior.Path, prior.Message}] = true
					}
				}
			}
			if known[[2]string{issue.Path, issue.Message}] {
				issue.Level = "warning"
			}
		}
		issues = append(issues, configIssue{issue.Level, issue.Path, issue.Message, issue.Fix})
	}
	return issues
}

func hasPlaceholderKey(cfg config.Config) bool {
	for _, key := range cfg.SecretKeys {
		if isPlaceholderSecret(key.Key) {
			return true
		}
	}
	return false
}

func isPlaceholderSecret(value string) bool {
	return strings.TrimSpace(value) == "replace-with-a-unique-secret"
}

func variantPattern(section, path string) string {
	if path == section {
		return "*"
	}
	return strings.TrimPrefix(path, section+".") + ".*"
}

// Validate the declared named entries against the effective configuration. Only
// explicitly configured fields are diagnosed when a variant replaces defaults.
func namedIssues(cfg config.Config, rules rules, inspection *config.Inspection) []configIssue {
	var issues []configIssue
	sections := sortedKeys(rules)
	if len(rules["database"].NamedEntries) > 0 {
		sections = append([]string{"database"}, slices.DeleteFunc(sections, func(name string) bool { return name == "database" })...)
	}
	for _, section := range sections {
		var scoped []configIssue
		for _, group := range rules[section].NamedEntries {
			groupValue, _ := valueAt(inspection.Effective, group.Path)
			entries, _ := groupValue.(object)
			aliases := rules[section].Variants[variantPattern(section, group.Path)].Aliases
			var names []string
			var accepted map[string]string
			var channels object
			if group.Path == "notification.channels" {
				channels, _ = cfg.Setting(group.Path).Value.(object)
			}
			if group.Path == "auth.authenticators" {
				names = cfg.AuthenticatorOrder()
				accepted = make(map[string]string)
			} else {
				names = sortedKeys(entries)
				if channels != nil {
					order := cfg.NotificationChannelOrder()
					rank := make(map[string]int, len(order))
					for index, name := range order {
						rank[name] = index + 1
					}
					slices.SortStableFunc(names, func(a, b string) int { return cmp.Compare(rank[a], rank[b]) })
				}
			}
			for _, name := range names {
				path := group.Path + "." + name
				if inspection.PublicPath(path) != path {
					continue
				}
				entry, _ := entries[name].(object)
				if accepted != nil {
					entry = cfg.Auth.Authenticators[name]
				} else if channels != nil {
					entry, _ = channels[name].(object)
					if entry == nil {
						continue
					}
					if _, err := notifyproviders.DeploymentChannel(cfg, name, entry); err != nil {
						scoped = append(scoped, configIssue{"error", path, err.Error(), ""})
					}
				}
				selector, _ := entry[group.Discriminator].(string)
				if _, present := entry[group.Discriminator]; !present {
					for _, kind := range sortedKeys(aliases) {
						for alias, target := range aliases[kind] {
							if target == group.Discriminator && entry[alias] == kind {
								selector = kind
							}
						}
					}
				}
				variant, known := group.Variants[selector]
				if group.Path == "database.connections" && strings.TrimSpace(selector) == "" {
					issues = append(issues, configIssue{"error", path + ".dialect", "is not set.", ""})
				}
				if !known {
					continue
				}
				fields := map[string]bool{group.Discriminator: true}
				plugin := slices.ContainsFunc(cfg.PluginVariants(), func(v config.PluginVariant) bool {
					return v.Variant == selector && v.Path() == group.Path
				})
				var aliasFor map[string]string
				if len(aliases[selector]) > 0 {
					aliasFor = make(map[string]string)
					for _, alias := range sortedKeys(aliases[selector]) {
						target := aliases[selector][alias]
						if aliasFor[target] == "" {
							aliasFor[target] = alias
						}
						root, _, _ := strings.Cut(alias, ".")
						fields[root] = true
					}
				}
				for _, field := range variant.Fields {
					root, _, _ := strings.Cut(field.Path, ".")
					fields[root] = true
					if plugin || channels != nil && aliases[selector]["provider"] == group.Discriminator {
						continue
					}
					value, present := valueAt(entry, field.Path)
					if !present && aliasFor[field.Path] != "" {
						value, _ = valueAt(entry, aliasFor[field.Path])
					}
					message := ""
					switch {
					case field.Required && emptyConfigValue(value):
						message = "is required."
					case section == "database" || value == nil || value == config.Redacted:
						continue
					case field.Type != "" && field.Type != "unknown" && valueKind(value) != field.Type:
						message = "must have type " + field.Type + "."
					case !validValue(policy{kind: "unknown", enum: field.Enum}, value):
						message = "must be an allowed value."
					default:
						continue
					}
					fieldPath := path + "." + field.Path
					fix := "pnpm nocobase config set " + fieldPath + "=<value>"
					if field.Secret {
						fix = "pnpm nocobase config set --from-env " + fieldPath + "=ENV_NAME"
					}
					scoped = append(scoped, configIssue{"error", fieldPath, message, fix})
				}
				keys := sortedKeys(entry)
				slices.SortStableFunc(keys, func(a, b string) int {
					return cmp.Compare(inspection.FieldOrder(path, a), inspection.FieldOrder(path, b))
				})
				for _, key := range keys {
					fieldPath := path + "." + key
					_, deployed := valueAt(inspection.Deployment, fieldPath)
					if !fields[key] && deployed && inspection.PublicPath(fieldPath) == fieldPath {
						issues = append(issues, configIssue{"warning", fieldPath, "does not belong to " + group.Discriminator + "=" + selector + ".", ""})
					}
				}
				if accepted != nil {
					scoped = authenticatorIssues(scoped, accepted, inspection, path, name, selector, entry)
				}
			}
		}
		issues = append(issues, scoped...)
	}
	return issues
}

func emptyConfigValue(value any) bool {
	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v) == ""
	case []any:
		return len(v) == 0
	case object:
		return len(v) == 0
	}
	return value == nil
}

func authenticatorIssues(issues []configIssue, accepted map[string]string, inspection *config.Inspection, path, name, kind string, entry object) []configIssue {
	if entry["enabled"] != false {
		var conflict string
		switch kind {
		case "username", "bearer", "two-factor", "device-authorization", "api-key":
			if first := accepted[kind]; first != "" {
				conflict = fmt.Sprintf(`Only one "%s" authenticator can be enabled, and "%s" already is.`, kind, first)
			} else {
				accepted[kind] = name
			}
		case "social":
			raw, exists := entry["provider"]
			provider, ok := raw.(string)
			if ok || raw == nil {
				key := "social/string/" + provider
				if !exists {
					key, provider = "social/undefined", "undefined"
				} else if raw == nil {
					key, provider = "social/null", "null"
				}
				if accepted[key] != "" {
					conflict = fmt.Sprintf(`Social provider "%s" can only be enabled once.`, inspection.Mask(path+".provider", provider))
				} else {
					accepted[key] = name
				}
			}
		}
		if conflict != "" {
			issues = append(issues, configIssue{"error", path, conflict, "Set " + path + ".enabled to false, or disable the authenticator it conflicts with."})
		}
	}
	var list string
	switch kind {
	case "two-factor":
		var invalid bool
		switch days := entry["trustDeviceDays"].(type) {
		case float64:
			invalid = days != math.Trunc(days) || days < 0 || days > 365
		case int:
			invalid = days < 0 || days > 365
		case int64:
			invalid = days < 0 || days > 365
		case uint64:
			invalid = days > 365
		}
		if invalid {
			issues = append(issues, configIssue{"error", path + ".trustDeviceDays", "must be a whole number of days from 0 to 365.", ""})
		}
	case "oidc":
		issues = appendOIDCIssues(issues, path, entry)
		list = "scopes"
	case "device-authorization":
		list = "clientIds"
	}
	if items, ok := entry[list].([]any); list != "" && ok {
		for _, item := range items {
			if text, _ := item.(string); strings.TrimSpace(text) == "" {
				issues = append(issues, configIssue{"error", path + "." + list, "must be a list of non-empty texts.", ""})
				break
			}
		}
	}
	return issues
}

func appendOIDCIssues(issues []configIssue, path string, entry object) []configIssue {
	missing := func(key string) bool {
		value := entry[key]
		return value == nil || value == "" || value == false || value == float64(0) || value == 0 || value == int64(0)
	}
	if missing("discoveryUrl") && (missing("authorizationUrl") || missing("tokenUrl")) {
		issues = append(issues, configIssue{"error", path + ".discoveryUrl", "Set discoveryUrl, or both authorizationUrl and tokenUrl.", ""})
	}
	for _, name := range []string{"discoveryUrl", "authorizationUrl", "tokenUrl", "userInfoUrl"} {
		text, ok := entry[name].(string)
		if !ok || text == "" || text == config.Redacted {
			continue
		}
		address, err := url.Parse(strings.TrimSpace(text))
		if err != nil || address.Host == "" || address.Scheme != "http" && address.Scheme != "https" {
			issues = append(issues, configIssue{"error", path + "." + name, "must be a complete http or https URL.", ""})
		}
	}
	return issues
}

func invalidEdit(inspection *config.Inspection, issues, existing []configIssue) *failure {
	paths := []object{}
	for _, issue := range issues {
		if issue.level != "error" || strings.HasPrefix(issue.path, "auth.authenticators.") && slices.Contains(existing, issue) {
			continue
		}
		path := inspection.PublicPath(issue.path)
		row := object{"path": path, "reason": "invalid", "message": issue.message}
		if issue.fix != "" && path == issue.path {
			row["fix"] = issue.fix
		}
		paths = append(paths, row)
	}
	if len(paths) == 0 {
		return nil
	}
	f := fail(2, "CONFIG_INVALID", "The changed configuration does not pass its validation.")
	f.Suggestions = []any{object{"message": "Correct the value; --dry-run validates without writing."}}
	f.Details = object{"paths": paths}
	return f
}
