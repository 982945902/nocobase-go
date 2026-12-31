package configcli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/secrets"
)

const exportPurpose = "@nocobase/app-cli/config-store-export"

func openStore(ctx context.Context, cfg config.Config, i *config.Inspection) (*database.Manager, *sql.DB, *failure) {
	if i.Store == "none" {
		return nil, nil, fail(1, "CONFIG_STORE_DISABLED", "The configuration store is off or its backend plugin is not registered.")
	}
	unavailable := fail(1, "CONFIG_STORE_UNAVAILABLE", "The configuration store is unavailable.")
	unavailable.Suggestions = []any{"Check the default database and apply pending migrations with db apply.", "To edit configuration offline, pass --target file."}
	if i.Store != "database" {
		return nil, nil, unavailable
	}
	if cfg.Database.Dialect == "sqlite" && cfg.Database.Filename != "" && cfg.Database.Filename != ":memory:" {
		if _, err := os.Stat(cfg.Database.Filename); err != nil {
			return nil, nil, unavailable
		}
	}
	manager, err := database.NewManager(cfg.Database, cfg.Paths.Storage)
	if err != nil {
		return nil, nil, unavailable
	}
	timed, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	db, err := manager.Open(timed, cfg.Database.Name)
	if err != nil {
		_ = manager.Close()
		return nil, nil, unavailable
	}
	return manager, db, nil
}

func storeConnection(ctx context.Context, c *command) (config.Config, *config.Inspection, rules, *database.Manager, *sql.DB, *failure) {
	cfg, i, rules, err := (options{c}).inspect()
	if err != nil {
		return cfg, i, rules, nil, nil, fail(1, "CONFIG_NOT_LOADABLE", "The configuration could not be loaded.")
	}
	m, db, problem := openStore(ctx, cfg, i)
	return cfg, i, rules, m, db, problem
}

