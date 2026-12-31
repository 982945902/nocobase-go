package database

import (
	"context"
	"crypto/tls"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/stdlib"
	mssql "github.com/microsoft/go-mssqldb"
	"github.com/microsoft/go-mssqldb/msdsn"
	goora "github.com/sijms/go-ora/v2"
	"modernc.org/sqlite"
)

func (c *connection) configureSQLite(o connectionOptions, storageDir string) error {
	var options struct {
		ReadOnly, FileMustExist, Verbose bool
		Timeout                          *int64
	}
	if err := o.readDriverOptions(&options, "readonly", "fileMustExist", "verbose", "timeout"); err != nil {
		return err
	}
	filename := orDefault(o.Database, o.Filename)
	if strings.TrimSpace(filename) == "" || strings.ContainsRune(filename, 0) {
		return errors.New("SQLite filename must be non-empty and valid")
	}
	if o.tlsEnabled() {
		return errors.New("SQLite does not support SSL")
	}
	q := url.Values{}
	busyTimeout := int64(5000)
	if options.Timeout != nil {
		busyTimeout = *options.Timeout
	}
	if busyTimeout < 0 || busyTimeout > 1<<31-1 {
		return errors.New("invalid SQLite driverOptions.timeout")
	}
	q.Add("_pragma", "busy_timeout("+strconv.FormatInt(busyTimeout, 10)+")")
	q.Add("_pragma", "foreign_keys(1)")
	dsn := url.URL{Scheme: "file"}
	if filename == ":memory:" {
		if options.ReadOnly || options.FileMustExist {
			return errors.New("private in-memory SQLite requires writable storage")
		}
		dsn.Opaque = filename
	} else {
		if !filepath.IsAbs(filename) {
			filename = filepath.Join(storageDir, filename)
		}
		filename, err := filepath.Abs(filename)
		if err != nil {
			return errors.New("invalid SQLite filename")
		}
		dsn.Path = filepath.ToSlash(filename)
		if !strings.HasPrefix(dsn.Path, "/") {
			dsn.Path = "/" + dsn.Path
		}
		switch {
		case options.ReadOnly:
			q.Set("mode", "ro")
		case options.FileMustExist:
			q.Set("mode", "rw")
		default:
			c.directory = filepath.Dir(filename)
		}
	}
	dsn.RawQuery = q.Encode()
	connector, err := sqlite.NewConnector(dsn.String())
	if err != nil {
		return errors.New("invalid SQLite connection options")
	}
	c.connector = connector
	return nil
}

