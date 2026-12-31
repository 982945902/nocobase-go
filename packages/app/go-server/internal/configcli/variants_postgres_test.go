package configcli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/tsroutes"
	"nocobase.local/server/internal/tsvariants"
)

func TestPostgresPluginVariantEdits(t *testing.T) {
	root, db := attachedStoreFixture(t)
	const binding = `[{"owner":"@local/records","bundle":"routes.js","section":"records","group":"backends.*","variant":"example","by":"type","fields":["endpoint","limit","signing"],"writable":["endpoint","limit","signing"],"aliases":{"url":"endpoint","legacy":"signing"},"secret":["signing"],"secretRules":{"signing":{"type":"string","required":true}},"validators":2}]`
	const declaration = `"records":{"variants":{"backends.*":{"aliases":{"example":{"url":"endpoint","legacy":"signing"}}}},"namedEntries":[{"path":"records.backends","discriminator":"type","writable":true,"apply":"restart","variants":{"example":{"fields":[{"path":"endpoint","type":"string","required":true,"writable":true},{"path":"limit","type":"number","writable":true},{"path":"signing","type":"string","secret":true,"writable":true}]}}}]},`
	put(t, root, "dist/config-manifest.json", strings.Replace(fixtureManifest, `"sections":{`, `"sections":{`+declaration, 1))
	put(t, root, "dist/variables.json", `{"schemaVersion":1,"variables":[]}`)
	put(t, root, "dist/foundation-plugins.json", `{"plugins":[{"packageName":"@local/records","server":true}]}`)
	put(t, root, "dist/runtime/config-variants.json", binding)
	const source = `import {defineConfigVariant} from '@nocobase/app-server/config';
import {defineServerPlugin} from '@nocobase/app-server/plugins';
export default defineServerPlugin({packageName:'@local/records',baseDir:import.meta.dirname,
  configVariants:[defineConfigVariant({section:'records',group:'backends.*',variant:'example',
    fields:{endpoint:{type:'string',required:true,writable:true},limit:{type:'number',writable:true},signing:{type:'string',secret:true,required:true,writable:true}},
    aliases:{url:'endpoint',legacy:'signing'},validate:[async (entry,ctx)=>{
      await Promise.resolve();
      if (typeof __nocobaseHost !== 'undefined' || ctx.get('database') || ctx.get('secrets.keys') || entry.other ||
          entry.legacy !== '[redacted]' || ctx.deployed('legacy') !== '[redacted]' ||
          entry.signing !== undefined && entry.signing !== '[redacted]') throw Error('unexpected exposure');
      if (ctx.name!=='primary'||ctx.section!=='records'||ctx.entryPath!=='backends.primary'||ctx.variant!=='example'||
          !ctx.isUserProvided('url')||ctx.get('records.backends.primary.limit')!==entry.limit) throw Error('wrong scope');
      if (entry.limit>8) ctx.error('limit','limit exceeded',{fix:'lower the limit'});
      if (entry.limit===7) throw Error('reserved capacity');
    }, (entry,ctx)=>{
      if (entry.limit===6 && (!ctx.isStored('limit')||ctx.deployed('limit')!==2)) ctx.error('limit','store override missing');
      if (entry.limit===5) ctx.warning('limit','limited capacity');
    }]})]});`
	deps, err := filepath.Abs("../../../../examples/app-plugin-routes-example/node_modules")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(deps, filepath.Join(root, "node_modules")); err != nil {
		t.Fatal(err)
	}
	put(t, root, "plugin.ts", source)
	dir := filepath.Join(root, "dist/runtime/plugins/@local/records")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := tsroutes.Package(filepath.Join(root, "plugin.ts"), filepath.Join(dir, "routes.js")); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "config.yml")
	baseline, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	deployed := string(baseline) + "records:\n  backends:\n    primary: {type: example, url: local, limit: 2, legacy: " + fixtureSecret + ", other: hidden}\n"
	put(t, root, "config.yml", deployed)
	t.Setenv("PATH", t.TempDir())
	call(t, root, 0, "check", "--no-connect")
	const prefix = "records.backends.primary."
	refuse := func(field, message string, args ...string) {
		t.Helper()
		problem := call(t, root, 2, append([]string{"set"}, args...)...)["error"].(object)
		if problem["code"] != "CONFIG_INVALID" {
			t.Fatalf("unexpected refusal %v", problem["code"])
		}
		paths := problem["details"].(object)["paths"].([]any)
		if len(paths) != 1 || paths[0].(object)["path"] != field || paths[0].(object)["message"] != message {
			t.Fatalf("wrong diagnostic for %s: %v", field, paths)
		}
	}
	t.Setenv("EMPTY_SIGNING", "  ")
	for _, target := range []string{"file", "store"} {
		refuse(prefix+"signing", "is required.", prefix+"signing=EMPTY_SIGNING", "--target", target, "--from-env")
		refuse(prefix+"limit", "limit exceeded", prefix+"limit=10", "--target", target, "--dry-run")
		refuse(prefix+"limit", "limit exceeded", prefix+"limit=9", "--target", target)
		refuse("records.backends.primary", "validation failed: reserved capacity", prefix+"limit=7", "--target", target)
	}
	refuse(prefix+"endpoint", "is required.", prefix+"endpoint=", "--literal", "--target", "file")
	if after, err := os.ReadFile(file); err != nil || string(after) != deployed {
		t.Fatal("refused file edit changed deployment")
	}
	if snapshot, err := config.LoadStoreAll(t.Context(), db); err != nil || snapshot.Revision != "0" || len(snapshot.Entries) != 0 {
		t.Fatal("refused edit modified the store")
	}
	call(t, root, 0, "set", prefix+"limit=6", "--target", "store")
	t.Setenv("RECORDS_SIGNING", fixtureSecret)
	call(t, root, 0, "set", prefix+"signing=RECORDS_SIGNING", "--target", "store", "--from-env")
	snapshot, err := config.LoadStoreAll(t.Context(), db)
	if err != nil || snapshot.Revision != "2" || !snapshot.Entries[prefix+"signing"].Sealed || string(snapshot.Entries[prefix+"limit"].Value) != "6" {
		t.Fatal("validated overrides not persisted or sealed")
	}
	load := func() config.Config {
		t.Helper()
		cfg, err := config.Load(config.Options{Root: root, CodeDir: filepath.Join(root, "dist")})
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	if err := tsvariants.CheckStartup(t.Context(), load(), db); err != nil {
		t.Fatal(err)
	}
	call(t, root, 0, "set", prefix+"endpoint=active", "--target", "store")
	put(t, root, "config.yml", strings.Replace(deployed, "config:\n", "config:\n  locked: ["+prefix+"endpoint, "+prefix+"limit]\n", 1))
	get := configResult(call(t, root, 0, "get", prefix+"endpoint", prefix+"limit", prefix+"url"))
	assertConfigFields(t, configRow(t, get, prefix+"endpoint"), object{"value": "active", "source": "store", "editable": false, "readonlyReason": "locked"})
	assertConfigFields(t, configRow(t, get, prefix+"limit"), object{"value": float64(6), "source": "store", "editable": false, "readonlyReason": "locked"})
	assertConfigFields(t, configRow(t, get, prefix+"url"), object{"editable": false, "readonlyReason": "locked"})
	refuse(prefix+"limit", "store override missing", prefix+"limit=3", "--target", "file", "--dry-run", "--fail-on-shadowed")
	shadow := call(t, root, 2, "set", prefix+"endpoint=next", "--target", "file", "--dry-run", "--fail-on-shadowed")["error"].(object)
	assertConfigFields(t, shadow, object{"code": "CONFIG_SHADOWED"})
	put(t, root, "config.yml", deployed)
	call(t, root, 0, "unset", prefix+"endpoint", "--target", "store")
	if _, err := db.ExecContext(t.Context(), `UPDATE config_entries SET value='9' WHERE path=$1`, prefix+"limit"); err != nil {
		t.Fatal(err)
	}
	if err := tsvariants.CheckStartup(t.Context(), load(), db); err == nil || !strings.Contains(err.Error(), "limit exceeded") {
		t.Fatal("startup accepted an invalid persisted value")
	}
	call(t, root, 0, "check", "--no-connect")
	problem := call(t, root, 1, "check")["error"].(object)
	found := false
	for _, finding := range problem["details"].(object)["findings"].([]any) {
		row := finding.(object)
		if row["key"] == prefix+"limit" && row["fix"] == "lower the limit" && row["message"] == prefix+"limit limit exceeded" {
			found = true
		}
	}
	if !found {
		t.Fatal("connected check missed the persisted violation")
	}
	refuse(prefix+"limit", "limit exceeded", prefix+"endpoint=active", "--target", "store")
	put(t, root, "config.yml", strings.Replace(deployed, "limit: 2", "limit: 9", 1))
	refuse(prefix+"limit", "limit exceeded", prefix+"endpoint=active", "--target", "file")
	put(t, root, "config.yml", deployed)
	put(t, root, "dist/runtime/config-variants.json", strings.Replace(binding, `"validators":2`, `"validators":2,"isolated":true`, 1))
	if err := tsvariants.CheckStartup(t.Context(), load(), db); err != nil {
		t.Fatal(err)
	}
	refuse("records.backends.primary", "validation failed: reserved capacity", prefix+"limit=7", "--target", "store")
	retained := configResult(call(t, root, 0, "set", prefix+"limit=11", "--target", "store", "--dry-run"))
	assertConfigFields(t, configWarning(t, retained, "invalid"), object{"message": "limit exceeded", "path": prefix + "limit"})
	result := configResult(call(t, root, 0, "set", prefix+"limit=5", "--target", "store"))
	assertConfigFields(t, configWarning(t, result, "invalid"), object{"message": "limited capacity", "path": prefix + "limit"})
	refuse(prefix+"limit", "limit exceeded", prefix+"limit=11", "--target", "store")
	if err := os.Remove(filepath.Join(dir, "routes.js")); err != nil {
		t.Fatal(err)
	}
	refuse("records.backends.primary", "could not load the configuration validator.", prefix+"endpoint=active", "--target", "file")
}
