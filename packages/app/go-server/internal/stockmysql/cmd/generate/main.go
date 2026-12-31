// Command generate extracts the stock schema and migration metadata after
// db apply --no-collections on a clean official Default template database.
// Generate the MariaDB baseline first, then extract the MySQL schema and verify
// that both engines have the same stock metadata.
//
//	go run ./internal/stockmysql/cmd/generate -cli /path/to/dist/cli/index.js -dsn-file /path/to/mariadb.dsn
//	go run ./internal/stockmysql/cmd/generate -cli /path/to/dist/cli/index.js -dsn-file /path/to/mysql.dsn -mysql-schema -out internal/stockmysql/mysql-schema.json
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
	"regexp"
	"slices"
	"strings"

	"github.com/go-sql-driver/mysql"

	"nocobase.local/server/internal/stockdb/snapshot"
)

func main() {
	cli := flag.String("cli", "", "path to the built official Default template dist/cli/index.js")
	dsnFile := flag.String("dsn-file", "", "file containing the private reference DSN")
	out := flag.String("out", "", "destination snapshot")
	mysqlSchema := flag.Bool("mysql-schema", false, "extract only native MySQL DDL and verify common metadata against the MariaDB baseline")
	const baselinePath = "internal/stockmysql/baseline.json"
	flag.Parse()
	if *out == "" {
		*out = baselinePath
		if *mysqlSchema {
			*out = "internal/stockmysql/mysql-schema.json"
		}
	}
	if *cli == "" || *dsnFile == "" || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	if err := generate(context.Background(), *cli, *dsnFile, *out, baselinePath, *mysqlSchema); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func generate(ctx context.Context, cli, dsnFile, out, baselinePath string, mysqlSchema bool) error {
	manifest, err := os.ReadFile(filepath.Join(filepath.Dir(cli), "..", "package.json"))
	if err != nil {
		return fmt.Errorf("read Default template deployment manifest: %w", err)
	}
	var app struct{ Name, Version string }
	if err := json.Unmarshal(manifest, &app); err != nil || app.Name != "@nocobase/app-template-default" || app.Version == "" {
		return fmt.Errorf("-cli must point to a built NocoBase Default template deployment")
	}
	raw, err := os.ReadFile(dsnFile)
	if err != nil {
		return fmt.Errorf("read reference DSN file: %w", err)
	}
	cfg, err := mysql.ParseDSN(strings.TrimSpace(string(raw)))
	if err != nil || cfg.DBName == "" {
		return fmt.Errorf("invalid reference DSN or missing database name")
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return fmt.Errorf("invalid reference connection settings")
	}
	db := sql.OpenDB(connector)
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("open reference session: connection failed")
	}
	defer conn.Close()
	var version string
	if err := conn.QueryRowContext(ctx, `SELECT VERSION()`).Scan(&version); err != nil {
		return fmt.Errorf("read reference server version: %w", err)
	}
	if mariaDB := strings.Contains(strings.ToLower(version), "mariadb"); mariaDB == mysqlSchema {
		return fmt.Errorf("extract the main baseline on MariaDB and use -mysql-schema on MySQL")
	}
	// Request backtick-quoted, full DDL regardless of DSN SQL modes.
	if _, err := conn.ExecContext(ctx, `SET SESSION sql_mode = '', SESSION sql_quote_show_create = 1`); err != nil {
		return fmt.Errorf("configure reference schema inspection: %w", err)
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return fmt.Errorf("begin read-only reference transaction: %w", err)
	}
	defer tx.Rollback()
	data, err := extract(ctx, tx, app.Version)
	if err != nil {
		return fmt.Errorf("extract official stock baseline: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("finish read-only reference transaction: %w", err)
	}
	var output any = data
	if mysqlSchema {
		if err := validateCommonMetadata(baselinePath, data); err != nil {
			return err
		}
		output = data.Schema
	}
	contents, err := json.MarshalIndent(output, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(out, append(contents, '\n'), 0644)
}

func validateCommonMetadata(path string, mysqlData snapshot.Snapshot) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read MariaDB baseline for metadata comparison: %w", err)
	}
	var mariaData snapshot.Snapshot
	if err := json.Unmarshal(raw, &mariaData); err != nil {
		return fmt.Errorf("decode MariaDB baseline for metadata comparison: %w", err)
	}
	if mariaData.Version != mysqlData.Version || mariaData.AppVersion != mysqlData.AppVersion ||
		mariaData.ConfigRevision != mysqlData.ConfigRevision || !slices.Equal(mariaData.Migrations, mysqlData.Migrations) ||
		!slices.Equal(mariaData.Collections, mysqlData.Collections) {
		return fmt.Errorf("MySQL reference migration and collection metadata differ from the MariaDB baseline")
	}
	return nil
}

var autoIncrement = regexp.MustCompile(` AUTO_INCREMENT=[0-9]+`)

