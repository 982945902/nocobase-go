package configcli

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"nocobase.local/server/internal/config"
)

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

type policy struct {
	known, writable, locked, acceptsStored bool
	apply, kind, reason                    string
	enum                                   []any
}

func (r rules) policy(path string, i *config.Inspection) policy {
	return r.selectedPolicy(path, i, "")
}

func (r rules) selectedPolicy(path string, i *config.Inspection, selected string) policy {
	canonical := path
	name, relative, _ := strings.Cut(path, ".")
	sec, exists := r[name]
	p := policy{apply: "restart"}
	value, known := valueAt(i.Effective, path)
	p.known = known || exists && relative == ""
	p.kind = valueKind(value)
	for _, f := range sec.KnownPaths {
		if f.Path == relative {
			p.known, p.kind, p.enum = true, f.Type, f.Enum
			break
		}
	}
	for _, pattern := range sec.Writable {
		if hasPath(pattern, relative) {
			p.writable = true
			break
		}
	}
	for _, declaration := range sec.Apply {
		if mode, ok := declaration.(string); ok {
			p.apply = mode
			continue
		}
		choices, _ := declaration.(object)
		for _, pattern := range sortedKeys(choices) {
			if pattern == "*" || hasPath(pattern, relative) {
				if mode, ok := choices[pattern].(string); ok {
					p.apply = mode
				}
			}
		}
	}
	for _, group := range sec.NamedEntries {
		rest, ok := strings.CutPrefix(path, group.Path+".")
		if !ok {
			continue
		}
		entry, child, hasChild := strings.Cut(rest, ".")
		if !entryName(group, entry) {
			continue
		}
		root := group.Path + "." + entry
		variant, _ := valueAt(i.Effective, root+"."+group.Discriminator)
		kind, _ := variant.(string)
		if selected != "" {
			kind = selected
		}
		if group.Apply != "" {
			p.apply = group.Apply
		}
		eligible := group.Writable && !slices.Contains(group.Protected, entry)
		if !hasChild {
			p.known, p.writable, p.kind = true, eligible, "object"
			continue
		}
		if target := sec.Variants[variantPattern(name, group.Path)].Aliases[kind][child]; target != "" {
			child, canonical = target, root+"."+target
		}
		p.writable = false
		if child == group.Discriminator {
			p.known, p.kind, p.reason = true, "string", "variantKey"
			continue
		}
		candidates := group.Variants[kind].Fields
		if kind != "" {
			p.reason = "unknownPath"
		}
		if kind == "" {
			for _, name := range sortedKeys(group.Variants) {
				candidates = append(candidates, group.Variants[name].Fields...)
			}
		}
		for _, f := range candidates {
			if hasPath(f.Path+".**", child) {
				p.reason = ""
				if f.Path == child {
					p.known, p.writable, p.kind, p.enum = true, eligible && f.Writable, f.Type, f.Enum
				}
				break
			}
		}
	}
	for _, pattern := range sec.Readonly {
		if hasPath(pattern, relative) || canonical != path && hasPath(pattern, strings.TrimPrefix(canonical, name+".")) {
			p.writable = false
			p.reason = "notWritable"
			break
		}
	}
	locked := func(lock string) bool {
		return hasPath(lock+".**", path) || canonical != path && hasPath(lock+".**", canonical)
	}
	locks, _ := valueAt(i.Effective, "config.locked")
	switch locks := locks.(type) {
	case []any:
		for _, raw := range locks {
			if lock, ok := raw.(string); ok && locked(lock) {
				p.locked = true
				break
			}
		}
	case []string:
		for _, lock := range locks {
			if locked(lock) {
				p.locked = true
				break
			}
		}
	}
	if sec.Bootstrap && p.reason != "unknownPath" {
		p.reason = "bootstrap"
	}
	p.acceptsStored = p.writable && !sec.Bootstrap
	if p.locked {
		p.reason = "locked"
	}
	if sec.Bootstrap || p.locked {
		p.writable = false
	}
	return p
}

