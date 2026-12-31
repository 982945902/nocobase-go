// Package database manages the application's named database connection pools.
package database

import (
	"context"
	"crypto/x509"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	"nocobase.local/server/internal/config"
)

var ErrClosed = errors.New("database connection manager is closed")

type Manager struct {
	defaultName string
	connections map[string]*connection
	shutdown    context.Context
	cancel      context.CancelFunc

	mu       sync.Mutex
	opening  sync.WaitGroup
	close    sync.Once
	closeErr error
}

type connection struct {
	name      string
	guard     SQLGuard
	dialect   string
	connector driver.Connector
	directory string
	pool      poolSettings
	db        *sql.DB
	attempt   *openAttempt
}

type openAttempt struct {
	done chan struct{}
	db   *sql.DB
	err  error
}

// NewManager validates the connection definitions. It opens each database on first use.
func NewManager(cfg config.Database, storageDir string) (*Manager, error) {
	return NewGuardedManager(cfg, storageDir, nil)
}

// NewGuardedManager checks application SQL before execution when a guard is supplied.
func NewGuardedManager(cfg config.Database, storageDir string, guard SQLGuard) (*Manager, error) {
	name := cfg.Name
	if name == "" {
		name = "main"
	}
	definitions := cfg.Connections
	if len(definitions) == 0 {
		definitions = map[string]map[string]any{name: {
			"dialect": cfg.Dialect, "filename": cfg.Filename, "database": cfg.Database,
			"host": cfg.Host, "port": cfg.Port, "username": cfg.Username,
			"password": cfg.Password, "ssl": cfg.SSL,
		}}
		// The flattened configuration uses zero values for omitted options.
		for key, value := range definitions[name] {
			if value == "" || value == 0 || value == false {
				delete(definitions[name], key)
			}
		}
	}
	if definitions[name] == nil {
		return nil, errors.New("database default must identify a configured connection")
	}
	connections := make(map[string]*connection, len(definitions))
	for key, definition := range definitions {
		if key == "" || definition == nil {
			return nil, errors.New("invalid named database connection")
		}
		conn, err := configureConnection(definition, storageDir)
		if err != nil {
			return nil, fmt.Errorf("database connection %q: %w", key, err)
		}
		conn.name, conn.guard = key, guard
		connections[key] = conn
	}
	shutdown, cancel := context.WithCancel(context.Background())
	return &Manager{defaultName: name, connections: connections, shutdown: shutdown, cancel: cancel}, nil
}

// ConnectionNames returns all configured database connection names.
func (m *Manager) ConnectionNames() []string {
	names := make([]string, 0, len(m.connections))
	for name := range m.connections {
		names = append(names, name)
	}
	return names
}

// Dialect returns the configured dialect name, including mariadb when selected.
// An empty connection name selects the default connection.
func (m *Manager) Dialect(name string) (string, error) {
	conn, err := m.lookup(name)
	if err != nil {
		return "", err
	}
	return conn.dialect, nil
}

// Open verifies and returns a shared pool owned by Manager. An empty connection
// name selects the default pool. Callers should leave pool closure to Manager.
func (m *Manager) Open(ctx context.Context, name string) (*sql.DB, error) {
	conn, err := m.lookup(name)
	if err != nil {
		return nil, err
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		m.mu.Lock()
		if m.shutdown.Err() != nil {
			m.mu.Unlock()
			return nil, ErrClosed
		}
		if conn.db != nil {
			db := conn.db
			m.mu.Unlock()
			return db, nil
		}
		if attempt := conn.attempt; attempt != nil {
			m.mu.Unlock()
			select {
			case <-attempt.done:
				if !errors.Is(attempt.err, context.Canceled) && !errors.Is(attempt.err, context.DeadlineExceeded) {
					return attempt.db, attempt.err
				}
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-m.shutdown.Done():
				return nil, ErrClosed
			}
			continue
		}
		attempt := &openAttempt{done: make(chan struct{})}
		conn.attempt = attempt
		m.opening.Add(1)
		m.mu.Unlock()
		return m.open(ctx, conn, attempt)
	}
}

