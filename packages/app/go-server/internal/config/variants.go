package config

import (
	"encoding/json"
	"fmt"
	"iter"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
)

type PluginVariant struct {
	Owner, Bundle, Section, Group, Variant, By string
	Fields, Secret, Reserved, Writable         []string
	Aliases                                    map[string]string
	SecretRules                                map[string]variantRule
	problems                                   map[string]string
	Isolated                                   bool
	Validators                                 int
}

type variantRule struct {
	Type     string `json:"type"`
	Required bool   `json:"required"`
	Enum     []any  `json:"enum"`
}

func (v PluginVariant) secretProblem(field string, value any) string {
	if canonical, ok := v.Aliases[field]; ok {
		field = canonical
	}
	rule, ok := v.SecretRules[field]
	if !ok || value == nil {
		return ""
	}
	kind, empty := "number", false
	switch raw := value.(type) {
	case string:
		kind, empty = "string", strings.TrimSpace(raw) == ""
	case bool:
		kind = "boolean"
	case []any:
		kind, empty = "array", len(raw) == 0
	case map[string]any:
		kind, empty = "object", len(raw) == 0
	}
	if rule.Required && empty {
		return "is required."
	}
	if rule.Type != "" && rule.Type != kind {
		return "must have type " + rule.Type + "."
	}
	if rule.Enum != nil {
		data, err := json.Marshal(value)
		var normalized any
		if err != nil || json.Unmarshal(data, &normalized) != nil || !slices.ContainsFunc(rule.Enum, func(option any) bool { return reflect.DeepEqual(option, normalized) }) {
			return "must be an allowed value."
		}
	}
	return ""
}

// Retain only diagnostics. The validator receives neither the secret nor its serialized representation.
func (v *PluginVariant) checkSecrets(values map[string]any) {
	if len(v.SecretRules) == 0 {
		return
	}
	for name, raw := range record(at(values, v.Path())) {
		check := func(field string) {
			if problem := v.secretProblem(field, at(record(raw), field)); problem != "" {
				if v.problems == nil {
					v.problems = map[string]string{}
				}
				v.problems[name+"."+field] = problem
			}
		}
		for field := range v.SecretRules {
			check(field)
		}
		for alias, field := range v.Aliases {
			if _, ok := v.SecretRules[field]; ok {
				check(alias)
			}
		}
	}
}

func (v PluginVariant) Path() string {
	return strings.TrimSuffix(v.Section+"."+v.Group, ".*")
}

func variantSegment(name string) bool {
	return displaySegment.MatchString(name) && name != "constructor" && name != "prototype" && name != "__proto__"
}

func (v PluginVariant) validBinding() bool {
	scope, pkg, _ := strings.Cut(v.Owner, "/")
	if !strings.HasPrefix(scope, "@") || !displaySegment.MatchString(scope[1:]) || !displaySegment.MatchString(pkg) ||
		(v.Bundle != "routes.js" && v.Bundle != "repository.js") || !variantSegment(v.Section) || !variantSegment(v.Variant) || !variantSegment(v.By) || v.Validators < 0 || v.Fields == nil {
		return false
	}
	if v.Group != "*" {
		group, ok := strings.CutSuffix(v.Group, ".*")
		if !ok {
			return false
		}
		for segment := range strings.SplitSeq(group, ".") {
			if !variantSegment(segment) {
				return false
			}
		}
	}
	paths := make(map[string]bool, len(v.Fields)+len(v.Aliases))
	for _, field := range v.Fields {
		if paths[field] {
			return false
		}
		paths[field] = true
	}
	for index, field := range v.Writable {
		if !paths[field] || slices.Contains(v.Writable[:index], field) {
			return false
		}
	}
	if len(v.Secret) != len(v.SecretRules) {
		return false
	}
	for index, field := range v.Secret {
		if _, ok := v.SecretRules[field]; !ok || !paths[field] || slices.Contains(v.Secret[:index], field) {
			return false
		}
	}
	for alias, target := range v.Aliases {
		if _, chained := v.Aliases[target]; chained || !paths[target] || paths[alias] {
			return false
		}
		paths[alias] = true
	}
	for path := range paths {
		var prefix string
		for part := range strings.SplitSeq(path, ".") {
			if !variantSegment(part) || prefix == "" && part == v.By || paths[prefix] {
				return false
			}
			prefix = joinSetting(prefix, part)
		}
	}
	return true
}

