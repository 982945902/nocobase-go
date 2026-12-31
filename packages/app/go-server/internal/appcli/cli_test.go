package appcli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/serverplugins"
)

func TestHelpAndInvalidUsageDoNotLoadApplication(t *testing.T) {
	t.Setenv("APP_CONFIG_FILE", filepath.Join(t.TempDir(), "missing-config.json"))
	for _, args := range [][]string{{"db", "--help"}, {"db", "apply", "--help"}, {"db", "help", "rollback"}} {
		var stdout bytes.Buffer
		code, err := Run(t.Context(), t.TempDir(), args, &stdout, io.Discard)
		if err != nil || code != 0 || !bytes.Contains(stdout.Bytes(), []byte("Usage:")) {
			t.Fatalf("help %v failed with code %d", args, code)
		}
	}
	var stdout bytes.Buffer
	code, err := Run(t.Context(), t.TempDir(), []string{"db", "apply", "--json", "--all", "--connection", "main"}, &stdout, io.Discard)
	var output envelope
	if err != nil || code != 2 || json.Unmarshal(stdout.Bytes(), &output) != nil || output.Error == nil || output.Error.Code != "INVALID_USAGE" {
		t.Fatalf("invalid flags returned code %d without INVALID_USAGE", code)
	}
}

func TestDeploymentRejectsSampleBeforeConfiguration(t *testing.T) {
	root := t.TempDir()
	t.Setenv("APP_CONFIG_FILE", filepath.Join(root, "missing.json"))
	if err := os.Mkdir(filepath.Join(root, "dist"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "dist", "package.json"), []byte(`{"nocobase":{"buildTarget":{"platform":"linux"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code, err := Run(t.Context(), root, []string{"db", "sample", "--json"}, &out, io.Discard)
	var reply envelope
	if code != 1 || err != nil || json.Unmarshal(out.Bytes(), &reply) != nil || reply.Error == nil || reply.Error.Code != "DEVELOPMENT_ONLY" || reply.Error.Details != nil {
		t.Fatalf("wrong deployment guard: %d %v %s", code, err, &out)
	}
}

func TestPostgresDatabaseCommands(t *testing.T) {
	host, username := os.Getenv("APPCLI_TEST_PG_SOCKET"), os.Getenv("APPCLI_TEST_PG_USER")
	if host == "" || username == "" {
		t.Skip("set APPCLI_TEST_PG_SOCKET and APPCLI_TEST_PG_USER to a local PostgreSQL instance")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	root := t.TempDir()
	maintenance, err := database.NewManager(config.Database{Dialect: "postgres", Host: host, Database: "postgres", Username: username}, root)
	if err != nil {
		t.Fatal("configure PostgreSQL maintenance connection")
	}
	defer maintenance.Close()
	admin, err := maintenance.Open(ctx, "")
	if err != nil {
		t.Fatal("connect to local PostgreSQL maintenance database")
	}
	name := fmt.Sprintf("nb_appcli_%d_%d", os.Getpid(), time.Now().UnixNano())
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name+" TEMPLATE template0"); err != nil {
		t.Fatal("create throwaway PostgreSQL database")
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(cleanup, "DROP DATABASE "+name); err != nil {
			t.Error("drop throwaway PostgreSQL database")
		}
	}()
	configPath := filepath.Join(root, "app.config.json")
	if err := os.WriteFile(configPath, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	codeDir := filepath.Join(root, "dist")
	if err := os.Mkdir(codeDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(codeDir, "runtime"), 0700); err != nil {
		t.Fatal(err)
	}
	for dest, source := range map[string]string{

		"agents-access.ts": "../../../../plugins/app-plugin-agents/shared/access.ts",
	} {
		data, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(codeDir, "runtime", dest), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(codeDir, "client"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codeDir, "client", "index.html"), []byte("<html><head></head><body></body></html>"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codeDir, "foundation-plugins.json"), []byte(`{"packageManager":"pnpm","plugins":[{"packageName":"@nocobase/app-plugin-table-views","server":true}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codeDir, "openapi.json"), []byte(`{"paths":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := serverplugins.Package(ctx, "../../../../..", codeDir); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{
		"APP_CONFIG_FILE": configPath, "DB_HOST": host, "DB_DIALECT": "postgres", "DB_DATABASE": name,
		"DB_USERNAME": username, "DB_PASSWORD": "", "DB_PORT": "5432", "DB_SSL": "false", "NODE_ENV": "test",
		"INITIAL_ADMIN_PASSWORD": name, "AUTH_SECRET": name + name,
	} {
		t.Setenv(key, value)
	}
	cfg, err := config.Load(config.Options{Root: root})
	if err != nil || !cfg.HasPlugin("table-views") {
		t.Fatal("load application configuration and table views plugin")
	}
	manager, err := database.NewManager(cfg.Database, cfg.Paths.Storage)
	if err != nil {
		t.Fatal("configure throwaway database connection")
	}
	defer manager.Close()
	db, err := manager.Open(ctx, "")
	if err != nil {
		t.Fatal("connect to throwaway PostgreSQL database")
	}
	count := func(query string) int {
		t.Helper()
		var n int
		if err := db.QueryRowContext(ctx, query).Scan(&n); err != nil {
			t.Fatal("inspect throwaway PostgreSQL database")
		}
		return n
	}
	exec := func(query string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatal("prepare throwaway PostgreSQL case")
		}
	}
	run := func(code int, args ...string) envelope {
		t.Helper()
		var stdout bytes.Buffer
		args = append(append([]string{"db"}, args...), "--json")
		got, err := Run(ctx, root, args, &stdout, io.Discard)
		var output envelope
		if json.Unmarshal(stdout.Bytes(), &output) != nil || err != nil || got != code {
			var reason string
			if output.Error != nil {
				reason = output.Error.Code + ": " + strings.ReplaceAll(output.Error.Message, name, "<fixture>")
			}
			t.Fatalf("%v returned exit %d with error code %q, expected exit %d", args, got, reason, code)
		}
		return output
	}

	preview := run(0, "apply", "--dry-run")
	if preview.Result == nil || preview.Result.Plan == nil || len(*preview.Result.Plan) != 2 ||
		len((*preview.Result.Plan)[0].Tasks) == 0 || len((*preview.Result.Plan)[1].Tasks) == 0 {
		t.Fatal("apply preview did not list pending migrations and seeds")
	}
	if count(`SELECT count(*) FROM pg_tables WHERE schemaname = current_schema()`) != 0 {
		t.Fatal("apply dry run created database tables")
	}
	if result := run(0, "apply", "--no-collections"); len(result.Result.Collections) != 0 {
		t.Fatal("disabled cache refresh wrote an artifact")
	}
	migrationCount := count(`SELECT count(*) FROM __nocobase_migrations`)
	seedCount := count(`SELECT count(*) FROM __nocobase_seeds`)
	if migrationCount == 0 || seedCount == 0 || count(`SELECT count(*) FROM pg_tables WHERE schemaname = current_schema() AND tablename = 'table_views'`) != 1 {
		t.Fatal("apply did not install the stock baseline, table views plugin, and seeds")
	}
	sample := run(0, "sample")
	if sample.Result.SampleData == nil || sample.Result.SampleData.Executed == nil || sample.Result.SampleData.Failed == nil {
		t.Fatal("sample command omitted service results")
	}
	if run(0, "apply").Status != "success-noop" || run(0, "seed").Status != "success-noop" || sample.Status != "success-noop" {
		t.Fatal("reapplying the installed application repeated work")
	}
	rollback := run(0, "rollback", "--dry-run")
	if rollback.Result == nil || rollback.Result.Plan == nil || len((*rollback.Result.Plan)[0].Tasks) != 3 {
		t.Fatal("rollback preview did not list the native plugin batch")
	}
	refused := run(2, "rollback")
	if refused.Error == nil || refused.Error.Code != "FORCE_REQUIRED" || count(`SELECT count(*) FROM __nocobase_migrations`) != migrationCount {
		t.Fatal("rollback without force changed migration history or failed to report confirmation")
	}
	applied := run(0, "rollback", "--force")
	if len(applied.Result.Collections) != 1 || applied.Result.Collections[0].Status != "completed" {
		t.Fatalf("rollback did not refresh the collection cache: %+v", applied.Result.Collections)
	}
	if count(`SELECT count(*) FROM pg_tables WHERE schemaname = current_schema() AND tablename = 'table_views'`) != 0 ||
		count(`SELECT count(*) FROM __nocobase_migrations`) != migrationCount-3 ||
		count(`SELECT count(*) FROM __nocobase_seeds`) != seedCount {
		t.Fatal("rollback did not undo exactly the latest native migration batch")
	}
	manifestPath := filepath.Join(codeDir, "package.json")
	if err := os.WriteFile(manifestPath, []byte(`{"nocobase":{"buildTarget":{"platform":"linux"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if applied := run(0, "apply", "--collections"); len(applied.Result.Collections) != 0 {
		t.Fatal("deployment tried to refresh development artifacts")
	}
	if err := os.Remove(manifestPath); err != nil {
		t.Fatal(err)
	}
	if count(`SELECT count(*) FROM __nocobase_migrations`) != migrationCount {
		t.Fatal("apply did not restore the rolled-back migrations")
	}

	redo := run(0, "redo", "--dry-run")
	if redo.Result == nil || redo.Result.Plan == nil || len(*redo.Result.Plan) != 3 ||
		len((*redo.Result.Plan)[0].Tasks) != 3 || len((*redo.Result.Plan)[1].Tasks) != 3 {
		t.Fatal("redo plan did not include both rollback and reapplication")
	}
	run(2, "redo")
	run(0, "redo", "--force")
	if count(`SELECT count(*) FROM __nocobase_migrations`) != migrationCount {
		t.Fatal("redo did not restore the rolled-back migrations")
	}

	const editedSeed = `name = '202611210010_ag_gpt_62_model_prices'`
	exec(`UPDATE __nocobase_seeds SET checksum = 'changed-fixture' WHERE ` + editedSeed)
	repair := run(0, "repair", "--dry-run")
	if repair.Result == nil || repair.Result.Plan == nil || len((*repair.Result.Plan)[1].Tasks) != 1 {
		t.Fatal("repair preview did not identify the modified seed checksum")
	}
	run(2, "repair")
	if count(`SELECT count(*) FROM __nocobase_seeds WHERE checksum = 'changed-fixture'`) != 1 {
		t.Fatal("repair without force changed a seed checksum")
	}
	run(0, "repair", "--force")
	if count(`SELECT count(*) FROM __nocobase_seeds WHERE checksum = 'changed-fixture'`) != 0 {
		t.Fatal("forced repair did not update the modified checksum")
	}
	exec(`DELETE FROM __nocobase_seeds WHERE ` + editedSeed)
	if run(0, "seed").Status != "success" || count(`SELECT count(*) FROM __nocobase_seeds`) != seedCount {
		t.Fatal("seed did not execute outstanding seed source")
	}

	exec(`INSERT INTO __nocobase_seed_lock(id, locked_by, locked_at, heartbeat_at) VALUES (1, 'fixture', now(), now())`)
	if run(0, "unlock").Status != "success-noop" || count(`SELECT count(*) FROM __nocobase_seed_lock`) != 1 {
		t.Fatal("unlock released an active lock without force")
	}
	if run(0, "unlock", "--force").Status != "success" || count(`SELECT count(*) FROM __nocobase_seed_lock`) != 0 {
		t.Fatal("forced unlock did not release the active fixture lock")
	}

	exec(`CREATE SCHEMA external_fixture`)
	exec(`CREATE TABLE external_fixture.keep (id int)`)
	exec(`INSERT INTO external_fixture.keep VALUES (1)`)
	exec(`CREATE TABLE reset_fixture (id serial PRIMARY KEY)`)
	exec(`INSERT INTO reset_fixture DEFAULT VALUES`)
	exec(`CREATE VIEW external_fixture.dependency AS SELECT id FROM public.reset_fixture`)
	run(1, "reset", "--force")
	if count(`SELECT count(*) FROM reset_fixture`) != 1 || count(`SELECT count(*) FROM external_fixture.dependency`) != 1 {
		t.Fatal("refused reset changed managed or dependent data")
	}
	exec(`DROP VIEW external_fixture.dependency`)
	exec(`CREATE FUNCTION external_fixture.dependent_type() RETURNS public.reset_fixture LANGUAGE sql RETURN NULL::public.reset_fixture`)
	blocked := run(1, "reset", "--force")
	if blocked.Error == nil || !strings.HasPrefix(blocked.Error.Message, "drop PostgreSQL reset tables:") {
		t.Fatalf("expected a PostgreSQL table dependency error, got %+v", blocked.Error)
	}
	if rows, migrations := count(`SELECT count(*) FROM reset_fixture`), count(`SELECT count(*) FROM __nocobase_migrations`); rows != 1 || migrations != migrationCount {
		t.Fatalf("RESTRICT rollback left %d rows and %d of %d migrations", rows, migrations, migrationCount)
	}
	exec(`DROP FUNCTION external_fixture.dependent_type()`)
	if err := os.WriteFile(configPath, []byte(`{"database":{"connections":{"main":{"schema":["missing_fixture","public"]}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	run(1, "reset", "--force")
	if count(`SELECT count(*) FROM reset_fixture`) != 1 {
		t.Fatal("reset targeted a fallback schema")
	}
	if err := os.WriteFile(configPath, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	reset := run(0, "reset", "--dry-run")
	if reset.Result == nil || reset.Result.Plan == nil || (*reset.Result.Plan)[0].Action != "reset" ||
		len((*reset.Result.Plan)[1].Tasks) != seedCount {
		t.Fatal("reset preview did not list fresh migrations and seeds")
	}
	run(2, "reset")
	if count(`SELECT count(*) FROM reset_fixture`) != 1 {
		t.Fatal("reset preview or refusal changed data")
	}
	run(0, "reset", "--force")
	if count(`SELECT count(*) FROM pg_tables WHERE schemaname = current_schema() AND tablename = 'reset_fixture'`) != 0 ||
		count(`SELECT count(*) FROM external_fixture.keep`) != 1 ||
		count(`SELECT count(*) FROM __nocobase_migrations`) != migrationCount || count(`SELECT count(*) FROM __nocobase_seeds`) != seedCount {
		t.Fatal("reset did not rebuild the managed schema in isolation")
	}
}
