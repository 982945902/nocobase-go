package apikeys

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/config"
)

var ruleNames = []string{"allowSameAsMe", "personalMaxDays", "personalDefaultDays", "idleDisableDays"}
var rulePaths = []string{"apiKeys.allowSameAsMe", "apiKeys.personalMaxDays", "apiKeys.personalDefaultDays", "apiKeys.idleDisableDays"}
var ruleEnv = []string{"API_KEYS_ALLOW_SAME_AS_ME", "API_KEYS_PERSONAL_MAX_DAYS", "API_KEYS_PERSONAL_DEFAULT_DAYS", "API_KEYS_IDLE_DISABLE_DAYS"}

type ruleView struct {
	AllowSameAsMe bool                      `json:"allowSameAsMe"`
	MaxDays       int                       `json:"-"`
	DefaultDays   int                       `json:"personalDefaultDays"`
	IdleDays      int                       `json:"-"`
	Max           *int                      `json:"personalMaxDays"`
	Idle          *int                      `json:"idleDisableDays"`
	IdleSince     *string                   `json:"idleSince"`
	Configuration map[string]any            `json:"configuration"`
	Fields        map[string]map[string]any `json:"fields"`
}

func (s *Service) loadRules(ctx context.Context) (config.StoreSnapshot, error) {
	if !s.config.StoreEnabled() {
		return config.StoreSnapshot{Revision: "0"}, nil
	}
	return config.LoadStore(ctx, s.db, rulePaths)
}

func (s *Service) rules(ctx context.Context) (ruleView, error) {
	snapshot, err := s.loadRules(ctx)
	if err != nil {
		return ruleView{}, err
	}
	return s.effectiveRules(snapshot, false)
}

func (s *Service) effectiveRules(snapshot config.StoreSnapshot, manage bool) (ruleView, error) {
	view := ruleView{DefaultDays: 90, Fields: map[string]map[string]any{}, Configuration: map[string]any{"revision": snapshot.Revision, "storeEnabled": s.config.StoreEnabled(), "canConfigure": manage && s.config.StoreEnabled()}}
	for i, name := range ruleNames {
		path := rulePaths[i]
		setting := s.config.Setting(path)
		source := map[string]string{"defaults": "default", "deployment": "config", "env": "environment"}[setting.Source]
		value := setting.Value
		if i == 1 && source == "default" {
			legacy := s.config.Setting("apiKeys.maxScopedKeyDays")
			if legacy.Value != nil {
				value = legacy.Value
				source = "config"
			}
		}
		base := value
		stored, exists := snapshot.Entries[path]
		if exists && source != "environment" {
			if stored.Sealed || json.Unmarshal(stored.Value, &value) != nil {
				return view, fmt.Errorf("invalid stored API key rule %s", path)
			}
			source = "store"
		}
		env, overridden := os.LookupEnv(ruleEnv[i])
		if overridden {
			source = "environment"
			if i == 0 {
				parsed, err := strconv.ParseBool(env)
				if err != nil {
					return view, fmt.Errorf("invalid API key rule %s", ruleEnv[i])
				}
				value = parsed
			} else {
				parsed, err := strconv.Atoi(env)
				if err != nil {
					return view, fmt.Errorf("invalid API key rule %s", ruleEnv[i])
				}
				value = parsed
			}
		}
		field := map[string]any{"source": source, "editable": manage && s.config.StoreEnabled() && !setting.Locked && source != "environment", "stored": exists, "overridden": exists && setting.BaseValue != nil}
		if exists {
			if i == 0 {
				enabled, _ := base.(bool)
				field["restoreValue"] = enabled
			} else if i == 2 && base == nil {
				field["restoreValue"] = 90
			} else if days, ok := daysValue(base); ok && days > 0 {
				field["restoreValue"] = days
			} else {
				field["restoreValue"] = nil
			}
		}
		switch {
		case !s.config.StoreEnabled():
			field["readonlyReason"] = "storeDisabled"
		case setting.Locked:
			field["readonlyReason"] = "locked"
		case source == "environment":
			field["readonlyReason"] = "shadowedByEnv"
			envName := setting.Variable
			if envName == "" {
				envName = ruleEnv[i]
			}
			field["env"] = envName
		}
		view.Fields[name] = field
		if value == nil {
			continue
		}
		if i == 0 {
			var ok bool
			view.AllowSameAsMe, ok = value.(bool)
			if !ok {
				return view, fmt.Errorf("invalid API key rule %s", path)
			}
			continue
		}
		days, ok := daysValue(value)
		if !ok || !validRuleDays(i, days) {
			return view, fmt.Errorf("invalid API key rule %s", path)
		}
		switch i {
		case 1:
			view.MaxDays = days
			if days > 0 {
				view.Max = &days
			}
		case 2:
			view.DefaultDays = days
		case 3:
			view.IdleDays = days
			if days > 0 {
				view.Idle = &days
			}
		}
	}
	if view.MaxDays > 0 {
		view.DefaultDays = min(view.MaxDays, view.DefaultDays)
	}
	return view, nil
}

