// Package demomode applies the optional demo deployment's request write policy.
package demomode

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
)

const PackageName = "@nocobase/app-plugin-demo-mode"

const readOnlyMessage = "This is a demo. Changes cannot be saved."

var (
	collectionName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)
	errReadOnly    = apierror.New(apierror.Options{Status: apierror.FailedPrecondition, Reason: "DEMO_READ_ONLY", Domain: "demoMode", Message: readOnlyMessage})
)

type Service struct {
	// PasswordSession must validate a trusted session and its password provenance.
	PasswordSession func(*http.Request) bool
	// PreferenceOrigin applies the host's trusted-origin policy to visitor writes.
	PreferenceOrigin func(*http.Request) error
	// IssueVisitorSession uses the host's normal session and cookie creation.
	IssueVisitorSession func(http.ResponseWriter, *http.Request, string) (bool, error)
	// RevokeCachedSessions invalidates shared sessions within a dataset transaction.
	RevokeCachedSessions func(context.Context, *sql.Tx, string) error

	enabled           bool
	quickSignIn       bool
	locale, basePath  string
	defaultConnection string
	defaultSchema     string
	fixed             []string
	db                *sql.DB
	catalog           *collection.Catalog
	preferences       map[string]string
	cookieScope       string
	cookiePath        string
	secureCookies     bool
	dataset           *Dataset
	adapters          map[string]MockAdapter
	resetPassphrase   string
	schedule          dailySchedule

	jobsMu     sync.Mutex
	jobs       sync.WaitGroup
	jobContext context.Context
	stopJobs   context.CancelFunc

	policyMu      sync.Mutex
	policyExpires time.Time
	policyTables  map[string]bool
}

// New resolves settings for an explicitly registered plugin in this application.
func New(cfg config.Config) (*Service, error) {
	s := &Service{
		locale: cfg.DefaultLocale, basePath: cfg.App.PublicBasePath,
		defaultConnection: cfg.Database.Name,
		fixed:             []string{"session", "verification"},
		quickSignIn:       true,
	}
	s.cookiePath = s.basePath
	if s.cookiePath == "" {
		s.cookiePath = "/"
	}
	s.cookieScope = cookieNameScope(s.cookiePath)
	s.secureCookies = strings.HasPrefix(cfg.App.PublicOrigin, "https://")
	s.resetPassphrase, _ = cfg.Setting("demoMode.resetPassphrase").Value.(string)
	if strings.TrimSpace(s.resetPassphrase) == "" {
		s.resetPassphrase = ""
	}
	preference := func(path, fallback string) string {
		value, _ := cfg.Setting(path).Value.(string)
		if value == "" {
			return fallback
		}
		return value
	}
	locale := cfg.DefaultLocale
	if locale == "" {
		locale = "en-US"
	}
	s.preferences = map[string]string{
		"i18n.locale":  locale,
		"theme.mode":   preference("client.app.defaultColorScheme", "system"),
		"theme.preset": preference("client.app.defaultTheme", "compact"),
	}
	if s.defaultConnection == "" {
		s.defaultConnection = "main"
	}
	if enabled := cfg.Setting("demoMode.enabled").Value; enabled != nil {
		var ok bool
		s.enabled, ok = enabled.(bool)
		if !ok {
			return nil, errors.New("demoMode.enabled must be a boolean")
		}
	}
	if quickSignIn := cfg.Setting("demoMode.quickSignIn").Value; quickSignIn != nil {
		var ok bool
		s.quickSignIn, ok = quickSignIn.(bool)
		if !ok {
			return nil, errors.New("demoMode.quickSignIn must be a boolean")
		}
	}
	schedule, err := scheduleSettings(cfg)
	if err != nil {
		return nil, err
	}
	s.schedule = schedule
	names, err := collections(cfg.Setting("demoMode.allowCollections").Value)
	if err != nil {
		return nil, fmt.Errorf("demoMode.allowCollections: %w", err)
	}
	for _, name := range names {
		if name != "session" && name != "verification" {
			s.fixed = append(s.fixed, name)
		}
	}
	if err := s.RegisterMock(MockAdapter{ID: demoModelAdapter, Title: "Dataset model", Kind: "model", Scope: "demo-model", Invoke: func(ctx context.Context, input any) (any, error) {
		request, ok := input.(ModelRequest)
		if !ok {
			return nil, fmt.Errorf("invalid demo model request")
		}
		return s.simulate(ctx, request)
	}}); err != nil {
		return nil, err
	}
	return s, nil
}

func collections(value any) ([]string, error) {
	var values []string
	switch v := value.(type) {
	case nil:
	case []string:
		values = v
	case []any:
		values = make([]string, 0, len(v))
		for _, item := range v {
			name, ok := item.(string)
			if !ok {
				return nil, errors.New("expected logical collection names")
			}
			values = append(values, name)
		}
	default:
		return nil, errors.New("expected an array of logical collection names")
	}
	names := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		name := strings.TrimSpace(value)
		if !collectionName.MatchString(name) {
			return nil, fmt.Errorf("invalid logical collection name %q", name)
		}
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	return names, nil
}

