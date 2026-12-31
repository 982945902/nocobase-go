package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"nocobase.local/server/internal/appcli"
	"nocobase.local/server/internal/application"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/serverplugins"
	"nocobase.local/server/internal/tsdatabase"
)

func TestPostgresNamedTaskParity(t *testing.T) {
	reference, dsn := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("STOCKPG_TEST_ADMIN_DSN")
	if reference == "" || dsn == "" {
		t.Skip("requires the built original and a private PostgreSQL socket")
	}
	adminCfg, err := pgx.ParseConfig(dsn)
	if err != nil || !filepath.IsAbs(adminCfg.Host) {
		t.Fatal("private socket required")
	}
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	admin := stdlib.OpenDB(*adminCfg)
	defer admin.Close()
	type object = map[string]any
	databases := map[string]*sql.DB{}
	connections := map[string]object{}
	for _, key := range []string{"main", "original", "native"} {
		name := "nb_named_" + strings.ToLower(rand.Text())
		_, err := admin.ExecContext(ctx, "CREATE DATABASE "+name+" TEMPLATE template0")
		check(err)
		defer func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := admin.ExecContext(cleanup, "DROP DATABASE "+name)
			if err != nil {
				t.Error("could not remove private database")
			}
		}()
		cfg := adminCfg.Copy()
		cfg.Database = name
		db := stdlib.OpenDB(*cfg)
		defer db.Close()
		databases[key] = db
		connections[key] = object{"dialect": "postgres", "host": adminCfg.Host, "port": adminCfg.Port, "database": name, "username": adminCfg.User, "ssl": false, "schema": "public"}
	}
	root := t.TempDir()
	upstream := filepath.Join(root, "original")
	code := filepath.Join(root, "dist")
	check(os.MkdirAll(filepath.Join(code, "runtime"), 0700))
	check(os.MkdirAll(upstream, 0700))
	for _, dir := range []string{"server", "cli"} {
		check(os.CopyFS(filepath.Join(upstream, dir), os.DirFS(filepath.Join(reference, dir))))
	}
	for _, path := range []string{"node_modules", "package.json", "client", "runtime", "variables.json"} {
		check(os.Symlink(filepath.Join(reference, path), filepath.Join(upstream, path)))
	}
	for _, path := range []string{"package.json", "variables.json"} {
		check(os.Symlink(filepath.Join(reference, path), filepath.Join(code, path)))
	}
	check(os.WriteFile(filepath.Join(code, "foundation-plugins.json"), []byte(`{"packageManager":"pnpm","plugins":[]}`), 0600))
	check(os.Symlink(filepath.Join(reference, "node_modules"), filepath.Join(root, "node_modules")))
	check(os.MkdirAll(filepath.Join(upstream, "database"), 0700))
	if _, err := os.Stat(filepath.Join(reference, "database", "main")); err == nil {
		check(os.Symlink(filepath.Join(reference, "database", "main"), filepath.Join(upstream, "database", "main")))
	}
	write := func(folder, filename, text string) {
		t.Helper()
		check(os.MkdirAll(folder, 0700))
		check(os.WriteFile(filepath.Join(folder, filename), []byte(text), 0600))
	}
	const first = "202612010001_shipments"
	const second = "202612010002_labels"
	const seed = "202612010003_label"
	dir := filepath.Join(upstream, "database", "reports", "migrations")
	write(dir, first+".mjs", `import {defineMigration} from '@nocobase/db'; export default defineMigration({name:'`+first+`',async up({builder}){await builder.createCollection('shipments',c=>{c.increments('id')})},async down({builder}){await builder.dropCollection('shipments')}})`)
	write(dir, second+".js", `import {defineMigration} from '@nocobase/db'; export default defineMigration({name:'`+second+`',async shouldRun({builder}){return await builder.hasCollection('shipments')},async up({builder}){await builder.createCollection('labels',c=>{c.increments('id')})},async down({builder}){await builder.dropCollection('labels')}})`)
	seedDir := filepath.Join(root, "configured-seeds")
	write(seedDir, seed+".mjs", `import {defineSeed} from '@nocobase/db'; export default defineSeed({name:'`+seed+`',async run({query}){await query.insertInto('labels').values({id:41}).execute()}})`)
	write(seedDir, "excluded.js", `throw Error('unexpected extension')`)
	configPath := filepath.Join(root, "fixture.json")
	setup := func(which string, migrate, seed bool) {
		secondary := connections[which]
		secondary["migrations"] = object{"autoRun": migrate}
		secondary["seeds"] = object{"autoRun": seed, "sources": []object{{"packageName": "local-reports", "directory": seedDir, "extensions": []string{".mjs"}}}}
		raw, err := json.Marshal(object{"database": object{"default": "main", "connections": object{"main": connections["main"], "reports": secondary}}, "config": object{"store": object{"type": "none"}}})
		check(err)
		check(os.WriteFile(configPath, raw, 0600))
	}
	setup("original", false, false)
	t.Setenv("NOCOBASE_TS_DATABASE_POSTGRES_DSN", dsn)
	command := func(args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, "node", args...)
		cmd.Dir = upstream
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + root, "TMPDIR=" + root, "APP_CONFIG_FILE=" + configPath, "APP_STORAGE_DIR=" + filepath.Join(root, "original-storage"), "NOCOBASE_DEV_ISOLATED=true", "CI=true"}
		return cmd
	}
	if _, err := tsdatabase.Capture(ctx, command("--input-type=module", "-e", inspection+"\n"+managementMetadata, code)); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			for _, line := range strings.Split(string(exit.Stderr), "\n") {
				if strings.HasPrefix(line, "    at ") || strings.HasPrefix(line, "Error:") {
					t.Log(line)
				}
			}
		}
		t.Fatal(err)
	}
	check(serverplugins.PackageNamedTasks(ctx, upstream, code))
	result, err := command("cli/index.js", "db", "apply", "--connection", "reports", "--json").Output()
	if err != nil {
		var failure struct {
			Error struct{ Code, Message string }
		}
		_ = json.Unmarshal(result, &failure)
		t.Fatalf("original apply %v %s %s", err, failure.Error.Code, failure.Error.Message)
	}
	count := func(which, query string) int {
		t.Helper()
		var n int
		check(databases[which].QueryRowContext(ctx, query).Scan(&n))
		return n
	}
	const empty = `SELECT count(*) FROM pg_tables WHERE schemaname='public'`
	if count("main", empty) != 0 || count("original", `SELECT count(*) FROM labels WHERE id=41`) != 1 {
		t.Fatal("upstream selected the wrong task target")
	}
	t.Setenv("APP_CONFIG_FILE", configPath)
	t.Setenv("NODE_ENV", "test")
	t.Setenv("NOCOBASE_TS_DATABASE_POSTGRES_DSN", "")
	t.Setenv("PATH", t.TempDir())
	check(os.RemoveAll(upstream))
	check(os.RemoveAll(seedDir))
	setup("native", false, false)
	run := func(want int, args ...string) {
		t.Helper()
		var stdout bytes.Buffer
		code, err := appcli.Run(ctx, root, append(append([]string{"db"}, args...), "--connection", "reports", "--json"), &stdout, io.Discard)
		var envelope struct {
			OK    bool
			Error struct{ Message string }
		}
		check(err)
		check(json.Unmarshal(stdout.Bytes(), &envelope))
		if code != want || envelope.OK != (want == 0) {
			t.Fatalf("command %v exit %d: %s", args, code, envelope.Error.Message)
		}
	}
	run(0, "apply", "--dry-run")
	if count("native", empty) != 0 {
		t.Fatal("dry run persisted tables")
	}
	run(0, "apply")
	run(0, "apply")
	history := func(which string) string {
		t.Helper()
		var summary string
		check(databases[which].QueryRowContext(ctx, `SELECT string_agg(package_name||':'||name||':'||checksum,',' ORDER BY name) FROM (SELECT package_name,name,checksum FROM __nocobase_migrations UNION ALL SELECT package_name,name,checksum FROM __nocobase_seeds) AS tasks`).Scan(&summary))
		return summary
	}
	expected := history("original")
	if history("native") != expected || !strings.Contains(expected, "local-reports:"+seed) || count("native", `SELECT count(*) FROM labels WHERE id=41`) != 1 || count("main", empty) != 0 {
		t.Fatal("named task history or data differed from original")
	}
	_, err = databases["native"].ExecContext(ctx, `UPDATE __nocobase_migrations SET checksum='changed'; UPDATE __nocobase_seeds SET checksum='changed'`)
	check(err)
	run(2, "repair")
	run(0, "repair", "--dry-run")
	if history("native") == expected {
		t.Fatal("unapproved repair changed history")
	}
	run(0, "repair", "--force")
	if history("native") != expected {
		t.Fatal("repair failed")
	}
	run(0, "redo", "--dry-run")
	run(0, "redo", "--force")
	if history("native") != expected {
		t.Fatal("redo changed task identity")
	}
	run(0, "reset", "--force")
	if count("native", `SELECT count(*) FROM labels WHERE id=41`) != 1 {
		t.Fatal("reset did not reapply seed")
	}
	run(0, "rollback", "--force")
	if count("native", `SELECT count(*) FROM pg_tables WHERE schemaname='public' AND tablename IN ('labels','shipments')`) != 0 {
		t.Fatal("rollback left managed objects")
	}
	connections["main"]["schemaManagement"] = "external"
	provision := func(migrate, seed bool) {
		t.Helper()
		setup("native", migrate, seed)
		cfg, err := config.Load(config.Options{Root: root})
		check(err)
		check(application.Provision(ctx, cfg))
	}
	_, err = databases["native"].ExecContext(ctx, `DELETE FROM __nocobase_seeds`)
	check(err)
	provision(false, false)
	if count("native", `SELECT count(*) FROM __nocobase_migrations`) != 0 {
		t.Fatal("disabled secondary migrated")
	}
	provision(true, false)
	if count("native", `SELECT count(*) FROM labels`) != 0 {
		t.Fatal("migration-only startup seeded")
	}
	provision(false, true)
	if count("native", `SELECT count(*) FROM labels WHERE id=41`) != 1 || count("main", empty) != 0 {
		t.Fatal("secondary startup policy crossed a connection boundary")
	}
}
