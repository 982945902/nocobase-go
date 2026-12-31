package tsdatabase

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/moe"
)

func TestPackageRepositoryDatabase(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join("..", "..", "..", "..", "examples", "app-plugin-repository-example")
	requirePackager(t)
	plan := filepath.Join(t.TempDir(), "database.js")
	if err := Package(ctx, root, plan); err != nil {
		t.Fatal(err)
	}
	dsn := "file:" + filepath.Join(t.TempDir(), "plugin.db") + "?_pragma=foreign_keys(1)"
	open := func() (*sql.DB, *migration.Runner) {
		db, err := sql.Open("sqlite", dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		options, err := Load(plan, db, moe.Compiler{})
		if err != nil {
			t.Fatal(err)
		}
		runner, err := migration.New(db, options)
		if err != nil {
			t.Fatal(err)
		}
		return db, runner
	}
	db, runner := open()
	migrated, err := runner.Latest(ctx)
	if err != nil || len(migrated.Executed) != 4 {
		t.Fatalf("migrate: %+v, %v", migrated, err)
	}
	seeded, err := runner.Seed(ctx, migration.SeedOptions{})
	if err != nil || len(seeded.Executed) != 4 {
		t.Fatalf("seed: %+v, %v", seeded, err)
	}
	catalog, err := collection.Load(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	projects, found := catalog.Lookup("repositoryExampleRelationProjects")
	if !found || projects.Relations["tags"].Through == nil || projects.Relations["tags"].Through.Name != "repositoryExampleRelationProjectTags" {
		t.Fatalf("missing upstream collection relation: %+v", projects)
	}
	if want, got := 13, len(catalog.Names()); got != want {
		t.Fatalf("managed collections: got %d, want %d", got, want)
	}
	var records int
	if err := db.QueryRow(`SELECT count(*) FROM repository_example_find_many_records`).Scan(&records); err != nil || records != 24 {
		t.Fatalf("find-many seed: count %d, %v", records, err)
	}
	const packageName = "@nocobase/app-plugin-repository-example"
	for _, tasks := range []struct {
		dir     string
		history func(context.Context) ([]migration.HistoryRecord, error)
	}{{"migrations", runner.History}, {"seeds", runner.SeedHistory}} {
		rows, err := tasks.history(ctx)
		if err != nil || len(rows) != 4 {
			t.Fatalf("%s ledger: %+v, %v", tasks.dir, rows, err)
		}
		for _, row := range rows {
			source, err := os.ReadFile(filepath.Join(root, "database", tasks.dir, row.Name+".ts"))
			if err != nil {
				t.Fatal(err)
			}
			if row.PackageName != packageName || row.Checksum != fmt.Sprintf("%x", sha256.Sum256(source)) {
				t.Fatalf("incorrect upstream ledger identity: %+v", row)
			}
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, runner = open()
	migrated, err = runner.Latest(ctx)
	if err != nil || len(migrated.Executed) != 0 || len(migrated.Skipped) != 4 || len(migrated.Warnings) != 0 {
		t.Fatalf("repeat migration: %+v, %v", migrated, err)
	}
	seeded, err = runner.Seed(ctx, migration.SeedOptions{})
	if err != nil || len(seeded.Executed) != 0 || len(seeded.Skipped) != 4 || len(seeded.Warnings) != 0 {
		t.Fatalf("repeat seed: %+v, %v", seeded, err)
	}
	if _, err := db.Exec(`UPDATE repository_example_relation_project_tags SET role = 'edited' WHERE project_id = 'project-1' AND tag_id = 'tag-docs'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM __nocobase_seeds WHERE package_name = ? AND name = ?`, packageName, "202609060004_repository_example_relation_mutations"); err != nil {
		t.Fatal(err)
	}
	seeded, err = runner.Seed(ctx, migration.SeedOptions{})
	if err != nil || len(seeded.Executed) != 1 {
		t.Fatalf("rerun interrupted seed: %+v, %v", seeded, err)
	}
	var role string
	if err := db.QueryRow(`SELECT role FROM repository_example_relation_project_tags WHERE project_id = 'project-1' AND tag_id = 'tag-docs'`).Scan(&role); err != nil || role != "edited" {
		t.Fatalf("existing composite identity: role %q, %v", role, err)
	}
	rolledBack, err := runner.Rollback(ctx, false)
	if err != nil || len(rolledBack.RolledBack) != 4 {
		t.Fatalf("rollback: %+v, %v", rolledBack, err)
	}
	catalog, err = collection.Load(ctx, db)
	if err != nil || len(catalog.Names()) != 0 {
		t.Fatalf("remaining collection metadata: %+v, %v", catalog, err)
	}
}

func TestPackageDatabaseExample(t *testing.T) {
	requirePackager(t)
	ctx := context.Background()
	root := filepath.Join("..", "..", "..", "..", "examples", "app-plugin-database-example")
	output := filepath.Join(t.TempDir(), "database.js")
	if err := Package(ctx, root, output, "migrations", "seeds"); err != nil {
		t.Fatal(err)
	}
	dsn := "file:" + filepath.Join(t.TempDir(), "plugin.db")
	open := func() (*sql.DB, *migration.Runner) {
		t.Helper()
		db, err := sql.Open("sqlite", dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		options, err := Load(output, db, moe.Compiler{})
		if err != nil {
			t.Fatal(err)
		}
		runner, err := migration.New(db, options)
		if err != nil {
			t.Fatal(err)
		}
		return db, runner
	}
	db, runner := open()
	if result, err := runner.Latest(ctx); err != nil || len(result.Executed) != 1 {
		t.Fatalf("migrate: %+v, %v", result, err)
	}
	if _, err := db.Exec(`CREATE TRIGGER reject_welcome BEFORE INSERT ON app_plugin_database_example_messages BEGIN SELECT RAISE(ABORT, 'reject welcome'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Seed(ctx, migration.SeedOptions{}); err == nil || !strings.Contains(err.Error(), "reject welcome") {
		t.Fatalf("blocked seed: %v", err)
	}
	if history, err := runner.SeedHistory(ctx); err != nil || len(history) != 0 {
		t.Fatalf("blocked seed history: %+v, %v", history, err)
	}
	if _, err := db.Exec(`DROP TRIGGER reject_welcome`); err != nil {
		t.Fatal(err)
	}
	before := time.Now().Truncate(time.Millisecond)
	if result, err := runner.Seed(ctx, migration.SeedOptions{}); err != nil || len(result.Executed) != 1 {
		t.Fatalf("seed: %+v, %v", result, err)
	}
	var id int
	var message, createdAt string
	if err := db.QueryRow(`SELECT id, message, created_at FROM app_plugin_database_example_messages`).Scan(&id, &message, &createdAt); err != nil {
		t.Fatal(err)
	}
	if id != 1 || message != "Welcome from @nocobase/app-plugin-database-example" {
		t.Fatalf("unexpected welcome row: id=%d, message=%q", id, message)
	}
	created, err := time.ParseInLocation("2006-01-02T15:04:05.000", createdAt, time.Local)
	if err != nil || created.Before(before) || created.After(time.Now()) {
		t.Fatalf("expected seed execution datetime, got %q, %v", createdAt, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, runner = open()
	if result, err := runner.Latest(ctx); err != nil || len(result.Executed) != 0 || len(result.Skipped) != 1 {
		t.Fatalf("migrate after reopening: %+v, %v", result, err)
	}
	if result, err := runner.Seed(ctx, migration.SeedOptions{}); err != nil || len(result.Executed) != 0 || len(result.Skipped) != 1 {
		t.Fatalf("seed after reopening: %+v, %v", result, err)
	}
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM app_plugin_database_example_messages`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("expected one welcome row after restart, got %d, %v", count, err)
	}
	for _, kind := range []string{"migrations", "seeds"} {
		if err := Package(ctx, root, output, kind); err != nil {
			t.Fatal(err)
		}
		options, err := Load(output, db, moe.Compiler{})
		if err != nil {
			t.Fatal(err)
		}
		if kind == "migrations" && (len(options.Migrations) != 1 || len(options.Seeds) != 0) ||
			kind == "seeds" && (len(options.Migrations) != 0 || len(options.Seeds) != 1) {
			t.Fatalf("unexpected tasks for declared directory %q", kind)
		}
	}
}

func TestPackageRejectsDataDependentSeed(t *testing.T) {
	modules := requirePackager(t)
	root := t.TempDir()
	dir := filepath.Join(root, "database", "seeds")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(modules, filepath.Join(root, "node_modules")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "package.json"), []byte(`{"name":"unsupported-plugin","type":"module"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	const seed = `import { defineSeed } from '@nocobase/db';
export default defineSeed({
  name: '202609060001_data_dependent',
  async run({ query }) {
    const existing = await query.selectFrom('records').select('id').where('id', '=', 'one').executeTakeFirst();
    await query.insertInto('records').values({ id: existing ? existing.id : 'one' }).execute();
  },
});`
	if err := os.WriteFile(filepath.Join(dir, "202609060001_data_dependent.ts"), []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(root, "database.js")
	err := Package(context.Background(), root, output, "migrations")
	if err == nil || !strings.Contains(err.Error(), "ENOENT") {
		t.Fatalf("missing declared migrations directory: %v", err)
	}
	err = Package(context.Background(), root, output, "seeds")
	if err == nil || !strings.Contains(err.Error(), "expected a literal one-shot insert or inserts guarded by a negated executeTakeFirst()") {
		t.Fatalf("packaging unsupported seed: %v", err)
	}
	if _, err := os.Stat(output); !os.IsNotExist(err) {
		t.Fatalf("unsupported seed installed an artifact: %v", err)
	}
}

func requirePackager(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("packaging requires Node.js")
	}
	modules, err := filepath.Abs(filepath.Join("..", "..", "..", "..", "..", "node_modules"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(modules, "tsx")); os.IsNotExist(err) {
		t.Skip("packaging requires installed TypeScript workspace dependencies")
	} else if err != nil {
		t.Fatal(err)
	}
	return modules
}
