package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/config"
)

const scriptRoot = "/app"
const scriptExternalStorage = "/storage"

// ScriptSettings projects the deployment settings needed by the scheduler TS accessor.
func (s *Service) ScriptSettings() map[string]any {
	storage := scriptRoot + "/storage"
	if s.cfg.Paths.Storage != "" {
		storage = s.scriptPath(s.cfg.Paths.Storage)
	}
	jobsConfig, jobsOverrides := s.scriptJobSettings()
	schedulerConfig, schedulerBase, schedulerOverrides := object{}, object{}, object{}
	environment := object{}
	defaults := s.cfg.SchedulerConfig()
	fallbacks := object{retentionField: defaults.RetentionDays, maxField: defaults.MaxOccurrencesPerSchedule, autoPruneField: defaults.AutoPrune}
	for _, field := range []string{retentionField, maxField, autoPruneField, "jobs"} {
		key := "scheduler." + field
		setting := s.cfg.Setting(key)
		baseSource, _ := s.cfg.BaseSource(key)
		value, base := setting.Value, setting.BaseValue
		if field == "jobs" {
			value, base = scriptJobName(value), scriptJobName(base)
		} else {
			if value == nil {
				value = fallbacks[field]
			}
			if base == nil {
				base = fallbacks[field]
			}
		}
		if value != nil {
			schedulerConfig[field] = value
		}
		if base != nil {
			schedulerBase[field] = base
			if baseSource == "deployment" {
				schedulerOverrides[field] = base
			}
		}
		if setting.Variable != "" {
			environment[setting.Variable] = object{"path": key}
		}
	}
	store := "none"
	if s.cfg.StoreEnabled() {
		store = "database"
	}
	return object{
		"jobs": jobsConfig, "scheduler": schedulerConfig,
		"defaults": object{"scheduler": schedulerBase},
		"overrides": object{"scheduler": schedulerOverrides, "jobs": jobsOverrides},
		"environment": environment, "store": object{"name": store},
		"paths": object{"rootDir": scriptRoot, "storage": storage},
	}
}

// scriptPath keeps app-relative locations and maps all external paths to one virtual location.
func (s *Service) scriptPath(directory string) string {
	if s.cfg.Paths.Code != "" {
		absolute, err := filepath.Abs(directory)
		if err == nil {
			relative, err := filepath.Rel(s.cfg.Paths.Code, absolute)
			if err == nil && !strings.HasPrefix(relative, "..") {
				return path.Join(scriptRoot, filepath.ToSlash(relative))
			}
		}
	}
	return scriptExternalStorage
}

func scriptJobName(value any) any {
	name, _ := value.(string)
	if name == "" || strings.ContainsAny(name, "/\\@\r\n\t") {
		return nil
	}
	return name
}

func (s *Service) scriptJobSettings() (object, object) {
	backends, deployed := object{}, object{}
	for name, value := range s.jobBackends {
		backend, ok := value.(map[string]any)
		if !ok || scriptJobName(name) == nil {
			continue
		}
		projected := object{}
		for _, key := range []string{"adapter", "namespace"} {
			if value := scriptJobName(backend[key]); value != nil {
				projected[key] = value
			}
		}
		for _, key := range []string{"attempts", "concurrency"} {
			switch value := backend[key].(type) {
			case int, int64, float64:
				projected[key] = value
			}
		}
		if persistence, ok := backend["persistence"].(map[string]any); ok {
			if directory, ok := persistence["path"].(string); ok && directory != "" {
				projected["persistence"] = object{"path": s.scriptPath(directory)}
			}
		}
		if address, ok := backend["url"].(string); ok && address != "" {
			putString(projected, "url", scriptJobURL(address))
		} else if connection, ok := backend["connection"].(map[string]any); ok {
			address, _ := connection["url"].(string)
			if address != "" {
				if safe := scriptJobURL(address); safe != "" {
					projected["connection"] = object{"url": safe}
				}
			} else if host, _ := connection["host"].(string); scriptJobHost(host) {
				public := object{"host": host}
				switch port := connection["port"].(type) {
				case int, int64, float64:
					public["port"] = port
				case string:
					if _, err := strconv.ParseUint(port, 10, 16); err == nil {
						public["port"] = port
					}
				}
				projected["connection"] = public
			}
		}
		backends[name] = projected
		if source, _ := s.cfg.BaseSource("jobs.backends." + name); source == "deployment" {
			deployed[name] = projected
		}
	}
	jobs, overrides := object{"backends": backends}, object{"backends": deployed}
	if name := scriptJobName(s.defaultBackend); name != nil {
		jobs["default"] = name
		if source, _ := s.cfg.BaseSource("jobs.default"); source == "deployment" {
			overrides["default"] = name
		}
	}
	return jobs, overrides
}

