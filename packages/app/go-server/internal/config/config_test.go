package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestDefaultConfigMatchesOriginalPage(t *testing.T) {
	root := t.TempDir()
	cfg, err := Load(Options{Root: root, BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.App != (App{Name: "main", PublicBasePath: "/main", PublicAPIURL: "/main/api"}) {
		t.Fatalf("app: %+v", cfg.App)
	}
	if cfg.Server != (Server{Host: "127.0.0.1", Port: 13000, StartLog: true}) {
		t.Fatalf("server: %+v", cfg.Server)
	}
	if cfg.SPA.IndexPath != filepath.Join(root, "dist", "client", "index.html") ||
		cfg.Database.Filename != filepath.Join(root, "storage", "database.sqlite") {
		t.Fatalf("paths: %+v", cfg.Paths)
	}
	if !cfg.Auth.Session.StoreSessionInDatabase || cfg.Auth.Authenticators["username"]["enabled"] != true ||
		cfg.Auth.Authenticators["two-factor"]["enabled"] != false {
		t.Fatal("default session and authenticator options were not loaded")
	}
	const original = `{"version":1,"config":{"personalSettings":{"openMode":"page"},"app":{"basePath":"/main"},"api":{"baseURL":"/main/api"}},"public":{"auth":{"emailAndPassword":{"enabled":true}},"drive":{"uploadLimits":{"default":"local","disks":{"local":{"maxFileSizeMb":20}}}},"i18n":{"defaultLocale":"en-US"},"app":{"displayName":"Default Template","version":"3.0.0-beta.15"}}}`
	assertJSON(t, cfg.RuntimeConfig(), original)
}

func TestConfigFormats(t *testing.T) {
	for name, contents := range map[string]string{
		"config.yml":  "server:\n  port: 43130\nauth:\n  emailAndPassword:\n    disableSignUp: true\n",
		"config.yaml": "server:\n  port: 43130\nauth:\n  emailAndPassword:\n    disableSignUp: true\n",
		"config.json": `{"server":{"port":43130},"auth":{"emailAndPassword":{"disableSignUp":true}}}`,
		"config.toml": "[server]\nport = 43130\n[auth.emailAndPassword]\ndisableSignUp = true\n",
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeFixture(t, root, name, contents)
			cfg, err := Load(Options{Root: root, BaseEnv: map[string]string{}})
			if err != nil {
				t.Fatal(err)
			}
			if cfg.ConfigFile != filepath.Join(root, name) || cfg.Server.Port != 43130 || !cfg.Auth.EmailAndPassword.DisableSignUp || !cfg.Auth.EmailAndPassword.Enabled {
				t.Fatal("deployment config did not override defaults")
			}
		})
	}
}

func TestChannelAliasLayers(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, "config.yml", `database:
  connections:
    main: {dialect: postgres, database: fixture}
notification:
  channels:
    legacy: {provider: smtp}
    primary: {type: web-push}
    conflict: {type: smtp, provider: resend}
    inactive: {enabled: false}
`)
	var inspection Inspection
	cfg, err := Load(Options{Root: root, BaseEnv: map[string]string{}, Inspection: &inspection})
	if err != nil {
		t.Fatal(err)
	}
	for path, expected := range map[string]string{"legacy.type": "smtp", "primary.provider": "web-push"} {
		key := "notification.channels." + path
		setting := cfg.Setting(key)
		if setting.Value != expected || setting.BaseValue != nil || at(inspection.Deployment, key) != nil || at(inspection.Effective, key) != expected {
			t.Errorf("derived alias %s did not stay in effective settings", path)
		}
	}
	if cfg.Setting("notification.channels.conflict.provider").Value != "resend" || cfg.Setting("notification.channels.inactive.type").Value != nil {
		t.Error("invalid or disabled declarations were rewritten")
	}
}

func TestMailProviderDeclarationOrder(t *testing.T) {
	for name, contents := range map[string]string{
		"config.yml":  "mail:\n  providers:\n    zeta: {type: imap}\n    alpha: {type: gmail}\n",
		"config.json": `{"mail":{"providers":{"zeta":{"type":"imap"},"alpha":{"type":"gmail"}}}}`,
		"config.toml": "[mail.providers.zeta]\ntype = 'imap'\n[mail.providers]\nalpha = {type = 'gmail'}\n",
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeFixture(t, root, name, contents)
			cfg, err := Load(Options{Root: root, BaseEnv: map[string]string{}})
			if err != nil {
				t.Fatal(err)
			}
			if got, want := cfg.MailProviderOrder(), []string{"zeta", "alpha"}; !reflect.DeepEqual(got, want) {
				t.Fatalf("mail provider order = %v, want %v", got, want)
			}
		})
	}
}