func entryName(group namedGroup, name string) bool {
	if slices.Contains(group.Reserved, name) || !validPath(name) {
		return false
	}
	if group.KeyPattern == "" {
		return true
	}
	valid, err := regexp.MatchString(group.KeyPattern, name)
	return err == nil && valid
}

func valueKind(value any) string {
	switch value.(type) {
	case string:
		return "string"
	case bool:
		return "boolean"
	case int, int64, uint64, float32, float64, json.Number:
		return "number"
	case []any, []string:
		return "array"
	case object:
		return "object"
	default:
		return "unknown"
	}
}

func variableFor(i *config.Inspection, path string) string {
	if variable := i.Variables[path]; variable != "" {
		return variable
	}
	for prefix, variable := range i.Variables {
		if strings.HasPrefix(path, prefix+".") {
			return variable
		}
	}
	return ""
}

func storeInfo(name string) object { return object{"name": name, "shared": name == "database"} }

func get(ctx context.Context, c *command) (object, *failure) {
	for _, path := range append(slices.Clone(c.args), c.flags["path"]...) {
		if !validPath(path) {
			return nil, fail(2, "INVALID_PATH", "Pass valid dotted configuration paths.")
		}
	}
	cfg, i, rules, err := (options{c}).inspect()
	path, exists, _ := configPath(c)
	if !exists && cfg.ConfigFile == "" {
		f := fail(1, "NOT_CONFIGURED", "This application has no configuration file.")
		f.Suggestions = []any{object{"message": "Write one first:", "run": object{"command": "nocobase", "args": []string{"config", "init"}}}}
		return nil, f
	}
	if err != nil {
		f := fail(1, "CONFIG_NOT_LOADABLE", "The configuration could not be loaded.")
		if text, err := os.ReadFile(path); err == nil {
			f.Details = object{"revision": textRevision(text)}
		}
		return nil, f
	}
	file, err := os.ReadFile(cfg.ConfigFile)
	if err != nil {
		return nil, fail(1, "CONFIG_GET_FAILED", "Could not read the deployment configuration file.")
	}
	revision := textRevision(file)
	revisions := object{"file": revision}
	snapshot := config.StoreSnapshot{}
	var storeOrder []string
	storeName := "none"
	warnings := []object{}
	warn := func(path, code, message string) {
		warnings = append(warnings, object{"level": "warning", "path": path, "code": code, "message": message})
	}
	if i.Store != "none" {
		switch {
		case i.Store != "database":
			if configured, _ := valueAt(i.Deployment, "config.store.type"); configured == i.Store {
				warn("config.store.type", "CONFIG_STORE_DISABLED", fmt.Sprintf("Configuration store %q is not registered (registered: database). Runtime writes are disabled.", i.Mask("config.store.type", i.Store)))
			} else {
				warn("config.store.type", "CONFIG_STORE_UNAVAILABLE", unattachedStoreMessage(i.Mask("config.store.type", i.Store)))
			}
		case cfg.Database.Name == "none" || cfg.Database.Dialect == "sqlite" && !sqliteExists(cfg):
			warn("config.store.type", "CONFIG_STORE_UNAVAILABLE", unattachedStoreMessage("database"))
		default:
			manager, db, problem := openStore(ctx, cfg, i)
			if problem == nil {
				snapshot, err = config.LoadStoreBackup(ctx, db)
				if err == nil {
					storeOrder = inspectionStoreOrder(ctx, db, cfg.Database.Dialect, snapshot)
				}
				_ = manager.Close()
			}
			if problem != nil || err != nil {
				warn("config.store", "CONFIG_STORE_UNAVAILABLE", storeUnavailableMessage)
			} else {
				storeName = i.Store
			}
		}
	}
	storedValues, unavailable, rejected := inspectionStoreValues(cfg, snapshot, i)
	if storeName != "none" {
		for path, value := range storedValues {
			p := effectivePolicy(rules, path, snapshot, i)
			if p.acceptsStored && variableFor(i, path) == "" && value != config.Redacted && !validValue(p, value) {
				rejected = true
				break
			}
		}
		if rejected {
			storeName, snapshot, storeOrder = "none", config.StoreSnapshot{}, nil
			storedValues = nil
			warn("config.store", "CONFIG_STORE_UNAVAILABLE", storeUnavailableMessage)
		} else {
			revisions["store"] = snapshot.Revision
			if len(rules["logging"].Writable) != 0 {
				warn("logging", "CONFIG_READ_BEFORE_STORE", "A writable section was read before the configuration store was attached.")
			}
		}
	}
	view := readInspectionView(options{c}, cfg, i, rules, file)
	for _, path := range storeOrder {
		if _, exists := storedValues[path]; !exists {
			continue
		}
		p := effectivePolicy(rules, path, snapshot, i)
		_, hasBase := view.base[path]
		section, _, _ := strings.Cut(path, ".")
		_, named := rules.named(path)
		if !p.acceptsStored && (named || !hasBase || rules[section].Bootstrap || p.reason == "variantKey" || p.reason == "unknownPath") {
			warnings = append(warnings, object{"level": "warning", "path": i.PublicPath(path), "code": "CONFIG_STORE_ORPHAN", "message": "Ignored a configuration store entry without an eligible deployment path."})
			delete(storedValues, path)
			continue
		}
		if !view.publicLeaf(i, path) {
			delete(storedValues, path)
			continue
		}
		view.add(path, nil)
	}
	view.applyStoredVariants(rules, i, storedValues)
	for _, path := range storeOrder {
		if reason := unavailable[path]; reason != "" {
			warnings = append(warnings, object{"level": "warning", "path": i.PublicPath(path), "code": "CONFIG_STORE_UNSEALABLE", "message": reason + ", so the value below the store applies. Set it again, or unset it to restore the default."})
		}
	}
	paths := c.args
	if c.name == "config list" {
		paths = c.flags["path"]
	}
	view.orderEffective()
	effectiveCount := len(view.paths)
	view.addOptional(rules, i)
	selected := view.selectPaths(c.args, effectiveCount)
	items := []object{}
	explanations := []object{}
	for _, path := range selected {
		if !matches(path, paths) {
			continue
		}
		if sections := c.flags["section"]; len(sections) != 0 {
			name, _, _ := strings.Cut(path, ".")
			if !slices.Contains(sections, name) {
				continue
			}
		}
		if view.drivers[path] || view.concealed[path] != "" {
			if c.has("editable") || c.has("status") {
				continue
			}
			row := object{"path": path, "value": nil, "source": "defaults", "recommendedTarget": "file"}
			if source := view.concealed[path]; source != "" {
				row["value"], row["source"], row["secret"] = config.Redacted, source, true
				if variable := variableFor(i, path); variable != "" {
					row["source"], row["variable"], row["recommendedTarget"] = "env", variable, "env"
				}
			}
			items = append(items, row)
			encoded, _ := json.Marshal(row["value"])
			if c.name == "config list" {
				c.say("%s = %s [unknown]", path, encoded)
			} else {
				c.say("%s = %s (%s)", path, encoded, explanationSource(row))
			}
			continue
		}
		p := effectivePolicy(rules, path, snapshot, i)
		if n, named := rules.named(path); named && n.field == n.group.Discriminator && !rules[strings.SplitN(path, ".", 2)[0]].Bootstrap {
			p.reason, p.writable = "variantKey", false
		}
		value := view.effective[path]
		defaultValue, defaultOk := view.defaults[path]
		deployment, deployed := view.deployment[path]
		base, hasBase := view.base[path]
		baseSrc := object{"source": "defaults"}
		if deployed {
			baseSrc = object{"source": "deployment", "sourceName": filepath.Base(cfg.ConfigFile)}
		}
		provenance := maps.Clone(baseSrc)
		variable := variableFor(i, path)
		stored, exists := storedValues[path]
		if exists && !publicAPIKeyField(path, stored) {
			stored = i.Mask(path, stored)
		}
		state := "readonly"
		editable := p.writable && storeName != "none" && variable == ""
		if editable {
			state = "default"
		}
		if exists {
			value = stored
			provenance = object{"source": "store"}
			if p.writable {
				state = "customized"
			}
		}
		if variable != "" {
			value = view.effective[path]
			if p.writable && storeName != "none" {
				state = "lockedByEnv"
			}
			provenance = object{"source": "env", "variable": variable}
		}
		public := publicAPIKeyField(path, value) || path == "apiKeys.systemApiKeyRoutes" && valueKind(value) == "boolean"
		optionalPasswordReset := value == nil && (path == "auth.passwordReset.enabled" || path == "auth.passwordReset.mailer")
		secret := value == config.Redacted || !public && !optionalPasswordReset && i.IsSensitive(path)
		if secret {
			value = config.Redacted
			if hasBase {
				base = config.Redacted
			}
		}
		target := "file"
		if editable {
			target = "store"
		}
		if variable != "" {
			target = "env"
		}
		actions := []string{}
		if p.writable && storeName != "none" {
			actions = append(actions, "set")
			if _, stored := snapshot.Entries[path]; stored {
				actions = append(actions, "reset")
			}
		}
		row := object{"path": path, "value": value, "source": provenance["source"], "provenance": provenance, "baseSource": baseSrc, "baseValue": base, "status": state, "editable": editable, "storeWritable": p.writable && storeName != "none", "apply": p.apply, "recommendedTarget": target, "actions": actions}
		for _, key := range []string{"sourceName", "variable"} {
			if val, ok := provenance[key]; ok {
				row[key] = val
			}
		}
		if secret {
			row["secret"] = true
		}
		if !hasBase {
			delete(row, "baseSource")
			delete(row, "baseValue")
			if !exists && variable == "" && path != "notification.channels.inbox.provider" {
				delete(row, "provenance")
			}
		}
		if exists && variable != "" {
			row["storeValue"], row["shadowedBy"] = stored, variable
		}
		if state == "lockedByEnv" {
			row["readonlyReason"] = "shadowedByEnv"
		}
		if state == "readonly" {
			reason := p.reason
			if path == "session.cookie" || path == "authorization" || path == "secrets" {
				reason = "unknownPath"
			}
			if reason == "" {
				named, isNamed := rules.named(path)
				switch {
				case isNamed && named.field == named.group.Discriminator:
					reason = "variantKey"
				case p.writable && storeName == "none":
					reason = "storeDisabled"
				case !hasBase && variable == "" && !p.writable:
					reason = "unknownPath"
				default:
					reason = "notWritable"
				}
			}
			row["readonlyReason"] = reason
		}
		if c.opt("status") != "" && c.opt("status") != state || c.has("editable") && (c.opt("editable") == "true") != editable {
			continue
		}
		items = append(items, row)
		encoded, _ := json.Marshal(value)
		if c.name == "config list" {
			if state == "customized" && hasBase {
				shown, _ := json.Marshal(base)
				c.say("%s = %s [%s] (default %s)", path, encoded, state, shown)
			} else {
				c.say("%s = %s [%s]", path, encoded, state)
			}
		} else {
			c.say("%s = %s (%s)", path, encoded, explanationSource(provenance))
		}
		if c.has("explain") {
			layers := []object{}
			if defaultOk {
				layers = append(layers, object{"layer": "defaults", "value": defaultValue})
			}
			if deployed {
				layers = append(layers, object{"layer": "deployment", "name": filepath.Base(cfg.ConfigFile), "value": deployment})
			}
			if exists {
				layers = append(layers, object{"layer": "store", "value": stored})
			}
			if variable != "" {
				layers = append(layers, object{"layer": "env", "name": variable, "value": value})
			}
			if secret {
				for _, layer := range layers {
					layer["value"] = config.Redacted
				}
			}
			current := maps.Clone(provenance)
			current["value"], current["status"] = value, state
			explanations = append(explanations, object{"path": path, "layers": layers, "effective": current})
		}
	}
	data := object{"items": items}
	if len(warnings) != 0 {
		data["warnings"] = warnings
		for _, warning := range warnings {
			c.warnings = append(c.warnings, fmt.Sprint(warning["message"]))
		}
	}
	if c.name == "config list" {
		if len(items) == 0 {
			c.say("No values match the filters.")
		}
		return object{"data": data}, nil
	}
	missing := []string{}
	named := []object{}
	for _, path := range paths {
		found := slices.ContainsFunc(items, func(item object) bool { return matches(item["path"].(string), []string{path}) })
		if c.has("explain") {
			for _, sec := range rules {
				for _, group := range sec.NamedEntries {
					name, child := strings.CutPrefix(path, group.Path+".")
					if group.KeyPattern == "" || path != group.Path && (!child || found || strings.Contains(name, ".") || !entryName(group, name)) {
						continue
					}
					locked := rules.policy(path, i).locked || rules.policy(path+"."+group.Discriminator, i).locked
					target := "file"
					if storeName != "none" && group.Writable && !locked && !slices.Contains(group.Protected, name) {
						target = "store"
					}
					variants := view.variants[group.Path]
					named = append(named, object{"path": path, "recommendedTarget": target, "keyPattern": group.KeyPattern, "discriminator": group.Discriminator, "variants": variants, "locked": locked})
					found = true
				}
			}
		}
		if !found {
			missing = appendUnique(missing, i.PublicPath(path))
		}
	}
	data["missing"], data["revision"], data["revisions"], data["store"] = missing, revision, revisions, storeInfo(storeName)
	if c.has("explain") {
		data["explain"] = explanations
		if len(named) != 0 {
			data["namedEntries"] = named
		}
		for _, e := range explanations {
			c.say("%s:", e["path"])
			for _, layer := range e["layers"].([]object) {
				name := ""
				if source, ok := layer["name"].(string); ok && source != "" {
					name = " (" + source + ")"
				}
				encoded, _ := json.Marshal(layer["value"])
				c.say("  %s%s: %s", layer["layer"], name, encoded)
			}
			effective := e["effective"].(object)
			value, _ := json.Marshal(effective["value"])
			c.say("  effective: %s from %s (%s)", value, explanationSource(effective), effective["status"])
			for _, item := range items {
				if item["path"] == e["path"] {
					c.say("  policy: editable=%t, apply=%s, recommendedTarget=%s", item["editable"], item["apply"], item["recommendedTarget"])
					break
				}
			}
		}
		for _, entry := range named {
			c.say("%s: keyPattern=%s, discriminator=%s, variants=%s, locked=%t, recommendedTarget=%s", entry["path"], entry["keyPattern"], entry["discriminator"], strings.Join(entry["variants"].([]string), ", "), entry["locked"], entry["recommendedTarget"])
		}
	}
	if len(missing) != 0 {
		c.say("Missing: %s.", strings.Join(missing, ", "))
	}
	if c.has("explain") {
		store := ""
		if snapshot.Revision != "" {
			store = ", store=" + snapshot.Revision
		}
		c.say("Revisions: file=%s%s", revision, store)
	} else {
		c.say("Revision: %s", revision)
	}
	return object{"data": data}, nil
}

func unattachedStoreMessage(name any) string {
	return fmt.Sprintf("The configured %q store was not attached. Auto writes to eligible paths still target the store. Pass --target file to edit the deployment baseline.", name)
}

func explanationSource(provenance object) string {
	for _, key := range []string{"variable", "sourceName", "source"} {
		if value, ok := provenance[key].(string); ok && value != "" {
			return value
		}
	}
	return ""
}

func walkLeaves(path string, value any, visit func(string, any)) {
	if children, ok := value.(object); ok {
		for key, child := range children {
			next := key
			if path != "" {
				next = path + "." + key
			}
			walkLeaves(next, child, visit)
		}
		return
	}
	if validPath(path) {
		visit(path, value)
	}
}
