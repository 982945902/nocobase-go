package configcli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nocobase.local/server/internal/appearance"
)

const fixtureSecret = "sample-secret-only-used-by-configcli-tests"
const fixtureManifest = `{"schemaVersion":1,"sections":{"app":{"knownPaths":[]},"database":{"knownPaths":[{"path":"connections.main.host","type":"string"}]},"config":{"bootstrap":true,"knownPaths":[]},"secrets":{"bootstrap":true,"secret":["keys"],"knownPaths":[]},"client":{"writable":["app.title"],"apply":[{"*":"live"}],"knownPaths":[{"path":"app.title","type":"string","default":"NocoBase"}]},"mail":{"writable":["pushWebhookSecret"],"apply":["live"],"secret":["pushWebhookSecret"],"knownPaths":[{"path":"pushWebhookSecret","type":"string"}]}}}`
const fixtureVariables = `{"schemaVersion":1,"variables":[{"name":"SECRETS_KEYS","path":"secrets.keys","secret":true,"required":false},{"name":"APP_CONFIG_FILE","description":"Configuration file"},{"name":"MUST_PROVIDE","path":"app.required","required":true}]}`

func put(t *testing.T, root, path, contents string) {
	t.Helper()
	full := filepath.Join(root, path)
	if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
}

func call(t *testing.T, root string, expected int, args ...string) object {
	t.Helper()
	var stdout, stderr bytes.Buffer
	params := append([]string{"config"}, args...)
	code, err := Run(context.Background(), root, params, &stdout, &stderr)
	if strings.Contains(stdout.String(), fixtureSecret) || strings.Contains(stderr.String(), fixtureSecret) {
		t.Fatal("configuration command disclosed a secret")
	}
	if code != expected || err != nil {
		t.Fatalf("%s exit=%d, err=%v, output=%s", args[0], code, err, stdout.String())
	}
	var doc object
	if json.Unmarshal(stdout.Bytes(), &doc) != nil {
		t.Fatalf("%s did not write a JSON envelope", args[0])
	}
	return doc
}

func testRoot(t *testing.T) string {
	t.Helper()
	t.Setenv("NOCOBASE_CONTENT_TYPE", "json")
	root := t.TempDir()
	put(t, root, "dist/config-manifest.json", fixtureManifest)
	put(t, root, "dist/variables.json", fixtureVariables)
	return root
}

