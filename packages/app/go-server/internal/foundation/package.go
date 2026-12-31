package foundation

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const defaultTemplate = "packages/templates/app-template-default"

var pluginPackageName = regexp.MustCompile(`^@[a-z0-9][a-z0-9-]*/app-(?:plugin|portal)-[a-z0-9]+(?:-[a-z0-9]+)*$`)

type manifest struct {
	Name                 string            `json:"name"`
	Version              string            `json:"version"`
	PackageManager       string            `json:"packageManager"`
	Dependencies         map[string]string `json:"dependencies"`
	DevDependencies      map[string]string `json:"devDependencies"`
	PeerDependencies     map[string]string `json:"peerDependencies"`
	PeerDependenciesMeta map[string]struct {
		Optional bool `json:"optional"`
	} `json:"peerDependenciesMeta"`
	Exports       map[string]json.RawMessage `json:"exports"`
	PublishConfig struct {
		Exports map[string]json.RawMessage `json:"exports"`
	} `json:"publishConfig"`
	Nocobase struct {
		BuiltAt            *string              `json:"builtAt"`
		DevelopmentPlugins map[string]*manifest `json:"developmentPlugins"`
		PluginSources      map[string]string    `json:"pluginSources"`
		DeprecatedEntries  []surface            `json:"deprecatedEntries"`
		Title              any                  `json:"title"`
		Description        any                  `json:"description"`
		Docs               any                  `json:"docs"`
		Edition            string               `json:"edition"`
		PluginPolicy       string               `json:"pluginPolicy"`
	} `json:"nocobase"`
}

// PackageDistribution extracts the Foundation catalog for the default application.
// The deployment manifest must already be staged in outputDir.
func PackageDistribution(workspaceRoot, outputDir string) error {
	appRoot := filepath.Join(workspaceRoot, defaultTemplate)
	var deployment manifest
	if err := readJSON(filepath.Join(outputDir, "package.json"), &deployment); err != nil {
		return err
	}
	if deployment.Nocobase.BuiltAt == nil {
		return fmt.Errorf("Foundation packaging requires a built application manifest in %s", outputDir)
	}
	server, err := registrations(filepath.Join(appRoot, "server", "plugins.ts"), serverSurface, "defineServerPlugins")
	if err != nil {
		return err
	}
	var cli struct {
		Plugins []string `json:"plugins"`
	}
	err = readJSON(filepath.Join(outputDir, "cli", "plugins.json"), &cli)
	if errors.Is(err, os.ErrNotExist) {
		cli.Plugins, err = registrations(filepath.Join(appRoot, "cli", "plugins.ts"), cliSurface, "defineCliPlugins")
	}
	if err != nil {
		return err
	}
	declarations := make(map[string]string)
	for name := range deployment.DevDependencies {
		if pluginPackageName.MatchString(name) {
			declarations[name] = "devDependencies"
		}
	}
	for name := range deployment.Dependencies {
		if pluginPackageName.MatchString(name) {
			declarations[name] = "dependencies"
		}
	}
	for name := range deployment.Nocobase.DevelopmentPlugins {
		if pluginPackageName.MatchString(name) {
			declarations[name] = "devDependencies"
		}
	}
	// Server registrations appear first, in composition order, then the other declarations sorted by package name.
	var remaining []string
	for name := range declarations {
		if !slices.Contains(server, name) {
			remaining = append(remaining, name)
		}
	}
	slices.Sort(remaining)
	manager, err := deploymentPackageManager(outputDir, deployment.PackageManager)
	if err != nil {
		return err
	}
	result := catalog{PackageManager: manager, Plugins: make([]pluginFacts, 0, len(server)+len(remaining))}
	for _, name := range append(slices.Clone(server), remaining...) {
		metadata, recorded := deployment.Nocobase.DevelopmentPlugins[name]
		if !recorded {
			metadata, err = deployedPlugin(workspaceRoot, outputDir, name, deployment.Dependencies[name])
			if err != nil {
				return err
			}
		}
		item := pluginFacts{
			PackageName: name, Source: deployment.Nocobase.PluginSources[name], DependencyField: declarations[name],
			Server: slices.Contains(server, name), CLI: slices.Contains(cli.Plugins, name),
			Metadata: pluginMetadata{Requires: []string{}, OptionalRequires: []string{}},
		}
		if !slices.Contains([]string{"official", "custom", "third-party"}, item.Source) {
			item.Source = "unknown"
		}
		if metadata != nil {
			item.withManifest(metadata)
		}
		result.Plugins = append(result.Plugins, item)
	}
	return writeCatalog(outputDir, result)
}

