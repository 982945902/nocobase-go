package configcli

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
)

func TestPostgresAttachedStoreInspectionAndEffects(t *testing.T) {
	root, db := attachedStoreFixture(t)
	const title = "client.app.title"
	const locale = "i18n.defaultLocale"
	const console = "logging.console.enabled"
	const secret = "mail.pushWebhookSecret"
	const orphan = "removedPlugin.setting"

	initial := configResult(call(t, root, 0, "get", title, "--explain"))
	revisions := initial["revisions"].(object)
	initialStore, initialFile := revisions["store"], revisions["file"]
	assertConfigFields(t, initial["store"].(object), object{"name": "database", "shared": true})
	assertConfigFields(t, configRow(t, initial, title), object{"value": "Deployment title", "source": "deployment", "status": "default", "editable": true, "recommendedTarget": "store", "actions": []any{"set"}})

	pinned := configResult(call(t, root, 0, "set", title+"=Deployment title", "--if-revision", initialStore.(string)))
	assertConfigFields(t, pinned, object{"target": "store", "storeName": "database", "takesEffect": "now", "changed": true, "changedPaths": []any{title}, "applied": []any{}, "pendingRestart": []any{}})
	assertConfigFields(t, configWarning(t, pinned, "CONFIG_STORE_EQUALS_BASE"), object{"path": title, "level": "warning"})
	pinnedRevision := pinned["revision"].(string)
	if pinnedRevision == initialStore {
		t.Fatal("pinning the deployment value did not advance the store revision")
	}
	noChange := call(t, root, 0, "set", title+"=Deployment title", "--if-revision", pinnedRevision)
	assertConfigFields(t, noChange, object{"status": "success-noop"})
	assertConfigFields(t, configResult(noChange), object{"revision": pinnedRevision, "changed": false, "applied": []any{}, "takesEffect": "unchanged"})

	t.Run("environment shadows a mixed store update", func(t *testing.T) {
		t.Setenv("APP_DEFAULT_LOCALE", "zh-CN")
		args := []string{"set", title + "=Runtime title", console + "=false", locale + "=ja-JP", "--fail-on-shadowed", "--if-revision", pinnedRevision}
		preview := call(t, root, 2, append(args, "--dry-run")...)["error"].(object)
		assertConfigFields(t, preview, object{"code": "CONFIG_SHADOWED", "message": "The proposed edit would be shadowed."})
		previewData := preview["details"].(object)
		assertConfigFields(t, previewData, object{"revision": pinnedRevision, "dryRun": true, "takesEffect": "shadowed", "applied": []any{title}, "pendingRestart": []any{console}, "shadowed": []any{object{"path": locale, "variable": "APP_DEFAULT_LOCALE"}}})
		before := configResult(call(t, root, 0, "get", title, locale))
		assertConfigFields(t, before["revisions"].(object), object{"store": pinnedRevision, "file": initialFile})
		assertConfigFields(t, configRow(t, before, title), object{"value": "Deployment title", "source": "store"})
		if row := configRow(t, before, locale); row["storeValue"] != nil {
			t.Fatal("dry run persisted an environment-shadowed override")
		}

		saved := call(t, root, 2, args...)["error"].(object)
		assertConfigFields(t, saved, object{"code": "CONFIG_SHADOWED", "message": "The edit was saved but is shadowed."})
		savedData := saved["details"].(object)
		assertConfigFields(t, savedData, object{"dryRun": false, "takesEffect": "shadowed", "applied": []any{title}, "pendingRestart": []any{console}})
		savedRevision := savedData["revision"].(string)
		if savedRevision == pinnedRevision {
			t.Fatal("the edit reported as saved did not advance the store revision")
		}
		get := configResult(call(t, root, 0, "get", locale, title, console, "--explain"))
		assertConfigFields(t, get["revisions"].(object), object{"store": savedRevision, "file": initialFile})
		assertConfigFields(t, configRow(t, get, title), object{"value": "Runtime title", "source": "store", "status": "customized", "baseValue": "Deployment title"})
		assertConfigFields(t, configRow(t, get, console), object{"value": false, "source": "store", "apply": "restart"})
		assertConfigFields(t, configRow(t, get, locale), object{"value": "zh-CN", "source": "env", "status": "lockedByEnv", "recommendedTarget": "env", "editable": false, "storeWritable": true, "readonlyReason": "shadowedByEnv", "storeValue": "ja-JP", "shadowedBy": "APP_DEFAULT_LOCALE", "baseValue": "fr-FR", "actions": []any{"set", "reset"}})
		explained := configRow(t, object{"items": get["explain"]}, locale)
		assertConfigFields(t, explained, object{"layers": []any{
			object{"layer": "defaults", "value": "en-US"},
			object{"layer": "deployment", "name": "config.yml", "value": "fr-FR"},
			object{"layer": "store", "value": "ja-JP"},
			object{"layer": "env", "name": "APP_DEFAULT_LOCALE", "value": "zh-CN"},
		}})
		filtered := configResult(call(t, root, 0, "list", "--section", "i18n", "--status", "lockedByEnv", "--editable", "false"))
		assertConfigFields(t, configRow(t, filtered, locale), object{"source": "env", "storeValue": "ja-JP"})
		if len(filtered["items"].([]any)) != 1 {
			t.Fatal("filtered list returned paths other than the environment-locked locale")
		}

		unchanged := call(t, root, 2, "set", locale+"=ja-JP", "--fail-on-shadowed")["error"].(object)
		assertConfigFields(t, unchanged, object{"code": "CONFIG_SHADOWED", "message": "No change was saved. The value is still shadowed."})
		assertConfigFields(t, unchanged["details"].(object), object{"revision": savedRevision, "changed": false})
		filePreview := call(t, root, 2, "set", locale+"=en-US", "--target", "file", "--dry-run", "--fail-on-shadowed")["error"].(object)
		assertConfigFields(t, filePreview, object{"code": "CONFIG_SHADOWED"})
		assertConfigFields(t, filePreview["details"].(object), object{"shadowed": []any{object{"path": locale, "variable": "APP_DEFAULT_LOCALE"}}})
	})

	t.Run("store overrides deployment until reset", func(t *testing.T) {
		get := configResult(call(t, root, 0, "get", title, locale))
		assertConfigFields(t, configRow(t, get, locale), object{"value": "ja-JP", "source": "store"})
		filePreview := call(t, root, 2, "set", title+"=Updated deployment", "--target", "file", "--dry-run", "--fail-on-shadowed")["error"].(object)
		assertConfigFields(t, filePreview, object{"code": "CONFIG_SHADOWED"})
		assertConfigFields(t, filePreview["details"].(object), object{"target": "file", "storeName": "database", "takesEffect": "shadowed", "revision": initialFile, "shadowed": []any{object{"path": title, "by": "store"}}})
		reset := configResult(call(t, root, 0, "unset", title, locale, console))
		assertConfigFields(t, reset, object{"target": "store", "takesEffect": "restart", "applied": []any{title, locale}, "pendingRestart": []any{console}})
		get = configResult(call(t, root, 0, "get", title, locale, "--explain"))
		assertConfigFields(t, configRow(t, get, title), object{"value": "Deployment title", "source": "deployment", "actions": []any{"set"}})
		assertConfigFields(t, configRow(t, get, locale), object{"value": "fr-FR", "source": "deployment"})
	})

	t.Run("invalid entries warn and leave the store attached", func(t *testing.T) {
		entries := map[string]config.StoreChange{
			secret: {Value: []byte(fmt.Sprintf("%q", fixtureSecret))},
			orphan: {Value: []byte(`"obsolete"`)},
		}
		before, err := config.LoadStore(t.Context(), db, nil)
		if err != nil {
			t.Fatal("could not read configuration fixture revision")
		}
		snapshot, err := config.UpdateStoreEntries(t.Context(), db, []string{secret, orphan}, before.Revision, "fixture", func(config.StoreSnapshot) (map[string]config.StoreChange, error) {
			return entries, nil
		})
		if err != nil {
			t.Fatal("could not prepare ignored configuration entries")
		}
		get := configResult(call(t, root, 0, "get", title, secret, orphan, "--explain"))
		assertConfigFields(t, get["revisions"].(object), object{"store": snapshot.Revision, "file": initialFile})
		assertConfigFields(t, get["store"].(object), object{"name": "database", "shared": true})
		assertConfigFields(t, get, object{"missing": []any{orphan}})
		assertConfigFields(t, configRow(t, get, secret), object{"value": "[redacted]", "source": "deployment", "status": "default", "actions": []any{"set", "reset"}})
		assertConfigFields(t, configWarning(t, get, "CONFIG_STORE_ORPHAN"), object{"path": orphan, "level": "warning"})
		assertConfigFields(t, configWarning(t, get, "CONFIG_STORE_UNSEALABLE"), object{"path": secret, "level": "warning", "message": "Ignored a stored value kept unencrypted for a setting that must be encrypted, so the value below the store applies. Set it again, or unset it to restore the default."})
		assertConfigFields(t, configWarning(t, get, "CONFIG_READ_BEFORE_STORE"), object{"path": "logging", "level": "warning"})

		t.Setenv("CONFIGCLI_EXAMPLE_SECRET", fixtureSecret)
		repair := configResult(call(t, root, 0, "set", "--from-env", secret+"=CONFIGCLI_EXAMPLE_SECRET"))
		assertConfigFields(t, repair, object{"changed": true, "applied": []any{secret}})
		recovered := configResult(call(t, root, 0, "get", secret, "--explain"))
		assertConfigFields(t, configRow(t, recovered, secret), object{"value": "[redacted]", "source": "store", "status": "customized"})
		for _, row := range recovered["warnings"].([]any) {
			if row.(object)["code"] == "CONFIG_STORE_UNSEALABLE" {
				t.Fatal("repair left an unsealable store value")
			}
		}
	})
}

