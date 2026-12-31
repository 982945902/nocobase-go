package database

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type connectionOptions struct {
	Dialect, Filename, Host, Database, Username, Password string
	SocketPath, Charset, Timezone, ServiceName            string
	Port                                                  *int
	Encrypt, TrustServerCertificate                       *bool
	Schema, SSL                                           json.RawMessage
	Pool                                                  poolOptions
	DriverOptions                                         map[string]json.RawMessage
}

type poolOptions struct {
	Min, Max, MaxIdleConns                                     *int
	IdleTimeoutMillis, MaxLifetimeMillis, AcquireTimeoutMillis *int64
}

const defaultConnectTimeout = 30 * time.Second

func configureConnection(definition map[string]any, storageDir string) (*connection, error) {
	data, err := json.Marshal(definition)
	if err != nil {
		return nil, errors.New("invalid configuration")
	}
	var opts connectionOptions
	if err := json.Unmarshal(data, &opts); err != nil {
		return nil, errors.New("invalid configuration field type")
	}
	for key := range definition {
		switch strings.ToLower(key) {
		case "dsn", "url", "uri", "connectionstring", "connectstring":
			return nil, errors.New("connection strings are unsupported; use individual connection fields")
		}
	}
	opts.Dialect = strings.ToLower(strings.TrimSpace(opts.Dialect))
	conn := &connection{dialect: opts.Dialect}
	memory := opts.Dialect == "sqlite" && (opts.Database == ":memory:" || opts.Database == "" && opts.Filename == ":memory:")
	conn.pool, err = opts.Pool.resolve(opts.Dialect == "sqlite", memory)
	if err != nil {
		return nil, err
	}
	if opts.Dialect != "mysql" && opts.Dialect != "mariadb" && opts.SocketPath != "" {
		return nil, errors.New("socketPath requires MySQL or MariaDB")
	}
	if opts.Port != nil && (*opts.Port < 1 || *opts.Port > 65535) {
		return nil, errors.New("port must be between 1 and 65535")
	}
	if strings.ContainsRune(opts.Username, 0) || strings.ContainsRune(opts.Password, 0) || strings.ContainsRune(opts.Database, 0) {
		return nil, errors.New("invalid connection credentials or database name")
	}
	switch opts.Dialect {
	case "sqlite":
		err = conn.configureSQLite(opts, storageDir)
	case "postgres":
		conn.connector, err = postgresConnector(opts)
	case "mysql", "mariadb":
		conn.connector, err = mysqlConnector(opts)
	case "mssql":
		conn.connector, err = mssqlConnector(opts)
	case "oracle":
		conn.connector, err = oracleConnector(opts)
	default:
		return nil, errors.New("unsupported database dialect")
	}
	if err != nil {
		return nil, err
	}
	return conn, nil
}

func (p poolOptions) resolve(sqlite, memory bool) (poolSettings, error) {
	max := 10
	if sqlite {
		max = 1
	}
	if p.Max != nil {
		max = *p.Max
	}
	if max < 1 || memory && max != 1 {
		return poolSettings{}, errors.New("pool.max must be positive and must equal 1 for private in-memory SQLite")
	}
	idle := min(2, max)
	if p.Min != nil {
		idle = *p.Min
	}
	if idle < 0 || idle > max {
		return poolSettings{}, errors.New("pool.min must be between zero and pool.max")
	}
	if p.MaxIdleConns != nil {
		idle = *p.MaxIdleConns
	}
	if idle < 0 || idle > max {
		return poolSettings{}, errors.New("pool.maxIdleConns must be between zero and pool.max")
	}
	idleTime, err := milliseconds(p.IdleTimeoutMillis, 0)
	if err != nil {
		return poolSettings{}, errors.New("invalid pool.idleTimeoutMillis")
	}
	lifetime, err := milliseconds(p.MaxLifetimeMillis, 0)
	if err != nil {
		return poolSettings{}, errors.New("invalid pool.maxLifetimeMillis")
	}
	acquireTimeout, err := milliseconds(p.AcquireTimeoutMillis, defaultConnectTimeout)
	if err != nil || acquireTimeout == 0 {
		return poolSettings{}, errors.New("pool.acquireTimeoutMillis must be positive")
	}
	if memory {
		// Closing the last underlying connection destroys the database.
		idle, idleTime, lifetime = 1, 0, 0
	}
	return poolSettings{max, idle, idleTime, lifetime, acquireTimeout}, nil
}

