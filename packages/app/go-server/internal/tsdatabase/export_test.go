package tsdatabase

import (
	"context"
	"crypto/rand"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
)

const PostgresCaptureDSN = postgresCaptureDSN

var RequirePackager = requirePackager
var PluginPostgresFixture = pluginPostgresFixture

func pluginPostgresFixture(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid PostgreSQL integration settings")
	}
	admin := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { admin.Close() })
	schema := "nb_plugin_tasks_" + strings.ToLower(rand.Text())
	if _, err := admin.ExecContext(t.Context(), "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	manager, err := database.NewManager(config.Database{Name: "main", Connections: map[string]map[string]any{
		"main": {"dialect": "postgres", "host": cfg.Host, "port": int(cfg.Port), "database": cfg.Database,
			"username": cfg.User, "password": cfg.Password, "schema": schema, "ssl": cfg.TLSConfig != nil},
	}}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { manager.Close() })
	db, err := manager.Open(t.Context(), "main")
	if err != nil {
		t.Fatal(err)
	}
	return db
}
