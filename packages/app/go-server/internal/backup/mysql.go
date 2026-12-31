package backup

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/go-sql-driver/mysql"
	"golang.org/x/sys/unix"
)

func mysqlEndpoint(c Connection) (string, int) {
	host, port := strings.Trim(c.Host, "[]"), c.Port
	if host == "" {
		host = "127.0.0.1"
	}
	if port == 0 {
		port = 3306
	}
	return host, port
}

func mysqlQuote(name string) string { return "`" + strings.ReplaceAll(name, "`", "``") + "`" }

func mysqlDB(c Connection) (*sql.DB, error) {
	if err := mysqlValidateValues(c); err != nil {
		return nil, err
	}
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd, cfg.DBName = c.Username, c.Password, c.Database
	cfg.Timeout = 10 * time.Second
	cfg.Logger = log.New(io.Discard, "", 0)
	host, port := mysqlEndpoint(c)
	cfg.Net, cfg.Addr = "tcp", net.JoinHostPort(host, strconv.Itoa(port))
	if c.SocketPath != "" {
		cfg.Net, cfg.Addr = "unix", c.SocketPath
	}
	if c.TLSMode != "" {
		cfg.TLS = &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12, InsecureSkipVerify: c.TLSMode == "require"}
		if c.TLSCAFile != "" {
			pem, err := os.ReadFile(c.TLSCAFile)
			if err != nil {
				return nil, err
			}
			cfg.TLS.RootCAs = x509.NewCertPool()
			if !cfg.TLS.RootCAs.AppendCertsFromPEM(pem) {
				return nil, problem("BACKUP_INVALID_TARGET", "The MySQL TLS CA file contains no certificates.")
			}
		}
	}
	if err := cfg.Apply(mysql.Charset("utf8mb4", "utf8mb4_unicode_ci")); err != nil {
		return nil, err
	}
	if cfg.TLS == nil && cfg.Passwd != "" && !c.AllowPublicKeyRetrieval {
		dialer := net.Dialer{Timeout: cfg.Timeout}
		cfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			return &mysqlAuthConnection{Conn: conn, input: bufio.NewReader(conn)}, nil
		}
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(connector), nil
}

// The driver retrieves an unconfigured RSA key during plaintext authentication.
// Inspect only handshake packets to enforce the application's explicit opt-in.
// TLS connections and post-authentication traffic use the unmodified protocol.
type mysqlAuthConnection struct {
	net.Conn
	input         *bufio.Reader
	packet        []byte
	authenticated bool
}

func (c *mysqlAuthConnection) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(c.packet) == 0 {
		if c.authenticated {
			return c.input.Read(p)
		}
		header, err := c.input.Peek(4)
		if err != nil {
			return 0, err
		}
		size := int(header[0]) | int(header[1])<<8 | int(header[2])<<16
		// Authentication packets fit in a single frame. Reject continued
		// packets so an untrusted key cannot straddle two frame boundaries.
		if size == 0xffffff {
			return 0, mysql.ErrMalformPkt
		}
		packet := make([]byte, 4+size)
		if _, err := io.ReadFull(c.input, packet); err != nil {
			return 0, err
		}
		if bytes.Contains(packet[4:], []byte("-----BEGIN PUBLIC KEY-----")) {
			return 0, problem("BACKUP_MYSQL_PUBLIC_KEY_RETRIEVAL_DISABLED", "MySQL requires TLS or explicitly enabled public key retrieval for this account.")
		}
		c.authenticated = size > 0 && packet[4] == 0
		c.packet = packet
	}
	n := copy(p, c.packet)
	c.packet = c.packet[n:]
	return n, nil
}

func mysqlInfo(ctx context.Context, db queryer) (Server, error) {
	var server Server
	var casing int
	if err := db.QueryRowContext(ctx, "SELECT VERSION(), @@character_set_database, @@lower_case_table_names").Scan(&server.Version, &server.Charset, &casing); err != nil {
		return Server{}, err
	}
	server.Type = "mysql"
	version := server.Version
	if strings.Contains(strings.ToLower(version), "mariadb") {
		server.Type = "mariadb"
		version = strings.TrimPrefix(version, "5.5.5-")
	}
	server.MajorVersion, server.LowerCaseTableNames = major(version), &casing
	return server, nil
}

