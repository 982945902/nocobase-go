package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// HasPlugin consults server registrations, not client dependencies or CLI surfaces.
func (c Config) HasPlugin(name string) bool {
	return c.plugins[strings.TrimPrefix(name, "@nocobase/app-plugin-")]
}

func readPlugins(dir string) (map[string]bool, error) {
	data, err := os.ReadFile(filepath.Join(dir, "foundation-plugins.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var catalog struct {
		Plugins []struct {
			PackageName string
			Server      bool
		}
	}
	if err := json.Unmarshal(data, &catalog); err != nil {
		return nil, err
	}
	active := make(map[string]bool, len(catalog.Plugins))
	for _, p := range catalog.Plugins {
		if p.Server {
			name := strings.TrimPrefix(p.PackageName, "@nocobase/app-plugin-")
			if name == "" || active[name] {
				return nil, fmt.Errorf("invalid or repeated plugin %q", p.PackageName)
			}
			active[name] = true
		}
	}
	if active["department"] && active["organization"] {
		return nil, errors.New("department and organization plugins cannot be enabled together")
	}
	return active, nil
}

var approvalEnvironment = []variable{
	{"APPROVALS_IMPORT", "approvals.import.enabled", 'b'},
	{"APPROVALS_IMPORT_ONLY", "approvals.import.only", 's'},
	{"APPROVALS_DIR", "approvals.dir", 's'},
}

func applyApprovalEnvironment(values map[string]any, env map[string]string) error {
	if raw := at(values, "approvals.import"); raw != nil {
		if _, ok := raw.(map[string]any); !ok {
			return errors.New("approvals.import must be an object")
		}
	}
	for _, v := range approvalEnvironment {
		raw, ok := env[v.name]
		if !ok {
			continue
		}
		text := strings.TrimSpace(raw)
		switch text {
		case "":
			return fmt.Errorf("%s is set but empty. Remove it to use %s from config.yml, or give it a value.", v.name, v.path)
		case "true", "false":
			set(values, v.path, text == "true")
		default:
			set(values, v.path, text)
		}
	}
	if enabled := at(values, "approvals.import.enabled"); enabled != nil {
		if _, ok := enabled.(bool); !ok {
			return errors.New("approvals.import.enabled must be true or false")
		}
	}
	if only := at(values, "approvals.import.only"); only != nil && only != "all" && only != "new" {
		return errors.New(`approvals.import.only must be "all" or "new"`)
	}
	if raw := at(values, "approvals.dir"); raw != nil {
		dir, ok := raw.(string)
		if !ok || strings.TrimSpace(dir) == "" {
			return errors.New("approvals.dir must be a path")
		}
		set(values, "approvals.dir", strings.TrimSpace(dir))
	}
	return nil
}

var demoEnvironment = []variable{
	{"NOCOBASE_DEMO_MODE", "demoMode.enabled", 'b'},
	{"NOCOBASE_DEMO_WRITABLE_COLLECTIONS", "demoMode.allowCollections", 'l'},
	{"NOCOBASE_DEMO_RESET_PASSPHRASE", "demoMode.resetPassphrase", 's'},
	{"NOCOBASE_DEMO_RESET_HOUR", "demoMode.dailyReset.hour", 'i'},
	{"NOCOBASE_DEMO_RESET_MINUTE", "demoMode.dailyReset.minute", 'i'},
	{"NOCOBASE_DEMO_RESET_TIMEZONE", "demoMode.dailyReset.timezone", 's'},
	{"NOCOBASE_DEMO_RESET_LANGUAGE", "demoMode.dailyReset.language", 's'},
}
