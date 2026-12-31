package notification

import (
	"context"
	"math"
	"net/http"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/config"
)

const maxAttemptsKey = "notification.retry.maxAttempts"
const retryIntervalKey = "notification.retry.intervalMs"
const ratePrefix = "notification.rateLimits."

var pushRuntimeKeys = []string{"push.privateKey", "push.contact"}

type pushRuntimeSettings interface {
	RuntimeSettings(context.Context, bool, config.StoreSnapshot) (map[string]any, error)
	ApplyRuntimeSetting(string, any) (config.StoreChange, error)
}

func (s *Service) runtimeSettingsRoute(w http.ResponseWriter, r request) error {
	push, _ := s.registry.transport("web-push").(pushRuntimeSettings)
	paths := settingsPaths
	if push != nil {
		paths = append([]string{settingsPath}, pushRuntimeKeys...)
	}
	snapshot, err := config.LoadStore(r.Context(), s.db, paths)
	if err != nil {
		return err
	}
	data, err := s.decodeSettings(snapshot)
	if err != nil {
		return err
	}
	conf := configuration(r, snapshot.Revision)
	editable := conf["canConfigure"] == true
	field := func(key, label, input string, fallback any) map[string]any {
		value, ok := data.Values[key]
		source := "store"
		if !ok {
			value, source = fallback, "default"
		}
		return map[string]any{"key": key, "label": label, "input": input, "value": value, "source": source, "editable": editable && input != "readonly"}
	}
	rate := []map[string]any{}
	titles := map[string]string{"channelTest": "Channel tests", "deliveryRetry": "Delivery retries", "kindPreview": "Template previews", "preferencesUpdate": "Preference changes"}
	for _, action := range keys(rateDefaults) {
		rate = append(rate, field(ratePrefix+action, titles[action], "rateLimit", map[string]int{"max": rateDefaults[action], "windowMs": 60000}))
	}
	attempts := field(maxAttemptsKey, "Attempts per delivery", "number", 1)
	attempts["min"], attempts["max"], attempts["unit"] = 1, 20, "attempts"
	interval := field(retryIntervalKey, "Time between attempts", "number", 5000)
	interval["min"], interval["max"], interval["scale"], interval["unit"] = 0, 86400, 1000, "seconds"
	queue := field(jobsSetting, "Job queue", "readonly", nil)
	if name, configured := s.configuredJobsName(); configured {
		queue["value"], queue["source"] = name, "config"
	} else if cfg := s.options.AccountMailConfig; cfg != nil {
		if name := cfg.Setting("jobs.default").Value; name != nil {
			queue["value"], queue["source"] = name, "config"
		}
	}
	groups := []map[string]any{{"key": "delivery", "title": "Delivery", "settings": []map[string]any{attempts, interval, queue}}, {"key": "rateLimits", "title": "Rate limits", "settings": rate}}
	if push != nil {
		group, err := push.RuntimeSettings(r.Context(), editable, snapshot)
		if err != nil {
			return err
		}
		if group != nil {
			groups = append(groups, group)
		}
	}
	return respond(w, 200, map[string]any{"configuration": conf, "groups": groups}, nil)
}

func integerWithin(value any, min, max float64) bool {
	n, ok := value.(float64)
	return ok && n >= min && n <= max && math.Trunc(n) == n
}

func validRuntimeValue(key string, value any) bool {
	switch key {
	case maxAttemptsKey:
		return value == nil || integerWithin(value, 1, 20)
	case retryIntervalKey:
		return value == nil || integerWithin(value, 0, 86400000)
	}
	action, ok := strings.CutPrefix(key, ratePrefix)
	if !ok || rateDefaults[action] == 0 {
		return false
	}
	if value == nil {
		return true
	}
	limit, ok := value.(map[string]any)
	return ok && len(limit) == 2 && integerWithin(limit["max"], 1, 1000000) && integerWithin(limit["windowMs"], 1, 86400000)
}

func (s *Service) updateRuntimeSettingsRoute(w http.ResponseWriter, r request) error {
	var body struct {
		Revision string         `json:"revision"`
		Values   map[string]any `json:"values"`
	}
	if err := input(w, r, &body); err != nil {
		return err
	}
	if body.Revision == "" || len(body.Revision) > 200 || body.Values == nil {
		return problem(apierror.InvalidArgument, "INVALID_INPUT", "A revision and runtime settings are required.")
	}
	push, _ := s.registry.transport("web-push").(pushRuntimeSettings)
	paths := []string{settingsPath}
	changes := map[string]config.StoreChange{}
	core := map[string]any{}
	for key, value := range body.Values {
		switch {
		case push != nil && (key == "push.privateKey" || key == "push.contact"):
			if secret, ok := value.(string); key == "push.privateKey" && ok && strings.TrimSpace(secret) == "" {
				continue
			}
			change, err := push.ApplyRuntimeSetting(key, value)
			if err != nil {
				return err
			}
			paths = append(paths, key)
			changes[key] = change
		case validRuntimeValue(key, value):
			core[key] = value
		default:
			return problem(apierror.InvalidArgument, "INVALID_NOTIFICATION_SETTING", "A notification runtime setting is unknown or invalid.")
		}
	}
	_, err := config.UpdateStoreEntries(r.Context(), s.db, paths, body.Revision, r.userID, func(snapshot config.StoreSnapshot) (map[string]config.StoreChange, error) {
		if len(core) == 0 {
			return changes, nil
		}
		data, err := s.decodeSettings(snapshot)
		if err != nil {
			return nil, err
		}
		for key, value := range core {
			if value == nil {
				delete(data.Values, key)
			} else {
				data.Values[key] = value
			}
		}
		raw, err := s.encodeSettings(data)
		if err != nil {
			return nil, err
		}
		changes[settingsPath] = config.StoreChange{Value: raw}
		return changes, nil
	})
	return settingsChange(w, 200, err)
}
