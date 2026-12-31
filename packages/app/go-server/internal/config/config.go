// Package config loads the default template's standalone startup configuration.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type Options struct {
	Root             string
	CodeDir          string
	StorageDir       string
	ClientDir        string
	ConfigPath       string
	BasePath         *string
	InternalBasePath string
	// BaseEnv replaces the process environment when set. Env has highest precedence.
	BaseEnv map[string]string
	Env     map[string]string
	// Inspection receives a redacted snapshot of the loaded settings when requested by a CLI.
	Inspection *Inspection
}

type Paths struct {
	Root, Code, Server, Client, Database, Config, Storage string
}

type App struct {
	Name, PublicBasePath, InternalBasePath, PublicAPIURL, PublicOrigin string
	TestData                                                           string
	SampleData                                                         bool
}

type Server struct {
	Host          string
	Port          int
	StartLog      bool
	StrictStartup bool
}

type SPA struct {
	IndexPath  string
	ViteDevURL string
}

type Database struct {
	Name, Dialect, Filename, Host, Database, Username, Password, SchemaManagement string
	Port                                                                          int
	SSL, Debug                                                                    bool
	Connections                                                                   map[string]map[string]any
	MigrationsAutoRun, SeedsAutoRun                                               *bool `json:"-"`
}

type AuthSecret struct {
	Version int
	Value   string
}

type SecretKey struct {
	Version int
	Key     string
}

type EmailAndPassword struct {
	Enabled, DisableSignUp, AutoSignIn, RequireEmailVerification bool
	MinPasswordLength, MaxPasswordLength                         int
}

type AuthSession struct {
	ExpiresIn, UpdateAge                          int
	DisableSessionRefresh, StoreSessionInDatabase bool
}

type Auth struct {
	Secret           string
	Secrets          []AuthSecret
	BaseURL          string
	TrustedOrigins   []string
	EmailAndPassword EmailAndPassword
	Session          AuthSession
	Advanced         map[string]any
	Authenticators   map[string]map[string]any
	Settings         map[string]any
}

type InitialAdmin struct {
	Username, Email, Password string
}

type Config struct {
	Paths         Paths
	ConfigFile    string
	App           App
	Server        Server
	SPA           SPA
	Database      Database
	Auth          Auth
	SecretKeys    []SecretKey
	InitialAdmin  InitialAdmin
	DefaultLocale string
	Title         string
	TenantMode    bool

	PluginQueryGrants        any `json:"-"`
	PluginDemoDataset        string `json:"-"`
	PluginBrokerGrants       any `json:"-"`
	PluginNotificationGrants any `json:"-"`
	PluginSignInGrants       any `json:"-"`
	PluginAgentSubjectGrants any `json:"-"`
	runtime                  RuntimeConfig
	settings                 settingLayers
	plugins                  map[string]bool
	fileOrder                sourceOrder
	variants                 []PluginVariant
	variantInspection        *Inspection
}

func Load(options Options) (Config, error) {
	return load(options, nil)
}

// PreviewYAML resolves an edited deployment configuration without publishing the file.
func PreviewYAML(options Options, file string, text []byte) (Config, error) {
	options.ConfigPath = file
	return load(options, &text)
}