func attachedStoreFixture(t *testing.T) (string, *sql.DB) {
	t.Helper()
	host, user := os.Getenv("NB_DATABASE_TEST_PG_HOST"), os.Getenv("NB_DATABASE_TEST_PG_USERNAME")
	if !filepath.IsAbs(host) || user == "" {
		t.Skip("set NB_DATABASE_TEST_PG_HOST to a local PostgreSQL socket and NB_DATABASE_TEST_PG_USERNAME to its test user")
	}
	port := os.Getenv("NB_DATABASE_TEST_PG_PORT")
	if port == "" {
		port = "5432"
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal("invalid local PostgreSQL port")
	}
	root := testRoot(t)
	manager, err := database.NewManager(config.Database{Dialect: "postgres", Database: "postgres", Host: host, Port: portNumber, Username: user}, root)
	if err != nil {
		t.Fatal("could not configure PostgreSQL maintenance connection")
	}
	t.Cleanup(func() { _ = manager.Close() })
	admin, err := manager.Open(t.Context(), "")
	if err != nil {
		t.Fatal("could not open PostgreSQL maintenance connection")
	}
	name := fmt.Sprintf("cfgcli_%d_%d", os.Getpid(), time.Now().UnixNano())
	if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+name+" TEMPLATE template0"); err != nil {
		t.Fatal("could not create isolated PostgreSQL database")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, "DROP DATABASE "+name); err != nil {
			t.Error("could not drop isolated PostgreSQL database")
		}
	})

	t.Setenv("APP_CONFIG_FILE", filepath.Join(root, "config.yml"))
	t.Setenv("APP_DEFAULT_LOCALE", "")
	if err := os.Unsetenv("APP_DEFAULT_LOCALE"); err != nil {
		t.Fatal(err)
	}
	const addedRules = `"i18n":{"writable":["defaultLocale"],"apply":["live"],"knownPaths":[{"path":"defaultLocale","type":"string","default":"en-US"}]},"logging":{"writable":["console.enabled"],"apply":["restart"],"knownPaths":[{"path":"console.enabled","type":"boolean","default":true}]},`
	put(t, root, "dist/config-manifest.json", strings.Replace(fixtureManifest, `"sections":{`, `"sections":{`+addedRules, 1))
	const baseline = `database:
  default: main
  connections:
    main:
      dialect: postgres
      host: %q
      port: %d
      database: %q
      username: %q
config:
  store:
    type: database
secrets:
  keys:
    - version: 1
      key: %q
client:
  app:
    title: Deployment title
i18n:
  defaultLocale: fr-FR
mail:
  pushWebhookSecret: deployment-only-fixture-value
`
	put(t, root, "config.yml", fmt.Sprintf(baseline, host, portNumber, name, user, strings.Repeat("ab", 32)))
	_, _, _, storeManager, db, problem := storeConnection(t.Context(), &command{root: root})
	if problem != nil {
		t.Fatal(problem)
	}
	t.Cleanup(func() { _ = storeManager.Close() })
	// Only the store tables are needed for the inspection and write entry points.
	const schema = `CREATE TABLE config_meta (id varchar(20) PRIMARY KEY, revision integer NOT NULL, updated_at timestamp(3) NOT NULL);
		CREATE TABLE config_entries (path varchar(300) PRIMARY KEY, value json, sealed_value text, updated_at timestamp(3) NOT NULL, updated_by varchar(300));
		INSERT INTO config_meta VALUES ('store', 0, now());`
	if _, err := db.ExecContext(t.Context(), schema); err != nil {
		t.Fatal(err)
	}
	return root, db
}

func configResult(doc object) object { return doc["result"].(object)["data"].(object) }

func configRow(t *testing.T, data object, path string) object {
	t.Helper()
	for _, row := range data["items"].([]any) {
		if item := row.(object); item["path"] == path {
			return item
		}
	}
	t.Fatalf("missing configuration row %s", path)
	return nil
}

func configWarning(t *testing.T, data object, code string) object {
	t.Helper()
	warnings, _ := data["warnings"].([]any)
	for _, row := range warnings {
		if warning := row.(object); warning["code"] == code {
			return warning
		}
	}
	t.Fatalf("missing configuration warning %s", code)
	return nil
}

func assertConfigFields(t *testing.T, actual, expected object) {
	t.Helper()
	for key, want := range expected {
		if got := actual[key]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s = %#v, want %#v", key, got, want)
		}
	}
}
