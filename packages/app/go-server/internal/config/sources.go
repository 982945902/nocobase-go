package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
	"go.yaml.in/yaml/v3"
)

type sourceOrder struct {
	mailProviders, notificationChannels, appearancePaths, authenticators []string
}

func loadFile(path string, optional bool, inspection *Inspection) (map[string]any, string, sourceOrder, error) {
	candidates := []string{path}
	if filepath.Ext(path) == "" {
		candidates = []string{path + ".yml", path + ".yaml", path + ".toml", path + ".json"}
	}
	for _, candidate := range candidates {
		var decode func([]byte, any) error
		ext := strings.ToLower(filepath.Ext(candidate))
		switch ext {
		case ".yml", ".yaml":
			decode = decodeYAML
		case ".toml":
			decode = toml.Unmarshal
		case ".json":
			decode = json.Unmarshal
		default:
			return nil, "", sourceOrder{}, fmt.Errorf("unsupported application config extension %q: expected .yml, .yaml, .toml or .json", filepath.Ext(candidate))
		}
		data, err := os.ReadFile(candidate)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, "", sourceOrder{}, err
		}
		var values map[string]any
		data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
		if err := decode(data, &values); err != nil || values == nil {
			// Parsers may include the offending value in their errors.
			return nil, "", sourceOrder{}, fmt.Errorf("invalid application configuration in %s", candidate)
		}
		order := namedSourceOrder(data, ext, values, inspection)
		if len(record(at(values, "mail.providers"))) > 1 {
			order.mailProviders = mappingOrder(data, ext, "mail", "providers")
		}
		if len(record(values["client"])) > 0 {
			order.appearancePaths = clientPathOrder(data, ext)
		}
		return values, candidate, order, nil
	}
	if optional {
		return nil, "", sourceOrder{}, nil
	}
	return nil, "", sourceOrder{}, fmt.Errorf("application config file not found: %s", candidates[0])
}

func namedSourceOrder(data []byte, ext string, values map[string]any, inspection *Inspection) sourceOrder {
	var order sourceOrder
	if len(record(at(values, "auth.authenticators"))) > 0 {
		order.authenticators = mappingOrder(data, ext, "auth", "authenticators")
	}
	if len(record(at(values, "notification.channels"))) > 0 {
		order.notificationChannels = mappingOrder(data, ext, "notification", "channels")
	}
	if inspection == nil || len(order.authenticators)+len(order.notificationChannels) == 0 {
		return order
	}
	inspection.fields = make(map[string][]string)
	if ext == ".toml" {
		walkTOMLPaths(data, func(path []string) bool {
			if len(path) < 4 {
				return true
			}
			root := strings.Join(path[:3], ".")
			if !slices.Contains(inspection.fields[root], path[3]) {
				inspection.fields[root] = append(inspection.fields[root], path[3])
			}
			return false
		})
		return order
	}
	root := yamlRoot(data)
	for _, path := range []string{"auth.authenticators", "notification.channels"} {
		section, group, _ := strings.Cut(path, ".")
		entries := yamlMappingValue(yamlMappingValue(root, section), group)
		if entries == nil || entries.Kind != yaml.MappingNode {
			continue
		}
		for i := 0; i < len(entries.Content); i += 2 {
			entry := entries.Content[i+1]
			if entry.Kind == yaml.AliasNode {
				entry = entry.Alias
			}
			if entry.Kind != yaml.MappingNode {
				continue
			}
			key := path + "." + entries.Content[i].Value
			for j := 0; j < len(entry.Content); j += 2 {
				inspection.fields[key] = append(inspection.fields[key], entry.Content[j].Value)
			}
		}
	}
	return order
}

func (c Config) AuthenticatorOrder() []string {
	remaining := make(map[string]bool, len(c.Auth.Authenticators))
	for name := range c.Auth.Authenticators {
		remaining[name] = true
	}
	names := make([]string, 0, len(remaining))
	for _, group := range [][]string{{"username", "two-factor", "api-key", "device", "bearer"}, c.fileOrder.authenticators} {
		for _, name := range group {
			if remaining[name] {
				names = append(names, name)
				delete(remaining, name)
			}
		}
	}
	return append(names, slices.Sorted(maps.Keys(remaining))...)
}

// MailProviderOrder returns deployment names in declaration order. Runtime
// settings and resolved provider values are read separately.
func (c Config) MailProviderOrder() []string {
	return c.fileOrder.mailProviders
}

// NotificationChannelOrder returns deployment channel names in declaration order.
func (c Config) NotificationChannelOrder() []string {
	return c.fileOrder.notificationChannels
}

// AppearanceDeploymentPaths returns the client deployment paths in declaration order.
func (c Config) AppearanceDeploymentPaths() []string {
	return c.fileOrder.appearancePaths
}

