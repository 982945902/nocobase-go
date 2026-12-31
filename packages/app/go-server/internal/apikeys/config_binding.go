package apikeys

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/config"
)

const legacyRulePath = "apiKeys.maxScopedKeyDays"

var ruleDefaults = [...]any{false, 0, 90, 0}

type ruleConfigItem struct {
	Path           string            `json:"path"`
	Value          any               `json:"value"`
	Source         string            `json:"source"`
	Variable       string            `json:"variable,omitempty"`
	BaseValue      any               `json:"baseValue"`
	BaseSource     map[string]string `json:"baseSource"`
	Stored         bool              `json:"stored"`
	StoreValue     any               `json:"storeValue,omitempty"`
	Editable       bool              `json:"editable"`
	ReadonlyReason string            `json:"readonlyReason,omitempty"`
}

type ruleConfigSnapshot struct {
	Revision     string           `json:"revision"`
	StoreEnabled bool             `json:"storeEnabled"`
	Items        []ruleConfigItem `json:"items"`
}

// RulesCall serves only the four API key rules. The host supplies the authenticated actor.
func (s *Service) RulesCall(ctx context.Context, userID, method string, payload json.RawMessage) (json.RawMessage, error) {
	result, err := s.callRuleConfig(ctx, userID, method, payload)
	if err != nil {
		if problem := apierror.Recognize(err); problem != nil {
			return json.Marshal(apierror.Body{Error: problem.Payload("")})
		}
		return nil, err
	}
	return json.Marshal(result)
}

func (s *Service) callRuleConfig(ctx context.Context, userID, method string, payload json.RawMessage) (any, error) {
	if userID == "" || method != "apiKeys.settings.read" && method != "apiKeys.settings.update" {
		return nil, errors.New("invalid API key configuration operation")
	}
	baseline, err := s.ruleConfigBaseline()
	if err != nil {
		return nil, err
	}
	if method == "apiKeys.settings.update" {
		return s.updateRuleConfig(ctx, userID, payload, baseline)
	}
	snapshot, err := s.loadRules(ctx)
	if err != nil {
		return nil, err
	}
	return baseline.withStore(snapshot), nil
}

// Project only known rules, scalar values and public provenance. The former
// name of personalMaxDays is read-only and has no entry in the store allowlist.
func (s *Service) ruleConfigBaseline() (ruleConfigSnapshot, error) {
	baseline := ruleConfigSnapshot{StoreEnabled: s.config.StoreEnabled(), Items: make([]ruleConfigItem, 0, len(rulePaths)+1)}
	for i, path := range rulePaths {
		setting := s.config.Setting(path)
		base, _ := s.config.BaseSource(path)
		value := setting.BaseValue
		if value == nil {
			value = ruleDefaults[i]
		}
		value, valid := ruleConfigScalar(i, value)
		if !valid {
			return ruleConfigSnapshot{}, invalidRuleConfig(path, "The deployment rule is invalid.")
		}
		item := ruleConfigItem{Path: path, Value: value, BaseValue: value, Source: base, BaseSource: map[string]string{"source": base}}
		if setting.Source == "env" {
			item.Source, item.Variable = "env", ruleEnv[i]
			item.Value, valid = ruleConfigScalar(i, setting.Value)
		}
		// The Go service also reads API key rule variables directly from the process.
		if env, found := os.LookupEnv(ruleEnv[i]); found {
			item.Source, item.Variable = "env", ruleEnv[i]
			item.Value, valid = ruleConfigEnv(i, env)
		}
		if !valid {
			return ruleConfigSnapshot{}, invalidRuleConfig(path, "The environment rule is invalid.")
		}
		switch {
		case setting.Locked:
			item.ReadonlyReason = "locked"
		case !baseline.StoreEnabled:
			item.ReadonlyReason = "storeDisabled"
		case item.Source == "env":
			item.ReadonlyReason = "shadowedByEnv"
		default:
			item.Editable = true
		}
		baseline.Items = append(baseline.Items, item)
	}
	if legacy := s.config.Setting(legacyRulePath); legacy.Source == "deployment" {
		value, valid := ruleConfigScalar(1, legacy.BaseValue)
		if !valid {
			return ruleConfigSnapshot{}, invalidRuleConfig(legacyRulePath, "The deployment rule is invalid.")
		}
		baseline.Items = append(baseline.Items, ruleConfigItem{
			Path: legacyRulePath, Value: value, BaseValue: value, Source: "deployment",
			BaseSource: map[string]string{"source": "deployment"}, ReadonlyReason: "notWritable",
		})
	}
	return baseline, nil
}

