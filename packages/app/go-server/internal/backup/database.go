package backup

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"modernc.org/sqlite"

	"nocobase.local/server/internal/backup/lease"
)

type sqliteConnectorConfig string

func (s sqliteConnectorConfig) Connect(ctx context.Context) (driver.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.Driver().Open(string(s))
}
func (s sqliteConnectorConfig) Driver() driver.Driver { return &sqlite.Driver{} }
func sqliteConnector(file, mode string) driver.Connector {
	return sqliteConnectorConfig(sqliteURI(file, mode))
}
func sqliteURI(file, mode string) string {
	return (&url.URL{Scheme: "file", Path: file, RawQuery: "mode=" + mode}).String()
}

func sqliteCopy(ctx context.Context, source, destination string) (err error) {
	db := sql.OpenDB(sqliteConnector(source, "ro"))
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	return conn.Raw(func(raw any) (err error) {
		b, err := raw.(interface {
			NewBackup(string) (*sqlite.Backup, error)
		}).NewBackup(sqliteURI(destination, "rwc"))
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, b.Finish()) }()
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			more, err := b.Step(128)
			if lease.Busy(err) {
				timer := time.NewTimer(25 * time.Millisecond)
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
				}
				continue
			}
			if err != nil || !more {
				return err
			}
		}
	})
}

func sqliteInfo(ctx context.Context, db queryer) (Server, error) {
	var result Server
	if err := db.QueryRowContext(ctx, "SELECT sqlite_version()").Scan(&result.Version); err != nil {
		return result, err
	}
	if err := db.QueryRowContext(ctx, "PRAGMA encoding").Scan(&result.Charset); err != nil {
		return result, err
	}
	result.Type, result.MajorVersion = "sqlite", major(result.Version)
	return result, nil
}

func major(version string) int {
	first, _, _ := strings.Cut(version, ".")
	number, _ := strconv.Atoi(first)
	return number
}

type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type reader struct {
	db                               queryer
	dialect, schema, migrationSchema string
}

func quote(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }

func (r reader) history(ctx context.Context, table string) ([]Migration, error) {
	if table == "" {
		table = "__nocobase_migrations"
	}
	schema := r.migrationSchema
	if schema == "" {
		schema = r.schema
	}
	if schema == "" {
		schema = "public"
	}
	exists, err := r.hasTable(ctx, schema, table)
	result := []Migration{}
	if err != nil || !exists {
		return result, err
	}
	rows, err := r.db.QueryContext(ctx, `SELECT package_name,name,checksum FROM `+r.relation(schema, table)+` ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var m Migration
		if err := rows.Scan(&m.PackageName, &m.Name, &m.Checksum); err != nil {
			return nil, err
		}
		result = append(result, m)
	}
	return result, rows.Err()
}

func (r reader) hasTable(ctx context.Context, schema, table string) (bool, error) {
	var exists bool
	var err error
	if r.dialect == "sqlite" {
		err = r.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM main.sqlite_schema WHERE type='table' AND name=?)`, table).Scan(&exists)
	} else if r.dialect == "mysql" {
		err = r.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_schema=? AND table_name=? AND table_type='BASE TABLE')`, schema, table).Scan(&exists)
	} else {
		err = r.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_schema=$1 AND table_name=$2 AND table_type='BASE TABLE')`, schema, table).Scan(&exists)
	}
	return exists, err
}
func (r reader) relation(schema, table string) string {
	if r.dialect == "sqlite" {
		schema = "main"
	}
	return r.identifier(schema) + "." + r.identifier(table)
}

func (r reader) identifier(name string) string {
	if r.dialect == "mysql" {
		return mysqlQuote(name)
	}
	return quote(name)
}

type fileTable struct{ schema, table, diskColumn, keyColumn, disk, prefix string }

