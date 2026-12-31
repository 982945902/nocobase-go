package configcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
	"nocobase.local/server/internal/config"
)

type change struct {
	path   string
	value  any
	order  []string
	unset  bool
	policy *policy
}

func write(ctx context.Context, c *command) (object, *failure) {
	setting := c.name == "config set"
	changes, problem := parseChanges(c, setting)
	if problem != nil {
		return nil, problem
	}
	cfg, i, rules, loadErr := (options{c}).inspect()
	if loadErr != nil {
		i = &config.Inspection{Sensitive: rules.sensitive, Store: "none"}
	}
	if setting && !c.has("from-env") && !c.has("literal") {
		names := []string{}
		for _, change := range changes {
			name, _ := change.value.(string)
			if envName.MatchString(name) && i.IsSensitive(change.path) {
				names = append(names, name)
			}
		}
		values, _ := config.ConfigEnvironment((options{c}).configOptions(), names)
		if len(values) > 0 {
			return nil, fail(2, "INVALID_ASSIGNMENT", "A sensitive value matches an existing environment variable name. Pass --from-env to read its value or --literal to store the name.")
		}
	}
	target := c.opt("target")
	if target == "" || target == "auto" {
		files, stored := []string{}, []string{}
		for _, change := range changes {
			path := i.PublicPath(change.path)
			p := rules.policy(change.path, i)
			named, dynamic := rules.named(change.path)
			knownNamedField := dynamic && named.group.Writable && !p.locked && entryName(named.group, named.name)
			if i.Store != "none" && (p.writable || knownNamedField) {
				stored = append(stored, path)
			} else {
				files = append(files, path)
			}
		}
		if len(files) > 0 && len(stored) > 0 {
			f := fail(2, "CONFIG_MIXED_TARGET", "This batch would write to both config.yml and the configuration store.")
			f.Suggestions = []any{"Split the batch by target, or pass --target file to write all paths to config.yml."}
			f.Details = object{"filePaths": files, "storePaths": stored}
			return nil, f
		}
		target = "file"
		if len(stored) > 0 {
			target = "store"
		}
	}
	if target == "store" {
		if loadErr != nil {
			return nil, fail(1, "CONFIG_NOT_LOADABLE", "The configuration could not be loaded.")
		}
		manager, db, problem := openStore(ctx, cfg, i)
		if problem != nil {
			return nil, problem
		}
		defer manager.Close()
		snapshot, err := config.LoadStoreBackup(ctx, db)
		if err != nil {
			return nil, fail(1, "CONFIG_STORE_UNAVAILABLE", "The configuration store is unavailable.")
		}
		return writeStore(ctx, c, cfg, i, rules, db, snapshot, changes, false)
	}
	return writeYAML(ctx, c, cfg, i, rules, changes, setting, loadErr == nil)
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func parseChanges(c *command, setting bool) ([]change, *failure) {
	if !setting {
		changes := make([]change, 0, len(c.args))
		if len(c.args) == 0 {
			return nil, fail(2, "INVALID_PATH", "Pass one or more valid dotted configuration paths.")
		}
		for _, path := range c.args {
			if !validPath(path) {
				return nil, fail(2, "INVALID_PATH", "Pass one or more valid dotted configuration paths.")
			}
			changes = append(changes, change{path: path, unset: true})
		}
		return changes, nil
	}
	invalid := fail(2, "INVALID_ASSIGNMENT", "Write each assignment as key=value, or provide a JSON batch.")
	if c.has("from-file") || c.has("stdin") {
		if len(c.args) > 0 || c.has("from-file") && c.has("stdin") || c.has("from-env") {
			return nil, invalid
		}
		var data []byte
		var err error
		if c.has("stdin") {
			data, err = io.ReadAll(os.Stdin)
		} else {
			data, err = os.ReadFile(c.opt("from-file"))
		}
		if err != nil {
			return nil, invalid
		}
		var entries object
		if json.Unmarshal(data, &entries) == nil && entries != nil {
			changes := make([]change, 0, len(entries))
			root := yamlDocument(data)
			for _, key := range orderedChangeKeys(entries, yamlKeys(root)) {
				if !validPath(key) {
					return nil, invalid
				}
				item := change{path: key, value: entries[key]}
				if _, ok := item.value.(object); ok && root != nil {
					item.order = mappingLeafOrder(inspectionYAMLChild(root, key))
				}
				changes = append(changes, item)
			}
			if len(changes) == 0 {
				return nil, invalid
			}
			return changes, nil
		}
		var rows []map[string]json.RawMessage
		if json.Unmarshal(data, &rows) != nil || len(rows) == 0 {
			return nil, invalid
		}
		changes := make([]change, 0, len(rows))
		for _, row := range rows {
			var key string
			var value any
			if json.Unmarshal(row["path"], &key) != nil || !validPath(key) || json.Unmarshal(row["value"], &value) != nil {
				return nil, invalid
			}
			item := change{path: key, value: value}
			if _, ok := value.(object); ok {
				item.order = mappingLeafOrder(yamlDocument(row["value"]))
			}
			changes = append(changes, item)
		}
		return dedupeChanges(changes), nil
	}
	args := c.args
	if c.has("json-value") && len(args) == 2 && !strings.Contains(args[0], "=") {
		args = []string{args[0] + "=" + args[1]}
	}
	if len(args) == 0 || c.has("from-env") && c.has("json-value") {
		return nil, invalid
	}
	changes := make([]change, 0, len(args))
	var names []string
	for _, raw := range args {
		key, text, ok := strings.Cut(raw, "=")
		key = strings.TrimSpace(key)
		if !ok || !validPath(key) {
			return nil, invalid
		}
		var value any
		switch {
		case c.has("from-env"):
			text = strings.TrimSpace(text)
			if !envName.MatchString(text) {
				return nil, invalid
			}
			names = append(names, text)
			value = text
		case c.has("json-value"):
			if json.Unmarshal([]byte(text), &value) != nil {
				return nil, invalid
			}
		case strings.TrimSpace(text) == "":
			value = ""
		default:
			var doc yaml.Node
			if yaml.Unmarshal([]byte(text), &doc) != nil || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.ScalarNode || doc.Content[0].Decode(&value) != nil {
				return nil, invalid
			}
		}
		item := change{path: key, value: value}
		if _, ok := value.(object); ok {
			item.order = mappingLeafOrder(yamlDocument([]byte(text)))
		}
		changes = append(changes, item)
	}
	if len(names) > 0 {
		values, err := config.ConfigEnvironment((options{c}).configOptions(), names)
		if err != nil {
			return nil, fail(1, "CONFIG_SET_FAILED", "Could not read the deployment environment.")
		}
		for index, change := range changes {
			value, ok := values[change.value.(string)]
			if !ok {
				return nil, fail(2, "ENVIRONMENT_VARIABLE_MISSING", "A required environment variable for this assignment is not set.")
			}
			changes[index].value = value
		}
	}
	return dedupeChanges(changes), nil
}

func orderedChangeKeys(values object, order []string) []string {
	if len(order) != len(values) {
		return sortedKeys(values)
	}
	seen := make(map[string]bool, len(order))
	for _, key := range order {
		if _, ok := values[key]; !ok || seen[key] {
			return sortedKeys(values)
		}
		seen[key] = true
	}
	return order
}

func dedupeChanges(changes []change) []change {
	index := map[string]int{}
	result := make([]change, 0, len(changes))
	for _, change := range changes {
		if pos, ok := index[change.path]; ok {
			result[pos] = change
			continue
		}
		index[change.path] = len(result)
		result = append(result, change)
	}
	return result
}

func writeYAML(ctx context.Context, c *command, cfg config.Config, i *config.Inspection, rules rules, changes []change, setting, loaded bool) (object, *failure) {
	path, exists, err := configPath(c)
	if err != nil {
		return nil, fail(1, "CONFIG_SET_FAILED", "Could not locate the configuration file.")
	}
	if !exists {
		return nil, fail(1, "NOT_CONFIGURED", "This application has no configuration file.")
	}
	if ext := strings.ToLower(filepath.Ext(path)); ext != ".yml" && ext != ".yaml" {
		return nil, fail(2, "UNSUPPORTED_FORMAT", "The deployment configuration is not YAML. Edit it directly.")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fail(1, "CONFIG_SET_FAILED", "Could not read the configuration file.")
	}
	revision := textRevision(raw)
	if c.has("if-revision") && c.opt("if-revision") != revision {
		return nil, fileConflict(revision)
	}
	var doc yaml.Node
	if yaml.Unmarshal(raw, &doc) != nil || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, fail(2, "NOT_A_SECTION", "The deployment configuration is not a YAML mapping.")
	}
	parent := doc.Content[0]
	changed, created, unchanged, missing, unconfirmed, unknown := []string{}, []string{}, []string{}, []string{}, []string{}, []string{}
	planned, shadowed, suggestions := []object{}, []object{}, []object{}
	fallback := object{}
	storeName := "none"
	var stored map[string]config.StoreEntry
	if loaded && i.Store == "database" {
		storeName = i.Store
		manager, db, problem := openStore(ctx, cfg, i)
		if problem == nil {
			if snapshot, err := config.LoadStoreAll(ctx, db); err == nil {
				stored = snapshot.Entries
			}
			_ = manager.Close()
		}
	}
	fileWarnings := []string{}
	for _, change := range changes {
		key := change.path
		shown := i.PublicPath(key)
		if shown == "" {
			shown = "[redacted]"
		}
		old, blocked := yamlAt(parent, key)
		if blocked {
			return nil, fail(2, "NOT_A_SECTION", "A parent configuration path is not a mapping.")
		}
		if change.unset {
			if old == nil {
				missing = appendUnique(missing, shown)
				continue
			}
			if old.Kind == yaml.MappingNode && !c.has("entry") {
				return nil, fail(2, "NOT_A_LEAF", "Use --entry to remove an entire YAML map.")
			}
			yamlRemove(parent, key)
			fallback[shown] = "none"
			if _, ok := valueAt(i.Defaults, key); ok {
				fallback[shown] = "default"
			}
		} else {
			if i.IsSensitive(key) && !c.has("from-env") && !c.has("from-file") && !c.has("stdin") {
				fileWarnings = append(fileWarnings, shown+" looks like a secret and was given on the command line, where it stays in the shell history. Prefer --from-env.")
			}
			section, _, _ := strings.Cut(key, ".")
			_, declared := rules[section]
			_, present := i.Effective[section]
			existing, _ := yamlChild(parent, section)
			if loaded && !declared && !present && existing == nil && !inExample(c, section) {
				f := fail(2, "UNKNOWN_KEY", fmt.Sprintf("%q is not a configuration section this application knows, so nothing would read %s.", strings.Split(shown, ".")[0], shown))
				f.Details = object{"key": shown}
				return nil, f
			}
			policy := rules.policy(key, i)
			if policy.known && !i.IsSensitive(key) && !validValue(policy, change.value) {
				return nil, fail(2, "INVALID_ASSIGNMENT", "A requested value does not match its configuration type or allowed values.")
			}
			if old != nil {
				if old.Kind == yaml.MappingNode && valueKind(change.value) != "object" {
					return nil, fail(2, "NOT_A_LEAF", "Pass a JSON object to replace an entire configuration map.")
				}
				var existing any
				if old.Decode(&existing) == nil && equalJSON(existing, change.value) {
					unchanged = appendUnique(unchanged, shown)
					continue
				}
			} else {
				created = appendUnique(created, shown)
			}
			if !yamlSet(parent, key, change.value) {
				return nil, fail(2, "NOT_A_SECTION", "A parent configuration path is not a mapping.")
			}
			if old == nil && loaded && !knownFileValue(i, rules, key) {
				unknown = appendUnique(unknown, shown)
				fileWarnings = append(fileWarnings, shown+" is a new configuration key the application does not recognize.")
			}
		}
		if !loaded {
			unconfirmed = appendUnique(unconfirmed, shown)
		}
		changed = appendUnique(changed, shown)
		op := "set"
		if change.unset {
			op = "unset"
		}
		planned = append(planned, object{"path": shown, "op": op, "created": old == nil})
		for _, envPath := range sortedKeys(i.Variables) {
			variable := i.Variables[envPath]
			if !pathsOverlap(key, envPath) {
				continue
			}
			shadowed = append(shadowed, object{"path": i.PublicPath(envPath), "variable": variable})
			timing := "was changed"
			if c.has("dry-run") {
				timing = "would be changed"
			}
			message := fmt.Sprintf("%s %s in %s, but environment variable %s overrides it at runtime. Update or unset %s to let the file value take effect.", i.PublicPath(envPath), timing, filepath.Base(path), variable, variable)
			suggestions = append(suggestions, object{"message": message})
			if change.unset {
				fallback[shown] = "env"
			}
		}
		for _, storePath := range sortedKeys(stored) {
			if pathsOverlap(key, storePath) && variableFor(i, storePath) == "" && effectivePolicy(rules, storePath, config.StoreSnapshot{Entries: stored}, i).acceptsStored {
				shadowed = append(shadowed, object{"path": i.PublicPath(storePath), "by": "store"})
				suggestions = append(suggestions, object{"message": "The active configuration store overrides this value. Reset its runtime override to follow the deployment file."})
			}
		}
	}
	dry := c.has("dry-run")
	refuseShadow := c.has("fail-on-shadowed") && len(shadowed) > 0
	if len(changed) > 0 {
		output, err := yamlBytes(&doc)
		if err != nil {
			return nil, fail(1, "CONFIG_SET_FAILED", "Could not serialize the deployment configuration.")
		}
		if cfg.HasPluginVariants() || setting && (loaded || c.has("json-value") || c.has("from-file") || c.has("stdin")) {
			preview := &config.Inspection{Sensitive: rules.sensitive}
			opts := (options{c}).configOptions()
			opts.Inspection = preview
			proposed, err := config.PreviewYAML(opts, path, output)
			issues := validationIssues(proposed, rules, preview)
			if err == nil && proposed.HasPluginVariants() {
				snapshot := config.StoreSnapshot{Entries: stored}
				issues = append(issues, pluginIssues(ctx, proposed, snapshot, nil, &cfg)...)
			}
			if problem := invalidEdit(preview, issues, namedIssues(cfg, rules, i)); problem != nil {
				return nil, problem
			}
			if err != nil {
				return nil, fail(2, "CONFIG_INVALID", "The changed configuration does not pass its validation.")
			}
		}
		if !dry {
			if problem := publishEdit(path, output, revision); problem != nil {
				return nil, problem
			}
			revision = textRevision(output)
		}
	}
	takesEffect := "unchanged"
	if len(changed) > 0 {
		takesEffect = "restart"
	}
	if len(shadowed) > 0 {
		takesEffect = "shadowed"
	}
	c.noop = dry || len(changed) == 0
	data := object{"configFile": path, "revision": revision, "shadowed": shadowed, "suggestions": suggestions, "target": "file", "storeName": storeName, "takesEffect": takesEffect, "unconfirmed": unconfirmed}
	if dry {
		data["planned"] = planned
	}
	if setting {
		data["changed"], data["created"], data["unchanged"], data["unknownToDefaults"] = changed, created, unchanged, unknown
	} else {
		data["removed"], data["missing"], data["fallback"] = changed, missing, fallback
	}
	for _, suggestion := range suggestions {
		fileWarnings = append(fileWarnings, suggestion["message"].(string))
	}
	if refuseShadow {
		message := "The proposed edit would be shadowed."
		if !dry {
			message = "The edit was saved but is shadowed."
		}
		f := fail(2, "CONFIG_SHADOWED", message)
		for _, suggestion := range suggestions {
			f.Suggestions = append(f.Suggestions, suggestion)
		}
		data["warnings"] = fileWarnings
		f.Details = data
		return nil, f
	}
	c.warnings = append(c.warnings, fileWarnings...)
	if storeName == "database" && stored == nil {
		c.warnings = append(c.warnings, storeUnavailableMessage)
	}
	if setting {
		verb := "Updated"
		if dry {
			verb = "Would update"
		}
		if len(changed) > 0 {
			c.say("%s %s: %s.", verb, path, strings.Join(changed, ", "))
		} else {
			c.say("No changes to %s.", path)
		}
		c.say("Target: file (store: %s). Takes effect: %s.", storeName, takesEffect)
		return object{"configFile": path, "changed": changed, "data": data}, nil
	}
	verb := "Removed"
	if dry {
		verb = "Would remove"
	}
	shown := strings.Join(changed, ", ")
	if shown == "" {
		shown = "(nothing)"
	}
	c.say("%s from %s: %s.", verb, path, shown)
	c.say("Target: file (store: %s). Takes effect: %s.", storeName, takesEffect)
	return object{"data": data}, nil
}