func clientPathOrder(data []byte, ext string) []string {
	var paths []string
	if ext == ".toml" {
		walkTOMLPaths(data, func(path []string) bool {
			if len(path) == 0 || path[0] != "client" {
				return false
			}
			paths = append(paths, strings.Join(path, "."))
			return true
		})
		return paths
	}
	var walk func(*yaml.Node, string)
	walk = func(node *yaml.Node, prefix string) {
		if node == nil || node.Kind != yaml.MappingNode {
			return
		}
		for i := 0; i < len(node.Content); i += 2 {
			key, value := node.Content[i], node.Content[i+1]
			path := prefix + "." + key.Value
			paths = append(paths, path)
			if value.Kind == yaml.AliasNode {
				value = value.Alias
			}
			walk(value, path)
		}
	}
	// YAML's syntax tree also preserves JSON object member order.
	walk(yamlMappingValue(yamlRoot(data), "client"), "client")
	return paths
}

func yamlRoot(data []byte) *yaml.Node {
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil || len(root.Content) == 0 {
		return nil
	}
	return root.Content[0]
}

func mappingOrder(data []byte, ext, section, collection string) []string {
	switch ext {
	case ".toml":
		return tomlMappingOrder(data, section, collection)
	case ".json":
		return jsonMappingOrder(data, section, collection)
	}
	mapping := yamlMappingValue(yamlMappingValue(yamlRoot(data), section), collection)
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	names := make([]string, 0, len(mapping.Content)/2)
	for i := 0; i < len(mapping.Content); i += 2 {
		names = append(names, mapping.Content[i].Value)
	}
	return names
}

func jsonMappingOrder(data []byte, path ...string) []string {
	for _, key := range path {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil {
			return nil
		}
		data = fields[key]
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil
	}
	var names []string
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return nil
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil
		}
		names = append(names, key.(string))
	}
	return names
}

func yamlMappingValue(node *yaml.Node, key string) *yaml.Node {
	if node != nil && node.Kind == yaml.MappingNode {
		for i := 0; i < len(node.Content); i += 2 {
			if node.Content[i].Value == key {
				value := node.Content[i+1]
				if value.Kind == yaml.AliasNode {
					return value.Alias
				}
				return value
			}
		}
	}
	return nil
}

func tomlMappingOrder(data []byte, section, collection string) []string {
	var names []string
	seen := map[string]bool{}
	walkTOMLPaths(data, func(path []string) bool {
		if len(path) >= 1 && path[0] != section || len(path) >= 2 && path[1] != collection {
			return false
		}
		if len(path) < 3 {
			return true
		}
		if name := path[2]; !seen[name] {
			names = append(names, name)
			seen[name] = true
		}
		return false
	})
	return names
}

// walkTOMLPaths visits keys and table declarations, including inline tables.
func walkTOMLPaths(data []byte, visitPath func([]string) bool) {
	var parser unstable.Parser
	parser.Reset(data)
	var visit func([]string, *unstable.Node)
	visit = func(parent []string, node *unstable.Node) {
		path := parent
		keys := node.Key()
		for keys.Next() {
			path = append(path, string(keys.Node().Data))
		}
		if visitPath(path) && node.Kind == unstable.KeyValue && node.Value().Kind == unstable.InlineTable {
			entries := node.Value().Children()
			for entries.Next() {
				visit(path, entries.Node())
			}
		}
	}
	var table []string
	for parser.NextExpression() {
		node := parser.Expression()
		switch node.Kind {
		case unstable.Table, unstable.ArrayTable:
			table = table[:0]
			keys := node.Key()
			for keys.Next() {
				table = append(table, string(keys.Node().Data))
			}
			visit(nil, node)
		case unstable.KeyValue:
			visit(table, node)
		}
	}
}

func decodeYAML(data []byte, target any) error {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return fmt.Errorf("expected one YAML document")
	}
	return nil
}

type appManifest struct {
	Name        string
	DisplayName string
	Version     string
	Nocobase    struct {
		Edition         string
		TemplatePackage string
		CLI             struct {
			Auth struct{ ClientID string }
		}
	}
}

func loadManifest(paths Paths) (appManifest, error) {
	for _, path := range []string{filepath.Join(paths.Code, "package.json"), filepath.Join(paths.Root, "package.json")} {
		data, err := readOptional(path)
		if err != nil {
			return appManifest{}, err
		}
		if data == nil {
			continue
		}
		var manifest appManifest
		if err := json.Unmarshal(data, &manifest); err != nil {
			return appManifest{}, fmt.Errorf("invalid application manifest in %s", path)
		}
		return manifest, nil
	}
	return appManifest{DisplayName: "Default Template", Version: "3.0.0-beta.15"}, nil
}