func postgresConnector(o connectionOptions) (driver.Connector, error) {
	var options struct {
		ApplicationName         string `json:"application_name"`
		StatementTimeout        *int64 `json:"statement_timeout"`
		ConnectionTimeoutMillis *int64
	}
	if err := o.readDriverOptions(&options, "application_name", "statement_timeout", "connectionTimeoutMillis"); err != nil {
		return nil, err
	}
	if strings.ContainsRune(options.ApplicationName, 0) {
		return nil, errors.New("invalid PostgreSQL application name")
	}
	host, port, err := o.endpoint(5432, true)
	if err != nil {
		return nil, err
	}
	serverName := host
	if strings.HasPrefix(host, "/") {
		serverName = ""
	}
	tlsConfig, err := o.tlsConfig(serverName)
	if err != nil {
		return nil, err
	}
	searchPath, err := postgresSearchPath(o.Schema)
	if err != nil {
		return nil, err
	}
	timeout, err := durationOption("connectionTimeoutMillis", options.ConnectionTimeoutMillis)
	if err != nil {
		return nil, err
	}
	username := orDefault(o.Username, "postgres")
	q := url.Values{
		"host": {host}, "port": {strconv.Itoa(port)}, "sslmode": {"disable"},
		"passfile": {""}, "dbname": {orDefault(o.Database, "app")},
		"target_session_attrs": {"any"},
	}
	// The libpq URL grammar decodes percent escapes but preserves literal plus signs.
	dsn := url.URL{Scheme: "postgres", Host: "localhost", User: url.UserPassword(username, o.Password), RawQuery: strings.ReplaceAll(q.Encode(), "+", "%20")}
	cfg, err := pgx.ParseConfigWithOptions(dsn.String(), pgx.ParseConfigOptions{
		ParseConfigOptions: pgconn.ParseConfigOptions{ConnStringAllowedKeys: []string{
			"host", "port", "sslmode", "passfile", "dbname", "target_session_attrs", "user", "password",
		}},
	})
	if err != nil {
		return nil, errors.New("invalid PostgreSQL connection options")
	}
	cfg.Password, cfg.TLSConfig, cfg.Fallbacks, cfg.ConnectTimeout = o.Password, tlsConfig, nil, timeout
	cfg.RuntimeParams["search_path"] = searchPath
	if options.ApplicationName != "" {
		cfg.RuntimeParams["application_name"] = options.ApplicationName
	}
	if options.StatementTimeout != nil {
		if _, err := milliseconds(options.StatementTimeout, 0); err != nil {
			return nil, errors.New("invalid driverOptions.statement_timeout")
		}
		cfg.RuntimeParams["statement_timeout"] = strconv.FormatInt(*options.StatementTimeout, 10)
	}
	return stdlib.GetConnector(*cfg, stdlib.OptionAfterConnect(func(_ context.Context, conn *pgx.Conn) error {
		codec := &wallClockCodec{pgtype.TimestampCodec{ScanLocation: time.Local}}
		conn.TypeMap().RegisterType(&pgtype.Type{Name: "timestamp", OID: pgtype.TimestampOID, Codec: codec})
		return nil
	})), nil
}

func postgresSearchPath(value json.RawMessage) (string, error) {
	var schema string
	var paths []string
	switch {
	case len(value) == 0 || string(value) == "null":
		paths = []string{"public"}
	case json.Unmarshal(value, &schema) == nil:
		paths = []string{schema}
	case json.Unmarshal(value, &paths) != nil:
		return "", errors.New("PostgreSQL schema must be a string or an array of strings")
	}
	for i, path := range paths {
		if path == "" || strings.ContainsRune(path, 0) {
			return "", errors.New("invalid PostgreSQL schema name")
		}
		paths[i] = `"` + strings.ReplaceAll(path, `"`, `""`) + `"`
	}
	return strings.Join(paths, ", "), nil
}

func IsMySQL(db *sql.DB) bool {
	if db == nil {
		return false
	}
	switch db.Driver().(type) {
	case mysql.MySQLDriver, *mysql.MySQLDriver:
		return true
	}
	return false
}

// IsOracle reports whether db uses the Go Oracle driver.
func IsOracle(db *sql.DB) bool {
	if db == nil {
		return false
	}
	_, ok := db.Driver().(*goora.OracleDriver)
	return ok
}

// IsMSSQL reports whether db uses the Go SQL Server driver.
func IsMSSQL(db *sql.DB) bool {
	if db == nil {
		return false
	}
	_, ok := db.Driver().(*mssql.Driver)
	return ok
}