func TestConfigFileCommands(t *testing.T) {
	root := testRoot(t)
	put(t, root, "dist/runtime/management.json", `{"catalog":{"commands":[{"id":"config check","summary":"Check configuration.","flags":[{"name":"strict","description":"Treat warnings as failures."}]}]}}`)
	var help bytes.Buffer
	if code, err := Run(t.Context(), root, []string{"config", "check", "--strict", "--help"}, &help, &help); code != 0 || err != nil || !strings.Contains(help.String(), "Treat warnings as failures.") {
		t.Fatal("config help did not use the deployed command catalog")
	}
	put(t, root, "config.example.yml", "# deployment example\nconfig:\n  store:\n    type: none\nclient:\n  app:\n    title: Original # keep title comment\nsecrets:\n  keys:\n    - version: 1\n      key: replace-with-a-unique-secret\n")
	initialized := call(t, root, 0, "init", "--dialect", "sqlite")
	if initialized["status"] != "success" || call(t, root, 0, "init")["status"] != "success-noop" {
		t.Fatal("init did not distinguish written and already-configured states")
	}
	file := filepath.Join(root, "config.yml")
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil || info.Mode().Perm() != 0600 || bytes.Contains(raw, []byte("replace-with-a-unique-secret")) {
		t.Fatal("init failed to replace the placeholder privately")
	}
	call(t, root, 0, "check", "--no-connect")
	call(t, root, 0, "variables")
	if rows := call(t, root, 0, "env", "--missing-required")["result"].(object)["variables"].([]any); len(rows) != 1 || rows[0].(object)["name"] != "MUST_PROVIDE" {
		t.Fatal("missing-required did not select the unset required variable")
	}
	if sections := call(t, root, 0, "manifest", "--section", "client")["result"].(object)["manifest"].(object)["sections"].(object); len(sections) != 1 || sections["client"] == nil {
		t.Fatal("manifest did not filter sections")
	}
	get := call(t, root, 0, "get", "client.app.title", "secrets.keys", "--explain")["result"].(object)["data"].(object)
	if len(get["items"].([]any)) != 2 || get["items"].([]any)[1].(object)["value"] != "[redacted]" {
		t.Fatal("get did not redact secrets.keys")
	}
	originalRevision := get["revision"].(string)
	planned := call(t, root, 0, "set", "client.app.title=Changed", "--dry-run", "--if-revision", originalRevision)
	if planned["status"] != "success-noop" {
		t.Fatal("dry run was reported as a write")
	}
	invalidPreview := call(t, root, 2, "set", "server.port=99999", "--target", "file", "--dry-run")
	if invalidPreview["error"].(object)["code"] != "CONFIG_INVALID" {
		t.Fatal("dry run did not validate the edited file through the native loader")
	}
	previewed, _ := os.ReadFile(file)
	if !bytes.Equal(previewed, raw) {
		t.Fatal("dry run altered the deployment file")
	}
	t.Setenv("CONFIGCLI_EXAMPLE_SECRET", fixtureSecret)
	call(t, root, 0, "set", "--from-env", "mail.pushWebhookSecret=CONFIGCLI_EXAMPLE_SECRET")
	const batch = "batch.json"
	put(t, root, batch, `{"client.app.title":"Changed"}`)
	call(t, root, 0, "set", "--from-file", filepath.Join(root, batch))
	t.Setenv("APP_DEFAULT_LOCALE", "zh-CN")
	shadow := call(t, root, 2, "set", "i18n.defaultLocale=en-US", "--target", "file", "--fail-on-shadowed")
	if shadow["error"].(object)["code"] != "CONFIG_SHADOWED" {
		t.Fatal("a higher environment layer was not reported")
	}
	after, _ := os.ReadFile(file)
	if !bytes.Contains(after, []byte("# keep title comment")) {
		t.Fatal("set dropped a neighboring comment")
	}
	call(t, root, 1, "set", "client.app.title=Raced", "--if-revision", originalRevision)
	call(t, root, 0, "get", "mail.pushWebhookSecret", "--explain")
	filtered := call(t, root, 0, "list", "--path", "client.app.title", "--editable", "false")["result"].(object)["data"].(object)["items"].([]any)
	if len(filtered) != 1 || filtered[0].(object)["value"] != "Changed" {
		t.Fatal("list did not report the updated deployment value")
	}
	call(t, root, 2, "unset", "mail")
	call(t, root, 0, "unset", "mail", "--entry")
	call(t, root, 0, "status")
}

