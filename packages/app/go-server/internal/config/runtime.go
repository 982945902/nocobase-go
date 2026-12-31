package config

import (
	"fmt"
	"maps"
)

// RuntimeConfig is the versioned payload embedded in the SPA entry page.
type RuntimeConfig struct {
	Version int            `json:"version"`
	Config  map[string]any `json:"config"`
	Public  map[string]any `json:"public"`
}

// RuntimeConfig returns browser settings and the explicitly published server values.
func (c Config) RuntimeConfig() RuntimeConfig {
	return RuntimeConfig{
		Version: c.runtime.Version,
		Config:  cloneRecords(c.runtime.Config),
		Public:  cloneRecords(c.runtime.Public),
	}
}

// ScriptSettings publishes browser settings and specific deployment metadata.
// The effective configuration and environment may contain credentials.
func (c Config) ScriptSettings() map[string]any {
	published := c.RuntimeConfig()
	values := published.Public
	if values == nil {
		values = make(map[string]any)
	}
	app, _ := values["app"].(map[string]any)
	if app == nil {
		app = map[string]any{}
		values["app"] = app
	}
	app["name"], app["publicBasePath"] = c.App.Name, c.App.PublicBasePath
	app["publicOrigin"], app["sampleData"] = c.App.PublicOrigin, c.App.SampleData
	values["client"] = published.Config
	values["server"] = map[string]any{"host": c.Server.Host, "port": c.Server.Port, "startLog": c.Server.StartLog}
	return values
}

func cloneRecords(values map[string]any) map[string]any {
	cloned := maps.Clone(values)
	for key, value := range cloned {
		if child := record(value); child != nil {
			cloned[key] = cloneRecords(child)
		}
	}
	return cloned
}

func PublicPaths() []string {
	return []string{"auth.emailAndPassword.enabled", "auth.emailAndPassword.disableSignUp"}
}

func makeRuntimeConfig(values map[string]any, cfg Config, manifest appManifest) (RuntimeConfig, error) {
	client := make(map[string]any)
	configured := record(values["client"])
	copyStrings(client, configured,
		"app.title", "app.defaultColorScheme", "app.defaultTheme", "app.favicon", "app.logo",
		"app.logo.light", "app.logo.dark", "app.logo.mark", "app.logo.markDark",
		"personalSettings.openMode", "systemSettings.entry", "layout.sidebarVariant", "layout.settingsMenuStyle",
		"layout.sidebarFooter", "layout.sidebarFooter.title", "layout.sidebarFooter.subtitle", "layout.sidebarFooter.href",
	)
	for _, path := range []string{"app.watermark", "systemSettings.enabled", "layout.sidebarFooter"} {
		if value, ok := at(configured, path).(bool); ok {
			set(client, path, value)
		}
	}
	copyStrings(client, configured, "app.watermark")
	set(client, "app.basePath", cfg.App.PublicBasePath)
	set(client, "api.baseURL", cfg.App.PublicAPIURL)

	public := make(map[string]any)
	for _, path := range PublicPaths() {
		if value, ok := at(values, path).(bool); ok {
			set(public, path, value)
		}
	}
	if cfg.DefaultLocale != "" {
		set(public, "i18n.defaultLocale", cfg.DefaultLocale)
	}
	if manifest.DisplayName != "" {
		set(public, "app.displayName", manifest.DisplayName)
	}
	if manifest.Version != "" {
		set(public, "app.version", manifest.Version)
	}
	limits, err := uploadLimits(record(values["drive"]))
	if err != nil {
		return RuntimeConfig{}, err
	}
	if limits != nil {
		set(public, "drive.uploadLimits", limits)
	}
	return RuntimeConfig{Version: 1, Config: client, Public: public}, nil
}

func copyStrings(dest, source map[string]any, paths ...string) {
	for _, path := range paths {
		if value, ok := at(source, path).(string); ok {
			set(dest, path, value)
		}
	}
}

func uploadLimits(drive map[string]any) (map[string]any, error) {
	name, _ := drive["default"].(string)
	disks := record(drive["disks"])
	limits := make(map[string]any, len(disks))
	for disk, value := range disks {
		entry := record(value)
		if entry == nil {
			return nil, fmt.Errorf("drive.disks.%s must be an object", disk)
		}
		limit := 20
		if raw, ok := entry["maxFileSizeMb"]; ok {
			if err := readValue(raw, "drive.disks."+disk+".maxFileSizeMb", &limit); err != nil || raw == nil || limit < 1 {
				return nil, fmt.Errorf("drive.disks.%s.maxFileSizeMb must be a positive integer", disk)
			}
		}
		limits[disk] = map[string]any{"maxFileSizeMb": limit}
	}
	selected := record(disks[name])
	switch selected["driver"] {
	case "fs":
		if selected["location"] == nil || selected["location"] == "" {
			return nil, nil
		}
	case "s3", "oss":
		if selected["bucket"] == nil || selected["bucket"] == "" || selected["region"] == nil || selected["region"] == "" {
			return nil, nil
		}
	default:
		return nil, nil
	}
	return map[string]any{"default": name, "disks": limits}, nil
}