func load(options Options, preview *[]byte) (Config, error) {
	root, err := filepath.Abs(options.Root)
	if err != nil {
		return Config{}, err
	}
	code := resolvePath(root, options.CodeDir, "dist")
	paths := Paths{
		Root: root, Code: code, Storage: resolvePath(root, options.StorageDir, "storage"),
		Client: resolvePath(root, options.ClientDir, filepath.Join(code, "client")),
		Server: filepath.Join(code, "server"), Database: filepath.Join(code, "database"),
		Config: filepath.Join(code, "server", "config"),
	}
	env, err := loadEnvironment(paths, options)
	if err != nil {
		return Config{}, err
	}
	if storage := strings.TrimSpace(env["APP_STORAGE_DIR"]); options.StorageDir == "" && storage != "" {
		paths.Storage = resolvePath(root, storage, "storage")
	}
	configuredPath, explicit := env["APP_CONFIG_FILE"]
	if options.ConfigPath != "" {
		configuredPath, explicit = options.ConfigPath, true
	}
	if !explicit {
		configuredPath = "config"
	}
	if configuredPath == "" {
		return Config{}, fmt.Errorf("application config path must not be empty")
	}
	var fileValues map[string]any
	var fileOrder sourceOrder
	configFile := resolvePath(root, configuredPath, "")
	if preview == nil {
		fileValues, configFile, fileOrder, err = loadFile(configFile, !explicit, options.Inspection)
		if err != nil {
			return Config{}, err
		}
	} else if err := decodeYAML(*preview, &fileValues); err != nil || fileValues == nil {
		return Config{}, fmt.Errorf("invalid application configuration in %s", configFile)
	} else {
		fileOrder = namedSourceOrder(*preview, ".yml", fileValues, options.Inspection)
	}
	manifest, err := loadManifest(paths)
	if err != nil {
		return Config{}, err
	}
	variants, err := loadPluginVariants(code)
	if err != nil {
		return Config{}, err
	}
	if len(variants) > 0 {
		if options.Inspection == nil {
			options.Inspection = &Inspection{}
		}
		prior := options.Inspection.Sensitive
		options.Inspection.Sensitive = func(path string) bool {
			return prior != nil && prior(path) || variantSecret(variants, path)
		}
	}
	baseValues := defaults(paths, manifest)
	set(baseValues, "session.cookie.secure", env["NODE_ENV"] == "production")
	var codeDefaults map[string]any
	if options.Inspection != nil {
		codeDefaults = cloneRecords(baseValues)
	}
	merge(baseValues, fileValues)
	values := cloneRecords(baseValues)
	if err := applyEnvironment(values, env); err != nil {
		return Config{}, err
	}
	for _, raw := range record(at(values, "notification.channels")) {
		entry := record(raw)
		if kind, err := ResolveChannelType(entry); err == nil && kind != "" {
			entry["type"], entry["provider"] = kind, kind
		}
	}
	plugins, err := readPlugins(code)
	if err != nil {
		return Config{}, err
	}
	if plugins["approvals"] {
		if err := applyApprovalEnvironment(values, env); err != nil {
			return Config{}, err
		}
	}
	if plugins["demo-mode"] {
		if err := applyVariables(values, env, demoEnvironment); err != nil {
			return Config{}, err
		}
	}
	if plugins["auth-ldap"] {
		if err := applyLDAPEnvironment(values, env); err != nil {
			return Config{}, err
		}
	}
	basePath := "/main"
	if value, ok := env["APP_BASE_PATH"]; ok {
		basePath = value
	}
	if options.BasePath != nil {
		basePath = *options.BasePath
	}
	basePath = normalizeBasePath(basePath)
	name := "main"
	if basePath != "" {
		name = strings.TrimSpace(basePath[strings.LastIndexByte(basePath, '/')+1:])
		if name == "" {
			name = "app"
		}
	}
	cfg := Config{Paths: paths, ConfigFile: configFile, TenantMode: env["NOCOBASE_TENANT_ID"] != "", plugins: plugins, fileOrder: fileOrder}
	if len(variants) > 0 {
		for _, variant := range variants {
			if !cfg.HasPlugin(variant.Owner) {
				return Config{}, fmt.Errorf("unregistered configuration variant owner %q", variant.Owner)
			}
		}
		cfg.variants, cfg.variantInspection = variants, options.Inspection
	}
	cfg.settings = newSettingLayers(baseValues, values, fileValues, env, manifest)
	if cfg.HasPlugin("config") {
		cfg.settings.storeRuntime, err = storeRuntime(values, fileValues, env)
		if err != nil {
			return Config{}, err
		}
	}
	cfg.PluginQueryGrants = fileValues["pluginQueryGrants"]
	if value, exists := fileValues["pluginDemoDataset"]; exists {
		owner, ok := value.(string)
		if !ok || owner == "" || strings.TrimSpace(owner) != owner {
			return Config{}, fmt.Errorf("pluginDemoDataset must name one server plugin")
		}
		cfg.PluginDemoDataset = owner
	}
	cfg.PluginBrokerGrants = fileValues["pluginBrokerGrants"]
	cfg.PluginNotificationGrants = fileValues["pluginNotificationGrants"]
	cfg.PluginSignInGrants = fileValues["pluginSignInGrants"]
	cfg.PluginAgentSubjectGrants = fileValues["pluginAgentSubjectGrants"]
	for name, bindings := range map[string][]variable{"auth-ldap": ldapEnvironment, "demo-mode": demoEnvironment, "approvals": approvalEnvironment} {
		if plugins[name] {
			for _, v := range bindings {
				if _, ok := env[v.name]; ok {
					cfg.settings.variables[v.path] = v.name
				}
			}
		}
	}
	sections := []struct {
		path string
		dest any
	}{
		{"app", &cfg.App}, {"server", &cfg.Server}, {"spa", &cfg.SPA},
		{"database.connections", &cfg.Database.Connections},
		{"auth", &cfg.Auth}, {"secrets.keys", &cfg.SecretKeys},
		{"users.initialAdmin", &cfg.InitialAdmin}, {"i18n.defaultLocale", &cfg.DefaultLocale},
	}
	for _, section := range sections {
		if err := readValue(at(values, section.path), section.path, section.dest); err != nil {
			return Config{}, err
		}
	}
	if options.Inspection != nil {
		mappings := append([]variable(nil), templateEnvironment...)
		if plugins["approvals"] {
			mappings = append(mappings, approvalEnvironment...)
		}
		if plugins["demo-mode"] {
			mappings = append(mappings, demoEnvironment...)
		}
		if plugins["auth-ldap"] {
			mappings = append(mappings, ldapEnvironment...)
		}
		for index := range variants {
			v := &variants[index]
			v.checkSecrets(values)
			for name, raw := range record(at(values, v.Path())) {
				if variantSegment(name) && secretPart.MatchString(name) && record(raw)[v.By] == v.Variant {
					if options.Inspection.variantEntries == nil {
						options.Inspection.variantEntries = make(map[string]bool)
					}
					options.Inspection.variantEntries[v.Path()+"."+name] = true
				}
			}
		}
		options.Inspection.capture(codeDefaults, fileValues, baseValues, values, env, mappings)
	}
	cfg.App.Name, cfg.App.PublicBasePath, cfg.App.InternalBasePath = name, basePath, normalizeBasePath(options.InternalBasePath)
	cfg.App.PublicAPIURL = basePath + "/api"
	cfg.Server.StrictStartup = env["NOCOBASE_STRICT_STARTUP"] == "true"
	if cfg.Server.Port < 0 || cfg.Server.Port > 65535 {
		return Config{}, fmt.Errorf("server.port must be between 0 and 65535")
	}
	cfg.SPA.IndexPath = resolvePath(root, cfg.SPA.IndexPath, filepath.Join(paths.Client, "index.html"))
	if err := resolveDatabase(values, paths.Storage, &cfg.Database); err != nil {
		return Config{}, err
	}
	cfg.Auth.Settings = record(values["auth"])
	if cfg.Auth.BaseURL == "" {
		cfg.Auth.BaseURL = cfg.App.PublicOrigin
	}
	cfg.Title = "NocoBase"
	if title, ok := at(values, "client.app.title").(string); ok && strings.TrimSpace(title) != "" {
		cfg.Title = title
	}
	cfg.runtime, err = makeRuntimeConfig(values, cfg, manifest)
	if err != nil {
		return Config{}, err
	}
	if plugins["demo-mode"] {
		enabled, _ := at(values, "demoMode.enabled").(bool)
		cfg.runtime.Public["demoMode"] = map[string]any{"enabled": enabled}
	}
	if plugins["auth-ldap"] {
		if ldap := publicLDAP(values); len(ldap) > 0 {
			cfg.runtime.Public["ldap"] = ldap
		}
	}
	return cfg, nil
}