func TestDeploymentCheckRequiredConfigSections(t *testing.T) {
	root := testRoot(t)
	t.Setenv("SECRETS_KEYS", "1:"+fixtureSecret)
	const baseline = `config:
  store:
    type: none
database:
  default: main
  connections:
    main:
      dialect: postgres
      host: 192.0.2.1
mail: {}
`
	const management = "dist/runtime/management.json"
	put(t, root, "config.yml", baseline)
	call(t, root, 0, "check", "--no-connect")
	put(t, root, management, `{"catalog":{"commands":[]}}`)
	call(t, root, 0, "check", "--no-connect")
	put(t, root, management, `{"configSections":{"requirements":[{"plugin":"@nocobase/app-plugin-mail","sections":["mail"]}]}}`)
	call(t, root, 0, "check", "--no-connect")

	put(t, root, management, `{"configSections":{
  "registered": ["configured"],
  "requirements": [
    {"plugin":"@nocobase/app-plugin-mail","sections":["mail","configured","mail","delivery","delivery"],"namespace":"mail"},
    {"plugin":"@example/app-plugin-reader","sections":["reader"],"namespace":"reader"},
    {"plugin":"@example/app","sections":["reporting","reporting","configured"]},
    {"plugin":"@example/app","sections":["reporting"]}
  ]
}}`)
	t.Setenv("SECRETS_KEYS", "")
	failure := call(t, root, 1, "check", "--no-connect")["error"].(object)
	details := failure["details"].(object)
	if failure["code"] != "CONFIG_INVALID" || len(details["connections"].([]any)) != 0 {
		t.Fatalf("unexpected offline check result: %v", failure)
	}
	findings := details["findings"].([]any)
	for index, want := range []struct{ plugin, section, fix string }{
		{"@nocobase/app-plugin-mail", "mail", "pnpm nocobase plugin register mail"},
		{"@nocobase/app-plugin-mail", "delivery", `Register the configuration factory for "delivery" in defaultAppConfigs() in server/config/index.ts.`},
		{"@example/app-plugin-reader", "reader", "pnpm nocobase plugin register @example/app-plugin-reader"},
		{"@example/app", "reporting", `Register the configuration factory for "reporting" in defaultAppConfigs() in server/config/index.ts.`},
		{"@example/app", "reporting", `Register the configuration factory for "reporting" in defaultAppConfigs() in server/config/index.ts.`},
	} {
		if index >= len(findings) {
			t.Fatalf("missing finding for %s at index %d", want.section, index)
		}
		row := findings[index].(object)
		if row["level"] != "error" || row["code"] != "config-section-missing" || row["plugin"] != want.plugin || row["section"] != want.section || row["key"] != want.section || row["fix"] != want.fix || row["message"] != fmt.Sprintf(`%s requires the "%s" configuration section.`, want.plugin, want.section) {
			t.Fatalf("finding %d: %v", index, row)
		}
	}
	if len(findings) < 6 || findings[5].(object)["code"] != "secrets-missing" {
		t.Fatalf("section findings did not precede secrets checks: %v", findings)
	}
}

func TestDeploymentNamedEntryValidation(t *testing.T) {
	root := testRoot(t)
	const manifest = `{"schemaVersion":1,"sections":{"database":{"bootstrap":true,"knownPaths":[{"path":"connections.main.filename","default":"/build/storage/database.sqlite"}],"namedEntries":[{"path":"database.connections","discriminator":"dialect","variants":{"postgres":{"fields":[{"path":"host","type":"string"},{"path":"ssl","type":"string"}]}}}]},"auth":{"namedEntries":[{"path":"auth.authenticators","discriminator":"type","variants":{"oidc":{"fields":[{"path":"clientId","type":"string","required":true},{"path":"clientSecret","type":"string","required":true,"secret":true},{"path":"discoveryUrl","type":"string"}]}}}]}}}`
	const baseline = `secrets:
  keys:
    - version: 1
      key: 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
config:
  store:
    type: none

database:
  default: main
  connections:
    main:
      dialect: postgres
      host: 192.0.2.1
      ssl: false
`
	put(t, root, "dist/config-manifest.json", strings.Replace(manifest, `"sections":{`, `"sections":{"config":{},"secrets":{},`, 1))
	put(t, root, "config.yml", baseline)
	call(t, root, 0, "check", "--no-connect")
	for _, test := range []struct {
		args  []string
		paths []string
	}{
		{[]string{"database.connections.reporting.host=192.0.2.2"}, []string{"database.connections.reporting.dialect"}},
		{[]string{`auth.authenticators.team={"type":"oidc","clientId":"fixture"}`, "--json-value"}, []string{"auth.authenticators.team.clientSecret", "auth.authenticators.team.discoveryUrl"}},
	} {
		args := append([]string{"set", "--target", "file", "--dry-run"}, test.args...)
		refusal := call(t, root, 2, args...)["error"].(object)
		got := refusal["details"].(object)["paths"].([]any)
		if refusal["code"] != "CONFIG_INVALID" || len(got) != len(test.paths) {
			t.Fatalf("unexpected validation errors: %v", refusal)
		}
		for index, path := range test.paths {
			if got[index].(object)["path"] != path {
				t.Fatalf("expected validation at %s, got %v", path, got[index])
			}
		}
	}
	output := call(t, root, 0, "manifest", "--section", "database")["result"].(object)["manifest"].(object)
	field := output["sections"].(object)["database"].(object)["knownPaths"].([]any)[0].(object)
	if field["default"] != filepath.Join(root, "storage", "database.sqlite") {
		t.Fatalf("manifest leaked its build directory: %v", field)
	}
	put(t, root, "config.yml", baseline+"    reporting:\n      dialect: invented\n")
	failure := call(t, root, 1, "check", "--no-connect")["error"].(object)
	findings := failure["details"].(object)["findings"].([]any)
	if len(findings) != 1 || findings[0].(object)["code"] != "driver-dependency" || findings[0].(object)["key"] != "database.connections.reporting.dialect" {
		t.Fatalf("unknown driver was not identified: %v", findings)
	}
}