func mysqlConnector(o connectionOptions) (driver.Connector, error) {
	var options struct {
		ConnectTimeout, ReadTimeout, WriteTimeout *int64
		DecimalNumbers                            bool
	}
	if err := o.readDriverOptions(&options, "connectTimeout", "readTimeout", "writeTimeout", "decimalNumbers"); err != nil {
		return nil, err
	}
	if options.DecimalNumbers {
		return nil, errors.New("driverOptions.decimalNumbers cannot be enabled with the Go MySQL driver")
	}
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd, cfg.DBName = orDefault(o.Username, "root"), o.Password, orDefault(o.Database, "app")
	cfg.ParseTime = true
	cfg.Logger = log.New(io.Discard, "", 0)
	var serverName string
	if o.SocketPath != "" {
		if o.Host != "" || o.Port != nil || strings.ContainsRune(o.SocketPath, 0) {
			return nil, errors.New("socketPath must be valid and cannot be used with host or port")
		}
		cfg.Net, cfg.Addr = "unix", o.SocketPath
	} else {
		host, port, err := o.endpoint(3306, false)
		if err != nil {
			return nil, err
		}
		cfg.Net, cfg.Addr = "tcp", net.JoinHostPort(host, strconv.Itoa(port))
		serverName = host
	}
	var err error
	if cfg.TLS, err = o.tlsConfig(serverName); err != nil {
		return nil, err
	}
	if cfg.Timeout, err = durationOption("connectTimeout", options.ConnectTimeout); err != nil {
		return nil, err
	}
	if cfg.ReadTimeout, err = milliseconds(options.ReadTimeout, 0); err != nil {
		return nil, errors.New("invalid driverOptions.readTimeout")
	}
	if cfg.WriteTimeout, err = milliseconds(options.WriteTimeout, 0); err != nil {
		return nil, errors.New("invalid driverOptions.writeTimeout")
	}
	if cfg.Loc, err = mysqlLocation(o.Timezone); err != nil {
		return nil, err
	}
	charset := orDefault(o.Charset, "utf8mb4")
	if !identifierPattern.MatchString(charset) {
		return nil, errors.New("invalid MySQL character set")
	}
	if err := cfg.Apply(mysql.Charset(charset, "")); err != nil {
		return nil, errors.New("invalid MySQL character set")
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, errors.New("invalid MySQL connection options")
	}
	statements := []string{
		"SET SESSION TRANSACTION ISOLATION LEVEL READ COMMITTED",
		"SET SESSION sql_mode = CONCAT_WS(',', NULLIF(@@SESSION.sql_mode, ''), 'ANSI_QUOTES')",
	}
	if cfg.Loc != time.Local {
		zone := time.Now().In(cfg.Loc).Format("-07:00")
		statements = append(statements, "SET SESSION time_zone = '"+zone+"'")
	}
	return sessionConnector{connector, statements}, nil
}

var identifierPattern = regexp.MustCompile(`^[A-Za-z0-9_]+$`)
var offsetPattern = regexp.MustCompile(`^[+-][0-9]{2}:?[0-9]{2}$`)

func mysqlLocation(value string) (*time.Location, error) {
	switch value {
	case "", "Z", "UTC":
		return time.UTC, nil
	case "local":
		return time.Local, nil
	}
	if offsetPattern.MatchString(value) {
		offset := strings.ReplaceAll(value, ":", "")
		hours, _ := strconv.Atoi(offset[1:3])
		minutes, _ := strconv.Atoi(offset[3:5])
		if hours < 24 && minutes < 60 {
			seconds := hours*3600 + minutes*60
			if value[0] == '-' {
				seconds = -seconds
			}
			return time.FixedZone(value, seconds), nil
		}
	}
	return nil, errors.New("MySQL timezone must be local, UTC or a numeric offset")
}

func mssqlConnector(o connectionOptions) (driver.Connector, error) {
	var options struct {
		AppName        string
		ConnectTimeout *int64
	}
	if err := o.readDriverOptions(&options, "appName", "connectTimeout"); err != nil {
		return nil, err
	}
	host, port, err := o.endpoint(1433, false)
	if err != nil {
		return nil, err
	}
	transport, err := o.tlsConfig(host)
	if err != nil {
		return nil, err
	}
	encrypt := transport != nil
	if o.Encrypt != nil {
		encrypt = *o.Encrypt
		if !encrypt && transport != nil {
			return nil, errors.New("MSSQL encrypt cannot be false when SSL is enabled")
		}
	}
	trust := transport != nil && transport.InsecureSkipVerify
	if o.TrustServerCertificate != nil {
		trust = *o.TrustServerCertificate
	}
	timeout, err := durationOption("connectTimeout", options.ConnectTimeout)
	if err != nil {
		return nil, err
	}
	q := url.Values{
		"database": {orDefault(o.Database, "app")}, "encrypt": {strconv.FormatBool(encrypt)},
		"TrustServerCertificate": {strconv.FormatBool(trust)}, "dial timeout": {timeoutSeconds(timeout)},
	}
	if options.AppName != "" {
		q.Set("app name", options.AppName)
	}
	dsn := url.URL{Scheme: "sqlserver", Host: net.JoinHostPort(host, strconv.Itoa(port)), User: url.UserPassword(orDefault(o.Username, "sa"), o.Password), RawQuery: q.Encode()}
	cfg, err := msdsn.Parse(dsn.String())
	if err != nil {
		return nil, errors.New("invalid MSSQL connection options")
	}
	cfg.DialTimeout = timeout
	if transport != nil {
		transport.InsecureSkipVerify = trust
		cfg.TLSConfig = transport
	}
	connector := mssql.NewConnectorConfig(cfg)
	// The driver resets pooled SQL Server sessions before reusing them.
	connector.SessionInitSQL = "SET QUOTED_IDENTIFIER ON; SET ANSI_NULLS ON;"
	return connector, nil
}

