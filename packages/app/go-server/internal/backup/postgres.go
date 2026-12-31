package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

func pgValues(c Connection) (host, port, user, mode string) {
	host, user, mode = c.Host, c.Username, c.TLSMode
	if host == "" {
		host = "127.0.0.1"
	}
	if user == "" {
		user = "postgres"
	}
	if mode == "" {
		mode = "disable"
	}
	port = strconv.Itoa(c.Port)
	if c.Port == 0 {
		port = "5432"
	}
	return
}

func postgresDB(c Connection) (*sql.DB, error) {
	host, port, user, mode := pgValues(c)
	values := url.Values{"host": {host}, "port": {port}, "dbname": {c.Database}, "user": {user}, "password": {c.Password}, "sslmode": {mode}, "connect_timeout": {"5"}, "application_name": {"nocobase-backup"}, "passfile": {"/dev/null"}}
	if c.TLSCAFile != "" {
		values.Set("sslrootcert", c.TLSCAFile)
	}
	// Explicit options pin the server and avoid resolving names through services.
	u := url.URL{Scheme: "postgres", Host: "localhost", RawQuery: strings.ReplaceAll(values.Encode(), "+", "%20")}
	cfg, err := pgx.ParseConfig(u.String())
	if err != nil {
		return nil, failure("BACKUP_INVALID_TARGET", "Invalid PostgreSQL connection options.", nil)
	}
	return stdlib.OpenDB(*cfg), nil
}

func postgresInfo(ctx context.Context, q queryer, schema string) (Server, error) {
	info := Server{Type: "postgres", Schema: schema}
	var versionNumber int
	err := q.QueryRowContext(ctx, `SELECT current_setting('server_version'),current_setting('server_version_num')::int,current_setting('server_encoding')`).Scan(&info.Version, &versionNumber, &info.Charset)
	info.MajorVersion = versionNumber / 10000
	if err != nil || schema == "" {
		return info, err
	}
	var exists bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname=$1)`, schema).Scan(&exists); err != nil {
		return info, err
	}
	if !exists {
		return info, failure("RESTORE_SERVER_MISMATCH", "The configured PostgreSQL schema does not exist.", nil)
	}
	return info, nil
}

func pgCommand(ctx context.Context, tool, fallback string, env []string, output io.Writer, args ...string) error {
	if tool == "" {
		tool = fallback
	}
	cmd := exec.CommandContext(ctx, tool, args...)
	cmd.Env = make([]string, 0, len(env)+2)
	// Avoid inherited libpq credentials, service aliases and client startup options.
	cmd.Env = append(cmd.Env, "PATH="+os.Getenv("PATH"), "LC_ALL=C")
	cmd.Env = append(cmd.Env, env...)
	cmd.Stdout = output
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return failure("BACKUP_CLIENT_MISSING", fallback+" is required for PostgreSQL backup operations.", nil)
		}
		return failure("BACKUP_CLIENT_FAILED", fmt.Sprintf("%s failed (%v).", fallback, err), nil)
	}
	return nil
}

func pgEnvironment(c Connection, dir string) ([]string, func(), error) {
	host, port, user, mode := pgValues(c)
	env := []string{"PGHOST=" + host, "PGPORT=" + port, "PGUSER=" + user, "PGDATABASE=" + c.Database, "PGSSLMODE=" + mode, "PGCONNECT_TIMEOUT=5", "PGAPPNAME=nocobase-backup"}
	if c.TLSCAFile != "" {
		env = append(env, "PGSSLROOTCERT="+c.TLSCAFile)
	}
	pass, err := os.CreateTemp(dir, ".pgpass-")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { _ = os.Remove(pass.Name()) }
	esc := strings.NewReplacer(`\`, `\\`, `:`, `\:`)
	if c.Password != "" {
		for _, value := range []string{host, user, c.Database, c.Password} {
			if strings.ContainsAny(value, "\r\n") {
				pass.Close()
				cleanup()
				return nil, nil, failure("BACKUP_INVALID_TARGET", "PostgreSQL credentials contain a line break.", nil)
			}
		}
		_, err = fmt.Fprintf(pass, "*:%s:%s:%s:%s\n", port, esc.Replace(c.Database), esc.Replace(user), esc.Replace(c.Password))
	}
	if err = errors.Join(err, pass.Close()); err != nil {
		cleanup()
		return nil, nil, err
	}
	return append(env, "PGPASSFILE="+pass.Name()), cleanup, nil
}

func snapshotPostgres(ctx context.Context, c Connection, file string, tools Tools, collect bool) (dbSnapshot, error) {
	db, err := postgresDB(c)
	if err != nil {
		return dbSnapshot{}, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return dbSnapshot{}, err
	}
	defer tx.Rollback()
	var token string
	var now time.Time
	if err := tx.QueryRowContext(ctx, `SELECT pg_export_snapshot(),statement_timestamp()`).Scan(&token, &now); err != nil {
		return dbSnapshot{}, err
	}
	var lsn string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(CASE WHEN pg_is_in_recovery() THEN pg_last_wal_replay_lsn() ELSE pg_current_wal_lsn() END::text,'')`).Scan(&lsn); err != nil {
		return dbSnapshot{}, err
	}
	info, err := postgresInfo(ctx, tx, c.Schema)
	if err != nil {
		return dbSnapshot{}, err
	}
	env, cleanup, err := pgEnvironment(c, filepath.Dir(file))
	if err != nil {
		return dbSnapshot{}, err
	}
	defer cleanup()
	dump, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return dbSnapshot{}, err
	}
	args := []string{"--format=custom", "--no-password", "--snapshot=" + token}
	if c.Schema != "" {
		args = append(args, "--schema="+quote(c.Schema), "--strict-names")
	}
	err = pgCommand(ctx, tools.PgDump, "pg_dump", env, dump, args...)
	if err = errors.Join(err, dump.Close()); err != nil {
		return dbSnapshot{}, err
	}
	return collectSnapshot(ctx, c, reader{tx, "postgres", c.Schema, c.MigrationSchema}, info, Snapshot{Time: now.UTC(), LSN: lsn}, collect)
}

