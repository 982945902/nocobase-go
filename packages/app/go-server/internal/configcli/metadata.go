package configcli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"nocobase.local/server/internal/config"
)

type options struct{ *command }

type outcome struct {
	result object
	text   string
}

func problem(code string, exit int, message string) *failure { return fail(exit, code, message) }
func (o options) flag(name string) string                    { return o.opt(name) }

func manifest(_ context.Context, c *command) (object, *failure)  { return reportMetadata(c) }
func variables(_ context.Context, c *command) (object, *failure) { return reportMetadata(c) }
func env(_ context.Context, c *command) (object, *failure)       { return reportMetadata(c) }

func reportMetadata(c *command) (object, *failure) {
	result, err := (options{c}).metadata()
	if err != nil {
		return nil, err.(*failure)
	}
	c.say("%s", strings.TrimRight(result.text, "\n"))
	return result.result, nil
}

type field struct {
	Path, Type                 string
	Default                    any
	Secret, Writable, Required bool
	Enum                       []any
}

type namedGroup struct {
	Path, KeyPattern, Discriminator, Apply string
	Writable                               bool
	Protected, Reserved                    []string
	Variants                               map[string]struct{ Fields []field }
}

type section struct {
	Bootstrap                  bool
	Writable, Readonly, Secret []string
	Apply                      []any
	KnownPaths                 []field
	NamedEntries               []namedGroup
	Variants                   map[string]struct{ Aliases map[string]map[string]string }
}

type rules map[string]section

func deploymentDir(root string) string {
	for _, name := range []string{"config-manifest.json", "variables.json"} {
		if _, err := os.Stat(filepath.Join(root, "dist", name)); err == nil {
			return filepath.Join(root, "dist")
		}
	}
	for _, name := range []string{"config-manifest.json", "variables.json"} {
		if _, err := os.Stat(filepath.Join(root, name)); err == nil {
			return root
		}
	}
	return filepath.Join(root, "dist")
}

func (o options) configOptions() config.Options {
	return config.Options{Root: o.root, CodeDir: deploymentDir(o.root)}
}

func (o options) document(name string) (object, error) {
	data, err := os.ReadFile(filepath.Join(deploymentDir(o.root), name))
	if err != nil {
		return nil, problem("CONFIG_METADATA_UNAVAILABLE", 1, "The deployment configuration metadata is unavailable.")
	}
	var doc object
	if json.Unmarshal(data, &doc) != nil || doc == nil {
		return nil, problem("CONFIG_METADATA_INVALID", 1, "The deployment configuration metadata is invalid.")
	}
	return doc, nil
}

func (o options) rules() rules {
	doc, _ := o.document("config-manifest.json")
	data, _ := json.Marshal(doc["sections"])
	var rules rules
	_ = json.Unmarshal(data, &rules)
	return rules
}

func valueAt(values object, path string) (any, bool) {
	var value any = values
	for part := range strings.SplitSeq(path, ".") {
		next, _ := value.(object)
		var ok bool
		value, ok = next[part]
		if !ok {
			return nil, false
		}
	}
	return value, true
}

func hasPath(pattern, path string) bool {
	return matchSegments(strings.Split(pattern, "."), strings.Split(path, "."))
}

func matchSegments(pattern, path []string) bool {
	if len(pattern) == 0 {
		return len(path) == 0
	}
	if pattern[0] == "**" {
		for i := range len(path) + 1 {
			if matchSegments(pattern[1:], path[i:]) {
				return true
			}
		}
		return false
	}
	return len(path) != 0 && (pattern[0] == "*" || pattern[0] == path[0]) && matchSegments(pattern[1:], path[1:])
}

func (r rules) sensitive(path string) bool {
	name, key, ok := strings.Cut(path, ".")
	if !ok {
		return false
	}
	sec := r[name]
	for _, pattern := range sec.Secret {
		if hasPath(pattern, key) || hasPath(pattern+".**", key) {
			return true
		}
	}
	for _, group := range sec.NamedEntries {
		if !strings.HasPrefix(path, group.Path+".") {
			continue
		}
		_, sub, _ := strings.Cut(strings.TrimPrefix(path, group.Path+"."), ".")
		aliases := sec.Variants[variantPattern(name, group.Path)].Aliases
		for kind, variant := range group.Variants {
			canonical := sub
			if target := aliases[kind][sub]; target != "" {
				canonical = target
			}
			for _, f := range variant.Fields {
				if f.Secret && hasPath(f.Path+".**", canonical) {
					return true
				}
			}
		}
	}
	return false
}

