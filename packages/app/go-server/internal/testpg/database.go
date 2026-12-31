package testpg

import (
	"context"
	"crypto/rand"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/stockpg"
)

// Open installs the current managed schema in a new database on the test socket.
func Open(t *testing.T) *sql.DB {
	t.Helper()
	host := os.Getenv("NB_DATABASE_TEST_PG_HOST")
	if host == "" {
		t.Skip("requires a private PostgreSQL test socket")
	}
	if !filepath.IsAbs(host) {
		t.Fatal("expected an absolute PostgreSQL socket directory")
	}
	open := func(name string) *sql.DB {
		t.Helper()
		cfg := config.Database{Dialect: "postgres", Host: host, Port: 5432, Username: os.Getenv("NB_DATABASE_TEST_PG_USERNAME"), Database: name}
		manager, err := database.NewManager(cfg, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = manager.Close() })
		db, err := manager.Open(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	admin := open("postgres")
	name := "nb_test_" + strings.ToLower(rand.Text())
	if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+name+" TEMPLATE template0"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, "DROP DATABASE "+name); err != nil {
			t.Error(err)
		}
	})
	db := open(name)
	if _, err := stockpg.Install(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	return db
}