func extractSchema(ctx context.Context, tx *sql.Tx) ([]snapshot.Object, error) {
	type table struct{ name, kind, engine string }
	tables, err := readRows(ctx, tx, `SELECT TABLE_NAME, TABLE_TYPE, COALESCE(ENGINE, '')
		FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE() ORDER BY BINARY TABLE_NAME`, func(row *sql.Rows) (table, error) {
		var value table
		err := row.Scan(&value.name, &value.kind, &value.engine)
		return value, err
	})
	if err != nil {
		return nil, err
	}
	type dependency struct{ child, parent, parentSchema string }
	dependencies, err := readRows(ctx, tx, `SELECT TABLE_NAME, REFERENCED_TABLE_NAME, UNIQUE_CONSTRAINT_SCHEMA
		FROM information_schema.REFERENTIAL_CONSTRAINTS WHERE CONSTRAINT_SCHEMA = DATABASE()`, func(row *sql.Rows) (dependency, error) {
		var value dependency
		err := row.Scan(&value.child, &value.parent, &value.parentSchema)
		return value, err
	})
	if err != nil {
		return nil, err
	}
	var database string
	if err := tx.QueryRowContext(ctx, `SELECT DATABASE()`).Scan(&database); err != nil {
		return nil, err
	}
	parents := make(map[string][]string)
	for _, dep := range dependencies {
		if dep.parentSchema != database {
			return nil, fmt.Errorf("table %q has a cross-database foreign key", dep.child)
		}
		if dep.child != dep.parent {
			parents[dep.child] = append(parents[dep.child], dep.parent)
		}
	}
	objects := make([]snapshot.Object, 0, len(tables))
	created := make(map[string]bool, len(tables))
	for len(created) < len(tables) {
		before := len(created)
		for _, table := range tables {
			if created[table.name] || !hasParents(created, parents[table.name]) {
				continue
			}
			if table.kind != "BASE TABLE" || table.engine != "InnoDB" {
				return nil, fmt.Errorf("unsupported schema object %q (%s %s)", table.name, table.kind, table.engine)
			}
			identifier := "`" + strings.ReplaceAll(table.name, "`", "``") + "`"
			var name, ddl string
			if err := tx.QueryRowContext(ctx, "SHOW CREATE TABLE "+identifier).Scan(&name, &ddl); err != nil {
				return nil, err
			}
			// SHOW CREATE includes the next runtime ID as a table option.
			// Column-level AUTO_INCREMENT declarations are schema and stay.
			end := strings.LastIndex(ddl, "\n) ")
			if end < 0 || !strings.HasPrefix(ddl, "CREATE TABLE "+identifier+" (") {
				return nil, fmt.Errorf("unexpected MariaDB DDL for table %q", table.name)
			}
			ddl = ddl[:end] + autoIncrement.ReplaceAllString(ddl[end:], "")
			objects = append(objects, snapshot.Object{Type: "table", Name: name, SQL: ddl})
			created[table.name] = true
		}
		if len(created) == before {
			return nil, fmt.Errorf("cyclic or unresolved MariaDB table dependencies")
		}
	}
	indexes, err := readRows(ctx, tx, `SELECT DISTINCT TABLE_NAME, INDEX_NAME
		FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = DATABASE() ORDER BY TABLE_NAME, INDEX_NAME`, func(row *sql.Rows) (snapshot.Object, error) {
		value := snapshot.Object{Type: "index"}
		err := row.Scan(&value.Table, &value.Name)
		return value, err
	})
	return append(objects, indexes...), err
}

func hasParents(created map[string]bool, parents []string) bool {
	for _, parent := range parents {
		if !created[parent] {
			return false
		}
	}
	return true
}

func extract(ctx context.Context, tx *sql.Tx, version string) (snapshot.Snapshot, error) {
	data := snapshot.Snapshot{Version: snapshot.Version, AppVersion: version}
	var err error
	data.Schema, err = extractSchema(ctx, tx)
	if err != nil {
		return data, err
	}
	data.Migrations, err = readRows(ctx, tx, "SELECT `id`, `package_name`, `name`, `batch`, `checksum` FROM `__nocobase_migrations` ORDER BY `id`", func(rows *sql.Rows) (snapshot.Migration, error) {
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
	// Read only migration-owned rows. In particular, seed history, default
	// users, and all other runtime state remain outside the baseline.
	data.Collections, err = readRows(ctx, tx, "SELECT `name`, `document`, `revision` FROM `__nocobase_collection_metadata` ORDER BY BINARY `name`", func(rows *sql.Rows) (snapshot.Collection, error) {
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
	if err := tx.QueryRowContext(ctx, "SELECT `revision` FROM `config_meta` WHERE `id` = 'store'").Scan(&data.ConfigRevision); err != nil {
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
