package application

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/tsvariants"
)

func TestPostgresPluginVariantStartup(t *testing.T) {
	root, env := stageThirdPartyPlugins(t, func(owner, _ string) string {
		return `import {defineConfigVariant} from '@nocobase/app-server/config';
import {defineServerPlugin} from '@nocobase/app-server/plugins';
export default defineServerPlugin({packageName:'` + owner + `',baseDir:import.meta.dirname,
  configVariants:[defineConfigVariant({section:'records',group:'backends.*',variant:'dispatch',
    fields:{limit:{type:'number',required:true}},validate(entry,ctx){
      if (entry.limit === 99) { while (true) {} }
      if (entry.limit > 8) ctx.error('limit','capacity exceeded');
    }})]});`
	}, "dispatch")
	const binding = `{"owner":"@local/app-plugin-dispatch","bundle":"routes.js","section":"records","group":"backends.*","variant":"dispatch","by":"type","fields":["limit"],"validators":1}`
	write := func(path, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, path), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	load := func(metadata string) (config.Config, error) {
		t.Helper()
		write("dist/runtime/config-variants.json", "["+metadata+"]")
		return config.Load(config.Options{Root: root, BaseEnv: env})
	}
	mustLoad := func(metadata string) config.Config {
		t.Helper()
		cfg, err := load(metadata)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	settings := func(limit string) {
		write("config.yml", "records:\n  backends:\n    primary: {type: dispatch, limit: "+limit+"}\n")
	}
	settings("10")
	for _, tc := range []struct{ name, metadata string }{
		{"duplicate", binding + "," + binding},
		{"unknown owner", strings.Replace(binding, "app-plugin-dispatch", "other", 1)},
		{"unsafe group", strings.Replace(binding, "backends.*", "backends.constructor.*", 1)},
		{"overlap", strings.Replace(binding, `["limit"]`, `["limit","limit.child"]`, 1)},
		{"discriminator", strings.Replace(binding, `["limit"]`, `["type"]`, 1)},
		{"unbound alias", strings.Replace(binding, `"validators"`, `"aliases":{"cap":"other"},"validators"`, 1)},
	} {
		if _, err := load(tc.metadata); err == nil || !strings.Contains(err.Error(), "configuration variant") {
			t.Fatalf("%s accepted or misdiagnosed: %v", tc.name, err)
		}
	}
	cfg := mustLoad(binding)
	const reason = "records.backends.primary.limit capacity exceeded"
	if err := Provision(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), reason) {
		t.Fatalf("provision: %v", err)
	}
	if app, err := Start(t.Context(), cfg); err == nil {
		app.Close()
		t.Fatal("startup accepted a blocking error")
	} else if !strings.Contains(err.Error(), reason) {
		t.Fatal(err)
	}
	isolated := strings.Replace(binding, `"validators":1`, `"validators":1,"isolated":true`, 1)
	start := func(cfg config.Config) {
		t.Helper()
		app, err := Start(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := app.Close(); err != nil {
			t.Fatal(err)
		}
	}
	start(mustLoad(isolated))
	mismatch := mustLoad(strings.Replace(isolated, `["limit"]`, `["limit","other"]`, 1))
	if err := Provision(t.Context(), mismatch); err == nil || !strings.Contains(err.Error(), "validation did not complete") {
		t.Fatalf("changed field set: %v", err)
	}
	settings("99")
	loop := mustLoad(isolated)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	issues := tsvariants.Validate(ctx, loop, config.StoreSnapshot{}, nil)
	if ctx.Err() != context.DeadlineExceeded || len(issues) != 1 || issues[0].Isolated || issues[0].Level != "error" || !strings.Contains(issues[0].Message, "did not complete") {
		t.Fatalf("interrupted validator: %v %v", ctx.Err(), issues)
	}
	settings("2")
	start(mustLoad(binding))
}
