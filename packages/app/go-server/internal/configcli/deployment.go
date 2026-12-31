package configcli

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/secrets"
)

func configPath(c *command) (string, bool, error) {
	explicit := c.opt("config")
	if explicit == "" {
		values, err := config.ConfigEnvironment((options{c}).configOptions(), []string{"APP_CONFIG_FILE"})
		if err != nil {
			return "", false, err
		}
		explicit = values["APP_CONFIG_FILE"]
	}
	base := explicit
	if base == "" {
		base = "config"
	}
	if !filepath.IsAbs(base) {
		base = filepath.Join(c.root, base)
	}
	if filepath.Ext(base) != "" {
		_, err := os.Stat(base)
		return base, err == nil, ignoreMissing(err)
	}
	for _, ext := range []string{".yml", ".yaml", ".toml", ".json"} {
		file := base + ext
		if _, err := os.Stat(file); err == nil {
			return file, true, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", false, err
		}
	}
	return base + ".yml", false, nil
}

func ignoreMissing(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func initialize(_ context.Context, c *command) (object, *failure) {
	file, exists, err := configPath(c)
	if err != nil {
		return nil, fail(1, "CONFIG_INIT_FAILED", "Could not locate the deployment configuration file.")
	}
	requested := c.opt("dialect")
	data := object{"mode": "deployment", "configFile": file, "configKey": "database.connections.main", "overriddenByEnvironment": []string{}, "requiredSettings": []string{}, "nextCommands": []string{"nocobase config check", "nocobase start"}}
	if exists && !c.has("force") {
		opts := (options{c}).configOptions()
		opts.ConfigPath = file
		cfg, _ := config.Load(opts)
		if requested != "" && requested != cfg.Database.Dialect {
			message := fmt.Sprintf("This application is already configured: %s, and which database it uses could not be read. Edit that file, or run with --force to replace it.", file)
			details := object{"configFile": file, "requestedDialect": requested}
			if cfg.Database.Dialect != "" {
				message = fmt.Sprintf("This application is already configured for %s: %s. Run with --force to replace it with a configuration for %s, or edit that file.", cfg.Database.Dialect, file, requested)
				details["configuredDialect"] = cfg.Database.Dialect
			}
			refusal := fail(1, "ALREADY_CONFIGURED", message)
			refusal.Details = details
			return nil, refusal
		}
		if cfg.Database.Dialect != "" {
			data["dialect"] = cfg.Database.Dialect
		}
		c.noop = true
		c.say("Already configured: %s. Edit it with nocobase config set, or run with --force to replace it.", file)
		return data, nil
	}
	available, declared := deploymentDialects(c.root)
	if requested == "" {
		switch len(available) {
		case 0:
			return nil, fail(1, "NO_DRIVERS", "This build includes no database driver. Install a driver in the application sources and build again.")
		case 1:
			requested = available[0]
		default:
			f := fail(1, "DIALECT_REQUIRED", fmt.Sprintf("Several database drivers are installed (%s). Pass --dialect to choose one.", strings.Join(available, ", ")))
			f.Details = object{"availableDialects": available}
			return nil, f
		}
	}
	if declared && !slices.Contains(available, requested) {
		packageName := "@nocobase/db-" + requested
		f := fail(1, "DRIVER_MISSING", fmt.Sprintf("This build does not include %s. Install it in the application sources and build again.", packageName))
		f.Details = object{"dialect": requested, "missingDrivers": []string{packageName}}
		return nil, f
	}
	if ext := strings.ToLower(filepath.Ext(file)); ext != ".yml" && ext != ".yaml" {
		return nil, fail(2, "CONFIG_UNSUPPORTED_FORMAT", "Use a YAML path for config init.")
	}
	var root yaml.Node
	example := filepath.Join(c.root, "config.example.yml")
	input, err := os.ReadFile(example)
	if errors.Is(err, os.ErrNotExist) && deploymentDir(c.root) != c.root {
		input, err = os.ReadFile(filepath.Join(deploymentDir(c.root), "config.example.yml"))
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fail(1, "CONFIG_INIT_FAILED", "Could not read the example configuration.")
	}
	if len(input) == 0 {
		input = []byte("database:\n  default: main\n  connections:\n    main:\n      dialect: sqlite\n      database: database.sqlite\n")
	}
	if yaml.Unmarshal(input, &root) != nil || len(root.Content) != 1 || root.Content[0].Kind != yaml.MappingNode {
		return nil, fail(1, "CONFIG_INIT_FAILED", "The example configuration is not a YAML mapping.")
	}
	var key [32]byte
	if _, err = rand.Read(key[:]); err != nil {
		return nil, fail(1, "CONFIG_INIT_FAILED", "Could not generate a secrets key.")
	}
	node := root.Content[0]
	_ = yamlSet(node, "secrets.keys", []object{{"version": 1, "key": hex.EncodeToString(key[:])}})
	_ = yamlSet(node, "database.default", "main")
	required := configureMainConnection(node, requested, filepath.Base(c.root))
	output, err := yamlBytes(&root)
	if err == nil {
		if c.has("force") {
			err = replaceFile(file, output, 0600)
		} else {
			err = createFile(file, output, 0600)
		}
	}
	if err != nil {
		return nil, fail(1, "CONFIG_INIT_FAILED", "Could not write the deployment configuration file.")
	}
	env, _ := config.ConfigEnvironment((options{c}).configOptions(), []string{"SECRETS_KEYS"})
	if env["SECRETS_KEYS"] != "" {
		data["overriddenByEnvironment"] = []string{"SECRETS_KEYS"}
		c.warnings = append(c.warnings, "SECRETS_KEYS overrides the keys in the deployment file.")
	}
	data["dialect"], data["requiredSettings"] = requested, required
	c.say("Wrote %s for %s.", file, requested)
	if len(required) != 0 {
		c.say("Set these for your database before starting: %s.", strings.Join(required, ", "))
	}
	return data, nil
}

func deploymentDialects(root string) ([]string, bool) {
	data, err := os.ReadFile(filepath.Join(deploymentDir(root), "package.json"))
	var manifest struct{ Dependencies map[string]json.RawMessage }
	if err != nil || json.Unmarshal(data, &manifest) != nil {
		return []string{"sqlite", "postgres"}, false
	}
	available := []string{}
	for _, dialect := range []string{"sqlite", "mysql", "postgres", "mssql", "oracle", "mariadb"} {
		if _, ok := manifest.Dependencies["@nocobase/db-"+dialect]; ok {
			available = append(available, dialect)
		}
	}
	return available, true
}

func configureMainConnection(root *yaml.Node, dialect, name string) []string {
	const path = "database.connections.main"
	current, _ := yamlAt(root, path)
	oldDialect, _ := yamlAt(root, path+".dialect")
	required := []string{}
	if dialect == "sqlite" && oldDialect != nil && oldDialect.Value == "sqlite" {
		return required
	}
	_ = yamlSet(root, path, object{})
	main, _ := yamlAt(root, path)
	_ = yamlSet(main, "dialect", dialect)
	if dialect == "sqlite" {
		_ = yamlSet(main, "database", "database.sqlite")
	} else {
		databaseField, databaseName := "database", name
		if dialect == "oracle" {
			databaseField, databaseName = "serviceName", "FREEPDB1"
		}
		port := map[string]int{"postgres": 5432, "mysql": 3306, "mariadb": 3306, "mssql": 1433, "oracle": 1521}[dialect]
		for _, field := range []struct {
			name  string
			value any
		}{{"host", "localhost"}, {"port", port}, {databaseField, databaseName}, {"username", name}, {"password", ""}} {
			_ = yamlSet(main, field.name, field.value)
			required = append(required, path+"."+field.name)
		}
	}
	if dialect == "postgres" {
		_ = yamlSet(main, "schema", "public")
		_ = yamlSet(main, "ssl", false)
	}
	if dialect == "mssql" {
		_ = yamlSet(main, "encrypt", true)
		_ = yamlSet(main, "trustServerCertificate", false)
	}
	_ = yamlSet(main, "debug", false)
	_ = yamlSet(main, "schemaManagement", "managed")
	if current != nil && current.Kind == yaml.MappingNode {
		for _, policy := range []string{"schemaManagement", "debug", "migrations", "seeds", "metadataStore", "naming", "internalTables"} {
			if value, index := yamlChild(current, policy); value != nil {
				yamlRemove(main, policy)
				main.Content = append(main.Content, current.Content[index], value)
			}
		}
	}
	return required
}

const storeUnavailableMessage = "Could not read the application configuration store. Check the default database and apply pending migrations with db apply."

var configurationReference = regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z0-9_]*\}`)

func check(ctx context.Context, c *command) (object, *failure) {
	cfg, inspection, rules, err := (options{c}).inspect()
	findings := []object{}
	connections := []object{}
	result := object{"mode": "deployment", "public": object{}}
	add := func(level, code, key, message string) {
		row := object{"level": level, "code": code, "message": message}
		if key != "" {
			row["key"] = inspection.PublicPath(key)
		}
		findings = append(findings, row)
	}
	if err != nil {
		if file, exists, _ := configPath(c); exists {
			result["configFile"] = file
		}
		add("error", "load-failed", "", "The deployment configuration could not be loaded.")
	} else {
		if cfg.ConfigFile != "" {
			result["configFile"] = cfg.ConfigFile
		}
		public := object{}
		if auth, ok := cfg.RuntimeConfig().Public["auth"]; ok {
			public["auth"] = inspection.Mask("auth", auth)
		}
		result["public"] = public
		findings = appendRequiredSectionFindings(findings, c.root)
		if len(cfg.SecretKeys) == 0 {
			message := "secrets.keys is not set: the application cannot sign anyone in or encrypt what it stores without it."
			fix := "Add secrets.keys to the configuration file with a key from: openssl rand -hex 32, or set SECRETS_KEYS=1:<key> in the environment."
			if cfg.ConfigFile == "" {
				message = "This application has no configuration, and it does not start without secrets.keys."
				fix = "pnpm nocobase config init"
			}
			add("error", "secrets-missing", "secrets.keys", message)
			findings[len(findings)-1]["fix"] = fix
			if enabled, _ := valueAt(inspection.Effective, "session.enabled"); enabled != false {
				if secret, _ := valueAt(inspection.Effective, "session.secret"); secret == nil || secret == "" {
					add("warning", "session-secret-ephemeral", "session.secret", "Neither secrets.keys nor session.secret is set, so a session key is generated at every start: sessions end when the process restarts and are not shared between instances.")
					findings[len(findings)-1]["fix"] = "Set secrets.keys, which the session key is derived from."
				}
			}
		} else if !hasPlaceholderKey(cfg) {
			if _, err := secrets.New(cfg.SecretKeys, config.EntrySealingPurpose); err != nil {
				add("error", "invalid", "secrets.keys", "The application secrets keys are invalid.")
			}
		}
		if isPlaceholderSecret(cfg.Auth.Secret) {
			add("error", "secret-placeholder", "auth.secret", "auth.secret is still the placeholder from config.example.yml, which the application refuses to start with.")
			findings[len(findings)-1]["fix"] = "Replace it with a unique value, for example one generated with: openssl rand -hex 32"
		}
		if len(rules) != 0 {
			for _, key := range sortedKeys(inspection.Deployment) {
				_, registered := rules[key]
				_, defaulted := inspection.Defaults[key]
				if !registered && !defaulted && !inExample(c, key) {
					add("warning", "unknown-key", key, fmt.Sprintf("%q is not a configuration section this application knows, so nothing reads it.", inspection.PublicPath(key)))
				}
			}
		}
		slices.Sort(inspection.References)
		for _, path := range slices.Compact(inspection.References) {
			deployed, exists := valueAt(inspection.Deployment, path)
			if !exists {
				continue
			}
			message := "This environment reference is used as literal text."
			if text, ok := deployed.(string); ok {
				if reference := configurationReference.FindString(text); reference != "" {
					message = reference + " is not expanded here: the value is used as that literal text."
				}
			}
			add("warning", "unexpanded-reference", path, message)
			findings[len(findings)-1]["fix"] = "Write the value itself, or supply it through an environment variable the application maps."
		}
		addIssue := func(issue configIssue) {
			key := inspection.PublicPath(issue.path)
			add(issue.level, "invalid", issue.path, key+" "+issue.message)
			if issue.fix != "" && key == issue.path {
				findings[len(findings)-1]["fix"] = issue.fix
			}
		}
		for _, issue := range validationIssues(cfg, rules, inspection) {
			addIssue(issue)
		}
		var store config.StoreSnapshot
		driverIssues := unregisteredDriverFindings(c, rules, inspection)
		findings = append(findings, driverIssues...)
		pending, pendingAll := []string{}, []string{}
		if len(driverIssues) == 0 && cfg.Database.Name != "none" && !c.has("no-connect") {
			manager, err := database.NewManager(cfg.Database, cfg.Paths.Storage)
			if err != nil {
				add("error", "invalid", "database.connections", "A database connection has invalid or unsupported settings.")
			} else {
				defer manager.Close()
				for _, name := range manager.ConnectionNames() {
					dialect, _ := manager.Dialect(name)
					entry := object{"name": inspection.PublicPath(name), "dialect": dialect, "status": "skipped"}
					probe := dialect != "sqlite" || c.has("connect")
					readStore := name == cfg.Database.Name && inspection.Store == "database" && (probe || sqliteExists(cfg))
					if probe || readStore {
						timed, cancel := context.WithTimeout(ctx, 5*time.Second)
						started := time.Now()
						db, err := manager.Open(timed, name)
						if probe {
							entry["durationMs"] = time.Since(started).Milliseconds()
							entry["status"] = "ok"
							if err != nil {
								entry["status"] = "failed"
								entry["reason"] = "Could not connect to the configured database."
								add("error", "connection-failed", "database.connections."+name, "Could not connect to the configured database.")
							}
						}
						if readStore && err == nil {
							snapshot, err := config.LoadStoreAll(timed, db)
							if err != nil {
								add("warning", "CONFIG_STORE_UNAVAILABLE", "config.store", storeUnavailableMessage)
							} else {
								pending, pendingAll = checkStored(snapshot, rules, inspection, add)
								store = snapshot
							}
						}
						cancel()
					}
					connections = append(connections, entry)
				}
			}
		}
		for _, issue := range pluginIssues(ctx, cfg, store, nil, nil) {
			addIssue(issue)
		}
		result["pendingRestart"], result["pendingRestartAll"] = pending, pendingAll
	}
	result["findings"], result["connections"] = findings, connections
	if file, ok := result["configFile"].(string); ok {
		c.say("Checked %s", file)
	} else {
		c.say("Checked the configuration (no configuration file)")
	}
	errs, warnings := 0, 0
	for _, item := range findings {
		c.say("%s", item["message"])
		if item["level"] == "error" {
			errs++
		} else {
			warnings++
		}
	}
	if errs > 0 || c.has("strict") && warnings > 0 {
		message := fmt.Sprintf("The configuration has %d %s that would stop the application from starting.", errs, plural(errs, "error"))
		if errs == 0 {
			message = fmt.Sprintf("The configuration has %d %s, which --strict treats as failures.", warnings, plural(warnings, "warning"))
		}
		failure := fail(1, "CONFIG_INVALID", message)
		var fixes []string
		for _, finding := range findings {
			if fix, ok := finding["fix"].(string); ok && finding["level"] == "error" && !slices.Contains(fixes, fix) {
				fixes = append(fixes, fix)
				failure.Suggestions = append(failure.Suggestions, object{"message": fix})
			}
		}
		if len(fixes) > 0 {
			failure.Suggestions = append(failure.Suggestions, object{"message": "Retry: " + checkInvocation(c)})
		}
		failure.Details = result
		return nil, failure
	}
	if len(findings) == 0 {
		c.say("No problems found.")
	}
	return result, nil
}

func appendRequiredSectionFindings(findings []object, root string) []object {
	data, err := os.ReadFile(filepath.Join(deploymentDir(root), "runtime", "management.json"))
	if err != nil {
		return findings
	}
	var metadata struct {
		ConfigSections struct {
			Registered   []string
			Requirements []struct {
				Plugin    string
				Sections  []string
				Namespace string
			}
		}
	}
	if json.Unmarshal(data, &metadata) != nil || metadata.ConfigSections.Registered == nil {
		return findings
	}
	for _, requirement := range metadata.ConfigSections.Requirements {
		for index, section := range requirement.Sections {
			if slices.Contains(requirement.Sections[:index], section) || slices.Contains(metadata.ConfigSections.Registered, section) {
				continue
			}
			fix := fmt.Sprintf(`Register the configuration factory for "%s" in defaultAppConfigs() in server/config/index.ts.`, section)
			if requirement.Namespace != "" && requirement.Namespace == section {
				fix = "pnpm nocobase plugin register " + strings.TrimPrefix(requirement.Plugin, "@nocobase/app-plugin-")
			}
			findings = append(findings, object{
				"level":   "error",
				"code":    "config-section-missing",
				"plugin":  requirement.Plugin,
				"section": section,
				"key":     section,
				"message": fmt.Sprintf(`%s requires the "%s" configuration section.`, requirement.Plugin, section),
				"fix":     fix,
			})
		}
	}
	return findings
}

func checkInvocation(c *command) string {
	args := []string{"nocobase", "config", "check"}
	for _, flag := range []string{"no-connect", "connect", "strict"} {
		if c.has(flag) {
			args = append(args, "--"+flag)
		}
	}
	if c.json {
		args = append(args, "--json")
	}
	return strings.Join(args, " ")
}

func unregisteredDriverFindings(c *command, rules rules, inspection *config.Inspection) []object {
	for _, group := range rules["database"].NamedEntries {
		if group.Path != "database.connections" {
			continue
		}
		configured, _ := valueAt(inspection.Effective, group.Path)
		entries, _ := configured.(object)
		unknown := map[string][]string{}
		for _, name := range sortedKeys(entries) {
			entry, _ := entries[name].(object)
			dialect, _ := entry[group.Discriminator].(string)
			if dialect == "" || dialect == "none" || dialect == config.Redacted || inspection.PublicPath(group.Path+"."+name) != group.Path+"."+name {
				continue
			}
			_, registered := group.Variants[dialect]
			_, configured := valueAt(inspection.Effective, "database.drivers."+dialect)
			if !registered && !configured {
				unknown[dialect] = append(unknown[dialect], name)
			}
		}
		var findings []object
		for _, dialect := range sortedKeys(unknown) {
			names := unknown[dialect]
			findings = append(findings, object{
				"level": "error", "code": "driver-dependency", "key": group.Path + "." + names[0] + "." + group.Discriminator,
				"connections": names, "dialect": dialect, "state": "unregistered",
				"message": fmt.Sprintf("Connections %s use the unregistered dialect %q.", strings.Join(names, ", "), dialect),
				"fix":     "Register its driver in database.drivers in the application sources. Rebuild and redeploy.", "retry": checkInvocation(c),
			})
		}
		return findings
	}
	return nil
}

func sqliteExists(cfg config.Config) bool {
	if cfg.Database.Filename == "" || cfg.Database.Filename == ":memory:" {
		return false
	}
	_, err := os.Stat(cfg.Database.Filename)
	return err == nil
}

func checkStored(snapshot config.StoreSnapshot, rules rules, inspection *config.Inspection, add func(string, string, string, string)) ([]string, []string) {
	pending, pendingAll := []string{}, []string{}
	for _, path := range sortedKeys(snapshot.Entries) {
		p := effectivePolicy(rules, path, snapshot, inspection)
		if !p.known {
			add("warning", "CONFIG_STORE_ORPHAN", path, "The stored configuration path is no longer declared.")
			continue
		}
		if !p.acceptsStored || p.apply == "live" || variableFor(inspection, path) != "" {
			continue
		}
		entry := snapshot.Entries[path]
		var value any
		base, _ := valueAt(inspection.Base, path)
		if !entry.Sealed && (json.Unmarshal(entry.Value, &value) != nil || equalJSON(base, inspection.Mask(path, value))) {
			continue
		}
		if p.apply == "restart-all" || p.apply == "restartAll" {
			pendingAll = appendUnique(pendingAll, inspection.PublicPath(path))
		} else {
			pending = appendUnique(pending, inspection.PublicPath(path))
		}
	}
	return pending, pendingAll
}

func plural(count int, singular string) string {
	if count == 1 {
		return singular
	}
	return singular + "s"
}

func textRevision(text []byte) string {
	hash := sha256.Sum256(text)
	return hex.EncodeToString(hash[:8])
}

func replaceFile(path string, contents []byte, mode os.FileMode) error {
	temp, err := os.CreateTemp(filepath.Dir(path), ".config-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	if err = temp.Chmod(mode); err == nil {
		_, err = temp.Write(contents)
	}
	err = errors.Join(err, temp.Close())
	if err != nil {
		return err
	}
	return os.Rename(temp.Name(), path)
}

func createFile(path string, contents []byte, mode os.FileMode) error {
	temp, err := os.CreateTemp(filepath.Dir(path), ".config-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	if err = temp.Chmod(mode); err == nil {
		_, err = temp.Write(contents)
	}
	if err := errors.Join(err, temp.Close()); err != nil {
		return err
	}
	return os.Link(temp.Name(), path)
}

func yamlBytes(node *yaml.Node) ([]byte, error) {
	var output bytes.Buffer
	enc := yaml.NewEncoder(&output)
	enc.SetIndent(2)
	if err := enc.Encode(node); err != nil {
		return nil, err
	}
	return output.Bytes(), enc.Close()
}

func yamlChild(node *yaml.Node, key string) (*yaml.Node, int) {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil, -1
	}
	for index := 0; index < len(node.Content); index += 2 {
		if node.Content[index].Value == key {
			return node.Content[index+1], index
		}
	}
	return nil, -1
}

func yamlSet(node *yaml.Node, path string, value any) bool {
	key, rest, more := strings.Cut(path, ".")
	old, index := yamlChild(node, key)
	if node.Kind != yaml.MappingNode {
		return false
	}
	if more {
		if old == nil {
			old = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, old)
		}
		return yamlSet(old, rest, value)
	}
	var next yaml.Node
	if next.Encode(value) != nil {
		return false
	}
	if old == nil {
		node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, &next)
	} else {
		next.HeadComment, next.LineComment, next.FootComment = old.HeadComment, old.LineComment, old.FootComment
		node.Content[index+1] = &next
	}
	return true
}

func yamlRemove(node *yaml.Node, path string) bool {
	key, rest, more := strings.Cut(path, ".")
	old, index := yamlChild(node, key)
	if old == nil {
		return false
	}
	if more {
		return yamlRemove(old, rest)
	}
	node.Content = slices.Delete(node.Content, index, index+2)
	return true
}