var oracleNamePattern = regexp.MustCompile(`^[A-Za-z0-9_.$#-]+$`)

func oracleConnector(o connectionOptions) (driver.Connector, error) {
	var options struct {
		ConnectTimeout *int64
		StmtCacheSize  *int
	}
	if err := o.readDriverOptions(&options, "connectTimeout", "stmtCacheSize"); err != nil {
		return nil, err
	}
	if options.StmtCacheSize != nil && *options.StmtCacheSize != 0 {
		return nil, errors.New("nonzero driverOptions.stmtCacheSize is unsupported by the Go Oracle driver")
	}
	host, port, err := o.endpoint(1521, false)
	if err != nil {
		return nil, err
	}
	service := orDefault(o.ServiceName, "FREEPDB1")
	if !oracleNamePattern.MatchString(service) {
		return nil, errors.New("invalid Oracle serviceName")
	}
	tlsConfig, err := o.tlsConfig(host)
	if err != nil {
		return nil, err
	}
	if tlsConfig != nil && tlsConfig.ServerName != host {
		return nil, errors.New("Oracle SSL serverName must match the connection host")
	}
	timeout, err := durationOption("connectTimeout", options.ConnectTimeout)
	if err != nil {
		return nil, err
	}
	// Oracle DATE and TIMESTAMP have no offset. Application timestamps use
	// UTC wall time, so decode those values in UTC independently of the host.
	q := url.Values{"CONNECTION TIMEOUT": {timeoutSeconds(timeout)}, "SERVER LOCATION": {"UTC"}}
	if tlsConfig != nil {
		q.Set("SSL", "true")
	}
	dsn := url.URL{Scheme: "oracle", Host: net.JoinHostPort(host, strconv.Itoa(port)), Path: "/" + service, User: url.UserPassword(orDefault(o.Username, "nocobase"), o.Password), RawQuery: q.Encode()}
	connector := goora.NewConnector(dsn.String())
	if tlsConfig != nil {
		connector = oracleTLSConnector{connector, dsn.String(), tlsConfig}
	}
	return sessionConnector{connector, []string{
		"ALTER SESSION SET TIME_ZONE = '+00:00'",
		"ALTER SESSION SET NLS_DATE_FORMAT = 'YYYY-MM-DD HH24:MI:SS'",
		`ALTER SESSION SET NLS_TIMESTAMP_FORMAT = 'YYYY-MM-DD"T"HH24:MI:SS.FF3'`,
	}}, nil
}

type oracleTLSConnector struct {
	driver.Connector
	dsn string
	tls *tls.Config
}

func (c oracleTLSConnector) Connect(ctx context.Context) (driver.Conn, error) {
	// The Oracle driver assigns ServerName while negotiating TLS. Keep each
	// physical connection's copy private to that connection.
	connector := goora.NewConnector(c.dsn).(*goora.OracleConnector)
	connector.WithTLSConfig(c.tls.Clone())
	return connector.Connect(ctx)
}

type sessionConnector struct {
	driver.Connector
	statements []string
}

func (c sessionConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	for _, query := range c.statements {
		if _, err := conn.(driver.ExecerContext).ExecContext(ctx, query, nil); err != nil {
			conn.Close()
			return nil, err
		}
	}
	return conn, nil
}