var (
	dotenvAssignment = regexp.MustCompile(`^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_.-]*)\s*=\s*(.*?)\s*$`)
	dotenvComment    = regexp.MustCompile(`\s+#.*$`)
	dotenvReference  = regexp.MustCompile(`\\?\$\{?([A-Za-z_][A-Za-z0-9_]*)\}?`)
	envInteger       = regexp.MustCompile(`^-?\d+$`)
	keyVersion       = regexp.MustCompile(`^\d+$`)
)

func loadEnvironment(paths Paths, options Options) (map[string]string, error) {
	base := options.BaseEnv
	if base == nil {
		base = make(map[string]string)
		for _, entry := range os.Environ() {
			name, value, _ := strings.Cut(entry, "=")
			base[name] = value
		}
	}
	env := make(map[string]string)
	if base["NOCOBASE_DEV_ISOLATED"] != "true" {
		files := []string{filepath.Join(paths.Root, ".env"), filepath.Join(paths.Root, ".env.local")}
		if paths.Code != paths.Root {
			files = append([]string{filepath.Join(paths.Code, ".env")}, files...)
		}
		var order []string
		for _, file := range files {
			data, err := readOptional(file)
			if err != nil {
				return nil, err
			}
			for line := range strings.SplitSeq(string(data), "\n") {
				parts := dotenvAssignment.FindStringSubmatch(line)
				if parts == nil {
					continue
				}
				key, value := parts[1], parts[2]
				if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
					value = value[1 : len(value)-1]
				} else {
					value = dotenvComment.ReplaceAllString(value, "")
				}
				if _, ok := env[key]; !ok {
					order = append(order, key)
				}
				env[key] = strings.NewReplacer(`\n`, "\n", `\r`, "\r").Replace(value)
			}
		}
		for _, key := range order {
			env[key] = dotenvReference.ReplaceAllStringFunc(env[key], func(reference string) string {
				if reference[0] == '\\' {
					return reference[1:]
				}
				name := dotenvReference.FindStringSubmatch(reference)[1]
				if value, ok := env[name]; ok {
					return value
				}
				return base[name]
			})
		}
	}
	for key, value := range base {
		env[key] = value
	}
	for key, value := range options.Env {
		env[key] = value
	}
	return env, nil
}

type variable struct {
	name, path string
	kind       byte
}

