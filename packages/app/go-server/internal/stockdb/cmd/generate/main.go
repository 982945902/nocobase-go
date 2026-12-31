// Command generate extracts the stock SQLite baseline from an official Default
// template deployment. Run it from the Go module with:
//
//	go run ./internal/stockdb/cmd/generate -cli /path/to/dist/cli/index.js
package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"

	_ "modernc.org/sqlite"

	"nocobase.local/server/internal/stockdb/snapshot"
)

func main() {
	cli := flag.String("cli", "", "absolute or relative path to the built official Default template dist/cli/index.js")
	out := flag.String("out", "internal/stockdb/baseline.json", "destination for the generated snapshot")
	flag.Parse()
	if *cli == "" || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	if err := generate(context.Background(), *cli, *out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func generate(ctx context.Context, cli, out string) error {
	cli, err := filepath.Abs(cli)
	if err != nil {
		return err
	}
	version, err := deploymentVersion(cli)
	if err != nil {
		return err
	}
	work, err := os.MkdirTemp("", "nocobase-stockdb-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return err
	}
	configPath := filepath.Join(work, "config.json")
	dbPath := filepath.Join(work, "apply.sqlite")
	config, err := json.Marshal(map[string]any{
		"secrets": map[string]any{"keys": []map[string]string{{"version": "v1", "key": base64.StdEncoding.EncodeToString(key)}}},
		"database": map[string]any{
			"default": "main",
			"connections": map[string]any{"main": map[string]string{
				"dialect": "sqlite", "filename": dbPath, "schemaManagement": "managed",
			}},
		},
	})
	if err != nil {
		return err
	}
	if err := os.WriteFile(configPath, config, 0600); err != nil {
		return err
	}

	cmd := exec.CommandContext(ctx, "node", cli, "db", "apply", "--no-collections", "--json")
	cmd.Dir = work
	// Isolate the build from deployment environment overrides and local app state.
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"APP_CONFIG_FILE=" + configPath,
		"APP_CONFIG_STORE=none",
		"APP_STORAGE_DIR=" + filepath.Join(work, "storage"),
	}
	output, runErr := cmd.Output()
	var result struct {
		OK      bool   `json:"ok"`
		Command string `json:"command"`
		Result  struct {
			Tasks []struct {
				Kind       string   `json:"kind"`
				Connection string   `json:"connection"`
				Executed   []string `json:"executed"`
			} `json:"results"`
		} `json:"result"`
	}
	// Keep disposable credentials and application diagnostics out of generated output.
	if runErr != nil {
		return fmt.Errorf("official db apply failed: %w", runErr)
	}
	if err := json.Unmarshal(output, &result); err != nil || !result.OK || result.Command != "db apply" {
		return fmt.Errorf("official db apply did not report success")
	}
	var migrations []string
	for _, task := range result.Result.Tasks {
		if task.Kind == "migrations" && task.Connection == "main" {
			migrations = append(migrations, task.Executed...)
		}
	}

	dsn := url.URL{Scheme: "file", Path: dbPath, RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return err
	}
	defer db.Close()
	data, err := extract(ctx, db, migrations)
	if err != nil {
		return fmt.Errorf("extract official SQLite baseline: %w", err)
	}
	data.AppVersion = version
	return writeSnapshot(out, data)
}

func deploymentVersion(cli string) (string, error) {
	manifest, err := os.ReadFile(filepath.Join(filepath.Dir(cli), "..", "package.json"))
	if err != nil {
		return "", fmt.Errorf("read Default template deployment manifest: %w", err)
	}
	var app struct{ Name, Version string }
	if err := json.Unmarshal(manifest, &app); err != nil || app.Name != "@nocobase/app-template-default" || app.Version == "" {
		return "", fmt.Errorf("-cli must point to a built NocoBase Default template deployment")
	}
	return app.Version, nil
}

func extract(ctx context.Context, db *sql.DB, expected []string) (snapshot.Snapshot, error) {
	data := snapshot.Snapshot{Version: snapshot.Version}
	err := readRows(ctx, db, `SELECT type, name, tbl_name, sql FROM main.sqlite_schema
		WHERE sql IS NOT NULL AND substr(name, 1, 7) <> 'sqlite_'
		ORDER BY CASE type WHEN 'table' THEN 0 WHEN 'index' THEN 1 WHEN 'view' THEN 2 WHEN 'trigger' THEN 3 END, name`,
		func(rows *sql.Rows) error {
			var object snapshot.Object
			if err := rows.Scan(&object.Type, &object.Name, &object.Table, &object.SQL); err != nil {
				return err
			}
			data.Schema = append(data.Schema, object)
			return nil
		})
	if err != nil {
		return data, err
	}
	var names []string
	err = readRows(ctx, db, `SELECT id, package_name, name, batch, checksum FROM main.__nocobase_migrations ORDER BY id`,
		func(rows *sql.Rows) error {
			var migration snapshot.Migration
			if err := rows.Scan(&migration.ID, &migration.Package, &migration.Name, &migration.Batch, &migration.Checksum); err != nil {
				return err
			}
			checksum, err := hex.DecodeString(migration.Checksum)
			if err != nil || len(checksum) != 32 || migration.Batch != 1 {
				return fmt.Errorf("invalid first-apply history for %q", migration.Name)
			}
			data.Migrations = append(data.Migrations, migration)
			names = append(names, migration.Name)
			return nil
		})
	if err != nil {
		return data, err
	}
	if len(expected) == 0 || !slices.Equal(names, expected) {
		return data, fmt.Errorf("migration ledger does not match official db apply result")
	}
	// Only migration-owned rows belong here. In particular, the collection
	// cache, seed ledgers, credentials and plugin runtime tables remain empty.
	err = readRows(ctx, db, `SELECT name, document, revision FROM main.__nocobase_collection_metadata ORDER BY name`,
		func(rows *sql.Rows) error {
			var collection snapshot.Collection
			if err := rows.Scan(&collection.Name, &collection.Document, &collection.Revision); err != nil {
				return err
			}
			var doc struct{ Name string }
			if err := json.Unmarshal([]byte(collection.Document), &doc); err != nil || doc.Name != collection.Name || collection.Revision < 1 {
				return fmt.Errorf("invalid collection metadata for %q", collection.Name)
			}
			data.Collections = append(data.Collections, collection)
			return nil
		})
	if err != nil {
		return data, err
	}
	if len(data.Collections) == 0 {
		return data, fmt.Errorf("official db apply produced no collection metadata")
	}
	if err := db.QueryRowContext(ctx, `SELECT revision FROM main.config_meta WHERE id = 'store'`).Scan(&data.ConfigRevision); err != nil {
		return data, err
	}
	if data.ConfigRevision != 0 {
		return data, fmt.Errorf("official db apply changed the runtime configuration store revision")
	}
	return data, nil
}

func readRows(ctx context.Context, db *sql.DB, query string, read func(*sql.Rows) error) error {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := read(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func writeSnapshot(out string, data snapshot.Snapshot) error {
	file, err := os.CreateTemp(filepath.Dir(out), ".stockdb-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	encoder := json.NewEncoder(file)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	encodeErr := encoder.Encode(data)
	closeErr := file.Close()
	if encodeErr != nil {
		return encodeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), out)
}