func TestConfigPrecedence(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, "config.yml", "server: {port: 1}\n")
	writeFixture(t, root, "config.yaml", "server: {port: 2}\n")
	writeFixture(t, root, "config.toml", "[server]\nport = 3\n")
	writeFixture(t, root, "config.json", `{"server":{"port":4}}`)
	writeFixture(t, root, "custom.json", `{"server":{"port":5,"host":"file"},"spa":{"viteDevUrl":"http://vite:3000"},"auth":{"secret":"file"}}`)
	writeFixture(t, root, "dist/.env", "APP_DEFAULT_LOCALE=fr-FR\nAPP_SERVER_HOST=compiled\n")
	writeFixture(t, root, ".env", "APP_CONFIG_FILE=custom\nAPP_SERVER_HOST=deployment\nAPP_SERVER_PORT=6\nDB_FILENAME=dev.db\n")
	writeFixture(t, root, ".env.local", "MOUNT=/operations/crm/\nAPP_BASE_PATH=$MOUNT\nAPP_SERVER_PORT=7\nAPP_SERVER_START_LOG=off\nAUTH_SECRET=local\n")
	cfg, err := Load(Options{Root: root, BaseEnv: map[string]string{"APP_SERVER_PORT": "8", "AUTH_SECRET": "process"},
		Env: map[string]string{"APP_SERVER_PORT": "9", "APP_VITE_DEV_URL": "0", "NOCOBASE_STRICT_STARTUP": "true"}})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ConfigFile != filepath.Join(root, "custom.json") || cfg.Server != (Server{Host: "deployment", Port: 9, StrictStartup: true}) ||
		cfg.Auth.Secret != "process" || cfg.SPA.ViteDevURL != "" || cfg.DefaultLocale != "fr-FR" {
		t.Fatal("environment precedence or value parsing differs from the template")
	}
	if cfg.App.Name != "crm" || cfg.App.PublicBasePath != "/operations/crm" || cfg.App.PublicAPIURL != "/operations/crm/api" ||
		cfg.Database.Filename != filepath.Join(root, "storage", "dev.db") {
		t.Fatalf("routing or database path: %+v, %s", cfg.App, cfg.Database.Filename)
	}
	basePath := "/"
	isolated, err := Load(Options{Root: root, BaseEnv: map[string]string{"NOCOBASE_DEV_ISOLATED": "true"}, BasePath: &basePath})
	if err != nil {
		t.Fatal(err)
	}
	if isolated.ConfigFile != filepath.Join(root, "config.yml") || isolated.Server.Port != 1 || isolated.App.PublicBasePath != "" || isolated.App.PublicAPIURL != "/api" {
		t.Fatal("isolated defaults, file priority or root mounting differed from the template")
	}
}

func TestApprovalEnvironment(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, "config.yml", "approvals: {dir: files, import: {enabled: true}}\n")
	writeFixture(t, root, ".env", "APPROVALS_DIR=flows\nAPPROVALS_IMPORT=false\nAPPROVALS_IMPORT_ONLY=new\n")
	t.Setenv("APPROVALS_DIR", "unrelated-app")
	load := func(env map[string]string) (Config, error) {
		return Load(Options{Root: root, BaseEnv: map[string]string{}, Env: env})
	}
	if cfg, err := load(nil); err != nil || cfg.Setting("approvals.dir").Value != "files" {
		t.Fatalf("inactive plugin consumed environment settings: %v", err)
	}
	writeFixture(t, root, "dist/foundation-plugins.json", `{"plugins":[{"packageName":"@nocobase/app-plugin-approvals","server":true}]}`)
	cfg, err := load(nil)
	if err != nil || cfg.Setting("approvals.dir").Value != "flows" || cfg.Setting("approvals.import.enabled").Value != false || cfg.Setting("approvals.import.only").Variable != "APPROVALS_IMPORT_ONLY" {
		t.Fatalf("approval dotenv settings or provenance missing: %v", err)
	}
	if cfg, err := load(map[string]string{"APPROVALS_IMPORT": "true", "APPROVALS_DIR": " override "}); err != nil || cfg.Setting("approvals.import.enabled").Value != true || cfg.Setting("approvals.dir").Value != "override" {
		t.Fatalf("application environment did not override dotenv: %v", err)
	}
	for key, invalid := range map[string][]string{"APPROVALS_DIR": {" ", "false"}, "APPROVALS_IMPORT": {"", "yes", "1"}, "APPROVALS_IMPORT_ONLY": {"", "changed"}} {
		for _, value := range invalid {
			if _, err := load(map[string]string{key: value}); err == nil {
				t.Errorf("accepted %s=%q", key, value)
			}
		}
	}
}