func knownFileValue(i *config.Inspection, rules rules, path string) bool {
	if _, known := rules.named(path); known {
		return true
	}
	if _, exists := valueAt(i.Effective, path); exists {
		return true
	}
	if _, exists := valueAt(i.Defaults, path); exists {
		return true
	}
	for index := strings.LastIndexByte(path, '.'); index >= 0; index = strings.LastIndexByte(path, '.') {
		path = path[:index]
		value, _ := valueAt(i.Defaults, path)
		if mapping, ok := value.(object); ok && len(mapping) == 0 {
			return true
		}
	}
	return false
}

func inExample(c *command, section string) bool {
	for _, root := range []string{c.root, deploymentDir(c.root)} {
		raw, err := os.ReadFile(filepath.Join(root, "config.example.yml"))
		if err != nil {
			continue
		}
		var doc yaml.Node
		if yaml.Unmarshal(raw, &doc) != nil || len(doc.Content) != 1 {
			continue
		}
		if child, _ := yamlChild(doc.Content[0], section); child != nil {
			return true
		}
	}
	return false
}

func pathsOverlap(a, b string) bool { return matches(a, []string{b}) || matches(b, []string{a}) }

func yamlAt(node *yaml.Node, path string) (*yaml.Node, bool) {
	for part := range strings.SplitSeq(path, ".") {
		if node.Kind != yaml.MappingNode {
			return nil, true
		}
		node, _ = yamlChild(node, part)
		if node == nil {
			return nil, false
		}
	}
	return node, false
}

func equalJSON(a, b any) bool {
	if reflect.DeepEqual(a, b) {
		return true
	}
	first, err := json.Marshal(a)
	second, err2 := json.Marshal(b)
	return err == nil && err2 == nil && string(first) == string(second)
}

func fileConflict(revision string) *failure {
	f := fail(1, "REVISION_CONFLICT", "The configuration file has changed.")
	f.Details = object{"currentRevision": revision}
	return f
}

func publishEdit(path string, data []byte, revision string) *failure {
	generic := fail(1, "CONFIG_SET_FAILED", "Could not write the deployment configuration.")
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return generic
	}
	lockPath := target + ".lock"
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, os.ErrExist) {
		return fail(1, "CONFIG_FILE_LOCKED", "The configuration file is locked by another edit.")
	}
	if err != nil {
		return generic
	}
	defer os.Remove(lockPath)
	defer lock.Close()
	previous, err := os.ReadFile(target)
	if err != nil {
		return generic
	}
	if current := textRevision(previous); current != revision {
		return fileConflict(current)
	}
	info, err := os.Stat(target)
	if err != nil {
		return generic
	}
	if replaceFile(target, data, info.Mode().Perm()) != nil {
		return generic
	}
	return nil
}
