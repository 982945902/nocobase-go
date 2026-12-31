package configcli

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"nocobase.local/server/internal/config"
)

type namedField struct {
	group             namedGroup
	name, root, field string
}

func (r rules) named(path string) (namedField, bool) {
	section, _, _ := strings.Cut(path, ".")
	for _, group := range r[section].NamedEntries {
		rest, ok := strings.CutPrefix(path, group.Path+".")
		if !ok {
			continue
		}
		name, field, _ := strings.Cut(rest, ".")
		return namedField{group: group, name: name, root: group.Path + "." + name, field: field}, true
	}
	return namedField{}, false
}

func effectivePolicy(rules rules, path string, snapshot config.StoreSnapshot, i *config.Inspection) policy {
	n, ok := rules.named(path)
	if !ok || n.field == "" {
		return rules.policy(path, i)
	}
	selected := n.selector(snapshot, i)
	p := rules.selectedPolicy(path, i, selected)
	if n.field == n.group.Discriminator && n.group.Writable && entryName(n.group, n.name) && !slices.Contains(n.group.Protected, n.name) && (p.reason == "variantKey" || p.locked) {
		_, p.acceptsStored = n.group.Variants[selected]
	}
	return p
}

func (n namedField) selector(snapshot config.StoreSnapshot, i *config.Inspection) string {
	path := n.root + "." + n.group.Discriminator
	selected, _ := valueAt(i.Effective, path)
	name, _ := selected.(string)
	if variableFor(i, path) == "" {
		if stored, ok := snapshot.Entries[path]; ok && !stored.Sealed {
			var next string
			if json.Unmarshal(stored.Value, &next) == nil {
				name = next
			}
		}
	}
	return name
}

func expandNamed(changes []change, snapshot config.StoreSnapshot, i *config.Inspection, rules rules, plugins []config.PluginVariant, storedPaths func() []string) ([]change, *failure) {
	changes = dedupeChanges(changes)
	out := make([]change, 0, len(changes))
	roots := map[string]bool{}
	for _, change := range changes {
		if n, ok := rules.named(change.path); ok && n.field == "" {
			roots[n.root] = true
		}
	}
	for _, input := range changes {
		n, ok := rules.named(input.path)
		if !ok {
			out = append(out, input)
			continue
		}
		if !n.group.Writable || !entryName(n.group, n.name) || slices.Contains(n.group.Protected, n.name) || rules.policy(n.root, i).locked {
			return nil, storeReadOnly(i, input.path)
		}
		selector := n.selector(snapshot, i)
		if n.field != "" {
			if roots[n.root] {
				return nil, fail(2, "CONFIG_TYPE_MISMATCH", "Write a named entry as a whole or write its individual fields.")
			}
			p := rules.selectedPolicy(input.path, i, selector)
			if !p.writable || selector == "" {
				return nil, namedRefusal(i, input.path, p.reason)
			}
			input.policy = &p
			out = append(out, input)
			continue
		}
		retained := map[string]bool{}
		if !input.unset {
			values, ok := input.value.(object)
			if !ok {
				return nil, namedType()
			}
			selected, _ := values[n.group.Discriminator].(string)
			variant, ok := n.group.Variants[selected]
			if !ok {
				return nil, namedType()
			}
			fields := map[string]any{}
			if !flattenNamed("", values, fields) {
				return nil, namedType()
			}
			if selected != selector {
				current, _ := valueAt(i.Effective, n.root)
				var locked string
				walkLeaves(n.root, current, func(path string, _ any) {
					if locked == "" && rules.selectedPolicy(path, i, selector).locked {
						locked = path
					}
				})
				if locked != "" {
					return nil, namedRefusal(i, locked, "locked")
				}
			}
			if !slices.ContainsFunc(plugins, func(v config.PluginVariant) bool { return v.Path() == n.group.Path && v.Variant == selected }) {
				for _, field := range variant.Fields {
					if field.Required && field.Default == nil && fields[field.Path] == nil {
						existing, _ := valueAt(i.Deployment, n.root+"."+field.Path)
						if selected != selector || existing == nil {
							return nil, namedType()
						}
					}
				}
			}
			for _, field := range orderedChangeKeys(fields, input.order) {
				value := fields[field]
				path := n.root + "." + field
				p := rules.selectedPolicy(path, i, selected)
				if p.locked {
					return nil, namedRefusal(i, path, "locked")
				}
				if field == n.group.Discriminator && p.reason == "variantKey" {
					p.writable = true
				}
				if !p.writable {
					return nil, storeReadOnly(i, n.root)
				}
				if value == config.Redacted && i.IsSensitive(path) {
					if selected != selector {
						return nil, namedType()
					}
					if _, ok := snapshot.Entries[path]; !ok {
						if _, ok := valueAt(i.Effective, path); !ok {
							return nil, namedType()
						}
					}
					retained[path] = true
					continue
				}
				retained[path] = true
				out = append(out, change{path: path, value: value, policy: &p})
			}
		}
		for _, path := range storedPaths() {
			if !matches(path, []string{n.root}) || retained[path] {
				continue
			}
			if rules.selectedPolicy(path, i, selector).locked {
				return nil, namedRefusal(i, path, "locked")
			}
			out = append(out, change{path: path, unset: true, policy: &policy{known: true, writable: true, apply: n.group.Apply}})
		}
	}
	return out, nil
}

var namedKey = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func flattenNamed(prefix string, input object, out object) bool {
	if len(input) == 0 {
		return false
	}
	for key, value := range input {
		if !namedKey.MatchString(key) || !validPath(key) {
			return false
		}
		path := key
		if prefix != "" {
			path = prefix + "." + key
		}
		if !validPath(path) {
			return false
		}
		if child, ok := value.(object); ok {
			if !flattenNamed(path, child, out) {
				return false
			}
			continue
		}
		out[path] = value
	}
	return true
}

func namedType() *failure {
	return fail(2, "CONFIG_TYPE_MISMATCH", "Supply a complete named entry with a supported discriminator and fields.")
}

func storeReadOnly(i *config.Inspection, path string) *failure {
	return namedRefusal(i, path, "notWritable")
}

func namedRefusal(i *config.Inspection, path, reason string) *failure {
	if reason == "" {
		reason = "notWritable"
	}
	f := fail(2, "CONFIG_PATH_NOT_WRITABLE", "The requested configuration path is not writable in the runtime store.")
	f.Details = object{"paths": []object{{"path": i.PublicPath(path), "reason": reason}}}
	f.Suggestions = []any{"Pass --target file to write config.yml offline."}
	return f
}

func groupImported(changes []change, rules rules) ([]change, *failure) {
	seen := map[string]bool{}
	for _, c := range changes {
		seen[c.path] = true
	}
	roots := map[string]object{}
	out := make([]change, 0, len(changes))
	for _, c := range changes {
		n, ok := rules.named(c.path)
		if !ok || n.field == "" || !seen[n.root+"."+n.group.Discriminator] {
			out = append(out, c)
			continue
		}
		if roots[n.root] == nil {
			roots[n.root] = object{}
		}
		parent := roots[n.root]
		parts := strings.Split(n.field, ".")
		for _, part := range parts[:len(parts)-1] {
			child, ok := parent[part]
			if !ok {
				child = object{}
				parent[part] = child
			}
			parent, ok = child.(object)
			if !ok {
				return nil, namedType()
			}
		}
		key := parts[len(parts)-1]
		if _, exists := parent[key]; exists {
			return nil, namedType()
		}
		parent[key] = c.value
	}
	for _, path := range sortedKeys(roots) {
		out = append(out, change{path: path, value: roots[path]})
	}
	return out, nil
}