func mysqlTextValue(value any, column *sql.ColumnType) any {
	if raw, ok := value.([]byte); ok {
		switch column.DatabaseTypeName() {
		case "CHAR", "VARCHAR", "TEXT", "TINYTEXT", "MEDIUMTEXT", "LONGTEXT", "ENUM", "SET", "JSON", "DECIMAL", "UNSIGNED DECIMAL":
			return string(raw)
		}
	}
	return value
}

func mysqlValidateValues(c Connection) error {
	for _, value := range []string{c.Username, c.Password, c.Host, c.SocketPath, c.TLSCAFile} {
		if strings.ContainsAny(value, "\r\n\x00") {
			return problem("BACKUP_INVALID_TARGET", "A MySQL connection value contains a line break or NUL.")
		}
	}
	return nil
}

func mysqlDefaults(c Connection, server Server, dir string) (string, func(), error) {
	file, err := os.CreateTemp(dir, ".mysql-client-*.cnf")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.Remove(file.Name()) }
	quoteValue := func(value string) string {
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value) + `"`
	}
	var options strings.Builder
	fmt.Fprintf(&options, "[client]\nuser=%s\npassword=%s\ndefault-character-set=utf8mb4\n", quoteValue(c.Username), quoteValue(c.Password))
	if c.SocketPath != "" {
		fmt.Fprintf(&options, "protocol=socket\nsocket=%s\n", quoteValue(c.SocketPath))
	} else {
		host, port := mysqlEndpoint(c)
		fmt.Fprintf(&options, "protocol=tcp\nhost=%s\nport=%d\n", quoteValue(host), port)
	}
	if server.Type == "mariadb" {
		switch c.TLSMode {
		case "require":
			options.WriteString("ssl\nssl-verify-server-cert=0\n")
		case "verify-full":
			options.WriteString("ssl\nssl-verify-server-cert=1\n")
		default:
			options.WriteString("skip-ssl\n")
		}
	} else {
		switch c.TLSMode {
		case "require":
			options.WriteString("ssl-mode=REQUIRED\n")
		case "verify-full":
			options.WriteString("ssl-mode=VERIFY_IDENTITY\n")
		default:
			options.WriteString("ssl-mode=DISABLED\n")
			if c.AllowPublicKeyRetrieval && c.SocketPath == "" {
				options.WriteString("get-server-public-key\n")
			}
		}
	}
	if c.TLSCAFile != "" {
		fmt.Fprintf(&options, "ssl-ca=%s\n", quoteValue(c.TLSCAFile))
	}
	_, err = file.WriteString(options.String())
	if err = errors.Join(err, file.Close()); err != nil {
		cleanup()
		return "", nil, err
	}
	return "--defaults-file=" + file.Name(), cleanup, nil
}

var mysqlExportDenied = regexp.MustCompile(`(?i)(?:command denied to user|access denied.*(?:privilege|to database)|you need \(at least one of\) the).*\((?:1044|1142|1227|1370)\)|insufficient privileges to SHOW CREATE`)
var mysqlCompletion = regexp.MustCompile(`(?:^|\n)-- Dump completed on \d{4}-\d{2}-\d{2}\s+\d{1,2}:\d{2}:\d{2}\s*$`)

type mysqlDiagnostic struct{ tail []byte }

func (d *mysqlDiagnostic) Write(p []byte) (int, error) {
	const limit = 16384
	if len(p) >= limit {
		d.tail = append(d.tail[:0], p[len(p)-limit:]...)
	} else {
		if excess := len(d.tail) + len(p) - limit; excess > 0 {
			d.tail = d.tail[:copy(d.tail, d.tail[excess:])]
		}
		d.tail = append(d.tail, p...)
	}
	return len(p), nil
}

