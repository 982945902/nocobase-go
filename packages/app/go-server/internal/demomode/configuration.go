package demomode

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
)

const configurationResource = "demoMode.configuration"

var configurationCollectionName = regexp.MustCompile(`(?i)^[a-z][a-z0-9_]*$`)

type policy struct {
	Collections []string        `json:"collections"`
	Mocks       map[string]bool `json:"mocks"`
	Chat        chatPolicy      `json:"chat"`
	Revision    int64           `json:"-"`
	LastDay     sql.NullString  `json:"-"`
}

type chatPolicy struct {
	Enabled bool              `json:"enabled"`
	Tools   map[string]string `json:"tools"`
}

const activeDatasetQuery = `SELECT 1 FROM "demo_mode_datasets" WHERE "state" IN ('importing', 'clearing')`

type policyStore interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (s *Service) readPolicy(ctx context.Context) (policy, error) {
	return s.readPolicyFrom(ctx, s.db)
}

func (s *Service) readPolicyFrom(ctx context.Context, store policyStore) (policy, error) {
	var value []byte
	p := policy{Collections: []string{}, Mocks: map[string]bool{}, Chat: chatPolicy{Enabled: true, Tools: map[string]string{}}}
	if err := store.QueryRowContext(ctx, `SELECT "revision", "value", "last_day" FROM "demo_mode_configuration" WHERE "id" = 'default'`).Scan(&p.Revision, &value, &p.LastDay); err != nil {
		return policy{}, err
	}
	if err := json.Unmarshal(value, &p); err != nil {
		return policy{}, err
	}
	if p.Mocks == nil {
		p.Mocks = make(map[string]bool)
	}
	for id, adapter := range s.adapters {
		if _, configured := p.Mocks[id]; !configured {
			p.Mocks[id] = adapter.DefaultEnabled == nil || *adapter.DefaultEnabled
		}
	}
	return p, nil
}

func (s *Service) busy(ctx context.Context) (bool, error) {
	return s.busyFrom(ctx, s.db)
}

func (s *Service) busyFrom(ctx context.Context, store policyStore) (bool, error) {
	var blocked bool
	err := store.QueryRowContext(ctx, s.existsSQL(activeDatasetQuery)).Scan(&blocked)
	return blocked, err
}

func (s *Service) view(p policy, busy bool) map[string]any {
	adapters := make([]MockAdapter, 0, len(s.adapters))
	for _, id := range slices.Sorted(maps.Keys(s.adapters)) {
		adapters = append(adapters, s.adapters[id])
	}
	return map[string]any{
		"enabled": s.Enabled(), "revision": p.Revision, "busy": busy,
		"collections": p.Collections, "fixedCollections": s.fixed, "mocks": p.Mocks, "chat": p.Chat,
		"schedule": s.schedule, "nextRun": s.schedule.nextRun(time.Now(), p.LastDay.String), "adapters": adapters,
	}
}