func (m *Manager) lookup(name string) (*connection, error) {
	if name == "" {
		name = m.defaultName
	}
	conn := m.connections[name]
	if conn == nil {
		return nil, fmt.Errorf("unknown database connection %q", name)
	}
	return conn, nil
}

func (m *Manager) open(ctx context.Context, conn *connection, attempt *openAttempt) (*sql.DB, error) {
	defer m.opening.Done()
	connectCtx, cancel := context.WithTimeout(ctx, conn.pool.acquireTimeout)
	stop := context.AfterFunc(m.shutdown, cancel)
	defer func() {
		stop()
		cancel()
	}()
	db, err := conn.open(connectCtx)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		err = fmt.Errorf("%s connection timed out", conn.dialect)
	}
	m.mu.Lock()
	if m.shutdown.Err() != nil {
		if db != nil {
			db.Close()
		}
		db, err = nil, ErrClosed
	}
	conn.db, conn.attempt = db, nil
	attempt.db, attempt.err = db, err
	close(attempt.done)
	m.mu.Unlock()
	return db, err
}

func (c *connection) open(ctx context.Context) (*sql.DB, error) {
	if c.directory != "" {
		if err := os.MkdirAll(c.directory, 0o755); err != nil {
			return nil, errors.New("cannot prepare SQLite storage directory")
		}
	}
	db := sql.OpenDB(protectedConnector{Connector: c.connector, dialect: c.dialect, name: c.name, guard: c.guard})
	db.SetMaxOpenConns(c.pool.max)
	db.SetMaxIdleConns(c.pool.idle)
	db.SetConnMaxIdleTime(c.pool.idleTime)
	db.SetConnMaxLifetime(c.pool.lifetime)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, safeConnectionError(c.dialect, err)
	}
	return db, nil
}

// Close prevents further opens, cancels pending connections and closes all pools.
func (m *Manager) Close() error {
	m.close.Do(func() {
		m.mu.Lock()
		m.cancel()
		var pools []*sql.DB
		for _, conn := range m.connections {
			if conn.db != nil {
				pools = append(pools, conn.db)
			}
		}
		m.mu.Unlock()
		m.opening.Wait()
		for _, db := range pools {
			if err := db.Close(); err != nil {
				m.closeErr = errors.New("could not close all database pools")
			}
		}
	})
	return m.closeErr
}

type protectedConnector struct {
	driver.Connector
	dialect string
	name    string
	guard   SQLGuard
}

func (c protectedConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err == nil {
		if pg, ok := conn.(*stdlib.Conn); ok {
			conn = postgresConn{pg}
		}
		switch c.dialect {
		case "mysql", "mariadb":
			conn = mysqlTimeConn{conn.(mysqlDriverConnection)}
		case "oracle":
			conn = oracleConn{nativeConn{nativeDriverConn: conn.(nativeDriverConn), oracle: true}}
		case "mssql":
			conn = nativeConn{nativeDriverConn: conn.(nativeDriverConn)}
		}
		if c.guard != nil {
			conn = guardedConn{Conn: conn, name: c.name, dialect: c.dialect, guard: c.guard}
		}
		return conn, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if errors.Is(err, driver.ErrBadConn) {
		return nil, driver.ErrBadConn
	}
	return nil, safeConnectionError(c.dialect, err)
}

type connectionError string

func (e connectionError) Error() string { return string(e) }

func safeConnectionError(dialect string, err error) error {
	// Driver errors can include the original DSN, server messages or key material.
	var alreadyProtected connectionError
	if errors.As(err, &alreadyProtected) {
		return alreadyProtected
	}
	var certErr x509.CertificateInvalidError
	var unknownAuthority x509.UnknownAuthorityError
	var hostnameErr x509.HostnameError
	var timeout interface{ Timeout() bool }
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return connectionError(dialect + " server refused the connection")
	case errors.As(err, &timeout) && timeout.Timeout():
		return connectionError(dialect + " connection timed out")
	case errors.As(err, &certErr), errors.As(err, &unknownAuthority), errors.As(err, &hostnameErr):
		return connectionError(dialect + " server certificate verification failed")
	default:
		return connectionError("could not connect to " + dialect + " database")
	}
}

type poolSettings struct {
	max, idle                          int
	idleTime, lifetime, acquireTimeout time.Duration
}