func mysqlCommand(ctx context.Context, tool, fallback, defaults string, input, output *os.File, args ...string) error {
	if tool == "" {
		tool = fallback
	}
	command := exec.CommandContext(ctx, tool, append([]string{defaults}, args...)...)
	// Do not inherit database client options or select the user's MySQL login path.
	for _, env := range os.Environ() {
		key, _, _ := strings.Cut(env, "=")
		key = strings.ToUpper(key)
		if !strings.HasPrefix(key, "MYSQL") && !strings.HasPrefix(key, "MARIADB") && !strings.HasPrefix(key, "PG") && !strings.HasPrefix(key, "KINGBASE_") && key != "LC_ALL" {
			command.Env = append(command.Env, env)
		}
	}
	command.Env = append(command.Env, "LC_ALL=C", "MYSQL_TEST_LOGIN_FILE="+strings.TrimPrefix(defaults, "--defaults-file=")+".login")
	if input != nil {
		command.Stdin = input
	}
	if output != nil {
		command.Stdout = output
	}
	var diagnostic mysqlDiagnostic
	command.Stderr = &diagnostic
	err := command.Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	details := map[string]any{"tool": filepath.Base(tool)}
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return &Error{Code: "BACKUP_CLIENT_MISSING", Message: "A required database client executable could not be found.", Details: details}
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if exit.ExitCode() < 0 {
			if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
				details["signal"] = unix.SignalName(status.Signal())
			}
			return &Error{Code: "BACKUP_CLIENT_INTERRUPTED", Message: "A database client was interrupted.", Details: details}
		}
		details["exitCode"] = exit.ExitCode()
	}
	if output != nil && mysqlExportDenied.Match(diagnostic.tail) {
		return &Error{Code: "BACKUP_EXPORT_DENIED", Message: "The database account cannot export this database.", Details: details}
	}
	if err != nil {
		return &Error{Code: "BACKUP_CLIENT_FAILED", Message: "A database client did not complete successfully.", Details: details}
	}
	return nil
}

func verifyMySQLDump(file string) error {
	input, err := os.Open(file)
	if err != nil {
		return err
	}
	defer input.Close()
	info, err := input.Stat()
	if err != nil {
		return err
	}
	chunk := make([]byte, min(info.Size(), 8192))
	if _, err := input.ReadAt(chunk, info.Size()-int64(len(chunk))); err != nil {
		return err
	}
	if !mysqlCompletion.Match(chunk) {
		return problem("BACKUP_MYSQL_INCOMPLETE", "The MySQL dump is missing its completion marker.")
	}
	return nil
}

func snapshotMySQL(ctx context.Context, c Connection, file string, tools Tools, collect, online bool) (dbSnapshot, error) {
	db, err := mysqlDB(c)
	if err != nil {
		return dbSnapshot{}, err
	}
	defer db.Close()
	server, err := mysqlInfo(ctx, db)
	if err != nil {
		return dbSnapshot{}, err
	}
	nonTransactional, err := mysqlStrings(ctx, db, `SELECT TABLE_NAME FROM information_schema.tables WHERE TABLE_SCHEMA = ? AND TABLE_TYPE = 'BASE TABLE' AND ENGINE <> 'InnoDB' ORDER BY TABLE_NAME`, c.Database)
	if err != nil {
		return dbSnapshot{}, err
	}
	if online && len(nonTransactional) > 0 {
		return dbSnapshot{}, &Error{Code: "BACKUP_NON_TRANSACTIONAL_TABLES", Message: "Stop the application before backing up non-InnoDB tables.", Details: map[string]any{"connection": c.Name, "tables": nonTransactional}}
	}
	defaults, cleanup, err := mysqlDefaults(c, server, filepath.Dir(file))
	if err != nil {
		return dbSnapshot{}, err
	}
	defer cleanup()
	var timestamp string
	if err := db.QueryRowContext(ctx, `SELECT DATE_FORMAT(UTC_TIMESTAMP(6), '%Y-%m-%dT%H:%i:%s.%fZ')`).Scan(&timestamp); err != nil {
		return dbSnapshot{}, err
	}
	snapshotTime, err := time.Parse(time.RFC3339Nano, timestamp)
	if err != nil {
		return dbSnapshot{}, err
	}
	lock := "--single-transaction"
	if len(nonTransactional) > 0 {
		lock = "--lock-tables"
	}
	args := []string{lock, "--routines", "--triggers", "--events", "--hex-blob", "--no-tablespaces", "--complete-insert"}
	tool, fallback := tools.MariadbDump, "mariadb-dump"
	if server.Type == "mysql" {
		tool, fallback = tools.MysqlDump, "mysqldump"
		args = append(args, "--set-gtid-purged=OFF")
	}
	out, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return dbSnapshot{}, err
	}
	err = mysqlCommand(ctx, tool, fallback, defaults, nil, out, append(args, "--", c.Database)...)
	if err = errors.Join(err, out.Close()); err != nil {
		return dbSnapshot{}, err
	}
	if err := verifyMySQLDump(file); err != nil {
		return dbSnapshot{}, err
	}
	result := dbSnapshot{server: server, snapshot: Snapshot{Time: snapshotTime}}
	if collect {
		err = collectMySQLDump(ctx, c, file, &result)
	}
	return result, err
}