var templateEnvironment = []variable{
	{"APP_SERVER_HOST", "server.host", 's'},
	{"APP_SERVER_PORT", "server.port", 'i'},
	{"APP_LOG_LEVEL", "logging.level", 's'},
	{"SNOWFLAKE_WORKER_ID", "snowflake.workerId", 'n'},
	{"API_BODY_LIMIT", "api.bodyLimit", 's'},
	{"API_TIMEOUT", "api.timeout", 's'},
	{"APP_SERVER_START_LOG", "server.startLog", 'b'},
	{"APP_PUBLIC_ORIGIN", "app.publicOrigin", 's'},
	{"APP_SAMPLE_DATA", "app.sampleData", 'b'},
	{"APP_TEST_DATA", "app.testData", 's'},
	{"APP_DEFAULT_LOCALE", "i18n.defaultLocale", 's'},
	{"APP_CONFIG_STORE", "config.store.type", 's'},
	{"APP_CONFIG_NODE_ID", "config.node.id", 's'},
	{"APP_CONFIG_SYNC_POLL_MS", "config.sync.pollIntervalMs", 'i'},
	{"WEB_PUSH_PRIVATE_KEY", "push.privateKey", 's'},
	{"WEB_PUSH_CONTACT", "push.contact", 's'},
	{"WEB_PUSH_PROXY_URL", "push.proxyUrl", 's'},
	{"WEB_PUSH_MAX_DEVICES", "push.maxDevices", 'i'},
	{"SCHEDULER_JOBS", "scheduler.jobs", 's'},
	{"SCHEDULER_RETENTION_DAYS", "scheduler.retentionDays", 'i'},
	{"SCHEDULER_MAX_OCCURRENCES_PER_SCHEDULE", "scheduler.maxOccurrencesPerSchedule", 'i'},
	{"SCHEDULER_AUTO_PRUNE", "scheduler.autoPrune", 'b'},
	{"APP_VITE_DEV_URL", "spa.viteDevUrl", 'v'},
	{"DB_DIALECT", "database.connections.main.dialect", 's'},
	{"DB_HOST", "database.connections.main.host", 's'},
	{"DB_PORT", "database.connections.main.port", 'i'},
	{"DB_DATABASE", "database.connections.main.database", 's'},
	{"DB_USERNAME", "database.connections.main.username", 's'},
	{"DB_PASSWORD", "database.connections.main.password", 's'},
	{"DB_SSL", "database.connections.main.ssl", 'b'},
	{"DB_FILENAME", "database.connections.main.filename", 's'},
	{"MAILERS_DEFAULT", "mailers.default", 's'},
	{"MAILERS_SYSTEM_PROVIDER", "mailers.system.provider", 's'},
	{"MAILERS_SYSTEM_HOST", "mailers.system.host", 's'},
	{"MAILERS_SYSTEM_PORT", "mailers.system.port", 'i'},
	{"MAILERS_SYSTEM_SECURE", "mailers.system.secure", 'b'},
	{"MAILERS_SYSTEM_USER", "mailers.system.auth.user", 's'},
	{"MAILERS_SYSTEM_PASSWORD", "mailers.system.auth.pass", 's'},
	{"MAILERS_SYSTEM_API_KEY", "mailers.system.apiKey", 's'},
	{"MAILERS_SYSTEM_FROM", "mailers.system.from", 's'},
	{"MAILERS_SYSTEM_REPLY_TO", "mailers.system.replyTo", 's'},
	{"MAILERS_SYSTEM_ENABLED", "mailers.system.enabled", 'b'},
	{"SESSION_SECRET", "session.secret", 's'},
	{"AUTH_SECRET", "auth.secret", 's'},
	{"AUTH_PASSWORD_RESET_MAILER", "auth.passwordReset.mailer", 's'},
	{"AUTH_EMAIL_PROVIDER", "auth.email.provider", 's'},
	{"AUTH_EMAIL_HOST", "auth.email.host", 's'},
	{"AUTH_EMAIL_PORT", "auth.email.port", 'i'},
	{"AUTH_EMAIL_SECURE", "auth.email.secure", 'b'},
	{"AUTH_EMAIL_USER", "auth.email.auth.user", 's'},
	{"AUTH_EMAIL_PASSWORD", "auth.email.auth.pass", 's'},
	{"AUTH_EMAIL_FROM", "auth.email.from", 's'},
	{"AUTH_EMAIL_REPLY_TO", "auth.email.replyTo", 's'},
	{"AUTH_EMAIL_API_KEY", "auth.email.apiKey", 's'},
	{"SECRETS_KEYS", "secrets.keys", 'k'},
	{"INITIAL_ADMIN_USERNAME", "users.initialAdmin.username", 's'},
	{"INITIAL_ADMIN_EMAIL", "users.initialAdmin.email", 's'},
	{"INITIAL_ADMIN_PASSWORD", "users.initialAdmin.password", 's'},
}

func applyEnvironment(values map[string]any, env map[string]string) error {
	return applyVariables(values, env, templateEnvironment)
}
func applyVariables(values map[string]any, env map[string]string, mappings []variable) error {
	for _, mapping := range mappings {
		raw, ok := env[mapping.name]
		if !ok {
			continue
		}
		var value any = raw
		switch mapping.kind {
		case 'l':
			list := []string{}
			for _, v := range strings.Split(raw, ",") {
				if v = strings.TrimSpace(v); v != "" {
					list = append(list, v)
				}
			}
			value = list
		case 'n':
			text := strings.TrimSpace(raw)
			number, err := strconv.ParseFloat(text, 64)
			if err != nil || !envInteger.MatchString(text) {
				return fmt.Errorf("%s must be an integer", mapping.name)
			}
			value = number
		case 'i':
			text := strings.TrimSpace(raw)
			number, err := strconv.Atoi(text)
			if err != nil || !envInteger.MatchString(text) {
				return fmt.Errorf("%s must be an integer", mapping.name)
			}
			value = number
		case 'b':
			switch strings.ToLower(strings.TrimSpace(raw)) {
			case "true", "1", "yes", "on":
				value = true
			case "false", "0", "no", "off":
				value = false
			default:
				return fmt.Errorf("%s must be a boolean", mapping.name)
			}
		case 'v':
			if raw == "false" || raw == "0" {
				value = nil
			}
		case 'k':
			keys, err := parseSecretKeys(raw)
			if err != nil {
				return err
			}
			value = keys
		}
		set(values, mapping.path, value)
	}
	return nil
}

func parseSecretKeys(raw string) ([]SecretKey, error) {
	var keys []SecretKey
	for entry := range strings.SplitSeq(raw, ",") {
		if strings.TrimSpace(entry) == "" {
			continue
		}
		version, key, _ := strings.Cut(entry, ":")
		version, key = strings.TrimSpace(version), strings.TrimSpace(key)
		number, err := strconv.Atoi(version)
		if err != nil || !keyVersion.MatchString(version) || key == "" {
			return nil, fmt.Errorf("SECRETS_KEYS must contain version:key pairs")
		}
		keys = append(keys, SecretKey{Version: number, Key: key})
	}
	return keys, nil
}