func milliseconds(value *int64, fallback time.Duration) (time.Duration, error) {
	if value == nil {
		return fallback, nil
	}
	if *value < 0 || *value > math.MaxInt64/int64(time.Millisecond) {
		return 0, errors.New("duration out of range")
	}
	return time.Duration(*value) * time.Millisecond, nil
}

var hostPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

func (o connectionOptions) endpoint(defaultPort int, unixSocket bool) (string, int, error) {
	host := orDefault(o.Host, "127.0.0.1")
	port := defaultPort
	if o.Port != nil {
		port = *o.Port
	}
	if unixSocket && strings.HasPrefix(host, "/") && !strings.ContainsAny(host, ",\x00") {
		return host, port, nil
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	if address, err := netip.ParseAddr(host); err == nil {
		if zone := address.Zone(); zone != "" && !hostPattern.MatchString(zone) {
			return "", 0, errors.New("invalid IPv6 zone")
		}
	} else if !hostPattern.MatchString(host) {
		return "", 0, errors.New("host must be a hostname or IP address")
	}
	return host, port, nil
}

func orDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func (o connectionOptions) readDriverOptions(dest any, allowed ...string) error {
	for key := range o.DriverOptions {
		found := false
		for _, supported := range allowed {
			if key == supported {
				found = true
				break
			}
		}
		if !found {
			return errors.New("unsupported driverOptions field")
		}
	}
	data, err := json.Marshal(o.DriverOptions)
	if err != nil || json.Unmarshal(data, dest) != nil {
		return errors.New("invalid driverOptions field type")
	}
	return nil
}

type tlsOptions struct {
	CA                 json.RawMessage
	Cert, Key          string
	ServerName         string
	RejectUnauthorized *bool
}

func (o connectionOptions) tlsEnabled() bool {
	switch string(o.SSL) {
	case "", "null", "false":
		return false
	default:
		return true
	}
}

func (o connectionOptions) tlsConfig(serverName string) (*tls.Config, error) {
	if !o.tlsEnabled() {
		return nil, nil
	}
	var options tlsOptions
	if !bytes.Equal(o.SSL, []byte("true")) {
		dec := json.NewDecoder(bytes.NewReader(o.SSL))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&options); err != nil {
			return nil, errors.New("invalid SSL options")
		}
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: orDefault(options.ServerName, serverName)}
	if options.RejectUnauthorized != nil && !*options.RejectUnauthorized {
		cfg.InsecureSkipVerify = true // Explicit opt out from certificate verification.
	}
	if len(options.CA) > 0 && !bytes.Equal(options.CA, []byte("null")) {
		var single string
		var bundle []string
		if json.Unmarshal(options.CA, &single) == nil {
			bundle = []string{single}
		} else if err := json.Unmarshal(options.CA, &bundle); err != nil || len(bundle) == 0 {
			return nil, errors.New("invalid SSL CA certificates")
		}
		cfg.RootCAs = x509.NewCertPool()
		for _, certificate := range bundle {
			if !cfg.RootCAs.AppendCertsFromPEM([]byte(certificate)) {
				return nil, errors.New("invalid SSL CA certificate")
			}
		}
	}
	if options.Cert != "" || options.Key != "" {
		pair, err := tls.X509KeyPair([]byte(options.Cert), []byte(options.Key))
		if err != nil {
			return nil, errors.New("invalid SSL client certificate or key")
		}
		cfg.Certificates = []tls.Certificate{pair}
	}
	if cfg.ServerName == "" && !cfg.InsecureSkipVerify {
		return nil, errors.New("SSL serverName is required for a Unix socket")
	}
	return cfg, nil
}

func durationOption(label string, value *int64) (time.Duration, error) {
	duration, err := milliseconds(value, defaultConnectTimeout)
	if err != nil || duration == 0 {
		return 0, fmt.Errorf("driverOptions.%s must be a positive number of milliseconds", label)
	}
	return duration, nil
}

func timeoutSeconds(timeout time.Duration) string {
	return strconv.FormatInt(int64((timeout-1)/time.Second)+1, 10)
}
