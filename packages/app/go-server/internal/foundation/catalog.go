package foundation

import (
	"fmt"
	"path/filepath"
)

const PackageName = "@nocobase/app-plugin-foundation"
const CatalogFilename = "foundation-plugins.json"

type surface string

const (
	clientSurface surface = "client"
	serverSurface surface = "server"
	cliSurface    surface = "cli"
)

var surfaces = [...]surface{clientSurface, serverSurface, cliSurface}

type pluginMetadata struct {
	Version          string   `json:"version,omitempty"`
	Title            any      `json:"title,omitempty"`
	Description      any      `json:"description,omitempty"`
	Docs             any      `json:"docs,omitempty"`
	Edition          string   `json:"edition,omitempty"`
	PluginPolicy     string   `json:"pluginPolicy,omitempty"`
	Requires         []string `json:"requires"`
	OptionalRequires []string `json:"optionalRequires"`
}

type pluginFacts struct {
	PackageName     string         `json:"packageName"`
	Source          string         `json:"source"`
	DependencyField string         `json:"dependencyField,omitempty"`
	Installed       bool           `json:"installed"`
	Server          bool           `json:"server"`
	CLI             bool           `json:"cli"`
	Entries         []surface      `json:"entries"`
	Deprecated      []surface      `json:"deprecated"`
	Metadata        pluginMetadata `json:"metadata"`
}

type catalog struct {
	PackageManager string        `json:"packageManager"`
	Plugins        []pluginFacts `json:"plugins"`
}

func PluginConfig(dir string) (map[string]any, error) {
	var c catalog
	if err := readJSON(filepath.Join(dir, CatalogFilename), &c); err != nil {
		return nil, err
	}
	if c.Plugins == nil || packageManager(c.PackageManager) == "" {
		return nil, fmt.Errorf("invalid Foundation catalog in %s", dir)
	}
	return map[string]any{"packageManager": c.PackageManager, "plugins": c.Plugins}, nil
}