func (r reader) referenceTables(ctx context.Context) ([]fileTable, error) {
	var rows *sql.Rows
	var err error
	if r.dialect == "sqlite" {
		rows, err = r.db.QueryContext(ctx, `SELECT 'main', s.name FROM main.sqlite_schema AS s, pragma_table_info(s.name) AS p WHERE s.type='table' AND substr(s.name,1,7)<>'sqlite_' AND p.name IN ('disk','key') GROUP BY s.name HAVING count(*)=2 ORDER BY s.name`)
	} else if r.dialect == "mysql" {
		rows, err = r.db.QueryContext(ctx, `SELECT c.table_schema, c.table_name FROM information_schema.columns c JOIN information_schema.tables t USING (table_schema,table_name) WHERE t.table_type='BASE TABLE' AND c.table_schema=? AND c.column_name IN ('disk','key') GROUP BY c.table_schema,c.table_name HAVING count(*)=2 ORDER BY c.table_name`, r.schema)
	} else {
		rows, err = r.db.QueryContext(ctx, `SELECT c.table_schema, c.table_name FROM information_schema.columns c JOIN information_schema.tables t USING (table_schema,table_name) WHERE t.table_type='BASE TABLE' AND c.table_schema NOT IN ('information_schema','pg_catalog') AND ($1='' OR c.table_schema=$1) AND c.column_name IN ('disk','key') GROUP BY c.table_schema,c.table_name HAVING count(*)=2 ORDER BY c.table_schema,c.table_name`, r.schema)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []fileTable
	for rows.Next() {
		entry := fileTable{diskColumn: "disk", keyColumn: "key"}
		if err := rows.Scan(&entry.schema, &entry.table); err != nil {
			return nil, err
		}
		result = append(result, entry)
	}
	return result, rows.Err()
}

func (r reader) references(ctx context.Context, configured []FileReferenceSource) ([]FileReference, error) {
	tables, err := r.referenceTables(ctx)
	if err != nil {
		return nil, err
	}
	for _, source := range configured {
		schema := source.Schema
		if schema == "" {
			schema = r.migrationSchema
		}
		if schema == "" {
			schema = r.schema
		}
		if schema == "" {
			schema = "public"
		}
		if (r.dialect == "postgres" || r.dialect == "mysql") && r.schema != "" && schema != r.schema {
			return nil, failure("BACKUP_INVALID_TARGET", "A file reference is outside the backup schema.", nil)
		}
		exists, err := r.hasTable(ctx, schema, source.Table)
		if err != nil {
			return nil, err
		}
		if exists {
			tables = append(tables, fileTable{schema, source.Table, source.DiskColumn, source.KeyColumn, source.Disk, source.KeyPrefix})
		}
	}
	var result []FileReference
	for _, table := range tables {
		refs, err := r.readFileTable(ctx, table)
		if err != nil {
			return nil, err
		}
		result = append(result, refs...)
	}
	return result, nil
}
func (r reader) readFileTable(ctx context.Context, table fileTable) ([]FileReference, error) {
	projection := r.identifier(table.keyColumn)
	if table.diskColumn != "" {
		projection += "," + r.identifier(table.diskColumn)
	}
	rows, err := r.db.QueryContext(ctx, "SELECT "+projection+" FROM "+r.relation(table.schema, table.table))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var types []*sql.ColumnType
	if r.dialect == "mysql" {
		types, err = rows.ColumnTypes()
		if err != nil {
			return nil, err
		}
	}
	var result []FileReference
	for rows.Next() {
		var keyValue, diskValue any
		diskValue = table.disk
		dest := []any{&keyValue}
		if table.diskColumn != "" {
			dest = append(dest, &diskValue)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		if len(types) > 0 {
			keyValue = mysqlTextValue(keyValue, types[0])
			if table.diskColumn != "" {
				diskValue = mysqlTextValue(diskValue, types[1])
			}
		}
		if err := appendReference(&result, keyValue, diskValue, table.prefix); err != nil {
			return nil, err
		}
	}
	return result, rows.Err()
}

func appendReference(result *[]FileReference, keyValue, diskValue any, prefix string) error {
	key, keyOK := keyValue.(string)
	disk, diskOK := diskValue.(string)
	if !keyOK || !diskOK || key == "" || disk == "" {
		return nil
	}
	if prefix != "" {
		key = strings.TrimRight(prefix, "/") + "/" + key
	}
	if !safeDrivePath(key) || !validName(disk) {
		return failure("BACKUP_UNSAFE_PATH", "A file reference contains an unsafe path.", nil)
	}
	*result = append(*result, FileReference{Disk: disk, Key: key})
	return nil
}

func probe(ctx context.Context, c Connection) (Server, error) {
	switch c.Dialect {
	case "sqlite":
		db := sql.OpenDB(sqliteConnector(c.Filename, "ro"))
		defer db.Close()
		return sqliteInfo(ctx, db)
	case "postgres":
		db, err := postgresDB(c)
		if err != nil {
			return Server{}, err
		}
		defer db.Close()
		return postgresInfo(ctx, db, c.Schema)
	case "mysql":
		db, err := mysqlDB(c)
		if err != nil {
			return Server{}, err
		}
		defer db.Close()
		return mysqlInfo(ctx, db)
	default:
		return Server{}, unsupported(c.Dialect)
	}
}

func snapshotDatabase(ctx context.Context, c Connection, file string, tools Tools, collect, online bool) (dbSnapshot, error) {
	switch c.Dialect {
	case "sqlite":
		now := time.Now().UTC()
		// Precreate with private permissions; SQLite opens an existing target file.
		created, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return dbSnapshot{}, err
		}
		if err := created.Close(); err != nil {
			return dbSnapshot{}, err
		}
		if err := sqliteCopy(ctx, c.Filename, file); err != nil {
			return dbSnapshot{}, err
		}
		db := sql.OpenDB(sqliteConnector(file, "ro"))
		defer db.Close()
		server, err := sqliteInfo(ctx, db)
		if err != nil {
			return dbSnapshot{}, err
		}
		return collectSnapshot(ctx, c, reader{db: db, dialect: "sqlite"}, server, Snapshot{Time: now}, collect)
	case "postgres":
		return snapshotPostgres(ctx, c, file, tools, collect)
	case "mysql":
		return snapshotMySQL(ctx, c, file, tools, collect, online)
	default:
		return dbSnapshot{}, unsupported(c.Dialect)
	}
}

type dbSnapshot struct {
	server     Server
	snapshot   Snapshot
	migrations []Migration
	references []FileReference
}

func collectSnapshot(ctx context.Context, c Connection, r reader, server Server, snapshot Snapshot, collect bool) (dbSnapshot, error) {
	result := dbSnapshot{server: server, snapshot: snapshot}
	if !collect {
		return result, nil
	}
	var err error
	result.migrations, err = r.history(ctx, c.MigrationTable)
	if err != nil {
		return dbSnapshot{}, err
	}
	result.references, err = r.references(ctx, c.FileReferences)
	return result, err
}

func verifyDump(ctx context.Context, file string, server Server, tools Tools) error {
	switch server.Type {
	case "sqlite":
		db := sql.OpenDB(sqliteConnector(file, "ro"))
		defer db.Close()
		rows, err := db.QueryContext(ctx, "PRAGMA integrity_check")
		if err != nil {
			return failure("BACKUP_SQLITE_INTEGRITY", "SQLite integrity_check failed for the backup.", err)
		}
		defer rows.Close()
		if rows.Next() {
			var result string
			if err := rows.Scan(&result); err == nil && result == "ok" && !rows.Next() {
				return rows.Err()
			}
		}
		return failure("BACKUP_SQLITE_INTEGRITY", "SQLite integrity_check failed for the backup.", rows.Err())
	case "postgres":
		return verifyPostgres(ctx, file, server.Schema, tools)
	case "mysql", "mariadb":
		return verifyMySQLDump(file)
	default:
		return unsupported(server.Type)
	}
}

func restoreDatabase(ctx context.Context, c Connection, file string, tools Tools) error {
	switch c.Dialect {
	case "sqlite":
		return sqliteCopy(ctx, file, c.Filename)
	case "postgres":
		return restorePostgres(ctx, c, file, tools)
	case "mysql":
		return restoreMySQL(ctx, c, file, tools)
	default:
		return unsupported(c.Dialect)
	}
}

func liveReferences(ctx context.Context, c Connection) ([]FileReference, error) {
	var db *sql.DB
	var err error
	switch c.Dialect {
	case "sqlite":
		db = sql.OpenDB(sqliteConnector(c.Filename, "ro"))
	case "postgres":
		db, err = postgresDB(c)
	case "mysql":
		db, err = mysqlDB(c)
		c.Schema = c.Database
	default:
		return nil, unsupported(c.Dialect)
	}
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return (reader{db: db, dialect: c.Dialect, schema: c.Schema, migrationSchema: c.MigrationSchema}).references(ctx, c.FileReferences)
}

func databaseFile(root, file string) string {
	if file == ":memory:" || filepath.IsAbs(file) {
		return file
	}
	return filepath.Join(root, file)
}

func unsupported(dialect string) error {
	return failure("BACKUP_DIALECT_UNSUPPORTED", fmt.Sprintf("The backup dialect %q is unsupported.", dialect), nil)
}