func (s *Service) registerConfiguration(mux *http.ServeMux, h *host.Host) {
	if h.Authz == nil || h.Permissions == nil {
		return
	}
	read := authorization.ActionAccess(configurationResource, "read")
	manage := authorization.ActionAccess(configurationResource, "manage")
	canManageSession := func(r *http.Request, p *authorization.Permissions) bool {
		return p.IsCredential() || s.PasswordSession != nil && s.PasswordSession(r)
	}
	type handler func(http.ResponseWriter, *http.Request, *authorization.Permissions) error
	attach := func(method, path string, run handler) {
		mux.HandleFunc(method+" /api/demoMode/configuration"+path, apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
			p, err := h.Permissions(r)
			if err != nil {
				return err
			}
			if !s.Enabled() {
				return demoError(apierror.NotFoundStatus, "DEMO_MODE_REQUIRED", "Demo management is unavailable in this deployment.")
			}
			if s.db == nil {
				return fmt.Errorf("demo mode database has not been probed")
			}
			if method == http.MethodPut && !canManageSession(r, p) {
				return demoError(apierror.PermissionDenied, "DEMO_PASSWORD_REQUIRED", "Sign in with a password to manage demo data or configuration.")
			}
			if err := p.Require(r.Context(), read); err != nil {
				return err
			}
			if method == http.MethodPut {
				if err := p.Require(r.Context(), manage); err != nil {
					return err
				}
				if s.PreferenceOrigin != nil {
					if err := s.PreferenceOrigin(r); err != nil {
						return err
					}
				}
			}
			return run(w, r, p)
		}))
	}
	attach(http.MethodGet, "", func(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
		current, err := s.readPolicy(r.Context())
		if err != nil {
			return err
		}
		busy, err := s.busy(r.Context())
		if err != nil {
			return err
		}
		view := s.view(current, busy)
		view["canManage"] = canManageSession(r, p) && p.Can(r.Context(), manage)
		writeData(w, view)
		return nil
	})
	attach(http.MethodGet, "/collections", func(w http.ResponseWriter, r *http.Request, _ *authorization.Permissions) error {
		writeData(w, s.configurationCollections())
		return nil
	})
	attach(http.MethodPut, "/collections", func(w http.ResponseWriter, r *http.Request, _ *authorization.Permissions) error {
		var input struct {
			ExpectedRevision *int64   `json:"expectedRevision"`
			Value            []string `json:"value"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&input); err != nil || decoder.Decode(new(any)) != io.EOF || input.ExpectedRevision == nil || *input.ExpectedRevision < 0 || input.Value == nil || len(input.Value) > 100 {
			return demoError(apierror.InvalidArgument, "DEMO_CONFIGURATION_INVALID", "Invalid demo configuration.")
		}
		view, err := s.saveCollections(r.Context(), *input.ExpectedRevision, input.Value)
		if err != nil {
			return err
		}
		writeData(w, view)
		return nil
	})
	attach(http.MethodPut, "/mocks", func(w http.ResponseWriter, r *http.Request, _ *authorization.Permissions) error {
		var value map[string]bool
		revision, err := decodePolicyUpdate(w, r, &value)
		if err != nil || value == nil {
			return invalidConfiguration("Invalid demo configuration.")
		}
		view, err := s.savePolicy(r.Context(), revision, func(p *policy) error {
			for id, enabled := range value {
				if _, ok := s.adapters[id]; !ok || len(id) > 128 {
					return invalidConfiguration("Unknown mock adapter.")
				}
				p.Mocks[id] = enabled
			}
			return nil
		})
		if err != nil {
			return err
		}
		writeData(w, view)
		return nil
	})
	attach(http.MethodPut, "/chat", func(w http.ResponseWriter, r *http.Request, _ *authorization.Permissions) error {
		var value struct {
			Enabled *bool             `json:"enabled"`
			Tools   map[string]string `json:"tools"`
		}
		revision, err := decodePolicyUpdate(w, r, &value)
		if err != nil || value.Enabled == nil || value.Tools == nil {
			return invalidConfiguration("Invalid demo configuration.")
		}
		for name, rule := range value.Tools {
			if len(name) == 0 || len(name) > 128 || rule != "read" && rule != "mock" && rule != "deny" {
				return invalidConfiguration("Invalid demo chat tool policy.")
			}
		}
		view, err := s.savePolicy(r.Context(), revision, func(p *policy) error {
			p.Chat = chatPolicy{Enabled: *value.Enabled, Tools: value.Tools}
			return nil
		})
		if err != nil {
			return err
		}
		writeData(w, view)
		return nil
	})
}

func decodePolicyUpdate(w http.ResponseWriter, r *http.Request, value any) (int64, error) {
	var input struct {
		ExpectedRevision *int64          `json:"expectedRevision"`
		Value            json.RawMessage `json:"value"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || decoder.Decode(new(any)) != io.EOF || input.ExpectedRevision == nil || *input.ExpectedRevision < 0 || input.Value == nil {
		return 0, invalidConfiguration("Invalid demo configuration.")
	}
	decoder = json.NewDecoder(bytes.NewReader(input.Value))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return 0, invalidConfiguration("Invalid demo configuration.")
	}
	return *input.ExpectedRevision, nil
}

func invalidConfiguration(message string) error {
	return demoError(apierror.InvalidArgument, "DEMO_CONFIGURATION_INVALID", message)
}

func (s *Service) configurationCollections() []map[string]string {
	entries := []map[string]string{}
	for _, name := range s.catalog.Names() {
		entry, _ := s.catalog.Lookup(name)
		if !entry.ReadOnly && !s.isFixed(name) && configurationCollectionName.MatchString(name) {
			item := map[string]string{"name": name}
			if entry.Title != "" {
				item["title"] = entry.Title
			}
			entries = append(entries, item)
		}
	}
	return entries
}

func (s *Service) saveCollections(ctx context.Context, revision int64, names []string) (map[string]any, error) {
	return s.savePolicy(ctx, revision, func(p *policy) error {
		return s.updateCollections(p, names)
	})
}

func (s *Service) updateCollections(p *policy, names []string) error {
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		entry, ok := s.catalog.Lookup(name)
		if !ok || entry.ReadOnly || seen[name] || utf16Length(name) > 128 || !configurationCollectionName.MatchString(name) {
			return invalidConfiguration("Unknown or duplicate collections cannot be configured.")
		}
		seen[name] = true
	}
	p.Collections = names
	return nil
}