func (o options) inspect() (config.Config, *config.Inspection, rules, error) {
	rules := o.rules()
	inspect := &config.Inspection{Sensitive: rules.sensitive}
	opts := o.configOptions()
	opts.Inspection = inspect
	cfg, err := config.Load(opts)
	return cfg, inspect, rules, err
}

// A built manifest records storage defaults from the build directory. The
// deployed application resolves these defaults against its own storage path.
func (o options) relocateStorageDefaults(doc object) {
	sections, _ := doc["sections"].(object)
	env, err := config.ConfigEnvironment(o.configOptions(), []string{"APP_STORAGE_DIR"})
	if err != nil {
		return
	}
	storage := strings.TrimSpace(env["APP_STORAGE_DIR"])
	if storage == "" {
		storage = "storage"
	}
	if !filepath.IsAbs(storage) {
		storage = filepath.Join(o.root, storage)
	}
	for _, section := range []struct{ name, path, suffix string }{
		{"database", "connections.main.filename", "database.sqlite"},
		{"drive", "disks.local.location", ""},
		{"jobs", "backends.memory.persistence.path", "jobs"},
		{"queue", "backends.memory.persistence.path", "queue"},
		{"session", "stores.fs.base", "sessions"},
		{"spa", "indexPath", ""},
	} {
		definition, _ := sections[section.name].(object)
		fields, _ := definition["knownPaths"].([]any)
		for _, raw := range fields {
			field, _ := raw.(object)
			defaultPath, _ := field["default"].(string)
			if field["path"] != section.path || !filepath.IsAbs(defaultPath) {
				continue
			}
			path := filepath.Join(storage, section.suffix)
			if section.name == "spa" {
				path = filepath.Join(deploymentDir(o.root), "client", "index.html")
			}
			for _, node := range fields {
				descriptor, _ := node.(object)
				if value, ok := descriptor["default"]; ok {
					descriptor["default"] = replaceManifestPath(value, defaultPath, path)
				}
			}
			break
		}
	}
}

func replaceManifestPath(value any, oldPath, newPath string) any {
	switch item := value.(type) {
	case string:
		if item == oldPath {
			return newPath
		}
	case object:
		for key, child := range item {
			item[key] = replaceManifestPath(child, oldPath, newPath)
		}
	case []any:
		for index, child := range item {
			item[index] = replaceManifestPath(child, oldPath, newPath)
		}
	}
	return value
}

