package tsdatabase

import (
	"context"
	"crypto/rand"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/moe"
)

func TestPostgresLiveMigrationConditions(t *testing.T) {
	dsn := os.Getenv("STOCKPG_TEST_ADMIN_DSN")
	if dsn == "" {
		t.Skip("requires isolated PostgreSQL build server")
	}
	ctx := t.Context()
	modules := requirePackager(t)
	t.Setenv(postgresCaptureDSN, dsn)
	root := t.TempDir()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(os.Symlink(modules, filepath.Join(root, "node_modules")))
	check(os.WriteFile(filepath.Join(root, "package.json"), []byte(`{"name":"@test/conditional","type":"module"}`), 0o600))
	write := func(kind, name, source string) {
		t.Helper()
		dir := filepath.Join(root, "database", kind)
		check(os.MkdirAll(dir, 0o700))
		check(os.WriteFile(filepath.Join(dir, name+".ts"), []byte(source), 0o600))
	}
	const original = "202610260001_ag_drop_directory_index"
	body, err := os.ReadFile(filepath.Join("../../../../plugins/app-plugin-agents/database/migrations", original+".ts"))
	check(err)
	write("migrations", original, string(body))
	write("migrations", "202610260002_if_present", `import { defineMigration } from '@nocobase/db';
export default defineMigration({
  name: '202610260002_if_present', transaction: false,
  async shouldRun({builder}) {
    if (await builder.hasCollection('invalidCondition')) return 'yes';
    return await builder.hasCollection('agRuns');
  },
  async up({builder}) { await builder.createCollection('checks', c => { c.increments('id'); }); },
  async down({builder}) { await builder.dropCollection('checks'); },
});`)
	write("seeds", "202610260003_checks", `import { defineSeed } from '@nocobase/db';
export default defineSeed({
  name: '202610260003_checks', transaction: false,
  async run({query}) { await query.insertInto('checks').values({id: 41}).execute(); },
});`)
	file := filepath.Join(t.TempDir(), "database.js")
	check(Package(ctx, root, file))
	t.Setenv("PATH", t.TempDir())
	t.Setenv(postgresCaptureDSN, "")
	db := pluginPostgresFixture(t, dsn)
	options, err := Load(file, db, moe.Compiler{})
	check(err)
	if len(options.Migrations) != 2 || !options.Migrations[1].NonTransactional || len(options.Seeds) != 1 || !options.Seeds[0].NonTransactional {
		t.Fatal("missing autocommit migration or seed")
	}
	runner, err := migration.New(db, options)
	check(err)
	exec := func(sql string) {
		t.Helper()
		_, err := db.ExecContext(ctx, sql)
		check(err)
	}
	if result, err := runner.Latest(ctx); err != nil || len(result.Executed) != 0 || len(result.Skipped) != 2 {
		t.Fatalf("absent collections: %+v, %v", result, err)
	}
	exec(`CREATE TABLE invalid_condition (id int PRIMARY KEY)`)
	if _, err := runner.Latest(ctx); err == nil || !strings.Contains(err.Error(), "must return a boolean") {
		t.Fatalf("invalid predicate result: %v", err)
	}
	exec(`DROP TABLE invalid_condition`)
	exec(`CREATE TABLE ag_runs (id int PRIMARY KEY, directory_key text, status text)`)
	exec(`CREATE INDEX reversed_fields ON ag_runs(status, directory_key)`)
	if result, err := runner.Latest(ctx); err != nil || len(result.Executed) != 1 || len(result.Skipped) != 1 || result.Skipped[0] != original {
		t.Fatalf("wrong index order: %+v, %v", result, err)
	}
	const create = `CREATE INDEX "custom name" ON ag_runs(directory_key, status)`
	exec(create)
	if result, err := runner.Latest(ctx); err != nil || len(result.Executed) != 1 || result.Executed[0] != original {
		t.Fatalf("matching live index: %+v, %v", result, err)
	}
	exec(create)
	if result, err := runner.Latest(ctx); err != nil || len(result.Skipped) != 2 {
		t.Fatalf("recorded migration ran again: %+v, %v", result, err)
	}
	if _, err := runner.Seed(ctx, migration.SeedOptions{}); err != nil {
		t.Fatal(err)
	}
	var kept bool
	check(db.QueryRowContext(ctx, `SELECT to_regclass('reversed_fields') IS NOT NULL AND to_regclass('"custom name"') IS NOT NULL AND EXISTS (SELECT 1 FROM checks WHERE id=41)`).Scan(&kept))
	if !kept {
		t.Fatal("unrelated or recreated index lost, or seed missing")
	}
}