func resolveDatabase(values map[string]any, storage string, database *Database) error {
	var name string
	if err := readValue(at(values, "database.default"), "database.default", &name); err != nil {
		return err
	}
	connections := database.Connections
	selected := connections[name]
	if selected == nil {
		return fmt.Errorf("database.default must identify a configured connection")
	}
	resolved := selected
	if _, structured := selected["ssl"].(map[string]any); structured {
		resolved = make(map[string]any, len(selected))
		for key, value := range selected {
			resolved[key] = value
		}
		resolved["ssl"] = true
	}
	if err := readValue(resolved, "database.connections."+name, database); err != nil {
		return err
	}
	database.Name, database.Connections = name, connections
	for _, task := range []struct {
		name string
		dest **bool
	}{
		{"migrations", &database.MigrationsAutoRun},
		{"seeds", &database.SeedsAutoRun},
	} {
		path := "database." + task.name + ".autoRun"
		value := at(values, path)
		if value == nil {
			path = "database.connections." + name + "." + task.name + ".autoRun"
			value = record(selected[task.name])["autoRun"]
		}
		if err := readValue(value, path, task.dest); err != nil {
			return err
		}
	}
	if database.Dialect == "sqlite" {
		if databaseName, ok := selected["database"].(string); ok {
			database.Filename = databaseName
		}
		if database.Filename != "" && database.Filename != ":memory:" {
			database.Filename = resolvePath(storage, database.Filename, "")
		}
	}
	return nil
}