func ruleConfigScalar(index int, value any) (any, bool) {
	if index == 0 {
		enabled, ok := value.(bool)
		return enabled, ok
	}
	days, ok := daysValue(value)
	return days, ok && validRuleDays(index, days)
}

func ruleConfigEnv(index int, value string) (any, bool) {
	value = strings.TrimSpace(value)
	if index == 0 {
		switch strings.ToLower(value) {
		case "true", "1", "yes", "on":
			return true, true
		case "false", "0", "no", "off":
			return false, true
		default:
			return nil, false
		}
	}
	days, err := strconv.Atoi(value)
	return days, err == nil && validRuleDays(index, days)
}

func storedRuleScalar(index int, entry config.StoreEntry) (any, bool) {
	var value any
	if entry.Sealed || json.Unmarshal(entry.Value, &value) != nil {
		return nil, false
	}
	return ruleConfigScalar(index, value)
}

func (baseline ruleConfigSnapshot) withStore(snapshot config.StoreSnapshot) ruleConfigSnapshot {
	result := baseline
	result.Revision = snapshot.Revision
	result.Items = slices.Clone(baseline.Items)
	for index, path := range rulePaths {
		if value, valid := storedRuleScalar(index, snapshot.Entries[path]); valid {
			item := &result.Items[index]
			item.StoreValue, item.Stored = value, true
			if item.Source != "env" {
				item.Value, item.Source = value, "store"
			}
		}
	}
	return result
}

type ruleConfigChange struct {
	Op    string          `json:"op"`
	Path  string          `json:"path"`
	Value json.RawMessage `json:"value"`
}

func parseRuleConfigUpdate(payload json.RawMessage) (string, map[string]ruleConfigChange, error) {
	var fields map[string]json.RawMessage
	var revision string
	if json.Unmarshal(payload, &fields) != nil || len(fields) != 2 ||
		json.Unmarshal(fields["expectedRevision"], &revision) != nil || revision == "" {
		return "", nil, errors.New("invalid API key configuration update")
	}
	decoder := json.NewDecoder(bytes.NewReader(fields["changes"]))
	decoder.DisallowUnknownFields()
	var changes []ruleConfigChange
	if decoder.Decode(&changes) != nil || changes == nil {
		return "", nil, errors.New("invalid API key configuration update")
	}
	requested := make(map[string]ruleConfigChange, len(rulePaths))
	for _, change := range changes {
		previous, duplicate := requested[change.Path]
		if !slices.Contains(rulePaths, change.Path) ||
			change.Op != "set" && change.Op != "unset" || change.Op == "unset" && change.Value != nil ||
			duplicate && (previous.Op != "unset" || change.Op != "unset") {
			return "", nil, errors.New("invalid API key configuration change")
		}
		requested[change.Path] = change
	}
	return revision, requested, nil
}

func invalidRuleConfig(path, description string) error {
	return apierror.New(apierror.Options{
		Status: apierror.InvalidArgument, Domain: "config", Reason: "CONFIG_INVALID",
		Message: "The changed configuration does not pass its validation.",
		FieldViolations: []apierror.FieldViolation{{Field: path, Description: description}},
	})
}