func TestPostgresPluginPlans(t *testing.T) {
	dsn := os.Getenv("STOCKPG_TEST_ADMIN_DSN")
	if dsn == "" {
		t.Skip("requires isolated PostgreSQL build server")
	}
	requirePackager(t)
	ctx := t.Context()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid PostgreSQL integration settings")
	}
	t.Setenv(postgresCaptureDSN, dsn)
	plans := map[string]string{}
	for _, kind := range []string{"database", "repository", "realtime"} {
		file := filepath.Join(t.TempDir(), "database.js")
		root := filepath.Join("../../../../examples", "app-plugin-"+kind+"-example")
		if err := Package(ctx, root, file); err != nil {
			t.Fatal(err)
		}
		plans[kind] = file
	}
	t.Setenv("PATH", t.TempDir())
	t.Setenv(postgresCaptureDSN, "")
	admin := stdlib.OpenDB(*cfg)
	defer admin.Close()
	schema := "nb_plans_" + strings.ToLower(rand.Text())
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(cleanup, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	}()
	manager, err := database.NewManager(config.Database{Name: "main", Connections: map[string]map[string]any{
		"main": {"dialect": "postgres", "host": cfg.Host, "port": int(cfg.Port), "database": cfg.Database,
			"username": cfg.User, "password": cfg.Password, "schema": schema, "ssl": cfg.TLSConfig != nil},
	}}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	db, err := manager.Open(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	var tasks migration.Options
	for _, kind := range []string{"database", "repository", "realtime"} {
		opts, err := Load(plans[kind], db, moe.Compiler{})
		if err != nil {
			t.Fatal(err)
		}
		tasks.Packages = append(tasks.Packages, opts.Packages...)
		tasks.Migrations = append(tasks.Migrations, opts.Migrations...)
		tasks.Seeds = append(tasks.Seeds, opts.Seeds...)
	}
	runner, err := migration.New(db, tasks)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := runner.Latest(ctx); err != nil || len(result.Executed) != 6 {
		t.Fatalf("migrations: %+v, %v", result, err)
	}
	before := time.Now().UTC().Truncate(time.Millisecond)
	if result, err := runner.Seed(ctx, migration.SeedOptions{}); err != nil || len(result.Executed) != 5 {
		t.Fatalf("seeds: %+v, %v", result, err)
	}
	var stamp time.Time
	if err := db.QueryRowContext(ctx, `SELECT created_at FROM app_plugin_database_example_messages WHERE id=1 AND message='Welcome from @nocobase/app-plugin-database-example'`).Scan(&stamp); err != nil || stamp.Before(before) || stamp.After(time.Now().Add(time.Millisecond)) {
		t.Fatal(stamp, err)
	}
	catalog, err := collection.LoadDialect(ctx, db, "postgres", schema)
	if err != nil {
		t.Fatal(err)
	}
	projects, ok := catalog.Lookup("repositoryExampleRelationProjects")
	if !ok || projects.Relations["tags"].Through == nil || projects.Relations["tags"].Through.Name != "repositoryExampleRelationProjectTags" {
		t.Fatal("missing project-tag relation")
	}
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM repository_example_find_many_records`).Scan(&count); err != nil || count != 24 {
		t.Fatal(count, err)
	}
	if result, err := runner.Latest(ctx); err != nil || len(result.Skipped) != 6 || len(result.Executed) != 0 {
		t.Fatalf("repeated migrations: %+v, %v", result, err)
	}
	if _, err := db.Exec(`UPDATE repository_example_relation_project_tags SET role='edited' WHERE project_id='project-1' AND tag_id='tag-docs'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM __nocobase_seeds WHERE name='202609060004_repository_example_relation_mutations'`); err != nil {
		t.Fatal(err)
	}
	if result, err := runner.Seed(ctx, migration.SeedOptions{}); err != nil || len(result.Executed) != 1 {
		t.Fatalf("seed recovery: %+v, %v", result, err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM repository_example_relation_project_tags WHERE project_id='project-1' AND tag_id='tag-docs' AND role='edited'`).Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
	if result, err := runner.Rollback(ctx, false); err != nil || len(result.RolledBack) != 6 {
		t.Fatalf("rollback: %+v, %v", result, err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM __nocobase_collection_metadata`).Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
	other, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := Load(plans["database"], other, moe.Compiler{}); err == nil || !strings.Contains(err.Error(), `targets "postgres"`) {
		t.Fatalf("wrong dialect: %v", err)
	}
}
