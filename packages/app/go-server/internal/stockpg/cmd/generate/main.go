// Command generate extracts the stock PostgreSQL baseline from a clean official
// Default template database after db apply --no-collections. Run it from the
// Go module with STOCKPG_REFERENCE_DSN set to the reference connection string:
//
//	go run ./internal/stockpg/cmd/generate -cli /path/to/dist/cli/index.js
package main

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	_ "github.com/jackc/pgx/v5/stdlib"

	"nocobase.local/server/internal/stockdb/snapshot"
)

func main() {
	cli := flag.String("cli", "", "path to the built official Default template dist/cli/index.js")
	out := flag.String("out", "internal/stockpg/baseline.json", "destination for the generated snapshot")
	flag.Parse()
	dsn := os.Getenv("STOCKPG_REFERENCE_DSN")
	if *cli == "" || dsn == "" || flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "Set STOCKPG_REFERENCE_DSN to a clean official Default template database.")
		flag.Usage()
		os.Exit(2)
	}
	if err := generate(context.Background(), dsn, *cli, *out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func generate(ctx context.Context, dsn, cli, out string) error {
	version, err := deploymentVersion(cli)
	if err != nil {
		return err
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return fmt.Errorf("open reference PostgreSQL connection: invalid connection settings")
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return fmt.Errorf("begin read-only PostgreSQL reference transaction")
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SET LOCAL search_path = public, pg_temp`); err != nil {
		return err
	}
	data, err := extract(ctx, tx, version)
	if err != nil {
		return fmt.Errorf("extract official PostgreSQL baseline: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit read-only PostgreSQL reference transaction: %w", err)
	}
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

func extract(ctx context.Context, tx *sql.Tx, version string) (snapshot.Snapshot, error) {
	data := snapshot.Snapshot{Version: snapshot.Version, AppVersion: version}
	var err error
	data.Schema, err = extractSchema(ctx, tx)
	if err != nil {
		return data, err
	}
	data.Migrations, err = readRows(ctx, tx, `SELECT id, package_name, name, batch, checksum
		FROM public.__nocobase_migrations ORDER BY id`, func(rows *sql.Rows) (snapshot.Migration, error) {
		var migration snapshot.Migration
		if err := rows.Scan(&migration.ID, &migration.Package, &migration.Name, &migration.Batch, &migration.Checksum); err != nil {
			return migration, err
		}
		checksum, err := hex.DecodeString(migration.Checksum)
		if err != nil || len(checksum) != 32 || migration.Batch != 1 {
			return migration, fmt.Errorf("invalid first-apply migration history")
		}
		return migration, nil
	})
	if err != nil {
		return data, err
	}
	// Extract only migration-owned rows. Runtime rows and seed data are excluded.
	data.Collections, err = readRows(ctx, tx, `SELECT name, document, revision
		FROM public.__nocobase_collection_metadata ORDER BY name COLLATE "C"`, func(rows *sql.Rows) (snapshot.Collection, error) {
		var collection snapshot.Collection
		if err := rows.Scan(&collection.Name, &collection.Document, &collection.Revision); err != nil {
			return collection, err
		}
		var doc struct{ Name string }
		if err := json.Unmarshal([]byte(collection.Document), &doc); err != nil || doc.Name != collection.Name || collection.Revision < 1 {
			return collection, fmt.Errorf("invalid collection metadata")
		}
		return collection, nil
	})
	if err != nil {
		return data, err
	}
	if len(data.Schema) == 0 || len(data.Migrations) == 0 || len(data.Collections) == 0 {
		return data, fmt.Errorf("official reference has no schema, migration history, or collection metadata")
	}
	if err := tx.QueryRowContext(ctx, `SELECT revision FROM public.config_meta WHERE id = 'store'`).Scan(&data.ConfigRevision); err != nil {
		return data, err
	}
	if data.ConfigRevision != 0 {
		return data, fmt.Errorf("official reference has an updated runtime configuration store revision")
	}
	return data, nil
}

func readRows[T any](ctx context.Context, tx *sql.Tx, query string, scan func(*sql.Rows) (T, error)) ([]T, error) {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []T
	for rows.Next() {
		value, err := scan(rows)
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

func writeSnapshot(out string, data snapshot.Snapshot) error {
	file, err := os.CreateTemp(filepath.Dir(out), ".stockpg-*.json")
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