func scriptJobHost(host string) bool {
	if net.ParseIP(strings.Trim(host, "[]")) != nil {
		return true
	}
	return host != "" && strings.IndexFunc(host, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_')
	}) == -1
}

func scriptJobURL(address string) string {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Scheme == "" || !scriptJobHost(parsed.Hostname()) {
		return ""
	}
	public := url.URL{Scheme: parsed.Scheme, Host: parsed.Host}
	// A numeric database index is safe; arbitrary URL paths can contain credentials or local locations.
	if index, found := strings.CutPrefix(parsed.Path, "/"); found {
		if index == "" {
			public.Path = "/"
		} else if _, err := strconv.ParseUint(index, 10, 64); err == nil {
			public.Path = parsed.Path
		}
	}
	return public.String()
}

func (s *Service) scriptSettingsSnapshot(snapshot config.StoreSnapshot) object {
	items := make([]object, 0, 4)
	saved := object{}
	for _, field := range []string{retentionField, maxField, autoPruneField, "jobs"} {
		key := "scheduler." + field
		setting := s.cfg.Setting(key)
		value, source, stored := setting.Value, setting.Source, false
		if field == "jobs" {
			value = scriptJobName(value)
		} else {
			value, _, _, stored = s.settingValue(snapshot, field)
			if row := snapshot.Entries[key]; stored && !row.Sealed && !setting.Locked {
				if number, valid := settingNumber(field, row.Value); valid {
					saved[field] = number
					if source != "env" {
						source = "store"
					}
				}
			}
		}
		item := object{"path": key, "source": source, "stored": stored}
		if value != nil {
			item["value"] = value
		}
		putString(item, "variable", setting.Variable)
		reason := ""
		switch {
		case !slices.Contains(settingsPaths, key):
			reason = "notWritable"
		case setting.Locked:
			reason = "locked"
		case source == "env":
			reason = "shadowedByEnv"
		}
		item["editable"] = reason == ""
		putString(item, "readonlyReason", reason)
		items = append(items, item)
	}
	return object{"revision": firstNonempty(snapshot.Revision, "0"), "items": items, "store": object{"scheduler": saved}}
}

type scriptSettingChange struct {
	Op, Path string
	Value    json.RawMessage
}

// ConfigCall serves only the scheduler configuration bridge. The host supplies the authenticated actor.
func (s *Service) ConfigCall(ctx context.Context, method string, actor string, payload json.RawMessage) (json.RawMessage, error) {
	var result object
	var err error
	switch method {
	case "scheduler.settings.read":
		var snapshot config.StoreSnapshot
		snapshot, err = s.loadSettings(ctx)
		if err == nil {
			result = s.scriptSettingsSnapshot(snapshot)
		}
	case "scheduler.settings.update":
		result, err = s.scriptSettingsUpdate(ctx, actor, payload)
	default:
		return nil, errors.New("invalid scheduler configuration operation")
	}
	if err != nil {
		if problem := apierror.Recognize(err); problem != nil {
			return json.Marshal(apierror.Body{Error: problem.Payload("")})
		}
		return nil, err
	}
	return json.Marshal(result)
}