func (s *Service) updateRuleConfig(ctx context.Context, userID string, payload json.RawMessage, baseline ruleConfigSnapshot) (map[string]any, error) {
	revision, requested, err := parseRuleConfigUpdate(payload)
	if err != nil {
		return nil, err
	}
	if !baseline.StoreEnabled {
		return nil, apierror.New(apierror.Options{Status: apierror.FailedPrecondition, Domain: "config", Reason: "CONFIG_STORE_DISABLED", Message: "Runtime configuration writes are disabled."})
	}
	changed, applied := []string{}, []string{}
	shadowed := []map[string]string{}
	stored, err := config.UpdateStore(ctx, s.db, rulePaths, revision, userID, func(snapshot config.StoreSnapshot) (map[string]json.RawMessage, error) {
		current := baseline.withStore(snapshot)
		patch := make(map[string]json.RawMessage, len(requested))
		var locked []map[string]string
		for index, path := range rulePaths {
			change, found := requested[path]
			if !found {
				continue
			}
			item := &current.Items[index]
			base := baseline.Items[index]
			_, exists := snapshot.Entries[path]
			if item.ReadonlyReason == "locked" && (change.Op == "set" || item.Stored || !exists) {
				locked = append(locked, map[string]string{"path": path, "reason": "locked", "readonlyReason": "locked"})
				continue
			}
			if item.Source == "env" {
				shadowed = append(shadowed, map[string]string{"path": path, "variable": item.Variable})
			}
			var next any
			if change.Op == "set" {
				var valid bool
				next, valid = storedRuleScalar(index, config.StoreEntry{Value: change.Value})
				if !valid {
					return nil, invalidRuleConfig(path, "The rule has an invalid value.")
				}
				if item.Stored && item.StoreValue == next {
					continue
				}
				// Canonicalize the scalar instead of keeping caller-supplied JSON.
				patch[path], _ = json.Marshal(next)
			} else {
				if !exists {
					continue
				}
				patch[path] = nil
			}
			changed = append(changed, path)
			before := item.Value
			*item = base
			if next != nil && base.Source != "env" {
				item.Value, item.Source = next, "store"
			}
			if item.Value != before {
				applied = append(applied, path)
			}
		}
		if len(locked) != 0 {
			return nil, apierror.New(apierror.Options{
				Status: apierror.InvalidArgument, Domain: "config", Reason: "CONFIG_PATH_NOT_WRITABLE",
				Message: "One or more configuration paths are read-only.", Metadata: map[string]any{"paths": locked},
			})
		}
		max := current.Items[1]
		maxDays := max.Value.(int)
		if max.Source == "defaults" && len(current.Items) > len(rulePaths) {
			maxDays = current.Items[len(rulePaths)].Value.(int)
		}
		defaultDays := current.Items[2]
		if defaultDays.Source != "defaults" && maxDays > 0 && defaultDays.Value.(int) > maxDays {
			return nil, invalidRuleConfig(defaultDays.Path, "Cannot be longer than apiKeys.personalMaxDays.")
		}
		return patch, nil
	})
	if err != nil {
		return nil, err
	}
	effect, hint := "now", "The running instance uses the new values. Other instances apply them when notified, or at their next poll."
	if len(shadowed) > 0 {
		names := make([]string, 0, len(shadowed))
		for _, item := range shadowed {
			source := "the environment"
			if variable := item["variable"]; variable != "" {
				source = "environment variable " + variable
			}
			names = append(names, item["path"]+" ("+source+")")
		}
		effect, hint = "shadowed", "Saved, but a higher layer keeps the value in use: "+strings.Join(names, ", ")+". Remove that override for the stored value to apply."
	} else if len(changed) == 0 {
		hint = "Nothing changed."
	}
	return map[string]any{
		"snapshot": baseline.withStore(stored), "revision": stored.Revision, "changed": changed, "applied": applied,
		"shadowed": shadowed, "pendingRestart": []string{}, "pendingRestartAll": []string{}, "warnings": []string{},
		"takesEffect": effect, "hint": hint, "dryRun": false,
	}, nil
}