func normalizeBasePath(value string) string {
	value = strings.Trim(strings.TrimSpace(value), "/")
	if value == "" {
		return ""
	}
	return "/" + value
}

func resolvePath(root, value, fallback string) string {
	if value == "" {
		value = fallback
	}
	if filepath.IsAbs(value) {
		return filepath.Clean(value)
	}
	return filepath.Join(root, value)
}

func readValue(value any, path string, dest any) error {
	if value == nil {
		return nil
	}
	data, err := json.Marshal(value)
	if err == nil {
		err = json.Unmarshal(data, dest)
	}
	if err != nil {
		return fmt.Errorf("invalid configuration value for %s", path)
	}
	return nil
}

func record(value any) map[string]any {
	result, _ := value.(map[string]any)
	return result
}

func at(values map[string]any, path string) any {
	for {
		key, tail, nested := strings.Cut(path, ".")
		if !nested {
			return values[key]
		}
		values, path = record(values[key]), tail
	}
}

func set(values map[string]any, path string, value any) {
	for {
		key, tail, nested := strings.Cut(path, ".")
		if !nested {
			values[key] = value
			return
		}
		child := record(values[key])
		if child == nil {
			child = make(map[string]any)
			values[key] = child
		}
		values, path = child, tail
	}
}

func merge(target, source map[string]any) {
	for key, value := range source {
		if child := record(target[key]); child != nil && record(value) != nil {
			merge(child, record(value))
			continue
		}
		target[key] = value
	}
}

func defaults(paths Paths, manifest appManifest) map[string]any {
	clientIDs := []string{"nocobase-cli"}
	if id := strings.TrimSpace(manifest.Nocobase.CLI.Auth.ClientID); id != "" && id != "nocobase-cli" {
		clientIDs = []string{id, "nocobase-cli"}
	}
	return map[string]any{
		"server":    map[string]any{"host": "127.0.0.1", "port": 13000, "startLog": true},
		"snowflake": map[string]any{"workerId": 0, "epoch": 1605024000},
		"spa":       map[string]any{"indexPath": filepath.Join(paths.Client, "index.html")},
		"database": map[string]any{"default": "main", "connections": map[string]any{
			"main": map[string]any{"dialect": "sqlite", "filename": filepath.Join(paths.Storage, "database.sqlite"), "schemaManagement": "managed", "debug": false},
		}},
		"auth": map[string]any{
			"emailAndPassword": map[string]any{"enabled": true, "autoSignIn": true},
			"session":          map[string]any{"storeSessionInDatabase": true},
			"account":          map[string]any{"encryptOAuthTokens": true},
			"authenticators": map[string]any{
				"username":   map[string]any{"type": "username", "enabled": true, "displayUsername": false},
				"two-factor": map[string]any{"type": "two-factor", "enabled": false, "issuer": "NocoBase", "trustDeviceDays": 30},
				"api-key":    map[string]any{"type": "api-key", "enabled": true},
				"device": map[string]any{"type": "device-authorization", "enabled": true, "verificationUri": "/device",
					"expiresIn": "10m", "interval": "5s", "clientIds": clientIDs},
				"bearer": map[string]any{"type": "bearer", "enabled": true},
			},
		},
		"client": map[string]any{"personalSettings": map[string]any{"openMode": "page"}},
		"drive": map[string]any{"default": "local", "disks": map[string]any{
			"local": map[string]any{"driver": "fs", "location": paths.Storage, "visibility": "private"},
		}},
		"i18n":      map[string]any{"defaultLocale": "en-US"},
		"scheduler": map[string]any{"retentionDays": 90, "maxOccurrencesPerSchedule": 1000, "autoPrune": true},
	}
}

func readOptional(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	return data, err
}