func daysValue(raw any) (int, bool) {
	switch n := raw.(type) {
	case int:
		return n, true
	case int64:
		return int(n), n >= 0 && n <= 365
	case float64:
		return int(n), n >= 0 && n <= 365 && n == float64(int(n))
	default:
		return 0, false
	}
}

func validRuleDays(i, days int) bool {
	if days < 0 || days > 365 {
		return false
	}
	switch i {
	case 2:
		return days > 0
	case 3:
		return days == 0 || days >= 8
	default:
		return true
	}
}

func (s *Service) rulesRoute(w http.ResponseWriter, r *http.Request, who *actor) error {
	ctx := r.Context()
	manage := who.permissions.Can(ctx, settingsManage)
	if reading(r) {
		snapshot, err := s.loadRules(ctx)
		if err != nil {
			return err
		}
		rules, err := s.effectiveRules(snapshot, manage)
		if err != nil {
			return err
		}
		return writeData(w, http.StatusOK, rules)
	}
	if !s.config.StoreEnabled() {
		return bad("CONFIG_STORE_DISABLED", "The configuration store is disabled.")
	}
	var input map[string]json.RawMessage
	if err := jsonBody(w, r, &input); err != nil {
		return err
	}
	var revision string
	if json.Unmarshal(input["revision"], &revision) != nil || revision == "" {
		return bad("INVALID_RULES", "Specify the configuration revision.")
	}
	restore := map[string]bool{}
	if raw := input["restore"]; len(raw) > 0 {
		if string(raw) == "true" {
			for _, name := range ruleNames {
				restore[name] = true
			}
		} else {
			var names []string
			if json.Unmarshal(raw, &names) != nil || names == nil {
				return bad("INVALID_RULES", "Specify the rules to restore.")
			}
			for _, name := range names {
				restore[name] = true
			}
		}
	}
	changes := map[string]json.RawMessage{}
	for i, name := range ruleNames {
		path := rulePaths[i]
		raw, present := input[name]
		if !present && !restore[name] {
			continue
		}
		if s.config.Setting(path).Locked {
			return failure(apierror.FailedPrecondition, "CONFIG_PATH_NOT_WRITABLE", "The rule is locked by deployment.")
		}
		if restore[name] {
			if present {
				return bad("INVALID_RULES", "A rule cannot be restored and changed together.")
			}
			changes[path] = nil
			delete(restore, name)
			continue
		}
		if i == 0 {
			if string(raw) != "true" && string(raw) != "false" {
				return bad("CONFIG_INVALID", "Expected a boolean rule.")
			}
		} else {
			if string(raw) == "null" && i != 2 {
				raw = json.RawMessage("0")
			}
			var days *int
			if json.Unmarshal(raw, &days) != nil || days == nil || !validRuleDays(i, *days) {
				return bad("CONFIG_INVALID", "API key lifetime is out of range.")
			}
		}
		changes[path] = raw
	}
	if len(restore) > 0 {
		return bad("INVALID_RULES", "Unknown API key rule.")
	}
	snapshot, err := config.UpdateStore(ctx, s.db, rulePaths, revision, who.principal.ID, func(snapshot config.StoreSnapshot) (map[string]json.RawMessage, error) { return changes, nil })
	if err != nil {
		return err
	}
	result, err := s.effectiveRules(snapshot, true)
	if err != nil {
		return err
	}
	shadowed := []map[string]any{}
	for i, path := range rulePaths {
		if _, changed := changes[path]; changed && result.Fields[ruleNames[i]]["source"] == "environment" {
			shadowed = append(shadowed, map[string]any{"path": path, "variable": result.Fields[ruleNames[i]]["env"]})
		}
	}
	effect := "now"
	if len(shadowed) > 0 {
		effect = "shadowed"
	}
	return writeData(w, http.StatusOK, map[string]any{"rules": result, "change": map[string]any{"takesEffect": effect, "shadowed": shadowed}})
}
