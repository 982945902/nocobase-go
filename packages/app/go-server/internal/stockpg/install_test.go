package stockpg

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
)

func TestInstallPostgres(t *testing.T) {
	dsn := os.Getenv("STOCKPG_TEST_ADMIN_DSN")
	if dsn == "" {
		t.Skip("STOCKPG_TEST_ADMIN_DSN is unset")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid PostgreSQL integration connection settings")
	}
	admin := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { admin.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("stockpg_test_%x", suffix)
	mustExec(t, ctx, admin, `CREATE DATABASE `+name+` TEMPLATE template0`)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, `DROP DATABASE `+name); err != nil {
			t.Error(err)
		}
	})

	connections := make(map[string]map[string]any)
	for connection, schema := range map[string]any{"main": nil, "custom": `stock "tenant"`, "missing": "missing_schema"} {
		connections[connection] = map[string]any{
			"dialect": "postgres", "database": name, "host": cfg.Host, "port": cfg.Port,
			"username": cfg.User, "password": cfg.Password, "ssl": false, "schema": schema,
		}
	}
	manager, err := database.NewManager(config.Database{Connections: connections}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { manager.Close() })
	db, err := manager.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}

	data, err := baseline()
	if err != nil {
		t.Fatal(err)
	}
	missing, err := manager.Open(ctx, "missing")
	if err != nil {
		t.Fatal(err)
	}
	if installed, err := Install(ctx, missing); installed || err == nil || !strings.Contains(err.Error(), "no current schema") {
		t.Fatalf("install with nonexistent search path returned (%v, %v)", installed, err)
	}
	assertCount(t, ctx, db, `SELECT count(*) FROM pg_tables WHERE schemaname = 'public'`, 0)

	mustExec(t, ctx, db, `CREATE SCHEMA "stock ""tenant"""`)
	custom, err := manager.Open(ctx, "custom")
	if err != nil {
		t.Fatal(err)
	}
	if installed, err := Install(ctx, custom); !installed || err != nil {
		t.Fatalf("install in custom schema returned (%v, %v)", installed, err)
	}
	assertCount(t, ctx, custom, `SELECT count(*) FROM __nocobase_migrations`, len(data.Migrations))
	assertCount(t, ctx, db, `SELECT count(*) FROM pg_tables WHERE schemaname = 'public'`, 0)
	if installed, err := Install(ctx, custom); installed || err != nil {
		t.Fatalf("repeat install in custom schema returned (%v, %v)", installed, err)
	}

	t.Run("live historical data", func(t *testing.T) {
		tasks, err := stockTasks()
		if err != nil {
			t.Fatal(err)
		}
		tx, err := custom.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		for _, name := range []string{"202610090002_ag_create_run_requests", "202612090001_config_store"} {
			m := tasks[name]
			if m.Down == nil || m.Up == nil {
				t.Fatalf("missing live task %s", name)
			}
			if err := m.Down(ctx, tx); err != nil {
				t.Fatal(err)
			}
			if name == "202610090002_ag_create_run_requests" {
				if _, err := tx.ExecContext(ctx, `INSERT INTO ag_runs(id,agent_id,subject_kind,subject_id,thread_scope,actor_user_id,created_at,updated_at) SELECT 'actor-'||n,'agent','test',n,'scope','person-'||(n%2),now(),now() FROM generate_series(1,5) n`); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.Up(ctx, tx); err != nil {
				t.Fatal(err)
			}
		}
		var total int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM ag_runs WHERE requested_by_user_id=actor_user_id AND confirmed_by_user_id IS NULL`).Scan(&total); err != nil || total != 5 {
			t.Fatalf("requesters %d: %v", total, err)
		}
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM config_meta WHERE id='store' AND revision=0 AND updated_at IS NOT NULL`).Scan(&total); err != nil || total != 1 {
			t.Fatalf("config metadata %d: %v", total, err)
		}
	})
	mustExec(t, ctx, db, `CREATE TABLE public.unrelated (id integer PRIMARY KEY)`)
	mustExec(t, ctx, db, `INSERT INTO public.unrelated VALUES ($1)`, 7)
	if installed, err := Install(ctx, db); installed || err == nil || !strings.Contains(err.Error(), "does not contain the stock baseline") {
		t.Fatalf("install into nonempty database returned (%v, %v)", installed, err)
	}
	var unrelated int
	if err := db.QueryRowContext(ctx, `SELECT id FROM public.unrelated`).Scan(&unrelated); err != nil || unrelated != 7 {
		t.Fatalf("existing table row = %d, %v", unrelated, err)
	}
	assertCount(t, ctx, db, `SELECT count(*) FROM pg_tables WHERE schemaname = 'public'`, 1)
	mustExec(t, ctx, db, `DROP TABLE public.unrelated`)

	// Two installers starting together must install once and both succeed.
	type result struct {
		installed bool
		err       error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			installed, err := Install(ctx, db)
			results <- result{installed, err}
		}()
	}
	var installedCount int
	for range 2 {
		result := <-results
		if result.err != nil {
			t.Fatal(result.err)
		}
		if result.installed {
			installedCount++
		}
	}
	if installedCount != 1 {
		t.Fatalf("concurrent installation succeeded %d times, want 1", installedCount)
	}

	assertCount(t, ctx, db, `SELECT count(*) FROM public.__nocobase_migrations`, len(data.Migrations))
	assertCount(t, ctx, db, `SELECT count(*) FROM public.__nocobase_collection_metadata`, len(data.Collections))
	assertCount(t, ctx, db, `SELECT count(*) FROM public.__nocobase_seeds`, 0)
	assertCount(t, ctx, db, `SELECT count(*) FROM public."user"`, 0)
	assertCount(t, ctx, db, `SELECT revision FROM public.config_meta WHERE id = 'store'`, int(data.ConfigRevision))
	assertCount(t, ctx, db, `SELECT count(*) FROM pg_attribute WHERE attrelid = 'public.__nocobase_migrations'::regclass
		AND attname = 'executed_at' AND atttypid = 'timestamptz'::regtype AND attnotnull`, 1)
	assertCount(t, ctx, db, `SELECT count(*) FROM pg_constraint WHERE connamespace = 'public'::regnamespace AND contype = 'f'`, 14)
	assertCount(t, ctx, db, `SELECT nextval('public.__nocobase_migrations_id_seq')`, int(data.Migrations[len(data.Migrations)-1].ID)+1)
	assertCount(t, ctx, db, `SELECT nextval('public.__nocobase_seeds_id_seq')`, 1)

	mustExec(t, ctx, db, `UPDATE public.config_meta SET revision = $1 WHERE id = 'store'`, 17)
	if installed, err := Install(ctx, db); installed || err != nil {
		t.Fatalf("repeat installation returned (%v, %v)", installed, err)
	}
	assertCount(t, ctx, db, `SELECT revision FROM public.config_meta WHERE id = 'store'`, 17)
	mustExec(t, ctx, db, `DELETE FROM public.__nocobase_collection_metadata WHERE name = $1`, data.Collections[0].Name)
	if installed, err := Install(ctx, db); installed || err == nil || !strings.Contains(err.Error(), "missing collection metadata") {
		t.Fatalf("install with missing collection metadata returned (%v, %v)", installed, err)
	}
	assertCount(t, ctx, db, `SELECT count(*) FROM public.__nocobase_collection_metadata`, len(data.Collections)-1)
}

func assertCount(t *testing.T, ctx context.Context, db *sql.DB, query string, want int) {
	t.Helper()
	var got int
	if err := db.QueryRowContext(ctx, query).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("%s = %d, want %d", query, got, want)
	}
}

func mustExec(t *testing.T, ctx context.Context, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(ctx, query, args...); err != nil {
		t.Fatal(err)
	}
}
