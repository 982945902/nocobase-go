package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/configcli"
	"nocobase.local/server/internal/tsroutes"
)

func TestPostgresPluginVariantParity(t *testing.T) {
	source, admin := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("STOCKPG_TEST_ADMIN_DSN")
	host, user := os.Getenv("NB_DATABASE_TEST_PG_HOST"), os.Getenv("NB_DATABASE_TEST_PG_USERNAME")
	if source == "" || admin == "" || !filepath.IsAbs(host) || user == "" {
		t.Skip("requires the built original and an isolated PostgreSQL socket")
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("NOCOBASE_TS_DATABASE_POSTGRES_DSN", admin)
	root := t.TempDir()
	original, dist := filepath.Join(root, "original"), filepath.Join(root, "dist")
	for _, dir := range []string{"server", "cli"} {
		check(os.CopyFS(filepath.Join(original, dir), os.DirFS(filepath.Join(source, dir))))
	}
	for _, path := range []string{"node_modules", "package.json", "client", "runtime", "variables.json"} {
		check(os.Symlink(filepath.Join(source, path), filepath.Join(original, path)))
	}
	const plugin = `import {defineConfigVariant} from '@nocobase/app-server/config';
import {defineAuthenticatorVariant} from '@nocobase/app-plugin-authentication/server';
import {defineServerPlugin} from '@nocobase/app-server/plugins';
export default defineServerPlugin({packageName:'@local/dispatch', baseDir:import.meta.dirname,
  configVariants:[defineAuthenticatorVariant({type:'badge',fields:{signing:{type:'string',secret:true}}}),
    defineAuthenticatorVariant({type:'region-pass',multiple:true,fields:{region:{type:'string',required:true}},validateAll(entries){
      const regions = [...entries.values()].map(entry => entry.region);
      return new Set(regions).size < regions.length ? 'Repeated region' : null;
    }}),
    defineConfigVariant({section:'notification',group:'channels.*',variant:'dispatch',
    fields:{limit:{type:'number',required:true,writable:true},region:{type:'string',enum:['east','west']},signing:{type:'string',secret:true,required:true,writable:true}},
    aliases:{capacity:'limit',legacy:'signing'},validate:[async (entry,ctx)=>{
      await Promise.resolve();
      const path = 'notification.channels.' + ctx.name;
      if (ctx.section!=='notification' || ctx.variant!=='dispatch' || ctx.entryPath!=='channels.'+ctx.name ||
          ctx.get(path+'.limit')!==entry.limit || !ctx.isUserProvided('type') || ctx.deployed('type')!=='dispatch') throw Error('wrong scope');
      if (ctx.isStored('limit') && !ctx.isUserProvided('limit')) throw Error('wrong override');
      if ((entry.limit === undefined ? entry.capacity : entry.limit) > 8) ctx.error('limit','capacity exceeded',{fix:'lower capacity'});
      if (entry.limit === 7) throw Error('reserved capacity');
      if (entry.limit === 6) ctx.warning('limit','near capacity');
    }, (entry,ctx)=>{
      if (entry.region === 'east') ctx.warning('region','verify regional capacity');
    }]}),defineConfigVariant({section:'notification',group:'channels.*',variant:'fallback',
      fields:{capacity:{type:'number',required:true,writable:true}},validate:(entry,ctx)=>{
        if (entry.capacity === 11) {
          if (ctx.variant !== 'fallback' || ctx.get('notification.channels.'+ctx.name+'.capacity') !== entry.capacity ||
              !ctx.isUserProvided('capacity') || ctx.deployed('capacity') !== entry.capacity) throw Error('wrong fallback scope');
          ctx.warning('capacity','verify fallback capacity',{fix:'review fallback capacity'});
        }
      }})]});`
	server := filepath.Join(original, "server")
	check(os.Rename(filepath.Join(server, "plugins.js"), filepath.Join(server, "stock.js")))
	module := filepath.Join(server, "dispatch")
	check(os.Mkdir(module, 0700))
	check(os.WriteFile(filepath.Join(module, "package.json"), []byte(`{"name":"@local/dispatch","type":"module","version":"1.0.0"}`), 0600))
	check(os.WriteFile(filepath.Join(module, "index.js"), []byte(plugin), 0600))
	check(os.WriteFile(filepath.Join(server, "plugins.js"), []byte(`import stock from './stock.js';
import dispatch from './dispatch/index.js';
import {defineServerPlugins} from '@nocobase/app-server/plugins';
export default defineServerPlugins([...stock.plugins, dispatch]);`), 0600))
	modules, err := filepath.Abs("../../../../templates/app-template-default/node_modules")
	check(err)
	check(os.Symlink(modules, filepath.Join(root, "node_modules")))
	entry := filepath.Join(root, "dispatch.ts")
	check(os.WriteFile(entry, []byte(plugin), 0600))
	bundle := filepath.Join(dist, "runtime/plugins/@local/dispatch")
	check(os.MkdirAll(bundle, 0700))
	check(tsroutes.Package(entry, filepath.Join(bundle, "routes.js")))
	check(os.WriteFile(filepath.Join(dist, "foundation-plugins.json"), []byte(`{"plugins":[{"packageName":"@local/dispatch","server":true}]}`), 0600))
	for _, file := range []string{"package.json", "variables.json"} {
		check(os.Symlink(filepath.Join(source, file), filepath.Join(dist, file)))
	}
	command := func(args ...string) *exec.Cmd {
		cmd := exec.CommandContext(t.Context(), "node", append([]string{filepath.Join(original, "cli/index.js")}, args...)...)
		cmd.Dir = root
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "NOCOBASE_DEV_ISOLATED=true", "APP_STORAGE_DIR=" + filepath.Join(root, "storage")}
		return cmd
	}
	if data, err := command("config", "manifest", "--out", filepath.Join(dist, "config-manifest.json"), "--json").Output(); err != nil {
		var failure struct{ Error struct{ Message string } }
		_ = json.Unmarshal(data, &failure)
		t.Fatalf("manifest: %v %s", err, failure.Error.Message)
	}
	if err := extractManagement(t.Context(), original, dist); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			for _, line := range bytes.Split(exit.Stderr, []byte("\n")) {
				if bytes.HasPrefix(line, []byte("    at ")) {
					t.Logf("%s", line)
				}
			}
		}
		t.Fatal(err)
	}
	file := filepath.Join(root, "config.json")
	t.Setenv("APP_CONFIG_FILE", file)
	t.Setenv("APP_STORAGE_DIR", filepath.Join(root, "storage"))
	var key [32]byte
	rand.Read(key[:])
	secret := hex.EncodeToString(key[:])
	const interleaved = "interleaved variants"
	for _, tc := range []struct {
		name, channels string
		exit, findings int
	}{
		{"legacy fields", `"primary":{"type":"dispatch","capacity":4,"legacy":"%s"}`, 0, 0},
		{"multiple entries", `"zulu":{"type":"dispatch","limit":9,"signing":"%s"},"alpha":{"type":"dispatch","limit":7}`, 1, 3},
		{interleaved, `"zulu":{"type":"fallback","capacity":11},"delta":{"type":"dispatch","limit":9,"region":"east","signing":"%s"},"bravo":{"type":"fallback","capacity":"large"},"alpha":{"type":"dispatch","limit":7}`, 1, 6},
		{"canonical priority", `"primary":{"type":"dispatch","limit":null,"capacity":4,"legacy":"%s","region":"north"}`, 1, 2},
		{"warning", `"primary":{"type":"dispatch","limit":6,"signing":"%s"}`, 0, 1},
		{"blank secret overrides alias", `"primary":{"type":"dispatch","limit":4,"signing":"  ","legacy":"%s"}`, 1, 1},
		{"secret alias type", `"primary":{"type":"dispatch","limit":4,"legacy":["%s"]}`, 1, 1},
		{"empty secret collection", `"primary":{"type":"dispatch","limit":4,"signing":{},"legacy":"%s"}`, 1, 1},
		{"credential-like channel name", `"tokenRelay":{"type":"dispatch","limit":10,"signing":"%s"}`, 1, 1},
		{"auth singleton", `"zulu":{"type":"badge","signing":"%s"},"alpha":{"type":"badge"}`, 1, 1},
		{"auth disabled", `"zulu":{"type":"badge","signing":"%s","enabled":false},"alpha":{"type":"badge"}`, 0, 0},
		{"auth validateAll", `"ignored":{"type":"badge","signing":"%s"},"zulu":{"type":"region-pass","region":"east"},"delta":{"type":"region-pass","region":"east"},"charlie":{"type":"region-pass","region":"west"},"bravo":{"type":"region-pass","region":"west"}`, 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			section, group := "notification", "channels"
			if strings.HasPrefix(tc.name, "auth ") {
				section, group = "auth", "authenticators"
			}
			fixture := fmt.Sprintf(`{"database":{"default":"main","connections":{"main":{"dialect":"postgres","host":%q,"port":5432,"database":"postgres","username":%q,"ssl":false}}},"config":{"store":{"type":"none"}},"secrets":{"keys":[{"version":1,"key":%q}]},%q:{%q:{%s}}}`, host, user, secret, section, group, fmt.Sprintf(tc.channels, secret))
			if err := os.WriteFile(file, []byte(fixture), 0600); err != nil {
				t.Fatal(err)
			}
			args := []string{"config", "check", "--no-connect", "--json"}
			cmd := command(args...)
			cmd.Env = append(cmd.Env, "APP_CONFIG_FILE="+file)
			var stderr, native, warnings bytes.Buffer
			cmd.Stderr = &stderr
			data, err := cmd.Output()
			var exit *exec.ExitError
			if err != nil && !errors.As(err, &exit) {
				t.Fatal(err)
			}
			code, err := configcli.Run(t.Context(), root, args, &native, &warnings)
			if err != nil || bytes.Contains(data, []byte(secret)) || bytes.Contains(stderr.Bytes(), []byte(secret)) || bytes.Contains(native.Bytes(), []byte(secret)) || bytes.Contains(warnings.Bytes(), []byte(secret)) {
				t.Fatal("config check execution failed or disclosed a secret")
			}
			type result struct{ Findings []map[string]any }
			decode := func(data []byte) []map[string]any {
				t.Helper()
				var response struct {
					Result *result
					Error  struct{ Details *result }
				}
				if json.Unmarshal(data, &response) != nil {
					t.Fatal("expected a config check envelope")
				}
				if response.Result == nil {
					response.Result = response.Error.Details
				}
				if response.Result == nil || response.Result.Findings == nil {
					t.Fatal("missing config check findings")
				}
				return response.Result.Findings
			}
			want, got := decode(data), decode(native.Bytes())
			if tc.name == interleaved {
				var messages []string
				for _, finding := range want {
					message, _ := finding["message"].(string)
					messages = append(messages, message)
				}
				if !slices.Equal(messages, []string{
					"notification.channels.zulu.capacity verify fallback capacity",
					"notification.channels.delta.limit capacity exceeded",
					"notification.channels.delta.region verify regional capacity",
					"notification.channels.bravo.capacity must have type number.",
					"notification.channels.alpha.signing is required.",
					"notification.channels.alpha validation failed: reserved capacity",
				}) {
					t.Fatalf("unexpected original finding order: %v", messages)
				}
			}
			if cmd.ProcessState.ExitCode() != tc.exit || code != tc.exit || len(want) != tc.findings || !reflect.DeepEqual(want, got) {
				t.Errorf("original exit %d findings %v, Go exit %d findings %v", cmd.ProcessState.ExitCode(), want, code, got)
			}
		})
	}
	t.Run("writes", func(t *testing.T) {
		pairVariantWrites(t, root, host, user, secret, command)
	})
}