func status(ctx context.Context, c *command) (object, *failure) {
	cfg, i, _, err := (options{c}).inspect()
	if err != nil {
		return nil, fail(1, "CONFIG_NOT_LOADABLE", "The configuration could not be loaded.")
	}
	data := object{"store": storeInfo(i.Store)}
	c.say("Store: %s", i.Store)
	if i.Store == "none" {
		hint := "The configuration store is off or its backend plugin is not registered, so there is no shared node status."
		data["hint"] = hint
		c.say("%s", hint)
		return object{"data": data}, nil
	}
	manager, db, problem := openStore(ctx, cfg, i)
	if problem != nil {
		return nil, problem
	}
	defer manager.Close()
	snapshot, err := config.LoadStore(ctx, db, nil)
	if err != nil {
		return nil, fail(1, "CONFIG_STORE_UNAVAILABLE", "The configuration store is unavailable.")
	}
	columns := []string{"node_id", "store_revision", "deployment_revision", "env_revision", "pending_restart", "pending_restart_all", "shadowed", "errors", "started_at", "reconciled_at", "heartbeat_at"}
	table := "config_nodes"
	if cfg.Database.Dialect == "oracle" {
		for index, col := range columns {
			columns[index] = `"` + col + `"`
		}
		table = `"config_nodes"`
	}
	rows, err := db.QueryContext(ctx, "SELECT "+strings.Join(columns, ", ")+" FROM "+table+" ORDER BY "+columns[0])
	if err != nil {
		return nil, fail(1, "CONFIG_STORE_UNAVAILABLE", "The configuration node status is unavailable.")
	}
	defer rows.Close()
	items := []object{}
	counts := map[string]int{"total": 0, "online": 0, "applied": 0, "pendingRestart": 0, "errors": 0}
	deployment, environment := map[string]bool{}, map[string]bool{}
	now := time.Now()
	for rows.Next() {
		var id, revision, dep, env string
		var pending, all, shadow, issues []byte
		var started, reconciled, heartbeat time.Time
		if rows.Scan(&id, &revision, &dep, &env, &pending, &all, &shadow, &issues, &started, &reconciled, &heartbeat) != nil {
			return nil, fail(1, "CONFIG_STORE_UNAVAILABLE", "The configuration node status is unavailable.")
		}
		parse := func(raw []byte) []string {
			result := []string{}
			var list []string
			if json.Unmarshal(raw, &list) == nil {
				for _, path := range list {
					if validPath(path) {
						result = append(result, i.PublicPath(path))
					}
				}
			}
			return result
		}
		pendingRows, allRows, shadows := parse(pending), parse(all), parse(shadow)
		found := []object{}
		var decoded []struct{ Path, Reason string }
		if json.Unmarshal(issues, &decoded) == nil {
			for _, issue := range decoded {
				if validPath(issue.Path) {
					found = append(found, object{"path": i.PublicPath(issue.Path), "reason": issue.Reason})
				}
			}
		}
		online := now.Sub(heartbeat) <= 3*time.Minute
		applied := revision == snapshot.Revision && len(found) == 0
		if online {
			counts["online"]++
			deployment[dep], environment[env] = true, true
			if applied {
				counts["applied"]++
			}
			if len(found) > 0 {
				counts["errors"]++
			}
			if len(pendingRows)+len(allRows) > 0 {
				counts["pendingRestart"]++
			}
		}
		counts["total"]++
		stamp := func(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z07:00") }
		items = append(items, object{"nodeId": id, "storeRevision": revision, "deploymentRevision": dep, "envRevision": env, "pendingRestart": pendingRows, "pendingRestartAll": allRows, "shadowed": shadows, "errors": found, "startedAt": stamp(started), "reconciledAt": stamp(reconciled), "heartbeatAt": stamp(heartbeat), "online": online, "applied": applied})
	}
	if rows.Err() != nil {
		return nil, fail(1, "CONFIG_STORE_UNAVAILABLE", "The configuration node status is unavailable.")
	}
	adapter, _ := valueAt(i.Effective, "config.notifier.adapter")
	if adapter == nil {
		adapter = "inProcess"
	}
	warnings := []object{}
	if counts["online"] > 1 && adapter == "inProcess" {
		warnings = append(warnings, object{"code": "CONFIG_NOTIFIER_LOCAL", "message": "Multiple instances are online, but the in-process configuration notifier reaches only its own process."})
	}
	data["cluster"] = object{"storeRevision": snapshot.Revision, "notifier": object{"adapter": adapter, "sharing": "local"}, "nodes": counts, "deploymentRevisionDiverged": len(deployment) > 1, "envRevisionDiverged": len(environment) > 1, "items": items, "warnings": warnings}
	c.say("Store revision: %s", snapshot.Revision)
	c.say("Notifier: %v (local)", adapter)
	c.say("Instances: %d online of %d, %d on the latest revision, %d waiting for a restart, %d with errors.", counts["online"], counts["total"], counts["applied"], counts["pendingRestart"], counts["errors"])
	return object{"data": data}, nil
}

func clearStore(ctx context.Context, c *command) (object, *failure) {
	for _, path := range c.flags["path"] {
		if !validPath(path) {
			return nil, fail(2, "CONFIG_PATH_INVALID", "Pass valid dotted configuration paths.")
		}
	}
	cfg, i, rules, m, db, problem := storeConnection(ctx, c)
	if problem != nil {
		return nil, problem
	}
	defer m.Close()
	snapshot, err := config.LoadStoreAll(ctx, db)
	if err != nil {
		return nil, fail(1, "CONFIG_STORE_UNAVAILABLE", "The configuration store is unavailable.")
	}
	var changes []change
	for _, path := range sortedKeys(snapshot.Entries) {
		if matches(path, c.flags["path"]) {
			changes = append(changes, change{path: path, unset: true})
		}
	}
	return writeStore(ctx, c, cfg, i, rules, db, snapshot, changes, true)
}

func exportStore(ctx context.Context, c *command) (object, *failure) {
	cfg, i, _, m, db, problem := storeConnection(ctx, c)
	if problem != nil {
		return nil, problem
	}
	defer m.Close()
	snapshot, err := config.LoadStoreBackup(ctx, db)
	if err != nil {
		return nil, fail(1, "CONFIG_STORE_UNAVAILABLE", "The configuration store is unavailable.")
	}
	entryKeys, _ := secrets.New(cfg.SecretKeys, config.EntrySealingPurpose)
	backupKeys, _ := secrets.New(cfg.SecretKeys, exportPurpose)
	entries, sealed := object{}, map[string]string{}
	omitted, unsealable := []string{}, []string{}
	groups := map[string]object{}
	decoded := object{}
	for _, path := range sortedKeys(snapshot.Entries) {
		entry := snapshot.Entries[path]
		raw := entry.Value
		if entry.Sealed {
			clear, err := entryKeys.Open(entry.Envelope, path)
			if err != nil {
				unsealable = append(unsealable, i.PublicPath(path))
				continue
			}
			raw = []byte(clear)
		}
		var value any
		if json.Unmarshal(raw, &value) != nil {
			unsealable = append(unsealable, i.PublicPath(path))
			continue
		}
		if entry.Sealed {
			i.Conceal(value)
		}
		decoded[path] = value
	}
	for _, path := range sortedKeys(decoded) {
		value := decoded[path]
		parent := i.PublicPath(path)
		if parent == "" {
			omitted = append(omitted, "[redacted]")
			continue
		}
		if parent == path && !snapshot.Entries[path].Sealed && reflect.DeepEqual(i.Mask(path, value), value) {
			entries[path] = value
			continue
		}
		if groups[parent] == nil {
			groups[parent] = object{}
		}
		groups[parent][path] = value
	}
	for _, parent := range sortedKeys(groups) {
		if !backupKeys.Ready() {
			omitted = append(omitted, parent)
			continue
		}
		raw, _ := json.Marshal(groups[parent])
		text, err := backupKeys.Seal(string(raw), parent)
		if err != nil {
			return nil, fail(1, "CONFIG_EXPORT_FAILED", "Could not seal the configuration store export.")
		}
		sealed[parent] = text
	}
	slices.Sort(unsealable)
	unsealable = slices.Compact(unsealable)
	document := object{"format": "nocobase-config-store", "version": 1, "revision": snapshot.Revision, "entries": entries, "sealed": sealed, "omitted": omitted, "unsealable": unsealable}
	for _, path := range omitted {
		c.warnings = append(c.warnings, "Sensitive values at or below "+path+" were left out.")
	}
	for _, path := range unsealable {
		c.warnings = append(c.warnings, "The store cannot open the stored value at "+path+".")
	}
	if c.has("file") {
		file, err := filepath.Abs(c.opt("file"))
		if err == nil {
			err = writeJSON(file, document, 0600)
		}
		if err != nil {
			return nil, fail(1, "CONFIG_EXPORT_FAILED", "Could not write the configuration store export.")
		}
		document["file"] = file
		c.say("Exported %d stored values and %d sealed groups at revision %s to %s.", len(entries), len(sealed), snapshot.Revision, file)
	} else {
		c.say("%s", pretty(document))
	}
	return object{"data": document}, nil
}

func importStore(ctx context.Context, c *command) (object, *failure) {
	raw, err := os.ReadFile(c.args[0])
	invalid := fail(2, "CONFIG_EXPORT_INVALID", "The file is not a valid configuration store export for this application.")
	if err != nil {
		return nil, invalid
	}
	var doc struct {
		Format  string
		Version int
		Entries object
		Sealed  map[string]string
	}
	if json.Unmarshal(raw, &doc) != nil || doc.Format != "nocobase-config-store" || doc.Version != 1 || doc.Entries == nil {
		return nil, invalid
	}
	cfg, i, rules, m, db, problem := storeConnection(ctx, c)
	if problem != nil {
		return nil, problem
	}
	defer m.Close()
	keys, _ := secrets.New(cfg.SecretKeys, exportPurpose)
	changes := []change{}
	paths := map[string]bool{}
	appendGroup := func(group object, parent string) bool {
		for _, path := range sortedKeys(group) {
			if !validPath(path) || paths[path] || parent != "" && !matches(path, []string{parent}) {
				return false
			}
			paths[path] = true
			changes = append(changes, change{path: path, value: group[path]})
		}
		return true
	}
	if !appendGroup(doc.Entries, "") {
		return nil, invalid
	}
	for _, parent := range sortedKeys(doc.Sealed) {
		if !validPath(parent) {
			return nil, invalid
		}
		clear, err := keys.Open(doc.Sealed[parent], parent)
		if err != nil {
			return nil, invalid
		}
		var group object
		if json.Unmarshal([]byte(clear), &group) != nil || group == nil || !appendGroup(group, parent) {
			return nil, invalid
		}
	}
	changes, issue := groupImported(changes, rules)
	if issue != nil {
		return nil, issue
	}
	snapshot, err := config.LoadStoreBackup(ctx, db)
	if err != nil {
		return nil, fail(1, "CONFIG_STORE_UNAVAILABLE", "The configuration store is unavailable.")
	}
	return writeStore(ctx, c, cfg, i, rules, db, snapshot, changes, false)
}

func writeStore(ctx context.Context, c *command, cfg config.Config, i *config.Inspection, rules rules, db *sql.DB, before config.StoreSnapshot, changes []change, clear bool) (object, *failure) {
	expected := c.opt("if-revision")
	if expected != "" && expected != before.Revision {
		return nil, storeConflict(before.Revision)
	}
	if !clear {
		var issue *failure
		var paths []string
		changes, issue = expandNamed(changes, before, i, rules, cfg.PluginVariants(), func() []string {
			if paths == nil && len(before.Entries) > 0 {
				paths = inspectionStoreOrder(ctx, db, cfg.Database.Dialect, before)
			}
			return paths
		})
		if issue != nil {
			return nil, issue
		}
	}
	keys, _ := secrets.New(cfg.SecretKeys, config.EntrySealingPurpose)
	entries := map[string]config.StoreChange{}
	var privatePreview map[string]config.StoreChange
	changed, applied, restart, restartAll := []string{}, []string{}, []string{}, []string{}
	shadowed, warnings := []object{}, []object{}
	for _, change := range changes {
		path, display := change.path, i.PublicPath(change.path)
		if display == "" {
			display = "[redacted]"
		}
		p := rules.policy(path, i)
		if change.policy != nil {
			p = *change.policy
		}
		if !clear && (!p.known || !p.writable) {
			return nil, storeReadOnly(i, path)
		}
		entry, exists := before.Entries[path]
		variable := variableFor(i, path)
		if variable != "" {
			shadowed = append(shadowed, object{"path": display, "variable": variable})
		}
		base, hasBase := storeBaseline(i, rules, path)
		var old any
		var readable bool
		if exists {
			old, readable = storedEntryValue(keys, path, entry)
		}
		previous := base
		if readable && (entry.Sealed || !i.IsSensitive(path) || publicAPIKeyField(path, old)) {
			previous = old
		}
		next := base
		if change.unset {
			if !exists {
				continue
			}
			entries[path] = config.StoreChange{}
		} else {
			if change.value == config.Redacted && i.IsSensitive(path) {
				continue
			}
			if _, mapping := change.value.(object); mapping {
				return nil, fail(2, "CONFIG_VALUE_NOT_LEAF", "Set each configuration leaf separately.")
			}
			if !validValue(p, change.value) {
				return nil, fail(2, "CONFIG_TYPE_MISMATCH", "A requested value does not match its configuration type or allowed values.")
			}
			next = change.value
			if hasBase && equalJSON(base, next) {
				warnings = append(warnings, object{"level": "warning", "path": display, "code": "CONFIG_STORE_EQUALS_BASE", "message": "The stored value equals the default, but stays stored and no longer follows the default. Run config unset --target store to follow the default."})
			}
			raw, err := json.Marshal(change.value)
			if err != nil {
				return nil, fail(2, "CONFIG_INVALID", "A requested value cannot be encoded.")
			}
			if i.IsSensitive(path) || !reflect.DeepEqual(i.Mask(path, change.value), change.value) {
				if !keys.Ready() {
					return nil, fail(1, "CONFIG_SECRET_REQUIRES_SEALED_STORE", "Secrets keys are required to store sensitive configuration values.")
				}
				if entry.Sealed && readable && equalJSON(old, next) {
					continue
				}
				text, err := keys.Seal(string(raw), path)
				if err != nil {
					return nil, fail(1, "CONFIG_STORE_UNSEALABLE", "Could not seal a sensitive configuration value.")
				}
				entries[path] = config.StoreChange{SealedValue: text}
				if cfg.HasPluginVariants() {
					if privatePreview == nil {
						privatePreview = map[string]config.StoreChange{}
					}
					privatePreview[path] = config.StoreChange{Value: raw}
				}
			} else {
				if !entry.Sealed && readable && equalJSON(old, next) {
					continue
				}
				entries[path] = config.StoreChange{Value: raw}
			}
		}
		changed = appendUnique(changed, display)
		if variable == "" && !equalJSON(previous, next) {
			switch p.apply {
			case "restart-all", "restartAll":
				restartAll = appendUnique(restartAll, display)
			case "live":
				applied = appendUnique(applied, display)
			default:
				restart = appendUnique(restart, display)
			}
		}
	}
	revision := before.Revision
	dry := c.has("dry-run")
	if len(entries) != 0 && cfg.HasPluginVariants() {
		preview := entries
		if privatePreview != nil {
			preview = maps.Clone(entries)
			maps.Copy(preview, privatePreview)
		}
		issues := pluginIssues(ctx, cfg, before, preview, &cfg)
		if problem := invalidEdit(i, issues, nil); problem != nil {
			return nil, problem
		}
		for _, issue := range issues {
			warnings = append(warnings, object{"level": issue.level, "path": i.PublicPath(issue.path), "code": "invalid", "message": issue.message})
		}
	}
	if len(entries) != 0 && !dry {
		updated, err := config.UpdateStoreEntries(ctx, db, sortedKeys(entries), before.Revision, "cli", func(config.StoreSnapshot) (map[string]config.StoreChange, error) { return entries, nil })
		if err != nil {
			var coded *apierror.Error
			if errors.As(err, &coded) {
				payload := coded.Payload("")
				if payload.Reason == "CONFIG_REVISION_CONFLICT" {
					current, _ := payload.Metadata["current"].(string)
					return nil, storeConflict(current)
				}
			}
			return nil, fail(1, "CONFIG_STORE_UNAVAILABLE", "Could not write the configuration store.")
		}
		revision = updated.Revision
	}
	effect, hint := "unchanged", "The stored configuration is unchanged."
	switch {
	case len(shadowed) != 0:
		names := make([]string, 0, len(shadowed))
		for _, entry := range shadowed {
			names = append(names, fmt.Sprintf("%s (environment variable %s)", entry["path"], entry["variable"]))
		}
		effect = "shadowed"
		hint = "Saved, but a higher layer keeps the value in use: " + strings.Join(names, ", ") + ". Remove that override for the stored value to apply."
	case len(restartAll) != 0:
		effect, hint = "restartAll", "Restart every instance for " + strings.Join(restartAll, ", ") + " to take effect."
	case len(restart) != 0:
		effect, hint = "restart", "Restart the application for " + strings.Join(restart, ", ") + " to take effect."
	case len(changed) != 0:
		effect, hint = "now", "Running instances apply the new values at their next poll; an instance that starts later reads them at startup."
	}
	c.noop = dry || len(changed) == 0
	data := object{"revision": revision, "changed": len(changed) > 0, "changedPaths": changed, "applied": applied, "pendingRestart": restart, "pendingRestartAll": restartAll, "shadowed": shadowed, "warnings": warnings, "dryRun": dry, "takesEffect": effect, "hint": hint, "target": "store", "storeName": i.Store, "announced": false}
	if c.name == "config unset" && c.opt("target") != "store" && len(changed) == 0 {
		const suggestion = "Pass --target file to remove the config.yml baseline."
		suggestions := []object{}
		if effect == "shadowed" {
			suggestions = append(suggestions, object{"message": hint})
		} else {
			hint = "The store has no override to remove."
		}
		hint += " " + suggestion
		data["hint"] = hint
		data["suggestions"] = append(suggestions, object{"message": suggestion})
	}
	if c.has("fail-on-shadowed") && effect == "shadowed" {
		message := "No change was saved. The value is still shadowed."
		if dry {
			message = "The proposed edit would be shadowed."
		} else if len(changed) != 0 {
			message = "The edit was saved but is shadowed."
		}
		failure := fail(2, "CONFIG_SHADOWED", message)
		failure.Details = data
		if suggestions, ok := data["suggestions"].([]object); ok {
			for _, suggestion := range suggestions {
				failure.Suggestions = append(failure.Suggestions, suggestion)
			}
		} else {
			failure.Suggestions = append(failure.Suggestions, hint)
		}
		return nil, failure
	}
	if len(changed) == 0 {
		c.say("No changes to the configuration store (revision %s).", revision)
	} else {
		verb := "Stored"
		if dry {
			verb = "Would store"
		}
		c.say("%s %s (store revision %s).", verb, strings.Join(changed, ", "), revision)
	}
	c.say("Target: store (%s). Takes effect: %s. %s", i.Store, effect, hint)
	return object{"data": data}, nil
}

func storeBaseline(i *config.Inspection, rules rules, path string) (any, bool) {
	if value, exists := valueAt(i.Deployment, path); exists {
		return value, true
	}
	section, relative, _ := strings.Cut(path, ".")
	for _, field := range rules[section].KnownPaths {
		if field.Path == relative && field.Default != nil {
			return field.Default, true
		}
	}
	return valueAt(i.Defaults, path)
}

func storedEntryValue(keys secrets.Keyring, path string, entry config.StoreEntry) (any, bool) {
	raw := entry.Value
	if entry.Sealed {
		opened, err := keys.Open(entry.Envelope, path)
		if err != nil {
			return nil, false
		}
		raw = []byte(opened)
	}
	var value any
	err := json.Unmarshal(raw, &value)
	return value, err == nil
}

func appendUnique(values []string, value string) []string {
	if slices.Contains(values, value) {
		return values
	}
	return append(values, value)
}
func storeConflict(current string) *failure {
	f := fail(1, "CONFIG_REVISION_CONFLICT", "The configuration store revision changed. Read it and retry.")
	f.Details = object{"current": current}
	return f
}
func validValue(p policy, value any) bool {
	return (value == nil || p.kind == "unknown" || p.kind == valueKind(value)) && (len(p.enum) == 0 || slices.ContainsFunc(p.enum, func(v any) bool { return reflect.DeepEqual(v, value) }))
}
