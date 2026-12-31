package config

import (
	"fmt"
	"path/filepath"
	"strings"
)

// EntrySealingPurpose is the key derivation purpose used by the configuration store.
const EntrySealingPurpose = "@nocobase/app-plugin-config/entry"

// Setting describes a value before runtime-store overrides are applied.
// A nil BaseValue means the defaults and deployment provide no value.
type Setting struct {
	BaseValue, Value             any
	Source, SourceName, Variable string
	Locked                       bool
}

type settingLayers struct {
	base, effective, deployed map[string]any
	storeRuntime              map[string]any
	variables                 map[string]string
	locks                     []string
	store, disk, edition      string
	jobQueue                  any
	jobQueueSet               bool
	nodeEnv                   string
}

func newSettingLayers(base, effective, deployed map[string]any, env map[string]string, manifest appManifest) settingLayers {
	// Keep settings used by runtime services and their provenance.
	selectSections := func(values map[string]any) map[string]any {
		out := make(map[string]any, 3)
		for _, section := range []string{"client", "api", "i18n", "session", "scheduler", "concurrency", "realtime", "snowflake", "logging", "caching", "queue", "queueExample", "messageBroker", "drive", "push", "agents", "mailers", "notification", "auth", "users", "apiKeys", "audit", "backup", "mail", "approvals", "verification", "demoMode", "ldap", "knowledge", "organization", "tableViews"} {
			if value, ok := values[section]; ok {
				out[section] = value
			}
		}
		jobs := make(map[string]any)
		if value := at(values, "jobs.default"); value != nil {
			jobs["default"] = value
		}
		if backends := record(at(values, "jobs.backends")); len(backends) > 0 {
			names := make(map[string]any)
			for name, value := range backends {
				if _, configured := value.(map[string]any); configured {
					names[name] = map[string]any{}
				}
			}
			// Runtime consumers only need to know which named backends exist.
			jobs["backends"] = names
		}
		if len(jobs) > 0 {
			out["jobs"] = jobs
		}
		return out
	}
	jobQueue, jobQueueSet := effective["jobs"]
	layers := settingLayers{
		base: selectSections(base), effective: selectSections(effective), deployed: selectSections(deployed),
		variables: make(map[string]string), edition: productEdition(manifest),
		jobQueue: jobQueue, jobQueueSet: jobQueueSet, nodeEnv: env["NODE_ENV"],
	}
	for _, mapping := range templateEnvironment {
		section, _, _ := strings.Cut(mapping.path, ".")
		if _, set := env[mapping.name]; set && layers.effective[section] != nil {
			layers.variables[mapping.path] = mapping.name
		}
	}
	locks, _ := at(effective, "config.locked").([]any)
	for _, lock := range locks {
		if pattern, ok := lock.(string); ok {
			layers.locks = append(layers.locks, pattern)
		}
	}
	layers.store, _ = at(effective, "config.store.type").(string)
	drive := record(effective["drive"])
	name, _ := drive["default"].(string)
	selected := record(record(drive["disks"])[name])
	if selected["driver"] == "fs" {
		layers.disk, _ = selected["location"].(string)
	}
	return layers
}

func ResolveChannelType(entry map[string]any) (string, error) {
	var kind string
	for _, key := range []string{"type", "provider"} {
		raw, present := entry[key]
		if !present {
			continue
		}
		value, ok := raw.(string)
		if !ok || value == "" || strings.TrimSpace(value) != value {
			return "", fmt.Errorf("Channel %s must be a non-empty trimmed string.", key)
		}
		if kind != "" && kind != value {
			return "", fmt.Errorf("Channel type and provider must match when both are configured.")
		}
		kind = value
	}
	if kind == "" && entry["enabled"] != false {
		return "", fmt.Errorf("Channel type is required (legacy provider is also supported).")
	}
	return kind, nil
}