func (s *Service) scriptSettingsUpdate(ctx context.Context, actor string, payload json.RawMessage) (object, error) {
	var input struct {
		ExpectedRevision string
		Changes          []scriptSettingChange
	}
	if actor == "" || json.Unmarshal(payload, &input) != nil || input.ExpectedRevision == "" || input.Changes == nil {
		return nil, errors.New("invalid scheduler configuration update")
	}
	requested := make(map[string]scriptSettingChange, len(settingsPaths))
	for _, change := range input.Changes {
		if !slices.Contains(settingsPaths, change.Path) || change.Op != "set" && change.Op != "unset" || change.Op == "unset" && change.Value != nil {
			return nil, errors.New("invalid scheduler configuration change")
		}
		requested[change.Path] = change
	}
	if !s.cfg.StoreEnabled() {
		return nil, apierror.New(apierror.Options{Status: apierror.FailedPrecondition, Domain: "config", Reason: "CONFIG_STORE_DISABLED", Message: "Runtime configuration writes are disabled."})
	}
	changed, applied := []string{}, []string{}
	shadowed := []object{}
	stored, err := config.UpdateStore(ctx, s.db, settingsPaths, input.ExpectedRevision, actor, func(snapshot config.StoreSnapshot) (map[string]json.RawMessage, error) {
		patch := make(map[string]json.RawMessage, len(requested))
		var locked []object
		for _, key := range settingsPaths {
			change, exists := requested[key]
			if !exists {
				continue
			}
			field := strings.TrimPrefix(key, "scheduler.")
			previous, _, setting, found := s.settingValue(snapshot, field)
			entry := snapshot.Entries[key]
			if setting.Locked && (change.Op == "set" || !found) {
				locked = append(locked, object{"path": key, "reason": "locked", "readonlyReason": "locked"})
				continue
			}
			if setting.Source == "env" {
				item := object{"path": key}
				putString(item, "variable", setting.Variable)
				shadowed = append(shadowed, item)
			}
			var next int
			if change.Op == "unset" {
				if !found {
					continue
				}
				patch[key] = nil
				baseline, _, _, _ := s.settingValue(config.StoreSnapshot{}, field)
				next = baseline.(int)
			} else {
				// Enforce the storage boundary even if the request bypasses upstream validation.
				number, valid := settingNumber(field, change.Value)
				if !valid {
					return nil, apierror.New(apierror.Options{Status: apierror.InvalidArgument, Domain: "config", Reason: "CONFIG_INVALID", Message: "The changed configuration does not pass its validation."})
				}
				if old, valid := settingNumber(field, entry.Value); valid && !entry.Sealed && old == number {
					continue
				}
				patch[key] = json.RawMessage(strconv.Itoa(number))
				next = number
			}
			changed = append(changed, key)
			if !setting.Locked && setting.Source != "env" && previous.(int) != next {
				applied = append(applied, key)
			}
		}
		if len(locked) != 0 {
			return nil, apierror.New(apierror.Options{Status: apierror.InvalidArgument, Domain: "config", Reason: "CONFIG_PATH_NOT_WRITABLE",
				Message: "One or more configuration paths are read-only.", Metadata: object{"paths": locked}})
		}
		return patch, nil
	})
	if err != nil {
		return nil, err
	}
	effect := "now"
	hint := "The running instance uses the new values. Other instances apply them when notified, or at their next poll."
	if len(shadowed) > 0 {
		effect = "shadowed"
		hint = "Saved, but a higher layer keeps the value in use. Remove that override for the stored value to apply."
	}
	return object{
		"snapshot": s.scriptSettingsSnapshot(stored), "revision": stored.Revision,
		"changed": changed, "applied": applied, "shadowed": shadowed,
		"pendingRestart": []string{}, "pendingRestartAll": []string{}, "warnings": []string{},
		"takesEffect": effect, "hint": hint, "dryRun": false,
	}, nil
}
