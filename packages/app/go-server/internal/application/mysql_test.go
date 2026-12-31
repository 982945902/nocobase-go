package application

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"nocobase.local/server/internal/config"
)

func mysqlRoot(t *testing.T, file string) string {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	o, err := mysql.ParseDSN(strings.TrimSpace(string(raw)))
	if err != nil || o.Net != "unix" || !strings.HasPrefix(o.DBName, "nb_") {
		t.Fatal("requires an isolated local nb_ database")
	}
	connector, err := mysql.NewConnector(o)
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(connector)
	t.Cleanup(func() { db.Close() })
	name := "nb_install_" + strings.ToLower(rand.Text())
	if _, err := db.ExecContext(t.Context(), "CREATE DATABASE `"+name+"` CHARACTER SET utf8mb4"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := db.ExecContext(ctx, "DROP DATABASE `"+name+"`"); err != nil {
			t.Error(err)
		}
	})
	root := t.TempDir()
	data, err := json.Marshal(map[string]any{"database": map[string]any{"default": "main", "connections": map[string]any{"main": map[string]any{"dialect": "mysql", "username": o.User, "password": o.Passwd, "database": name, "socketPath": o.Addr}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "config.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestMySQLInstallSessionAndRestart(t *testing.T) {
	files := filepath.SplitList(os.Getenv("NB_APP_TEST_MYSQL_ADMIN_FILES"))
	if len(files) == 0 {
		t.Skip("requires isolated local MySQL fixtures with database creation privileges")
	}
	for _, file := range files {
		t.Run(filepath.Base(filepath.Dir(file)), func(t *testing.T) { exerciseRoot(t, mysqlRoot(t, file), nil) })
	}
}

// Use an empty or previously provisioned isolated database, never a production DSN.
func TestMySQLInstallation(t *testing.T) {
	dir := os.Getenv("NB_TEST_DIST")
	files := os.Getenv("NB_APP_TEST_MYSQL_FILES")
	if dir == "" || files == "" {
		t.Skip("needs packaged client and dedicated disposable MySQL fixtures")
	}
	for _, file := range filepath.SplitList(files) {
		t.Run(filepath.Base(filepath.Dir(file)), func(t *testing.T) {
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			o, err := mysql.ParseDSN(strings.TrimSpace(string(data)))
			if err != nil || o.Net != "unix" || !strings.HasPrefix(o.DBName, "nb_") {
				t.Fatal("test requires an isolated local nb_ database")
			}
			dirRoot := t.TempDir()
			raw, err := json.Marshal(map[string]any{"database": map[string]any{"default": "main", "connections": map[string]any{"main": map[string]any{"dialect": "mysql", "username": o.User, "password": o.Passwd, "database": o.DBName, "socketPath": o.Addr}}}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dirRoot, "config.json"), raw, 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Load(config.Options{Root: dirRoot, CodeDir: dir, BaseEnv: map[string]string{"AUTH_SECRET": rand.Text() + rand.Text(), "INITIAL_ADMIN_PASSWORD": rand.Text()}})
			if err != nil {
				t.Fatal(err)
			}
			if err := Provision(t.Context(), cfg); err != nil {
				t.Fatal(err)
			}
			a, err := Start(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := a.Close(); err != nil {
					t.Error(err)
				}
			}()
			for _, path := range []string{"/main/", "/main/api/authentication/capabilities", "/main/api/i18n/locales", "/main/api/auth/get-session"} {
				res := httptest.NewRecorder()
				a.ServeHTTP(res, httptest.NewRequest("GET", path, nil))
				if res.Code != 200 {
					t.Errorf("%s status %d", path, res.Code)
				}
			}
		})
	}
}