func loadPluginVariants(code string) ([]PluginVariant, error) {
	data, err := readOptional(filepath.Join(code, "runtime", "config-variants.json"))
	if err != nil || data == nil {
		return nil, err
	}
	var variants []PluginVariant
	if err := json.Unmarshal(data, &variants); err != nil {
		return nil, fmt.Errorf("invalid configuration variant metadata: %w", err)
	}
	seen := make(map[[2]string]bool)
	bundles := make(map[string]string)
	for _, v := range variants {
		key := [2]string{v.Path(), v.Variant}
		if !v.validBinding() || seen[key] || bundles[v.Owner] != "" && bundles[v.Owner] != v.Bundle {
			return nil, fmt.Errorf("invalid configuration variant binding")
		}
		seen[key], bundles[v.Owner] = true, v.Bundle
	}
	return variants, nil
}

func variantSecret(variants []PluginVariant, path string) bool {
	for _, v := range variants {
		rest, ok := strings.CutPrefix(path, v.Path()+".")
		if !ok {
			continue
		}
		_, field, _ := strings.Cut(rest, ".")
		if slices.Contains(v.Secret, field) || slices.Contains(v.Secret, v.Aliases[field]) {
			return true
		}
	}
	return false
}

type authenticatorPeer struct {
	Name  string         `json:"name"`
	Entry map[string]any `json:"entry"`
}

type VariantInput struct {
	Owner       string                 `json:"owner"`
	Section     string                 `json:"section"`
	Group       string                 `json:"group"`
	Variant     string                 `json:"variant"`
	Name        string                 `json:"name"`
	Validators  int                    `json:"validators"`
	Fields      []string               `json:"fields"`
	Writable    []string               `json:"writable"`
	Aliases     map[string]string      `json:"aliases"`
	SecretRules map[string]variantRule `json:"secretRules"`
	Entry       map[string]any         `json:"entry"`
	Deployed    map[string]any         `json:"deployed"`
	Stored      map[string]any         `json:"stored"`
	Provided    map[string]any         `json:"provided"`
	Problems    map[string]string      `json:"problems,omitempty"`
	Peers       []authenticatorPeer    `json:"peers,omitempty"`
}

func (c Config) HasPluginVariants() bool { return len(c.variants) > 0 }

func (c Config) PluginVariants() []PluginVariant { return c.variants }

// MaskVariantValue applies the same credential and URL rules to live provider settings as to configuration checks.
func (c Config) MaskVariantValue(path string, value any) any {
	if c.variantInspection == nil {
		return Redacted
	}
	return c.variantInspection.Mask(path, value)
}

func lookupField(values map[string]any, path string) (any, bool) {
	for {
		key, tail, nested := strings.Cut(path, ".")
		value, present := values[key]
		if !nested || !present {
			return value, present
		}
		values, path = record(value), tail
	}
}

// VariantInputs visits entries in configuration order, regardless of which variant each uses.
func (c Config) VariantInputs(snapshot StoreSnapshot) iter.Seq2[PluginVariant, VariantInput] {
	return func(yield func(PluginVariant, VariantInput) bool) {
		var groups []string
		variantsByGroup := make(map[string][]PluginVariant)
		for _, variant := range c.variants {
			group := variant.Path()
			if len(variantsByGroup[group]) == 0 {
				groups = append(groups, group)
			}
			variantsByGroup[group] = append(variantsByGroup[group], variant)
		}
		for _, group := range groups {
			type binding struct {
				index int
				input VariantInput
			}
			var authenticators []binding
			var peers [][]authenticatorPeer
			if group == "auth.authenticators" {
				peers = make([][]authenticatorPeer, len(variantsByGroup[group]))
			}
			for _, name := range c.variantEntryNames(group, snapshot) {
				path := group + "." + name
				if c.variantInspection.PublicPath(path) != path || c.variantInspection.IsSensitive(path) || strings.Contains(name, ".") {
					continue
				}
				for index, variant := range variantsByGroup[group] {
					if slices.Contains(variant.Reserved, name) {
						continue
					}
					input, matches := c.variantInput(variant, name, path, snapshot)
					if !matches {
						continue
					}
					if peers != nil {
						authenticators = append(authenticators, binding{index, input})
						peers[index] = append(peers[index], authenticatorPeer{name, input.Entry})
					} else if !yield(variant, input) {
						return
					}
				}
			}
			for _, auth := range authenticators {
				auth.input.Peers = peers[auth.index]
				if !yield(variantsByGroup[group][auth.index], auth.input) {
					return
				}
			}
		}
	}
}