func pairVariantWrites(t *testing.T, root, host, user, secret string, command func(...string) *exec.Cmd) {
	dsn := url.URL{Scheme: "postgresql", User: url.User(user), Path: "/postgres", RawQuery: url.Values{
		"host": {host}, "port": {"5432"}, "sslmode": {"disable"},
	}.Encode()}
	admin, err := sql.Open("pgx", dsn.String())
	if err != nil {
		t.Fatal("could not open PostgreSQL fixture connection")
	}
	defer admin.Close()
	const prefix = "notification.channels.primary."
	type receipt struct {
		Exit  int
		Error struct {
			Code    string
			Details struct{ Paths []map[string]any }
		}
		Result struct {
			Data struct {
				Target, Revision, TakesEffect string
				Changed                       any
				ChangedPaths                  []string
				DryRun                        bool
			}
		}
		Snapshot config.StoreSnapshot
	}
	type item struct {
		Path, Source, Status, ReadonlyReason, RecommendedTarget, Apply string
		Value                                                          any
		Editable, StoreWritable, Secret                                bool
		Actions                                                        []string
	}
	var expectedItems []item
	var want []receipt
	for _, engine := range []string{"original", "go"} {
		if !t.Run(engine, func(t *testing.T) {
			name := "nb_variant_" + strings.ToLower(rand.Text())
			if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+name+" TEMPLATE nocobase_reference"); err != nil {
				t.Fatal("cannot clone PostgreSQL fixture")
			}
			defer func() {
				if _, err := admin.ExecContext(t.Context(), "DROP DATABASE "+name); err != nil {
					t.Error("could not remove disposable PostgreSQL database")
				}
			}()
			dsn.Path = "/" + name
			db, err := sql.Open("pgx", dsn.String())
			if err != nil {
				t.Fatal("could not open isolated PostgreSQL database")
			}
			defer db.Close()
			file := filepath.Join(root, engine+".yml")
			t.Setenv("APP_CONFIG_FILE", file)
			fixture := fmt.Sprintf(`database:
  default: main
  connections:
    main: {dialect: postgres, host: %q, port: 5432, database: %q, username: %q, ssl: false}
config:
  store: {type: database}
  locked: []
secrets:
  keys: [{version: 1, key: %q}]
notification:
  channels:
    primary: {type: dispatch, capacity: 4, legacy: %q}
    archive: {type: dispatch, capacity: 4, legacy: %q}
`, host, name, user, secret, secret, secret)
			if os.WriteFile(file, []byte(fixture), 0600) != nil {
				t.Fatal("could not stage configuration")
			}
			current, err := config.LoadStoreAll(t.Context(), db)
			if err != nil || len(current.Entries) != 0 {
				t.Fatal("expected an empty PostgreSQL configuration store")
			}
			step := 0
			run := func(label string, response any, args ...string) int {
				t.Helper()
				var stdout, stderr bytes.Buffer
				var code int
				if engine == "original" {
					cmd := command(args...)
					cmd.Env = append(cmd.Env, "APP_CONFIG_FILE="+file, "DISPATCH_VALUE="+secret)
					cmd.Stdout, cmd.Stderr = &stdout, &stderr
					var exit *exec.ExitError
					if err := cmd.Run(); err != nil && !errors.As(err, &exit) {
						t.Fatal("could not execute original CLI")
					}
					code = cmd.ProcessState.ExitCode()
				} else {
					t.Setenv("DISPATCH_VALUE", secret)
					code, err = configcli.Run(t.Context(), root, args, &stdout, &stderr)
					if err != nil {
						t.Fatal("could not execute native CLI")
					}
				}
				if bytes.Contains(stdout.Bytes(), []byte(secret)) || bytes.Contains(stderr.Bytes(), []byte(secret)) || json.Unmarshal(stdout.Bytes(), response) != nil {
					t.Fatalf("%s: unsafe or invalid CLI output", label)
				}
				return code
			}
			set := func(label, failure string, changed bool, args ...string) {
				t.Helper()
				var result receipt
				result.Exit = run(label, &result, append([]string{"config", "set", "--json"}, args...)...)
				result.Snapshot, err = config.LoadStoreAll(t.Context(), db)
				raw, _ := json.Marshal(result.Snapshot)
				if err != nil || bytes.Contains(raw, []byte(secret)) {
					t.Fatalf("%s: unreadable or unsealed store", label)
				}
				after, err := os.ReadFile(file)
				if err != nil || string(after) != fixture || changed != (current.Revision != result.Snapshot.Revision) || !changed && !reflect.DeepEqual(current, result.Snapshot) {
					t.Fatalf("%s: unexpected file or store change, code %s, revision %s -> %s", label, result.Error.Code, current.Revision, result.Snapshot.Revision)
				}
				if result.Error.Code != failure || (result.Exit == 0) != (failure == "") {
					t.Fatalf("%s: unexpected exit %d, code %s", label, result.Exit, result.Error.Code)
				}
				data := &result.Result.Data
				if failure == "" {
					if data.TakesEffect == "" || data.Revision == "" || data.Changed == nil {
						t.Fatalf("%s: incomplete write receipt", label)
					}
					if slices.Contains(args, "file") {
						digest := sha256.Sum256(after)
						if data.Target != "file" || data.Revision != hex.EncodeToString(digest[:8]) || !reflect.DeepEqual(data.Changed, []any{prefix + "capacity"}) {
							t.Fatalf("%s: incorrect file receipt", label)
						}
						data.Revision = ""
					} else if data.Target != "store" || data.Revision != result.Snapshot.Revision || data.DryRun != slices.Contains(args, "--dry-run") || data.ChangedPaths == nil || data.Changed != (len(data.ChangedPaths) > 0) || !data.DryRun && data.Changed != changed {
						t.Fatalf("%s: inconsistent store receipt %v", label, data)
					}
				}
				if engine == "original" {
					want = append(want, result)
				} else if !reflect.DeepEqual(want[step], result) {
					t.Fatalf("%s: original %d %v %v, native %d %v %v, equal store %t", label, want[step].Exit, want[step].Error, want[step].Result, result.Exit, result.Error, result.Result, reflect.DeepEqual(want[step].Snapshot, result.Snapshot))
				}
				current = result.Snapshot
				step++
			}
			set("file preview", "", false, prefix+"capacity=5", "--target", "file", "--dry-run")
			set("invalid file", "CONFIG_INVALID", false, prefix+"capacity=9", "--target", "file", "--dry-run")
			set("alias preview", "", false, prefix+"capacity=5", "--target", "store", "--dry-run")
			set("alias commit", "", true, prefix+"capacity=5")
			if string(current.Entries[prefix+"capacity"].Value) != "5" {
				t.Fatal("alias was not stored under its original path")
			}
			set("callback refusal", "CONFIG_INVALID", false, prefix+"capacity=9", "--target", "store")
			set("selector refusal", "CONFIG_PATH_NOT_WRITABLE", false, prefix+"type=dispatch", "--target", "store")
			set("read only", "CONFIG_PATH_NOT_WRITABLE", false, prefix+"region=east", "--target", "store")
			set("auto selector refusal", "CONFIG_PATH_NOT_WRITABLE", false, prefix+"type=fallback")
			set("replacement drops inherited capacity", "CONFIG_INVALID", false, `notification.channels.archive={"type":"fallback"}`, "--json-value", "--target", "store")
			set("reverse replacement preview", "", false, `notification.channels.archive={"capacity":6,"type":"fallback"}`, "--json-value", "--target", "store", "--dry-run")
			for _, batch := range []string{
				`{"notification.channels.primary.limit":3,"notification.channels.archive":{"type":"fallback","capacity":6}}`,
				`[{"path":"notification.channels.primary.limit","value":3},{"path":"notification.channels.archive","value":{"type":"fallback","capacity":6}}]`,
			} {
				path := filepath.Join(root, engine+"-batch.json")
				if err := os.WriteFile(path, []byte(batch), 0600); err != nil {
					t.Fatal(err)
				}
				set("batch replacement preview", "", false, "--from-file", path, "--target", "store", "--dry-run")
			}
			set("replacement commit", "", true, `notification.channels.archive={"type":"fallback","capacity":6}`, "--json-value", "--target", "store")
			set("stored selector rejects former alias", "CONFIG_PATH_NOT_WRITABLE", false, "notification.channels.archive.limit=2", "--target", "store")
			set("sealed alias", "", true, prefix+"legacy=DISPATCH_VALUE", "--target", "store", "--from-env")
			if !current.Entries[prefix+"legacy"].Sealed {
				t.Fatal("expected sealed alias")
			}
			set("canonical priority", "", true, prefix+"limit=3", "--target", "store")
			set("shadowed alias", "", true, prefix+"capacity=9", "--target", "store")
			fixture = strings.Replace(fixture, "locked: []", "locked: ["+prefix+"limit]", 1)
			if os.WriteFile(file, []byte(fixture), 0600) != nil {
				t.Fatal("could not lock the canonical field")
			}
			set("locked alias", "CONFIG_PATH_NOT_WRITABLE", false, prefix+"capacity=2", "--target", "store")
			set("locked canonical", "CONFIG_PATH_NOT_WRITABLE", false, prefix+"limit=2", "--target", "store")
			set("locked replacement", "CONFIG_PATH_NOT_WRITABLE", false, `notification.channels.primary={"type":"fallback","capacity":6}`, "--json-value", "--target", "store")
			set("locked file shadow", "CONFIG_SHADOWED", false, prefix+"limit=8", "--target", "file", "--dry-run", "--fail-on-shadowed")
			set("locked override retained", "", false, prefix+"legacy=DISPATCH_VALUE", "--target", "store", "--from-env", "--dry-run")
			var read struct {
				Result struct{ Data struct{ Items []item } }
			}
			if run("read back", &read, "config", "get", "notification.channels.primary", "notification.channels.archive", "--json") != 0 {
				t.Fatal("cannot inspect persisted channels")
			}
			items := read.Result.Data.Items
			if len(items) == 0 {
				t.Fatal("missing effective channels")
			}
			for _, row := range items {
				if row.Path == "notification.channels.archive.legacy" {
					t.Fatal("former provider credential retained after replacement")
				}
			}
			if engine == "original" {
				expectedItems = items
			} else if !reflect.DeepEqual(items, expectedItems) {
				for j := range min(len(items), len(expectedItems)) {
					if !reflect.DeepEqual(items[j], expectedItems[j]) {
						t.Errorf("item %d original %+v native %+v", j, expectedItems[j], items[j])
					}
				}
				t.Fatalf("effective channels differ: original %d items, native %d", len(expectedItems), len(items))
			}
		}) {
			return
		}
	}
}
