package stockseeds_test

import (
	"database/sql"
	"net"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/stockoracle"
	"nocobase.local/server/internal/stockseeds"
)

// Use disposable databases with no seed data. The Oracle test also installs the stock schema when needed.
func TestStockSeedsNative(t *testing.T) {
	for _, fixture := range []struct {
		driver, pathEnv, openQuote, closeQuote string
	}{
		{"oracle", "STOCKORACLE_TEST_SEEDS_DSN_FILE", `"`, `"`},
		{"sqlserver", "STOCKMSSQL_TEST_SEEDS_DSN_FILE", "[", "]"},
	} {
		t.Run(fixture.driver, func(t *testing.T) {
			path := os.Getenv(fixture.pathEnv)
			if path == "" {
				t.Skipf("set %s to a DSN file for a disposable native stock seed fixture", fixture.pathEnv)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal("read native stock seed fixture settings")
			}
			dsn, err := url.Parse(strings.TrimSpace(string(raw)))
			if err != nil || dsn.Scheme != fixture.driver || dsn.User == nil || dsn.User.Username() == "" || !net.ParseIP(dsn.Hostname()).IsLoopback() {
				t.Fatal("native stock seed fixture requires a private loopback URL DSN")
			}
			password, _ := dsn.User.Password()
			connection := map[string]any{
				"dialect": fixture.driver, "host": dsn.Hostname(), "username": dsn.User.Username(), "password": password,
			}
			if dsn.Port() != "" {
				port, err := strconv.Atoi(dsn.Port())
				if err != nil {
					t.Fatal("invalid native stock seed fixture port")
				}
				connection["port"] = port
			}
			if fixture.driver == "sqlserver" {
				name := dsn.Query().Get("database")
				switch strings.ToLower(name) {
				case "", "master", "msdb", "model", "tempdb":
					t.Fatal("SQL Server stock seed fixture requires a disposable application database")
				}
				connection["dialect"], connection["database"] = "mssql", name
				for _, option := range []string{"encrypt", "trustServerCertificate"} {
					for name, values := range dsn.Query() {
						if strings.EqualFold(name, option) {
							value, err := strconv.ParseBool(values[0])
							if err != nil {
								t.Fatal("invalid SQL Server stock seed fixture TLS option")
							}
							connection[option] = value
						}
					}
				}
			} else {
				connection["serviceName"] = strings.TrimPrefix(dsn.Path, "/")
			}
			manager, err := database.NewManager(config.Database{Connections: map[string]map[string]any{"main": connection}}, t.TempDir())
			if err != nil {
				t.Fatal("configure native stock seed fixture")
			}
			defer manager.Close()
			db, err := manager.Open(t.Context(), "")
			if err != nil {
				t.Fatal("open native stock seed fixture")
			}
			if fixture.driver == "oracle" {
				if _, err := stockoracle.Install(t.Context(), db); err != nil {
					t.Fatalf("install stock Oracle seed fixture: %v", err)
				}
			}
			q := func(name string) string { return fixture.openQuote + name + fixture.closeQuote }
			assertNativeStockSeeds(t, db, q)
		})
	}
}

