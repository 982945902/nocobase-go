package application

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/foundation"
	"nocobase.local/server/internal/messagebroker"
	"nocobase.local/server/internal/provider"
	"nocobase.local/server/internal/sampledata"
	"nocobase.local/server/internal/serverplugins"
	"nocobase.local/server/internal/stockdb/snapshot"
	"nocobase.local/server/internal/stockpg"
)

func TestStartupDatabasePolicy(t *testing.T) {
	t.Run("postgres", func(t *testing.T) {
		if os.Getenv("NB_DATABASE_TEST_PG_HOST") == "" {
			t.Skip("requires an isolated PostgreSQL cluster")
		}
		fixture := t.TempDir()
		stageTestAssets(t, fixture)
		code := filepath.Join(fixture, "dist")
		catalogPath := filepath.Join(code, foundation.CatalogFilename)
		raw, err := os.ReadFile(catalogPath)
		if err != nil {
			t.Fatal(err)
		}
		var catalog map[string]json.RawMessage
		if err := json.Unmarshal(raw, &catalog); err != nil {
			t.Fatal(err)
		}
		var plugins []json.RawMessage
		if err := json.Unmarshal(catalog["plugins"], &plugins); err != nil {
			t.Fatal(err)
		}
		const tableViews = "@nocobase/app-plugin-table-views"
		registered := false
		for i, plugin := range plugins {
			var entry map[string]json.RawMessage
			if err := json.Unmarshal(plugin, &entry); err != nil {
				t.Fatal(err)
			}
			if string(entry["packageName"]) == `"`+tableViews+`"` {
				entry["server"] = json.RawMessage(`true`)
				plugins[i], err = json.Marshal(entry)
				if err != nil {
					t.Fatal(err)
				}
				registered = true
				break
			}
		}
		if !registered {
			plugins = append(plugins, json.RawMessage(`{"packageName":"`+tableViews+`","server":true,"installed":true,"entries":["server"]}`))
		}
		catalog["plugins"], err = json.Marshal(plugins)
		if err != nil {
			t.Fatal(err)
		}
		raw, err = json.Marshal(catalog)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(catalogPath, raw, 0600); err != nil {
			t.Fatal(err)
		}
		if err := serverplugins.Package(t.Context(), "../../../../..", code); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name, settings string
			prepared       bool
			wantSchema     bool
			wantSeeds      bool
		}{
			{"defaults", `{}`, false, true, true},
			{"seed-disabled", `{"seeds":{"autoRun":false},"connections":{"main":{"seeds":{"autoRun":true}}}}`, false, true, false},
			{"tasks-disabled", `{"migrations":{"autoRun":false},"connections":{"main":{"migrations":{"autoRun":true},"seeds":{"autoRun":false}}}}`, false, false, false},
			{"seeds-only", `{"connections":{"main":{"migrations":{"autoRun":false}}}}`, true, true, true},
			{"external-empty", `{"migrations":{"autoRun":true},"connections":{"main":{"schemaManagement":"external","seeds":{"autoRun":true}}}}`, false, false, false},
			{"external-prepared", `{"connections":{"main":{"schemaManagement":"external"}}}`, true, true, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx := t.Context()
				root := t.TempDir()
				env := postgresEnv(t)
				env["AUTH_SECRET"] = rand.Text() + rand.Text()
				env["INITIAL_ADMIN_USERNAME"] = "testroot"
				env["INITIAL_ADMIN_PASSWORD"] = rand.Text()
				env["APP_SAMPLE_DATA"] = "true"
				if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(`{"database":`+tc.settings+`}`), 0600); err != nil {
					t.Fatal(err)
				}
				cfg, err := config.Load(config.Options{Root: root, CodeDir: code, BaseEnv: env})
				if err != nil {
					t.Fatal(err)
				}
				if cfg.Database.Dialect != "postgres" {
					t.Fatal("expected PostgreSQL configuration")
				}
				manager, err := database.NewManager(cfg.Database, cfg.Paths.Storage)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = manager.Close() })
				db, err := manager.Open(ctx, "")
				if err != nil {
					t.Fatal(err)
				}

				if tc.prepared {
					if _, err := stockpg.InstallProfile(ctx, db, snapshot.Profile{Organization: cfg.HasPlugin("organization")}); err != nil {
						t.Fatal(err)
					}
					broker, err := messagebroker.New(ctx, db, messagebroker.Options{})
					if err != nil {
						t.Fatal(err)
					}
					if err := broker.Close(ctx); err != nil {
						t.Fatal(err)
					}
				}
				if tc.prepared || !tc.wantSchema {
					if _, err := db.ExecContext(ctx, `CREATE TABLE tenant_owned (value text NOT NULL); INSERT INTO tenant_owned VALUES ('preserve')`); err != nil {
						t.Fatal(err)
					}
				}
				before := startupSchemaRelations(t, db)
				if err := Provision(ctx, cfg); err != nil {
					t.Fatal(err)
				}
				checkTasks := func(wantJobs bool) {
					t.Helper()
					var stock, extension bool
					if err := db.QueryRowContext(ctx, `SELECT to_regclass('schedule_definitions') IS NOT NULL, to_regclass('table_views') IS NOT NULL`).Scan(&stock, &extension); err != nil {
						t.Fatal(err)
					}
					wantExtension := tc.wantSchema && !tc.prepared
					if stock != tc.wantSchema || extension != wantExtension {
						t.Fatalf("stock schema = %t, native extension schema = %t, want %t and %t", stock, extension, tc.wantSchema, wantExtension)
					}
					if !stock {
						return
					}
					var seeded, jobs bool
					if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM __nocobase_seeds WHERE name = '202608220003_authentication_create_default_admin_user'), EXISTS (SELECT 1 FROM schedule_definitions)`).Scan(&seeded, &jobs); err != nil {
						t.Fatal(err)
					}
					if seeded != tc.wantSeeds || jobs != wantJobs {
						t.Fatalf("seeded = %t and scheduler definitions present = %t, want %t and %t", seeded, jobs, tc.wantSeeds, wantJobs)
					}
				}
				checkTasks(false)
				samples := 0
				app, err := Start(ctx, cfg, provider.Provider{Name: "startup-policy-test", Boot: func(_ context.Context, scope *provider.Scope) error {
					service, err := provider.Resolve(scope, SampleData)
					if err != nil {
						return err
					}
					return service.Register(sampledata.Registration{Name: "startup-policy/sample", PackageName: "startup-policy-test", Run: func(context.Context) error {
						samples++
						return nil
					}})
				}})
				if tc.wantSchema {
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() {
						if err := app.Close(); err != nil {
							t.Error(err)
						}
					})
					checkTasks(true)
				} else if err == nil || !strings.Contains(err.Error(), "message_broker_sqlite_identity") {
					if app != nil {
						_ = app.Close()
					}
					t.Fatalf("Start on an unprepared runtime schema: %v", err)
				}
				wantSamples := 0
				if tc.wantSeeds {
					wantSamples = 1
				}
				if samples != wantSamples {
					t.Fatalf("automatic provider samples = %d, want %d", samples, wantSamples)
				}
				if tc.prepared || !tc.wantSchema {
					if after := startupSchemaRelations(t, db); after != before {
						t.Error("startup changed the preexisting PostgreSQL relations")
					}
					var value string
					if err := db.QueryRowContext(ctx, `SELECT value FROM tenant_owned`).Scan(&value); err != nil || value != "preserve" {
						t.Fatalf("startup changed the tenant-owned row: %q, %v", value, err)
					}
				}
			})
		}
	})
}

func startupSchemaRelations(t *testing.T, db *sql.DB) string {
	t.Helper()
	var relations string
	if err := db.QueryRowContext(t.Context(), `SELECT coalesce(string_agg(relname || ':' || relkind::text, ',' ORDER BY relname), '') FROM pg_class WHERE relnamespace = current_schema()::regnamespace`).Scan(&relations); err != nil {
		t.Fatal(err)
	}
	return relations
}