func mysqlStrings(ctx context.Context, db queryer, statement, schema string) ([]string, error) {
	rows, err := db.QueryContext(ctx, statement, schema)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

func mysqlIdle(ctx context.Context, c Connection) error {
	db, err := mysqlDB(c)
	if err == nil {
		defer db.Close()
		var busy bool
		err = db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.PROCESSLIST WHERE DB = DATABASE() AND ID <> CONNECTION_ID() AND COMMAND NOT IN ('Daemon', 'Binlog Dump', 'Binlog Dump GTID'))`).Scan(&busy)
		if err == nil && busy {
			return &Error{Code: "RESTORE_APP_RUNNING", Message: "Database sessions are still connected. Stop the application and disconnect clients.", Details: map[string]any{"connection": c.Name}}
		}
	}
	if err != nil {
		return operationError(err, "RESTORE_SESSION_CHECK_FAILED", "Database sessions could not be inspected.")
	}
	return nil
}

func restoreMySQL(ctx context.Context, c Connection, file string, tools Tools) error {
	db, err := mysqlDB(c)
	if err != nil {
		return err
	}
	defer db.Close()
	server, err := mysqlInfo(ctx, db)
	if err != nil {
		return err
	}
	prefix, err := mysqlClear(ctx, db, c.Database)
	if err != nil {
		return err
	}
	defaults, cleanup, err := mysqlDefaults(c, server, filepath.Dir(file))
	if err != nil {
		return err
	}
	defer cleanup()
	dump, err := os.Open(file)
	if err != nil {
		return err
	}
	defer dump.Close()
	script, err := os.CreateTemp(filepath.Dir(file), ".mysql-restore-*.sql")
	if err != nil {
		return err
	}
	defer os.Remove(script.Name())
	defer script.Close()
	if _, err := io.Copy(script, mysqlRestoreInput{ctx, io.MultiReader(bytes.NewReader(prefix), dump)}); err != nil {
		return err
	}
	if _, err := script.Seek(0, io.SeekStart); err != nil {
		return err
	}
	tool, fallback := tools.Mariadb, "mariadb"
	if server.Type == "mysql" {
		tool, fallback = tools.Mysql, "mysql"
	}
	return mysqlCommand(ctx, tool, fallback, defaults, script, nil, "--binary-mode", "--database="+c.Database)
}

type mysqlRestoreInput struct {
	ctx   context.Context
	input io.Reader
}

func (r mysqlRestoreInput) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.input.Read(p)
}

func mysqlClear(ctx context.Context, db queryer, schema string) ([]byte, error) {
	var script bytes.Buffer
	script.WriteString("SET FOREIGN_KEY_CHECKS=0;\n")
	for _, object := range []struct{ kind, query string }{
		{"EVENT", "SELECT EVENT_NAME FROM information_schema.events WHERE EVENT_SCHEMA = ?"},
		{"VIEW", "SELECT TABLE_NAME FROM information_schema.tables WHERE TABLE_SCHEMA = ? AND TABLE_TYPE = 'VIEW'"},
		{"SEQUENCE", "SELECT TABLE_NAME FROM information_schema.tables WHERE TABLE_SCHEMA = ? AND TABLE_TYPE = 'SEQUENCE'"},
		{"TABLE", "SELECT TABLE_NAME FROM information_schema.tables WHERE TABLE_SCHEMA = ? AND TABLE_TYPE NOT IN ('VIEW','SEQUENCE')"},
		{"FUNCTION", "SELECT ROUTINE_NAME FROM information_schema.routines WHERE ROUTINE_SCHEMA = ? AND ROUTINE_TYPE = 'FUNCTION'"},
		{"PROCEDURE", "SELECT ROUTINE_NAME FROM information_schema.routines WHERE ROUTINE_SCHEMA = ? AND ROUTINE_TYPE = 'PROCEDURE'"},
	} {
		names, err := mysqlStrings(ctx, db, object.query, schema)
		if err != nil {
			return nil, err
		}
		for _, name := range names {
			fmt.Fprintf(&script, "DROP %s IF EXISTS %s.%s;\n", object.kind, mysqlQuote(schema), mysqlQuote(name))
		}
	}
	script.WriteString("SET FOREIGN_KEY_CHECKS=1;\n")
	return script.Bytes(), nil
}