func assertNativeStockSeeds(t *testing.T, db *sql.DB, q func(string) string) {
	t.Helper()
	ctx := t.Context()
	users, accounts := q("user"), q("account")
	sets, assignments, prices := q("authorization_permission_sets"), q("authorization_permission_set_assignments"), q("ag_model_prices")
	count := func(query string, want int) {
		t.Helper()
		var got int
		if err := db.QueryRowContext(ctx, query).Scan(&got); err != nil || got != want {
			t.Fatalf("%s = %d, %v, want %d", query, got, err, want)
		}
	}
	for _, table := range []string{users, accounts, sets, assignments, prices, q("__nocobase_seeds")} {
		count(`SELECT COUNT(*) FROM `+table, 0)
	}

	seeds := stockseeds.Seeds(config.Config{InitialAdmin: config.InitialAdmin{Username: "Seed.Admin", Password: "test-fixture-password"}})
	runner, err := migration.New(db, migration.Options{Seeds: seeds, OnChecksumMismatch: migration.Error, LockTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, seed := range seeds {
		names = append(names, seed.Name)
	}
	adminOnly := migration.SeedOptions{Filter: func(source migration.Source) bool { return source.Name == names[0] }}
	if result, err := runner.Seed(ctx, adminOnly); err != nil || !reflect.DeepEqual(result.Executed, names[:1]) || len(result.Warnings) != 0 {
		t.Fatalf("apply native stock admin seed = %+v, %v", result, err)
	}
	insertUser := `INSERT INTO ` + users + ` (` + q("id") + `, ` + q("name") + `, ` + q("username") + `, ` + q("email") + `, ` + q("created_at") + `, ` + q("updated_at") + `, ` + q("deleted_at") + `)`
	for _, query := range []string{
		insertUser + ` VALUES ('fixture-active', 'Active', 'fixture.active', 'active@example.test', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, NULL)`,
		insertUser + ` VALUES ('fixture-deleted', 'Deleted', 'fixture.deleted', 'deleted@example.test', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
		`INSERT INTO ` + prices + ` (` + q("id") + `, ` + q("tool") + `, ` + q("model") + `, ` + q("input_per_m") + `, ` + q("currency") + `, ` + q("created_at") + `, ` + q("updated_at") + `)` +
			` VALUES ('custom-price', 'codex', 'gpt-6.2-astra*', 0.75, 'USD', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
	} {
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatalf("set up native stock seed data: %v", err)
		}
	}
	if result, err := runner.Seed(ctx, migration.SeedOptions{}); err != nil || !reflect.DeepEqual(result.Executed, names[1:]) || len(result.Warnings) != 0 {
		t.Fatalf("apply remaining native stock seeds = %+v, %v", result, err)
	}
	if result, err := runner.Seed(ctx, migration.SeedOptions{}); err != nil || len(result.Executed) != 0 || !reflect.DeepEqual(result.Skipped, names) || len(result.Warnings) != 0 {
		t.Fatalf("repeat native stock seeds = %+v, %v", result, err)
	}
	count(`SELECT COUNT(*) FROM `+users+` u JOIN `+accounts+` a ON a.`+q("user_id")+` = u.`+q("id")+
		` WHERE u.`+q("username")+` = 'seed.admin' AND u.`+q("email_verified")+` = 1 AND a.`+q("provider_id")+` = 'credential' AND a.`+q("password")+` IS NOT NULL`, 1)
	count(`SELECT COUNT(*) FROM `+sets+` WHERE `+q("key")+` IN ('root', 'member') AND `+q("grants")+` = '"[]"'`, 2)
	count(`SELECT COUNT(*) FROM `+assignments+` a JOIN `+users+` u ON a.`+q("subject_id")+` = u.`+q("id")+
		` WHERE u.`+q("username")+` = 'seed.admin' AND a.`+q("subject_type")+` = 'user' AND a.`+q("permission_set_key")+` IN ('root', 'member')`, 2)
	count(`SELECT COUNT(*) FROM `+assignments+` WHERE `+q("subject_id")+` = 'fixture-active' AND `+q("permission_set_key")+` = 'member'`, 1)
	count(`SELECT COUNT(*) FROM `+assignments+` WHERE `+q("subject_id")+` = 'fixture-deleted' OR `+q("subject_type")+` = 'authenticated'`, 0)
	count(`SELECT COUNT(*) FROM `+assignments, 3)
	count(`SELECT COUNT(*) FROM `+prices, 169)
	count(`SELECT COUNT(*) FROM `+prices+` WHERE `+q("model_service")+` IS NULL AND `+q("currency")+` = 'USD'`, 169)
	count(`SELECT COUNT(*) FROM `+prices+` WHERE `+q("model")+` = 'gpt-6.2-sol*' AND `+q("input_per_m")+` = 2 AND `+q("cache_read_per_m")+` BETWEEN 0.099 AND 0.101`, 3)
	count(`SELECT COUNT(*) FROM `+prices+` WHERE `+q("id")+` = 'custom-price' AND `+q("input_per_m")+` = 0.75`, 1)
}