func (s *Service) savePolicy(ctx context.Context, revision int64, update func(*policy) error) (map[string]any, error) {
	p, err := s.updatePolicy(ctx, revision, update)
	if err != nil {
		return nil, err
	}
	return s.view(p, false), nil
}

func (s *Service) updatePolicy(ctx context.Context, revision int64, update func(*policy) error) (policy, error) {
	// Authorization has already succeeded. Only the fixed lock and policy update use this context.
	adminCtx := context.WithValue(ctx, requestKey{}, (*requestState)(nil))
	var store policyStore = s.db
	var tx *sql.Tx
	if database.IsPostgres(s.db) {
		var err error
		tx, err = s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			return policy{}, err
		}
		defer tx.Rollback()
		// Dataset claims insert or update this table, including when there is no active row to lock.
		if _, err := tx.ExecContext(adminCtx, `LOCK TABLE "demo_mode_datasets" IN SHARE MODE`); err != nil {
			return policy{}, err
		}
		store = tx
	}
	busy, err := s.busyFrom(ctx, store)
	if err != nil {
		return policy{}, err
	}
	if busy {
		return policy{}, demoError(apierror.FailedPrecondition, "DEMO_DATA_BUSY", "Wait for the demo operation to finish.")
	}
	p, err := s.readPolicyFrom(ctx, store)
	if err != nil {
		return policy{}, err
	}
	conflict := demoError(apierror.AlreadyExists, "DEMO_CONFIGURATION_CONFLICT", "The configuration changed. Reload before saving.")
	if p.Revision != revision {
		return policy{}, conflict
	}
	if err := update(&p); err != nil {
		return policy{}, err
	}
	value, err := json.Marshal(p)
	if err != nil {
		return policy{}, err
	}
	result, err := store.ExecContext(adminCtx, `UPDATE "demo_mode_configuration" SET "value" = ?, "revision" = "revision" + 1 WHERE "id" = 'default' AND "revision" = ?`, string(value), revision)
	if err != nil {
		return policy{}, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return policy{}, err
	}
	if count != 1 {
		return policy{}, conflict
	}
	if tx != nil {
		if err := tx.Commit(); err != nil {
			return policy{}, err
		}
	}
	s.policyMu.Lock()
	s.policyExpires = time.Time{}
	s.policyMu.Unlock()
	p.Revision++
	return p, nil
}

func demoError(status apierror.Status, reason, message string) error {
	return apierror.New(apierror.Options{Status: status, Reason: reason, Domain: "demoMode", Message: message})
}
