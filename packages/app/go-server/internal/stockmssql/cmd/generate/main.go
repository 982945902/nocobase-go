// Command generate extracts the stock SQL Server baseline from an isolated
// official Default template database. Before running it, apply the deployment
// once on an empty dbo schema with `node dist/cli/index.js db apply --no-collections
// --json` and save stdout. Do not start the server or run seeds in this database.
//
// Run from the Go module:
//
//	go run ./internal/stockmssql/cmd/generate -cli /path/to/dist/cli/index.js -dsn-file /path/to/reference.dsn -apply-result /path/to/apply.json
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/microsoft/go-mssqldb"
	"github.com/microsoft/go-mssqldb/msdsn"

	"nocobase.local/server/internal/stockdb/snapshot"
	"nocobase.local/server/internal/stockmssql"
)

func main() {
	cli := flag.String("cli", "", "path to the built official Default template dist/cli/index.js")
	dsnFile := flag.String("dsn-file", "", "file containing the private reference DSN")
	report := flag.String("apply-result", "", "JSON stdout from the official first db apply --no-collections")
	out := flag.String("out", "internal/stockmssql/assets/baseline.json", "destination for the generated baseline")
	flag.Parse()
	if *cli == "" || *dsnFile == "" || *report == "" || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := generate(ctx, *cli, *dsnFile, *report, *out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func generate(ctx context.Context, cli, dsnFile, report, out string) error {
	if _, err := os.Stat(cli); err != nil {
		return fmt.Errorf("read Default template CLI: %w", err)
	}
	manifest, err := os.ReadFile(filepath.Join(filepath.Dir(cli), "..", "package.json"))
	if err != nil {
		return fmt.Errorf("read Default template deployment manifest: %w", err)
	}
	var app struct{ Name, Version string }
	if err := json.Unmarshal(manifest, &app); err != nil || app.Name != "@nocobase/app-template-default" || app.Version == "" {
		return errors.New("-cli must point to a built NocoBase Default template deployment")
	}
	result, err := os.ReadFile(report)
	if err != nil {
		return fmt.Errorf("read official db apply result: %w", err)
	}
	expected, err := migrationNames(result)
	if err != nil {
		return err
	}
	rawDSN, err := os.ReadFile(dsnFile)
	if err != nil {
		return fmt.Errorf("read reference DSN file: %w", err)
	}
	dsn := strings.TrimSpace(string(rawDSN))
	config, err := msdsn.Parse(dsn)
	if err != nil || config.Database == "" {
		return errors.New("invalid reference SQL Server DSN or missing database name")
	}
	db, err := sql.Open("sqlserver", dsn)
	if err != nil {
		return errors.New("invalid reference SQL Server connection settings")
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return errors.New("begin SQL Server reference inspection: connection or transaction failed")
	}
	defer tx.Rollback()
	data, err := stockmssql.ExtractReference(ctx, tx, app.Version)
	if err != nil {
		return err
	}
	if err := matchMigrationReport(data.Migrations, expected); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("finish SQL Server reference inspection: %w", err)
	}
	contents, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(out, append(contents, '\n'), 0644)
}

func migrationNames(result []byte) ([]string, error) {
	var report struct {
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
	if err := json.Unmarshal(result, &report); err != nil || !report.OK || report.Command != "db apply" {
		return nil, errors.New("official db apply did not report success")
	}
	var names []string
	for _, task := range report.Result.Tasks {
		if task.Kind == "migrations" && task.Connection == "main" {
			names = append(names, task.Executed...)
		}
	}
	if len(names) == 0 {
		return nil, errors.New("official db apply did not execute migrations on main")
	}
	return names, nil
}

func matchMigrationReport(ledger []snapshot.Migration, expected []string) error {
	if len(ledger) != len(expected) {
		return fmt.Errorf("migration ledger has %d entries, official db apply reported %d", len(ledger), len(expected))
	}
	for i, entry := range ledger {
		if entry.Name != expected[i] {
			return fmt.Errorf("migration ledger entry %d is %q, official db apply reported %q", i+1, entry.Name, expected[i])
		}
	}
	return nil
}