func (o options) metadata() (outcome, error) {
	filename := "config-manifest.json"
	if o.name == "config variables" || o.name == "config env" {
		filename = "variables.json"
	}
	doc, err := o.document(filename)
	if err != nil {
		return outcome{}, err
	}
	if o.name == "config env" {
		variables, ok := doc["variables"].([]any)
		if !ok {
			return outcome{}, problem("CONFIG_METADATA_INVALID", 1, "The deployment variables manifest is invalid.")
		}
		names := make([]string, 0, len(variables))
		for _, item := range variables {
			if row, ok := item.(object); ok {
				if name, ok := row["name"].(string); ok {
					names = append(names, name)
				}
			}
		}
		env, err := config.ConfigEnvironment(o.configOptions(), names)
		if err != nil {
			return outcome{}, problem("CONFIG_ENV_FAILED", 1, "Could not read the deployment environment.")
		}
		declared, runtime := []object{}, []object{}
		for _, item := range variables {
			row, ok := item.(object)
			if !ok {
				continue
			}
			name, _ := row["name"].(string)
			path, _ := row["path"].(string)
			output := object{"name": name, "set": env[name] != ""}
			if description, ok := row["description"]; ok {
				output["description"] = description
			}
			if path == "" {
				if !o.has("missing-required") && len(o.flags["section"]) == 0 {
					runtime = append(runtime, output)
				}
				continue
			}
			section, _, _ := strings.Cut(path, ".")
			if len(o.flags["section"]) != 0 && !slices.Contains(o.flags["section"], section) || o.has("missing-required") && (row["required"] != true || output["set"] == true) {
				continue
			}
			output["path"], output["secret"], output["required"] = path, row["secret"] == true, row["required"] == true
			declared = append(declared, output)
		}
		slices.SortStableFunc(declared, func(a, b object) int {
			return strings.Compare(strings.ToLower(a["path"].(string)), strings.ToLower(b["path"].(string)))
		})
		rows := append(declared, runtime...)
		var text strings.Builder
		for _, row := range rows {
			marker := "○"
			if row["set"] == true {
				marker = "●"
			}
			fmt.Fprintf(&text, "%s %s", marker, row["name"])
			for _, key := range []string{"path", "description"} {
				if value, ok := row[key].(string); ok {
					fmt.Fprintf(&text, "  %s", value)
				}
			}
			text.WriteByte('\n')
		}
		text.WriteString("\n● set in the environment   ○ not set   `config variables` describes each one\n")
		return outcome{result: object{"variables": rows}, text: text.String()}, nil
	}
	if o.name == "config manifest" {
		o.relocateStorageDefaults(doc)
	} else if o.name == "config variables" {
		if err := o.refreshVariables(doc); err != nil {
			return outcome{}, err
		}
	}
	if names := o.flags["section"]; len(names) != 0 {
		all, _ := doc["sections"].(object)
		filtered := object{}
		for _, name := range names {
			if sec, ok := all[name]; ok {
				filtered[name] = sec
			}
		}
		doc["sections"] = filtered
	}
	result := object{"manifest": doc}
	if out := o.flag("out"); out != "" {
		path, err := filepath.Abs(out)
		if err == nil {
			err = os.MkdirAll(filepath.Dir(path), 0755)
		}
		if err == nil {
			err = writeJSON(path, doc, 0644)
		}
		if err != nil {
			return outcome{}, problem("CONFIG_METADATA_WRITE_FAILED", 1, "Could not write the configuration manifest.")
		}
		result["file"] = path
		return outcome{result: result, text: "Wrote " + path}, nil
	}
	if o.name == "config variables" {
		var text strings.Builder
		rows, _ := doc["variables"].([]any)
		width := 0
		for _, item := range rows {
			row, _ := item.(object)
			name, _ := row["name"].(string)
			width = max(width, len(name))
		}
		for _, item := range rows {
			row, ok := item.(object)
			if !ok {
				continue
			}
			path, _ := row["path"].(string)
			if path == "" {
				path = "(runtime)"
			}
			fmt.Fprintf(&text, "%-*s  %s", width, row["name"], path)
			marks := []string{}
			if row["required"] == true {
				marks = append(marks, "required")
			}
			if row["secret"] == true {
				marks = append(marks, "secret")
			}
			if generator, ok := row["generate"].(string); ok && generator != "" {
				marks = append(marks, "generate:"+generator)
			}
			if row["firstStartOnly"] == true {
				marks = append(marks, "first start")
			}
			if len(marks) > 0 {
				fmt.Fprintf(&text, "  [%s]", strings.Join(marks, ", "))
			}
			text.WriteByte('\n')
			if d, ok := row["description"].(string); ok && d != "" {
				fmt.Fprintf(&text, "%*s  %s\n", width, "", d)
			}
		}
		return outcome{result: result, text: text.String()}, nil
	}
	return outcome{result: result, text: pretty(doc)}, nil
}

func (o options) refreshVariables(doc object) error {
	doc["generatedAt"] = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	if data, err := os.ReadFile(filepath.Join(deploymentDir(o.root), "package.json")); err == nil {
		var identity object
		if json.Unmarshal(data, &identity) == nil {
			if name, ok := identity["name"].(string); ok {
				app := object{"name": name}
				if version, ok := identity["version"].(string); ok {
					app["version"] = version
				}
				doc["app"] = app
			}
		}
	}
	var example object
	data, err := os.ReadFile(filepath.Join(o.root, "config.example.yml"))
	if err == nil {
		var decoded any
		if yaml.Unmarshal(data, &decoded) != nil {
			return problem("CONFIG_METADATA_INVALID", 1, "The deployment configuration example is invalid.")
		}
		example, _ = decoded.(object)
	} else if !os.IsNotExist(err) {
		return problem("CONFIG_METADATA_UNAVAILABLE", 1, "Could not read the deployment configuration example.")
	}
	rows, _ := doc["variables"].([]any)
	for _, item := range rows {
		row, _ := item.(object)
		path, _ := row["path"].(string)
		if path == "" {
			continue
		}
		value, _ := valueAt(example, path)
		provided := value != nil && value != "" && !containsExamplePlaceholder(value)
		if array, ok := value.([]any); ok && len(array) == 0 {
			provided = false
		}
		row["exampleProvided"] = provided
	}
	return nil
}

func containsExamplePlaceholder(value any) bool {
	switch value := value.(type) {
	case string:
		trimmed := strings.TrimSpace(value)
		return trimmed == "replace-with-a-unique-secret" || trimmed == "admin123"
	case object:
		for _, child := range value {
			if containsExamplePlaceholder(child) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(value, containsExamplePlaceholder)
	}
	return false
}

func pretty(value any) string {
	encoded, _ := json.MarshalIndent(value, "", "  ")
	return string(encoded)
}

func writeJSON(path string, value any, mode os.FileMode) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return replaceFile(path, append(data, '\n'), mode)
}
