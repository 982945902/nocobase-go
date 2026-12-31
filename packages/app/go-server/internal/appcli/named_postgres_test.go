package appcli

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/backup"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
)

func TestBuiltPostgresNamedDatabaseCommands(t *testing.T) {
	host, username := os.Getenv("APPCLI_TEST_PG_SOCKET"), os.Getenv("APPCLI_TEST_PG_USER")
	if host == "" || username == "" {
		t.Skip("set APPCLI_TEST_PG_SOCKET and APPCLI_TEST_PG_USER to a local PostgreSQL instance")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	root := t.TempDir()
	maintenance, err := database.NewManager(config.Database{Dialect: "postgres", Host: host, Database: "postgres", Username: username}, root)
	if err != nil {
		t.Fatal(err)
	}
	defer maintenance.Close()
	admin, err := maintenance.Open(ctx, "")
	if err != nil {
		t.Fatal("connect to PostgreSQL maintenance database")
	}
	const primary, secondary, external = "z-primary", "a-secondary", "main"
	suffix := fmt.Sprintf("%d_%d", os.Getpid(), time.Now().UnixNano())
	primaryDB, secondaryDB := "nb_appcli_main_"+suffix, "nb_appcli_peer_"+suffix
	for _, name := range []string{primaryDB, secondaryDB} {
		if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name+" TEMPLATE template0"); err != nil {
			t.Fatal("create disposable PostgreSQL database")
		}
		defer func() {
			cleanup, finish := context.WithTimeout(context.Background(), 5*time.Second)
			defer finish()
			if _, err := admin.ExecContext(cleanup, "DROP DATABASE "+name); err != nil {
				t.Error("drop disposable PostgreSQL database")
			}
		}()
	}
	code := filepath.Join(root, "dist")
	if err := os.Mkdir(code, 0700); err != nil {
		t.Fatal(err)
	}
	for filename, content := range map[string]string{
		"package.json":            `{"nocobase":{"buildTarget":{"platform":"linux"}}}`,
		"foundation-plugins.json": `{"packageManager":"pnpm","plugins":[{"packageName":"@nocobase/app-plugin-table-views","server":true}]}`,
	} {
		if err := os.WriteFile(filepath.Join(code, filename), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	configPath := filepath.Join(root, "app.config.json")
	t.Setenv("APP_CONFIG_FILE", configPath)
	t.Setenv("NODE_ENV", "test")
	t.Setenv("INITIAL_ADMIN_PASSWORD", "test-only-"+suffix)
	definition := func(db, schema, management string) map[string]any {
		return map[string]any{"dialect": "postgres", "host": host, "username": username, "database": db, "schema": schema, "schemaManagement": management}
	}
	connections := map[string]map[string]any{
		primary: definition(primaryDB, "public", "managed"), secondary: definition(secondaryDB, "public", "managed"),
		external: definition(secondaryDB, "outside", "external"),
	}
	writeConfig := func() {
		t.Helper()
		data, err := json.Marshal(map[string]any{"database": map[string]any{"default": primary, "connections": connections}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(configPath, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeConfig()
	manager, err := database.NewManager(config.Database{Name: primary, Connections: connections}, root)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	main, err := manager.Open(ctx, primary)
	if err != nil {
		t.Fatal("connect to disposable primary database")
	}
	peer, err := manager.Open(ctx, secondary)
	if err != nil {
		t.Fatal("connect to disposable secondary database")
	}
	exec := func(db *sql.DB, query string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatalf("execute fixture SQL: %v", err)
		}
	}
	count := func(db *sql.DB, query string) int {
		t.Helper()
		var n int
		if err := db.QueryRowContext(ctx, query).Scan(&n); err != nil {
			t.Fatalf("inspect fixture SQL: %v", err)
		}
		return n
	}
	run := func(want int, args ...string) envelope {
		t.Helper()
		var stdout bytes.Buffer
		code, err := Run(ctx, root, append(append([]string{"db"}, args...), "--json"), &stdout, io.Discard)
		var reply envelope
		if code != want || err != nil || json.Unmarshal(stdout.Bytes(), &reply) != nil || reply.OK != (want == 0) {
			t.Fatalf("%v gave exit %d, error %v and output %s", args, code, err, strings.ReplaceAll(stdout.String(), suffix, "<fixture>"))
		}
		return reply
	}
	checkSkip := func(task taskResult, name, kind, reason string) {
		t.Helper()
		if task.Connection != name || task.Kind != kind || task.Status != "skipped" || task.Reason != reason {
			t.Fatalf("expected %s %s skipped (%s), got %+v", name, kind, reason, task)
		}
	}
	const publicTables = `SELECT count(*) FROM pg_tables WHERE schemaname = 'public'`
	const stockTable = `SELECT count(*) FROM pg_tables WHERE schemaname = 'public' AND tablename = '__nocobase_migrations'`
	exec(peer, `CREATE SCHEMA outside`)
	exec(peer, `CREATE TABLE outside.keep (id int PRIMARY KEY)`)
	exec(peer, `INSERT INTO outside.keep VALUES (1)`)

	preview := run(0, "apply", "--dry-run", "--all").Result
	if len(preview.Results) != 6 || preview.Results[0].Connection != primary || preview.Results[1].Connection != primary ||
		len((*preview.Plan)[0].Tasks) == 0 || len((*preview.Plan)[1].Tasks) == 0 {
		t.Fatalf("--all did not resolve primary first with its owned sources: %+v", preview.Results)
	}
	checkSkip(preview.Results[2], secondary, "migrations", "missing-directory")
	checkSkip(preview.Results[3], secondary, "seeds", "missing-directory")
	checkSkip(preview.Results[4], external, "migrations", "external")
	checkSkip(preview.Results[5], external, "seeds", "external")
	if count(main, publicTables) != 0 || count(peer, publicTables) != 0 {
		t.Fatal("dry-run created database objects")
	}
	if result := run(1, "apply", "--connection", external); !strings.Contains(result.Error.Message, "is external") {
		t.Fatalf("explicit external selection should fail: %+v", result.Error)
	}
	if result := run(1, "apply", "--connection", "unknown"); !strings.Contains(result.Error.Message, "unknown database connection") {
		t.Fatalf("unknown connection should fail: %+v", result.Error)
	}

	custom := filepath.Join(code, "database", secondary, "migrations")
	if err := os.MkdirAll(custom, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(custom, "001_custom.js"), []byte(`export default {}`), 0600); err != nil {
		t.Fatal(err)
	}
	if result := run(1, "apply", "--all"); !strings.Contains(result.Error.Message, "custom migrations sources") || count(main, publicTables) != 0 {
		t.Fatal("unsupported secondary source did not stop the whole plan before the primary applied")
	}
	if err := os.RemoveAll(custom); err != nil {
		t.Fatal(err)
	}
	connections[secondary]["seeds"] = map[string]any{"sources": []map[string]any{{"packageName": "custom", "directory": "missing"}}}
	writeConfig()
	if result := run(1, "reset", "--all", "--force"); !strings.Contains(result.Error.Message, "custom seeds sources") {
		t.Fatalf("explicit missing source should fail closed: %+v", result.Error)
	}
	delete(connections[secondary], "seeds")
	writeConfig()

	peerApply := run(0, "apply", "--connection", secondary).Result
	checkSkip(peerApply.Results[0], secondary, "migrations", "missing-directory")
	checkSkip(peerApply.Results[1], secondary, "seeds", "missing-directory")
	checkSkip(run(0, "seed", "--connection", secondary).Result.Results[0], secondary, "seeds", "missing-directory")
	checkSkip(run(0, "rollback", "--connection", secondary, "--dry-run").Result.Results[0], secondary, "migrations", "missing-directory")
	if count(main, publicTables) != 0 || count(peer, publicTables) != 0 {
		t.Fatal("secondary-only operations installed stock schema or created a history table")
	}
	if result := run(0, "apply", "--all").Result; len(result.Collections) != 0 || count(main, stockTable) != 1 || count(peer, publicTables) != 0 {
		t.Fatalf("built --all failed to apply only the primary stock schema: %+v", result.Results)
	}
	if count(main, `SELECT count(*) FROM __nocobase_migrations`) <= 3 {
		t.Fatal("the primary ledger lacks stock migrations")
	}
	exec(main, `UPDATE __nocobase_seeds SET checksum = 'fixture-drift' WHERE id = (SELECT min(id) FROM __nocobase_seeds)`)
	if result := run(2, "repair", "--all"); result.Error.Code != "FORCE_REQUIRED" {
		t.Fatalf("checksum repair should require force: %+v", result.Error)
	}
	repair := run(0, "repair", "--all", "--dry-run").Result
	checkSkip(repair.Results[2], secondary, "migrations", "missing-directory")
	checkSkip(repair.Results[3], secondary, "seeds", "missing-directory")
	if len((*repair.Plan)[1].Tasks) != 1 || count(main, `SELECT count(*) FROM __nocobase_seeds WHERE checksum = 'fixture-drift'`) != 1 {
		t.Fatal("repair preview failed to report primary checksum without changing it")
	}
	run(0, "repair", "--all", "--force")
	if count(main, `SELECT count(*) FROM __nocobase_seeds WHERE checksum = 'fixture-drift'`) != 0 {
		t.Fatal("forced repair failed to restore the original checksum")
	}
	redo := run(0, "redo", "--all", "--dry-run").Result
	if len(*redo.Plan) != 9 || len((*redo.Plan)[0].Tasks) != 3 || len((*redo.Plan)[3].Tasks) != 3 || (*redo.Plan)[5].Action != "skip" {
		t.Fatalf("redo should reapply only the primary's rolled-back migration names: %+v", *redo.Plan)
	}
	run(2, "rollback", "--all")
	run(0, "rollback", "--all", "--force")
	if count(main, `SELECT count(*) FROM pg_tables WHERE schemaname = 'public' AND tablename = 'table_views'`) != 0 {
		t.Fatal("rollback did not undo the primary's native migration batch")
	}
	run(0, "apply", "--connection", primary)

	exec(peer, `CREATE TABLE __nocobase_seed_lock (id int PRIMARY KEY, locked_by varchar(191) NOT NULL, locked_at timestamptz NOT NULL, heartbeat_at timestamptz NOT NULL)`)
	exec(peer, `INSERT INTO __nocobase_seed_lock VALUES (1, 'fixture', now(), now())`)
	if result := run(0, "unlock", "--connection", secondary).Result; result.Results[1].LockReason != "active" {
		t.Fatalf("unlock did not report the secondary active lock: %+v", result.Results)
	}
	if result := run(0, "unlock", "--all", "--force").Result; result.Results[3].Released == nil || !*result.Results[3].Released {
		t.Fatalf("forced unlock did not release the secondary lock: %+v", result.Results)
	}
	checkSkip(run(0, "unlock", "--all").Result.Results[5], external, "seeds", "external")

	exec(peer, `CREATE TABLE __nocobase_migrations (id int PRIMARY KEY, package_name varchar(191) NOT NULL, name varchar(191) NOT NULL, batch int NOT NULL, checksum varchar(191) NOT NULL, executed_at timestamptz NOT NULL, duration_ms int NOT NULL)`)
	exec(peer, `INSERT INTO __nocobase_migrations VALUES (1, 'secondary-fixture', '001_custom', 1, 'fixture', now(), 0)`)
	if result := run(1, "rollback", "--all", "--force"); !strings.Contains(result.Error.Message, "001_custom") || count(peer, `SELECT count(*) FROM __nocobase_migrations`) != 1 {
		t.Fatalf("rollback must refuse unavailable secondary migration sources: %+v", result.Error)
	}
	if result := run(1, "apply", "--connection", secondary); !strings.Contains(result.Error.Message, "recorded migrations") {
		t.Fatalf("apply ignored secondary recorded migrations: %+v", result.Error)
	}

	exec(main, `CREATE TABLE keep_until_reset (id int)`)
	exec(peer, `CREATE TABLE secondary_fixture (id serial PRIMARY KEY)`)
	exec(peer, `CREATE VIEW outside.depends_on_secondary AS SELECT id FROM public.secondary_fixture`)
	if result := run(1, "reset", "--all", "--force"); result.Error.Details == nil || result.Error.Details.Results[2].Status != "failed" ||
		count(main, `SELECT count(*) FROM pg_tables WHERE schemaname = 'public' AND tablename = 'keep_until_reset'`) != 1 {
		t.Fatal("unsafe secondary reset did not fail before resetting the primary")
	}
	exec(peer, `DROP VIEW outside.depends_on_secondary`)
	connections["alias"] = definition(secondaryDB, "public", "managed")
	writeConfig()
	if result := run(1, "reset", "--connection", secondary, "--force"); !strings.Contains(result.Error.Message, "same PostgreSQL database and schema") {
		t.Fatalf("duplicate managed ownership should fail: %+v", result.Error)
	}
	connections["alias"]["schemaManagement"] = "external"
	writeConfig()
	if result := run(1, "reset", "--connection", secondary, "--force"); !strings.Contains(result.Error.Message, "with external connection") {
		t.Fatalf("external alias must prevent destructive reset: %+v", result.Error)
	}
	delete(connections, "alias")
	writeConfig()

	reset := run(0, "reset", "--connection", secondary, "--dry-run").Result
	if len(*reset.Plan) != 2 || (*reset.Plan)[0].Action != "reset" || len((*reset.Plan)[0].Tasks) != 0 || (*reset.Plan)[1].Action != "skip" {
		t.Fatalf("source-free reset plan should reset migrations and skip seeding: %+v", *reset.Plan)
	}
	if result := run(2, "reset", "--connection", secondary); result.Error.Code != "FORCE_REQUIRED" {
		t.Fatalf("reset must require force: %+v", result.Error)
	}
	release, err := backup.EnterRunningApplication(ctx, filepath.Join(root, "storage"))
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer release()
		if result := run(1, "reset", "--connection", secondary, "--force"); !strings.Contains(result.Error.Message, "Stop the application") {
			t.Fatalf("running application must prevent reset: %+v", result.Error)
		}
	}()
	if count(peer, publicTables) != 3 {
		t.Fatal("a preview or refused reset changed secondary tables")
	}
	run(0, "reset", "--connection", secondary, "--force")
	if count(peer, publicTables) != 0 || count(peer, `SELECT count(*) FROM outside.keep`) != 1 || count(main, stockTable) != 1 {
		t.Fatal("secondary reset crossed schema ownership or installed stock objects")
	}
	connections["unavailable"] = definition("nb_missing_"+suffix, "public", "external")
	writeConfig()
	checkSkip(run(0, "unlock", "--all").Result.Results[6], "unavailable", "migrations", "external")
	exec(peer, `CREATE TABLE secondary_fixture (id int)`)
	allReset := run(0, "reset", "--force", "--all").Result
	if !allReset.Results[0].Fresh || !allReset.Results[2].Fresh || count(main, stockTable) != 1 || count(peer, publicTables) != 0 || count(peer, `SELECT count(*) FROM outside.keep`) != 1 {
		t.Fatalf("--all reset did not rebuild the primary and clear only the owned secondary schema: %+v", allReset.Results)
	}
}