func TestStorageEnvironment(t *testing.T) {
	root := t.TempDir()
	shared := t.TempDir()
	cfg, err := Load(Options{Root: root, Env: map[string]string{"APP_STORAGE_DIR": shared}})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Paths.Storage != shared || cfg.Database.Filename != filepath.Join(shared, "database.sqlite") {
		t.Fatalf("paths = %+v, database = %+v", cfg.Paths, cfg.Database)
	}
	cfg, err = Load(Options{Root: root, StorageDir: "explicit", Env: map[string]string{"APP_STORAGE_DIR": shared}})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Paths.Storage != filepath.Join(root, "explicit") {
		t.Fatalf("storage = %q", cfg.Paths.Storage)
	}
}
func TestRuntimeProjectsPublicValues(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, "dist/package.json", `{"displayName":"Example","version":"5.1.0","nocobase":{"cli":{"auth":{"clientId":"example-cli"}}},"private":"never-publish"}`)
	writeFixture(t, root, "config.yml", `
app:
  publicOrigin: https://example.test
  displayName: file-name
client:
  app:
    title: Console
    basePath: /wrong
    logo: {dark: /dark.svg, token: never-publish}
    watermark: false
  api: {baseURL: /wrong, token: never-publish}
  personalSettings: {openMode: dialog}
auth:
  secret: never-publish
  secrets: [{version: 1, value: never-publish}]
  emailAndPassword: {enabled: false, disableSignUp: true, requireEmailVerification: true}
  session: {expiresIn: 1800, updateAge: 60, disableSessionRefresh: true}
  advanced: {cookiePrefix: private-prefix}
  authenticators: {username: {displayUsername: true}}
  email: {apiKey: never-publish}
drive:
  default: external
  disks:
    external: {driver: s3, bucket: never-publish, region: test, maxFileSizeMb: 80, credentials: {secretAccessKey: never-publish}}
i18n: {defaultLocale: zh-CN, private: never-publish}
public: {anything: never-publish}
`)
	cfg, err := Load(Options{Root: root, BaseEnv: map[string]string{"SECRETS_KEYS": "2:never-publish,1:never-publish"}})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Title != "Console" || cfg.Auth.BaseURL != "https://example.test" || cfg.Auth.Advanced["cookiePrefix"] != "private-prefix" ||
		!cfg.Auth.Session.DisableSessionRefresh || cfg.Auth.Session.ExpiresIn != 1800 || len(cfg.SecretKeys) != 2 || cfg.SecretKeys[0].Version != 2 ||
		len(cfg.Auth.Secrets) != 1 || cfg.Auth.Authenticators["username"]["type"] != "username" ||
		!reflect.DeepEqual(cfg.Auth.Authenticators["device"]["clientIds"], []any{"example-cli", "nocobase-cli"}) {
		t.Fatal("private bootstrap configuration was not loaded")
	}
	const expected = `{"version":1,"config":{"app":{"title":"Console","basePath":"/main","logo":{"dark":"/dark.svg"},"watermark":false},"api":{"baseURL":"/main/api"},"personalSettings":{"openMode":"dialog"}},"public":{"auth":{"emailAndPassword":{"enabled":false,"disableSignUp":true}},"drive":{"uploadLimits":{"default":"external","disks":{"local":{"maxFileSizeMb":20},"external":{"maxFileSizeMb":80}}}},"i18n":{"defaultLocale":"zh-CN"},"app":{"displayName":"Example","version":"5.1.0"}}}`
	assertJSON(t, cfg.RuntimeConfig(), expected)
	runtime := cfg.RuntimeConfig()
	record(runtime.Public["auth"])["added"] = "test"
	assertJSON(t, cfg.RuntimeConfig(), expected)
}

func TestConfigErrors(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, "broken.json", `{"auth":{"secret":unparseable-secret}}`)
	writeFixture(t, root, "null.json", `null`)
	writeFixture(t, root, "multi.yml", "server: {port: 10}\n---\nserver: {port: 20}\n")
	writeFixture(t, root, "invalid-drive.yml", "drive: {disks: {local: {maxFileSizeMb: 0}}}\n")
	for _, test := range []struct {
		name, path, want string
		env              map[string]string
	}{
		{name: "missing explicit file", path: "missing", want: "not found"},
		{name: "unsupported extension", path: "config.ini", want: "unsupported"},
		{name: "malformed file", path: "broken.json", want: "invalid application configuration"},
		{name: "null root", path: "null.json", want: "invalid application configuration"},
		{name: "multiple YAML documents", path: "multi.yml", want: "invalid application configuration"},
		{name: "invalid upload limit", path: "invalid-drive.yml", want: "maxFileSizeMb"},
		{name: "invalid port", env: map[string]string{"APP_SERVER_PORT": "not-a-port"}, want: "APP_SERVER_PORT"},
		{name: "invalid boolean", env: map[string]string{"APP_SERVER_START_LOG": "maybe"}, want: "APP_SERVER_START_LOG"},
		{name: "invalid key syntax", env: map[string]string{"SECRETS_KEYS": "invalid:unparseable-secret"}, want: "SECRETS_KEYS"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := Load(Options{Root: root, ConfigPath: test.path, BaseEnv: map[string]string{}, Env: test.env})
			if err == nil || !strings.Contains(err.Error(), test.want) || strings.Contains(err.Error(), "unparseable-secret") {
				t.Fatalf("unexpected config error: %v", err)
			}
		})
	}
}

func writeFixture(t *testing.T, root, name, contents string) {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
}

func assertJSON(t *testing.T, value any, expected string) {
	t.Helper()
	actual, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var got, want any
	if err := json.Unmarshal(actual, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(expected), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %s, want %s", actual, expected)
	}
}