func TestAuthenticatorPreviewOrder(t *testing.T) {
	root := testRoot(t)
	put(t, root, "dist/config-manifest.json", `{"sections":{"auth":{"namedEntries":[{"path":"auth.authenticators","discriminator":"type","variants":{"username":{"fields":[{"path":"enabled","type":"boolean"}]}}}]}}}`)
	const source = `database:
  connections:
    main: {dialect: postgres, database: fixture}
config: {store: {type: none}}
auth:
  authenticators:
    username: {enabled: false}
    zulu: {type: username}
    alpha: {type: username}
`
	put(t, root, "config.yml", source)
	call(t, root, 0, "set", "server.port=13001", "--target", "file", "--dry-run")
	failure := call(t, root, 2, "set", "auth.authenticators.bravo.type=username", "--target", "file", "--dry-run")["error"].(object)
	paths := failure["details"].(object)["paths"].([]any)
	if len(paths) != 1 || paths[0].(object)["path"] != "auth.authenticators.bravo" || !strings.Contains(paths[0].(object)["message"].(string), "zulu") {
		t.Fatalf("preview failed to isolate the newly introduced conflict: %v", paths)
	}
	if data, err := os.ReadFile(filepath.Join(root, "config.yml")); err != nil || string(data) != source {
		t.Fatal("preview changed the deployment")
	}
}