func verifyPostgres(ctx context.Context, file, schema string, tools Tools) error {
	if schema == "" {
		return pgCommand(ctx, tools.PgRestore, "pg_restore", nil, nil, "--list", file)
	}
	// Listing only reads the table of contents. Rendering the schema applies strict matching.
	return pgCommand(ctx, tools.PgRestore, "pg_restore", nil, nil, "--schema-only", "--file=-", "--strict-names", "--schema="+schema, file)
}

func postgresIdle(ctx context.Context, c Connection) error {
	db, err := postgresDB(c)
	if err != nil {
		return err
	}
	defer db.Close()
	var busy bool
	err = db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_stat_activity a
  WHERE a.datname=current_database() AND a.pid<>pg_backend_pid() AND a.backend_type='client backend'
  AND ($1='' OR EXISTS (SELECT 1 FROM pg_catalog.pg_locks l JOIN pg_catalog.pg_class c ON c.oid=l.relation
    JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE l.pid=a.pid AND n.nspname=$1)))`, c.Schema).Scan(&busy)
	if err != nil {
		return failure("RESTORE_SESSION_CHECK_FAILED", "Could not check PostgreSQL sessions.", err)
	}
	if busy {
		return failure("RESTORE_APP_RUNNING", "Database sessions are still connected. Stop the application and disconnect clients.", nil)
	}
	return nil
}

func restorePostgres(ctx context.Context, c Connection, file string, tools Tools) error {
	db, err := postgresDB(c)
	if err != nil {
		return err
	}
	prefix, err := postgresClear(ctx, db, c.Schema)
	db.Close()
	if err != nil {
		return err
	}
	script, err := os.CreateTemp(filepath.Dir(file), ".restore-*.sql")
	if err != nil {
		return err
	}
	defer os.Remove(script.Name())
	args := []string{"--clean", "--if-exists", "--file=-"}
	if c.Schema != "" {
		args = append(args, "--schema="+c.Schema, "--strict-names", "--no-owner", "--no-privileges")
	}
	if _, err := io.WriteString(script, prefix); err != nil {
		script.Close()
		return err
	}
	err = pgCommand(ctx, tools.PgRestore, "pg_restore", nil, script, append(args, file)...)
	if err = errors.Join(err, script.Close()); err != nil {
		return err
	}
	env, cleanup, err := pgEnvironment(c, filepath.Dir(file))
	if err != nil {
		return err
	}
	defer cleanup()
	return pgCommand(ctx, tools.Psql, "psql", env, nil, "-X", "--no-password", "--set=ON_ERROR_STOP=1", "--single-transaction", "--file", script.Name())
}

func postgresClear(ctx context.Context, db *sql.DB, schema string) (string, error) {
	var script strings.Builder
	if schema == "" {
		info, err := postgresInfo(ctx, db, "")
		if err != nil {
			return "", err
		}
		rows, err := db.QueryContext(ctx, `SELECT nspname FROM pg_catalog.pg_namespace WHERE substr(nspname,1,3)<>'pg_' AND nspname<>'information_schema' ORDER BY nspname`)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return "", err
			}
			fmt.Fprintf(&script, "DROP SCHEMA %s CASCADE;\n", quote(name))
		}
		if err := rows.Err(); err != nil {
			return "", err
		}
		if info.MajorVersion >= 15 {
			script.WriteString("CREATE SCHEMA public AUTHORIZATION pg_database_owner;\nGRANT USAGE ON SCHEMA public TO PUBLIC;\n")
		} else {
			script.WriteString("CREATE SCHEMA public;\nGRANT ALL ON SCHEMA public TO PUBLIC;\n")
		}
		return script.String(), nil
	}
	var crossing bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_inherits i JOIN pg_catalog.pg_class p ON p.oid=i.inhparent JOIN pg_catalog.pg_class c ON c.oid=i.inhrelid JOIN pg_catalog.pg_namespace n ON n.oid=p.relnamespace WHERE n.nspname=$1 AND c.relnamespace<>p.relnamespace)`, schema).Scan(&crossing); err != nil {
		return "", err
	}
	if crossing {
		return "", failure("RESTORE_DATABASE_FAILED", "A partition is outside the backup schema.", nil)
	}
	rows, err := db.QueryContext(ctx, `SELECT c.relkind::text,c.relname FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relkind IN ('m','v','r','p','S') ORDER BY c.relname`, schema)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	groups := make(map[string][]string)
	for rows.Next() {
		var kind, name string
		if err := rows.Scan(&kind, &name); err != nil {
			return "", err
		}
		if kind == "p" {
			kind = "r"
		}
		groups[kind] = append(groups[kind], quote(schema)+"."+quote(name))
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	for _, group := range []struct{ kind, typ string }{{"m", "MATERIALIZED VIEW"}, {"v", "VIEW"}, {"r", "TABLE"}, {"S", "SEQUENCE"}} {
		if names := groups[group.kind]; len(names) > 0 {
			fmt.Fprintf(&script, "DROP %s IF EXISTS %s RESTRICT;\n", group.typ, strings.Join(names, ", "))
		}
	}
	return script.String(), nil
}
