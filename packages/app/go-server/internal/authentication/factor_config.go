package authentication

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
)

type factorPolicy struct {
	active, disabled bool
	issuer           string
	trustDays        int
}

type factorOverrides map[string]map[string]any

func (o *factorOverrides) add(path string, raw []byte) {
	path, found := strings.CutPrefix(path, "auth.authenticators.")
	name, field, split := strings.Cut(path, ".")
	if !found || !split || name == "" {
		return
	}
	switch field {
	case "type", "enabled", "issuer", "trustDeviceDays":
	default:
		return
	}
	var value any
	if json.Unmarshal(raw, &value) != nil {
		value = struct{}{}
	}
	if *o == nil {
		*o = make(factorOverrides)
	}
	if (*o)[name] == nil {
		(*o)[name] = make(map[string]any)
	}
	(*o)[name][field] = value
}

func (s *Service) factorPolicy(overrides factorOverrides) factorPolicy {
	if !s.factorSchema {
		return factorPolicy{}
	}
	entries := s.options.factorAuthenticators
	if len(overrides) != 0 {
		entries = maps.Clone(entries)
		if entries == nil {
			entries = make(map[string]map[string]any, len(overrides))
		}
		for name, fields := range overrides {
			entry := maps.Clone(entries[name])
			if entry == nil {
				entry = make(map[string]any, len(fields))
			}
			maps.Copy(entry, fields)
			entries[name] = entry
		}
	}
	policy := factorPolicy{}
	invalid := false
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		entry := entries[name]
		if entry["type"] != "two-factor" {
			continue
		}
		if entry["enabled"] == false {
			policy.disabled = true
			continue
		}
		issuer, issuerOK := entry["issuer"].(string)
		days, daysOK := factorDays(entry["trustDeviceDays"])
		if (entry["enabled"] != nil && entry["enabled"] != true) || (entry["issuer"] != nil && !issuerOK) || !daysOK {
			invalid = true
			continue
		}
		issuer = strings.TrimSpace(issuer)
		if issuer == "" {
			issuer = "NocoBase"
		}
		return factorPolicy{active: true, issuer: issuer, trustDays: days}
	}
	policy.disabled = policy.disabled && !invalid
	return policy
}

func factorDays(value any) (int, bool) {
	switch days := value.(type) {
	case nil:
		return 30, true
	case int:
		return days, days >= 0 && days <= 365
	case float64:
		if days >= 0 && days <= 365 && days == float64(int(days)) {
			return int(days), true
		}
	}
	return 0, false
}