func (c Config) Setting(path string) Setting {
	setting := Setting{Source: "defaults", BaseValue: at(c.settings.base, path), Value: at(c.settings.effective, path)}
	if at(c.settings.deployed, path) != nil {
		setting.Source = "deployment"
		setting.SourceName = filepath.Base(c.ConfigFile)
	}
	if name := c.settings.variables[path]; name != "" {
		setting.Variable = name
		setting.Source = "env"
	}
	for _, pattern := range c.settings.locks {
		if matchesLock(strings.Split(pattern, "."), strings.Split(path, ".")) {
			setting.Locked = true
			break
		}
	}
	return setting
}

// BaseSource returns the provenance of BaseValue even if an environment setting wins.
func (c Config) BaseSource(path string) (source, sourceName string) {
	if at(c.settings.deployed, path) != nil {
		return "deployment", filepath.Base(c.ConfigFile)
	}
	return "defaults", ""
}

func matchesLock(pattern, path []string) bool {
	if len(pattern) == 0 {
		return true // A lock on a parent also locks its descendants.
	}
	if pattern[0] == "**" {
		for index := range len(path) + 1 {
			if matchesLock(pattern[1:], path[index:]) {
				return true
			}
		}
		return false
	}
	if len(path) == 0 || (pattern[0] != "*" && pattern[0] != path[0]) {
		return false
	}
	return matchesLock(pattern[1:], path[1:])
}

// StoreEnabled reports whether the application's default database stores configuration.
func (c Config) StoreEnabled() bool {
	return c.settings.store == "" || c.settings.store == "database"
}

func (c Config) NodeEnv() string { return c.settings.nodeEnv }

// JobQueueSettings returns the deployment's server-only jobs configuration and environment.
func (c Config) JobQueueSettings() (value any, configured bool, env string) {
	value = c.settings.jobQueue
	if section, ok := value.(map[string]any); ok {
		value = cloneRecords(section)
	}
	return value, c.settings.jobQueueSet, c.settings.nodeEnv
}

// DefaultLocalDisk returns the filesystem location of the default disk, if any.
func (c Config) DefaultLocalDisk() string {
	if c.settings.effective == nil {
		return c.Paths.Storage
	}
	return c.settings.disk
}

func (c Config) AllowsCustomSidebarFooter() bool {
	return c.settings.edition == "pro" || c.settings.edition == "ee"
}

func productEdition(manifest appManifest) string {
	switch strings.ToLower(strings.TrimSpace(manifest.Nocobase.Edition)) {
	case "ce", "community":
		return "ce"
	case "pro", "professional":
		return "pro"
	case "ee", "enterprise":
		return "ee"
	}
	template := manifest.Nocobase.TemplatePackage
	if template == "" {
		template = manifest.Name
	}
	switch template {
	case "@nocobase/app-template-default":
		return "ce"
	case "@nocobase/app-template-pro":
		return "pro"
	case "@nocobase/app-template-enterprise", "@nocobase/app-template-multi-app", "@nocobase/app-template-sub-app", "@nocobase/app-template-multi-portal":
		return "ee"
	}
	return ""
}

// Scheduler contains deployment defaults and environment overrides for Scheduler.
type Scheduler struct {
	RetentionDays, MaxOccurrencesPerSchedule int
	AutoPrune                                bool
	Jobs                                     string
}

func (c Config) SchedulerConfig() Scheduler {
	cfg := Scheduler{RetentionDays: 90, MaxOccurrencesPerSchedule: 1000, AutoPrune: true}
	if value, ok := c.Setting("scheduler.retentionDays").Value.(int); ok {
		cfg.RetentionDays = value
	}
	if value, ok := c.Setting("scheduler.maxOccurrencesPerSchedule").Value.(int); ok {
		cfg.MaxOccurrencesPerSchedule = value
	}
	if value, ok := c.Setting("scheduler.autoPrune").Value.(bool); ok {
		cfg.AutoPrune = value
	}
	cfg.Jobs, _ = c.Setting("scheduler.jobs").Value.(string)
	if cfg.Jobs == "" {
		cfg.Jobs, _ = c.Setting("jobs.default").Value.(string)
	}
	return cfg
}