func (c Config) variantEntryNames(prefix string, snapshot StoreSnapshot) []string {
	i := c.variantInspection
	names := make(map[string]bool)
	for name := range record(at(i.Deployment, prefix)) {
		names[name] = true
	}
	for path := range snapshot.Entries {
		if rest, ok := strings.CutPrefix(path, prefix+"."); ok {
			name, _, _ := strings.Cut(rest, ".")
			names[name] = true
		}
	}
	for path := range i.Variables {
		if rest, ok := strings.CutPrefix(path, prefix+"."); ok {
			name, _, _ := strings.Cut(rest, ".")
			names[name] = true
		}
	}
	var ordered []string
	switch prefix {
	case "notification.channels":
		ordered = c.NotificationChannelOrder()
	case "auth.authenticators":
		ordered = c.AuthenticatorOrder()
	}
	var entries []string
	for _, name := range ordered {
		if names[name] {
			entries = append(entries, name)
			delete(names, name)
		}
	}
	return append(entries, slices.Sorted(maps.Keys(names))...)
}

// Only projected fields cross the VM boundary. A sealed setting contributes presence, never its envelope.
func (c Config) variantInput(v PluginVariant, name, path string, snapshot StoreSnapshot) (VariantInput, bool) {
	i := c.variantInspection
	input := VariantInput{Owner: v.Owner, Section: v.Section, Group: v.Group, Variant: v.Variant, Name: name, Validators: v.Validators,
		Fields: v.Fields, Aliases: v.Aliases, SecretRules: v.SecretRules, Writable: v.Writable,
		Entry: map[string]any{}, Deployed: map[string]any{}, Stored: map[string]any{}, Provided: map[string]any{}}
	replaced := false
	project := func(field string) {
		key := path + "." + field
		value, present := lookupField(i.Effective, key)
		problem := v.problems[name+"."+field]
		if deployed, ok := lookupField(i.Deployment, key); ok {
			set(input.Deployed, field, deployed)
			set(input.Provided, field, true)
		}
		variable := i.Variables[key] != ""
		if variable {
			set(input.Provided, field, true)
		}
		if replaced && !variable {
			present = false
		}
		canonical := field
		if target := v.Aliases[field]; target != "" {
			canonical = target
		}
		if stored, ok := snapshot.Entries[key]; ok && (field == v.By || slices.Contains(v.Writable, canonical)) {
			set(input.Stored, field, true)
			set(input.Provided, field, true)
			if !variable {
				present = true
				var raw any
				problem = ""
				if stored.Sealed || json.Unmarshal(stored.Value, &raw) != nil {
					value = Redacted
				} else {
					value = i.Mask(key, raw)
					problem = v.secretProblem(field, raw)
				}
			}
		}
		if present {
			set(input.Entry, field, value)
			if problem != "" {
				if input.Problems == nil {
					input.Problems = map[string]string{}
				}
				input.Problems[field] = problem
			}
		}
	}
	project(v.By)
	if input.Entry[v.By] != v.Variant {
		return VariantInput{}, false
	}
	if _, ok := input.Stored[v.By]; ok {
		deployed, _ := lookupField(i.Base, path+"."+v.By)
		replaced = deployed != input.Entry[v.By]
	}
	for _, field := range v.Fields {
		project(field)
	}
	for alias := range v.Aliases {
		project(alias)
	}
	return input, true
}