func deployedPlugin(workspaceRoot, outputDir, name, dependency string) (*manifest, error) {
	deployment := filepath.Join(workspaceRoot, defaultTemplate, "dist")
	candidates := []string{filepath.Join(outputDir, "node_modules", name), filepath.Join(deployment, "node_modules", name)}
	if target, ok := strings.CutPrefix(dependency, "file:"); ok {
		if !filepath.IsAbs(target) {
			candidates = append(candidates, filepath.Join(deployment, target))
			target = filepath.Join(outputDir, target)
		}
		candidates = append(candidates, target)
	}
	if strings.HasPrefix(name, "@nocobase/") && dependency != "" {
		candidates = append(candidates, filepath.Join(workspaceRoot, "packages", "plugins", strings.TrimPrefix(name, "@nocobase/")))
	}
	for _, candidate := range candidates {
		var plugin manifest
		err := readJSON(filepath.Join(candidate, "package.json"), &plugin)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if plugin.Name == name {
			return &plugin, nil
		}
	}
	return nil, nil
}

func (p *pluginFacts) withManifest(m *manifest) {
	p.Installed = true
	entries := m.Exports
	if m.PublishConfig.Exports != nil {
		entries = m.PublishConfig.Exports
	}
	for _, s := range surfaces {
		if raw := entries["./"+string(s)]; len(raw) != 0 && !bytes.Equal(raw, []byte("null")) {
			p.Entries = append(p.Entries, s)
		}
		if slices.Contains(m.Nocobase.DeprecatedEntries, s) {
			p.Deprecated = append(p.Deprecated, s)
		}
	}
	p.Metadata.Version = m.Version
	p.Metadata.Title = localizedText(m.Nocobase.Title, nil)
	p.Metadata.Description = localizedText(m.Nocobase.Description, nil)
	p.Metadata.Docs = localizedText(m.Nocobase.Docs, webAddress)
	if slices.Contains([]string{"pro", "enterprise"}, m.Nocobase.Edition) {
		p.Metadata.Edition = m.Nocobase.Edition
	}
	if slices.Contains([]string{"preinstall-and-enable", "preinstall-only", "do-not-preinstall", "deprecated"}, m.Nocobase.PluginPolicy) {
		p.Metadata.PluginPolicy = m.Nocobase.PluginPolicy
	}
	for name := range m.Dependencies {
		if pluginPackageName.MatchString(name) {
			p.Metadata.Requires = append(p.Metadata.Requires, name)
		}
	}
	for name := range m.PeerDependencies {
		if _, direct := m.Dependencies[name]; direct || !pluginPackageName.MatchString(name) {
			continue
		}
		p.Metadata.Requires = append(p.Metadata.Requires, name)
		if m.PeerDependenciesMeta[name].Optional {
			p.Metadata.OptionalRequires = append(p.Metadata.OptionalRequires, name)
		}
	}
	slices.Sort(p.Metadata.Requires)
	slices.Sort(p.Metadata.OptionalRequires)
}

func localizedText(value any, filter func(string) bool) any {
	usable := func(s string) bool { return s != "" && (filter == nil || filter(s)) }
	switch v := value.(type) {
	case string:
		if usable(v) {
			return v
		}
	case map[string]any:
		translations := make(map[string]string, len(v))
		for locale, text := range v {
			if text, ok := text.(string); ok && usable(text) {
				translations[locale] = text
			}
		}
		if len(translations) > 0 {
			return translations
		}
	}
	return nil
}

func webAddress(text string) bool {
	u, err := url.Parse(text)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && (u.Host != "" || u.Opaque != "")
}

func packageManager(value string) string {
	name, _, _ := strings.Cut(value, "@")
	switch name {
	case "pnpm", "npm", "yarn":
		return name
	default:
		return ""
	}
}

func deploymentPackageManager(root, value string) (string, error) {
	if manager := packageManager(value); manager != "" {
		return manager, nil
	}
	for _, lockfile := range []struct{ filename, manager string }{{"pnpm-lock.yaml", "pnpm"}, {"yarn.lock", "yarn"}, {"package-lock.json", "npm"}} {
		_, err := os.Stat(filepath.Join(root, lockfile.filename))
		if err == nil {
			return lockfile.manager, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	return "pnpm", nil
}

func readJSON(path string, target any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, target); err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	return nil
}

func writeCatalog(outputDir string, result catalog) error {
	file, err := os.CreateTemp(outputDir, ".foundation-plugins-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")
	writeErr := encoder.Encode(result)
	if writeErr == nil {
		writeErr = file.Chmod(0o644)
	}
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), filepath.Join(outputDir, CatalogFilename))
}
