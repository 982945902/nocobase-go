package democli

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"nocobase.local/server/internal/application"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/demomode"
)

func runJSON(t *testing.T, root string, expectedExit int, args ...string) envelope {
	t.Helper()
	var out, stderr bytes.Buffer
	exit, err := Run(t.Context(), root, append(args, "--json"), &out, &stderr)
	if err != nil || exit != expectedExit || stderr.Len() != 0 {
		t.Fatalf("%v: exit=%d err=%v stderr=%q out=%q", args, exit, err, &stderr, &out)
	}
	var response envelope
	if err := json.Unmarshal(out.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	return response
}

func TestDryRunAndMutationGuardsSkipStartup(t *testing.T) {
	t.Setenv("APP_CONFIG_FILE", filepath.Join(t.TempDir(), "missing.yml"))
	root := t.TempDir()
	preview := runJSON(t, root, 0, "--language", "fr-FR", "reset", "--actor=42", "--dry-run")
	result := preview.Result.(map[string]any)
	if preview.Status != "success-noop" || result["operation"] != "reset" || result["actor"] != "42" || result["language"] != "fr-FR" || result["dryRun"] != true {
		t.Fatalf("unexpected plan: %+v", preview)
	}
	guard := runJSON(t, root, 2, "clear")
	if guard.OK || guard.Error == nil || guard.Error.Code != "FORCE_REQUIRED" || guard.Error.Details.Operation != "clear" {
		t.Fatalf("unexpected guard: %+v", guard)
	}
	noActor := runJSON(t, root, 2, "import", "--force")
	if noActor.Error == nil || noActor.Error.Code != "INVALID_USAGE" {
		t.Fatalf("unexpected missing actor response: %+v", noActor)
	}
}

func TestPostgresDatasetLifecycle(t *testing.T) {
	db := demoPostgres(t)
	root := t.TempDir()
	dist := filepath.Join(root, "dist")
	if err := os.MkdirAll(dist, 0o755); err != nil {
		t.Fatal(err)
	}
	runtime := filepath.Join(dist, "runtime")
	if err := os.MkdirAll(runtime, 0o700); err != nil {
		t.Fatal(err)
	}
	for file, source := range map[string]string{

		"agents-access.ts": "../../../../plugins/app-plugin-agents/shared/access.ts",
	} {
		content, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(runtime, file), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dist, "client"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dist, "client", "index.html"), []byte(`<html><head></head><body></body></html>`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dist, "foundation-plugins.json"), []byte(`{"packageManager":"pnpm","plugins":[{"packageName":"@nocobase/app-plugin-demo-mode","server":true}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NOCOBASE_DEMO_MODE", "true")
	const adminUsername = "demo_cli_admin"
	t.Setenv("INITIAL_ADMIN_USERNAME", adminUsername)
	t.Setenv("INITIAL_ADMIN_PASSWORD", rand.Text())
	t.Setenv("AUTH_SECRET", rand.Text()+rand.Text())
	ctx := t.Context()
	cfg, err := config.Load(config.Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	app, err := application.Start(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := app.Close(); err != nil {
			t.Error(err)
		}
	})
	unavailable := runJSON(t, root, 0, "status")
	if unavailable.Result.(map[string]any)["available"] != false {
		t.Fatalf("expected the stock application to report no dataset: %+v", unavailable)
	}
	rejected := runJSON(t, root, 1, "reset", "--force")
	if rejected.Error == nil || rejected.Error.Code != "DEMO_DATA_UNAVAILABLE" {
		t.Fatalf("unexpected unavailable error: %+v", rejected)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE "demo_cli_items" (id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, language text)`); err != nil {
		t.Fatal(err)
	}
	service := app.DemoData()
	if err := service.RegisterDataset(demomode.Dataset{
		ID: "demo-cli-test", Languages: []string{"en-US", "fr-FR"},
		Accounts: func(string) []demomode.Account {
			return []demomode.Account{{Username: "fixture", Password: "fixture-password-never-in-output"}}
		},
		Generate: func(ctx context.Context, operation *demomode.DatasetOperation) error {
			var id string
			if err := operation.DB.QueryRowContext(ctx, `INSERT INTO "demo_cli_items"(language) VALUES (?) RETURNING id`, operation.Language).Scan(&id); err != nil {
				return err
			}
			return operation.Track(ctx, "demo_cli_items", "id", id)
		},
		Clear: func(ctx context.Context, operation *demomode.DatasetOperation) error {
			_, err := operation.DB.ExecContext(ctx, `DELETE FROM "demo_cli_items"`)
			return err
		},
	}); err != nil {
		t.Fatal(err)
	}
	apply := func(request plan, language string, count int) {
		t.Helper()
		result, failed := operate(ctx, service, request)
		if failed != nil {
			t.Fatalf("%s: %+v", request.Operation, failed)
		}
		raw, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "fixture-password") || result["present"] != (count > 0) || result["counts"].(map[string]int)["demo_cli_items"] != count {
			t.Fatalf("%s: unexpected status %s", request.Operation, raw)
		}
		var rows int
		var storedLanguage string
		if err := db.QueryRowContext(ctx, `SELECT count(*), COALESCE(max(language),'') FROM "demo_cli_items"`).Scan(&rows, &storedLanguage); err != nil {
			t.Fatal(err)
		}
		if rows != count || storedLanguage != language {
			t.Fatalf("%s: found %d rows in language %q", request.Operation, rows, storedLanguage)
		}
	}
	var actor string
	if err := db.QueryRowContext(ctx, `SELECT id FROM "user" WHERE username=$1`, adminUsername).Scan(&actor); err != nil {
		t.Fatal(err)
	}
	french, invalidLanguage := "fr-FR", "invalid-language"
	apply(plan{Operation: "import", Actor: &actor, Language: &french}, french, 1)
	var originalID int
	if err := db.QueryRowContext(ctx, `SELECT id FROM "demo_cli_items"`).Scan(&originalID); err != nil {
		t.Fatal(err)
	}
	apply(plan{Operation: "reset"}, french, 1)
	var resetID int
	if err := db.QueryRowContext(ctx, `SELECT id FROM "demo_cli_items"`).Scan(&resetID); err != nil || originalID == resetID {
		t.Fatalf("reset did not replace the business record (id=%d, err=%v)", resetID, err)
	}
	apply(plan{Operation: "clear", Actor: &actor, Language: &invalidLanguage}, "", 0)
}

func demoPostgres(t *testing.T) *sql.DB {
	t.Helper()
	host, user := os.Getenv("NB_DATABASE_TEST_PG_HOST"), os.Getenv("NB_DATABASE_TEST_PG_USERNAME")
	if host == "" {
		t.Skip("requires private PostgreSQL cluster with CREATE DATABASE permission")
	}
	cfg, err := pgx.ParseConfig("sslmode=disable dbname=postgres")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Host, cfg.User = host, user
	admin := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { admin.Close() })
	name := "nb_demo_cli_" + strings.ToLower(rand.Text())
	if _, err := admin.ExecContext(t.Context(), fmt.Sprintf(`CREATE DATABASE "%s" TEMPLATE template0`, name)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, fmt.Sprintf(`DROP DATABASE "%s"`, name)); err != nil {
			t.Error(err)
		}
	})
	cfg.Database = name
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { db.Close() })
	for key, value := range map[string]string{
		"DB_DIALECT": "postgres", "DB_HOST": host, "DB_DATABASE": name,
		"DB_USERNAME": user, "DB_PORT": "5432", "DB_SSL": "false",
	} {
		t.Setenv(key, value)
	}
	return db
}