func TestPostgresStoreCommands(t *testing.T) {
	databaseName := os.Getenv("NOCOBASE_CONFIGCLI_ISOLATED_PG")
	host, username := os.Getenv("NB_DATABASE_TEST_PG_HOST"), os.Getenv("NB_DATABASE_TEST_PG_USERNAME")
	if !strings.HasPrefix(databaseName, "cfgcli_") || !namePattern.MatchString(databaseName) || host == "" || username == "" {
		t.Skip("set NOCOBASE_CONFIGCLI_ISOLATED_PG to a fresh cfgcli_* clone and set NB_DATABASE_TEST_PG_HOST and NB_DATABASE_TEST_PG_USERNAME")
	}
	port := os.Getenv("NB_DATABASE_TEST_PG_PORT")
	if port == "" {
		port = "5432"
	}
	root := testRoot(t)
	put(t, root, "config.yml", fmt.Sprintf("database:\n  default: main\n  connections:\n    main:\n      dialect: postgres\n      host: %q\n      port: %s\n      database: %q\n      username: %q\nsecrets:\n  keys:\n    - version: 1\n      key: %q\n", host, port, databaseName, username, strings.Repeat("ab", 32)))
	// Restrict clearing to temporary fixture paths and assert reset/import against actual runtime storage.
	call(t, root, 0, "check")
	initial := call(t, root, 0, "status")["result"].(object)["data"].(object)["cluster"].(object)["storeRevision"].(string)
	call(t, root, 0, "set", "client.app.title=CLI fixture", "--if-revision", initial)
	cfg, _, _, manager, db, problem := storeConnection(t.Context(), &command{root: root})
	if problem != nil {
		t.Fatal(problem)
	}
	runtime, revision, err := appearance.ProjectWithRevision(t.Context(), db, cfg)
	_ = manager.Close()
	app, _ := runtime.Config["app"].(map[string]any)
	if err != nil || revision == initial || app["title"] != "CLI fixture" {
		t.Fatal("the runtime appearance service did not observe the CLI store write")
	}
	t.Setenv("CONFIGCLI_EXAMPLE_SECRET", fixtureSecret)
	call(t, root, 0, "set", "--from-env", "mail.pushWebhookSecret=CONFIGCLI_EXAMPLE_SECRET")
	if result := call(t, root, 0, "set", "--from-env", "mail.pushWebhookSecret=CONFIGCLI_EXAMPLE_SECRET"); result["status"] != "success-noop" {
		t.Fatal("repeating the same sensitive assignment changed the store revision")
	}
	call(t, root, 1, "set", "client.app.title=Stale", "--if-revision", initial)
	items := call(t, root, 0, "get", "client.app.title", "mail.pushWebhookSecret", "--explain")["result"].(object)["data"].(object)["items"].([]any)
	if items[0].(object)["value"] != "CLI fixture" || items[0].(object)["source"] != "store" || items[1].(object)["value"] != "[redacted]" {
		t.Fatal("get did not project store values safely")
	}
	exported := filepath.Join(root, "export.json")
	output := call(t, root, 0, "store", "export", "--file", exported)["result"].(object)["data"].(object)
	if output["sealed"].(object)["mail.pushWebhookSecret"] == nil {
		t.Fatal("export did not seal the sensitive entry")
	}
	info, err := os.Stat(exported)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("export was not private")
	}
	call(t, root, 0, "store", "clear", "--path", "client.app.title", "--path", "mail.pushWebhookSecret", "--dry-run")
	call(t, root, 0, "store", "clear", "--path", "client.app.title", "--path", "mail.pushWebhookSecret")
	// Limit import to the two fixture paths because a cloned template may contain other saved settings.
	output["entries"] = object{"client.app.title": "CLI fixture"}
	output["sealed"] = object{"mail.pushWebhookSecret": output["sealed"].(object)["mail.pushWebhookSecret"]}
	encoded, _ := json.Marshal(output)
	put(t, root, "fixture-export.json", string(encoded))
	call(t, root, 0, "store", "import", filepath.Join(root, "fixture-export.json"), "--dry-run")
	call(t, root, 0, "store", "import", filepath.Join(root, "fixture-export.json"))
	call(t, root, 0, "unset", "client.app.title")
	call(t, root, 0, "unset", "mail.pushWebhookSecret")

	const authRules = `"auth":{"namedEntries":[{"path":"auth.authenticators","keyPattern":"^[a-z][a-z0-9-]+$","discriminator":"type","apply":"live","writable":true,"variants":{"oidc":{"fields":[{"path":"issuer","type":"string","writable":true,"required":true},{"path":"clientId","type":"string","writable":true,"required":true},{"path":"clientSecret","type":"string","writable":true,"secret":true},{"path":"enabled","type":"boolean","writable":true}]}}}]}`
	put(t, root, "dist/config-manifest.json", strings.Replace(fixtureManifest, `"sections":{`, `"sections":{`+authRules+`,`, 1))
	const entry = "auth.authenticators.cfgcli-oidc"
	call(t, root, 2, "set", entry+`={"type":"oidc","enabled":true}`, "--json-value")
	call(t, root, 0, "set", entry+`={"type":"oidc","issuer":"https://fixture.example","clientId":"cfgcli","enabled":true}`, "--json-value")
	call(t, root, 0, "set", "--from-env", entry+".clientSecret=CONFIGCLI_EXAMPLE_SECRET")
	entryData := configResult(call(t, root, 0, "get", entry, "--explain"))
	if len(entryData["items"].([]any)) != 5 {
		t.Fatal("named entry did not resolve all five fields")
	}
	assertConfigFields(t, configRow(t, entryData, entry+".clientSecret"), object{"value": "[redacted]", "source": "store"})
	call(t, root, 0, "unset", entry)
	if items := call(t, root, 0, "get", entry)["result"].(object)["data"].(object)["items"].([]any); len(items) != 0 {
		t.Fatal("reset did not remove the complete named entry")
	}
}