func (s *Service) Enabled() bool { return s != nil && s.enabled }

func (s *Service) isFixed(name string) bool { return slices.Contains(s.fixed, name) }

type requestKey struct{}

type requestState struct {
	owner          *Service
	blocked, ended atomic.Bool
	strict         bool
	allowed        map[string]bool
}

// CheckSQL is called by the database manager before direct and prepared execution.
func (s *Service) CheckSQL(ctx context.Context, connection, dialect, query string) error {
	state, _ := ctx.Value(requestKey{}).(*requestState)
	if state == nil || state.owner != s || state.ended.Load() {
		return nil
	}
	blocked := false
	writes(query, dialect, func(write sqlWrite) {
		writable := state.allowed[write.table] && (write.statement == "insert" || write.statement == "update" || write.statement == "delete")
		if state.strict || connection != s.defaultConnection || write.schema != "" && write.schema != s.defaultSchema || !writable && !s.conversationAllowed(ctx, write) {
			blocked = true
		}
	})
	if blocked {
		state.blocked.Store(true)
		return errReadOnly
	}
	return nil
}

// Probe verifies every configured connection, then loads the writable collection metadata.
// Call after migrations and before dispatching requests.
func (s *Service) Probe(ctx context.Context, manager *database.Manager) error {
	if !s.Enabled() {
		return nil
	}
	state := &requestState{owner: s, strict: true}
	probeCtx := context.WithValue(ctx, requestKey{}, state)
	for _, name := range manager.ConnectionNames() {
		dialect, err := manager.Dialect(name)
		if err != nil {
			return err
		}
		if dialect != "sqlite" && dialect != "postgres" && dialect != "oracle" && !mysqlDialect(dialect) {
			return fmt.Errorf("demo mode does not support the %s dialect on connection %q", dialect, name)
		}
		db, err := manager.Open(ctx, name)
		if err != nil {
			return err
		}
		if _, err := db.ExecContext(probeCtx, "DELETE FROM __nocobase_demo_mode_probe__ WHERE 1 = 0"); !errors.Is(err, errReadOnly) {
			return fmt.Errorf("demo mode could not guard database connection %q", name)
		}
	}
	db, err := manager.Open(ctx, "")
	if err != nil {
		return err
	}
	dialect, err := manager.Dialect("")
	if err != nil {
		return err
	}
	if dialect == "oracle" {
		if err := db.QueryRowContext(ctx, `SELECT SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA') FROM dual`).Scan(&s.defaultSchema); err != nil {
			return err
		}
	} else if mysqlDialect(dialect) {
		if err := db.QueryRowContext(ctx, `SELECT DATABASE()`).Scan(&s.defaultSchema); err != nil {
			return err
		}
	}
	catalog, err := collection.LoadDialect(ctx, db, dialect, s.defaultSchema)
	if err != nil {
		return err
	}
	for _, name := range s.fixed {
		if name == "session" || name == "verification" {
			continue
		}
		entry, ok := catalog.Lookup(name)
		if !ok || entry.ReadOnly {
			return fmt.Errorf("unknown demoMode.allowCollections collection in the default database: %s", name)
		}
	}
	s.db, s.catalog = db, catalog
	_, err = db.ExecContext(ctx, s.insertIfMissing(`INSERT INTO "demo_mode_configuration" ("id", "revision", "value") VALUES ('default', 0, '{"collections":[],"mocks":{}}')`, "id", "id"))
	return err
}

// requestTables snapshots a policy for the request's lifetime. Updates made by
// another process can take up to five seconds to become visible here.
func (s *Service) requestTables(ctx context.Context) (map[string]bool, error) {
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	now := time.Now()
	if now.Before(s.policyExpires) {
		return s.policyTables, nil
	}
	p, err := s.readPolicy(ctx)
	if err != nil {
		return nil, err
	}
	s.policyTables = s.allowedTables(p.Collections)
	s.policyExpires = now.Add(5 * time.Second)
	return s.policyTables, nil
}

func (s *Service) allowedTables(stored []string) map[string]bool {
	allowed := map[string]bool{"session": true, "verification": true}
	if s.catalog != nil {
		for _, names := range [][]string{s.fixed, stored} {
			for _, name := range names {
				if entry, ok := s.catalog.Lookup(name); ok && !entry.ReadOnly {
					table := entry.Table
					if !database.IsMySQL(s.db) && !database.IsOracle(s.db) {
						table = strings.ToLower(table)
					}
					allowed[table] = true
				}
			}
		}
	}
	return allowed
}
