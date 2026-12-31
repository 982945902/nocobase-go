package authentication

import (
	"context"
	"database/sql"

	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"nocobase.local/server/internal/config"
)

const legacyKeyPath = "/api/auth/api-key/"

// LegacyAPIKeyOptions carries the configuration of the managed Better Auth API-key authenticator.
type LegacyAPIKeyOptions struct {
	config config.Config
	policy func(context.Context, string) (mayCreate, allowSameAsMe bool, idleDays int, err error)
}

func legacyAPIKeyOptions(cfg config.Config) LegacyAPIKeyOptions {
	return LegacyAPIKeyOptions{config: cfg}
}

func (opts LegacyAPIKeyOptions) enabledFor(ctx context.Context, db *sql.DB) (bool, error) {
	return config.APIKeyAuthenticatorEnabled(ctx, db, opts.config)
}

// SetLegacyKeyPolicy connects the app's personal-key rules before registering its routes.
func (s *Service) SetLegacyKeyPolicy(policy func(context.Context, string) (bool, bool, int, error)) {
	s.options.LegacyAPIKeys.policy = policy
}

func (s *Service) registerLegacyKeys(mux *http.ServeMux) {
	var lastExpirySweep atomic.Int64
	for _, route := range []struct {
		method string
		name   string
		serve  func(*http.Request, string, legacyKeyInput) (any, error)
	}{
		{http.MethodPost, "create", s.createLegacyKey},
		{http.MethodGet, "get", s.getLegacyKey},
		{http.MethodGet, "list", s.listLegacyKeys},
		{http.MethodPost, "update", s.updateLegacyKey},
		{http.MethodPost, "delete", s.deleteLegacyKey},
	} {
		s.registerAuthRoute(mux, route.method+" "+legacyKeyPath+route.name, func(w http.ResponseWriter, r *http.Request) {
			enabled, err := s.options.LegacyAPIKeys.enabledFor(r.Context(), s.db)
			if err != nil {
				writeLegacyKeyError(w, err)
				return
			}
			if !enabled {
				http.NotFound(w, r)
				return
			}
			if route.method == http.MethodPost && !s.checkOrigin(w, r, false) {
				return
			}
			if key := strings.Join(r.Header.Values("X-API-Key"), ", "); key != "" {
				writeLegacyKeyError(w, s.legacyKeyHeaderError(r.Context(), key))
				return
			}
			input, err := readLegacyKeyInput(w, r, route.name)
			if err != nil {
				writeLegacyKeyError(w, err)
				return
			}
			identity, err := s.Identity(r.Context(), r.Header)
			if err != nil {
				writeLegacyKeyError(w, err)
				return
			}
			if identity == nil {
				// Create and update resolve their own authoritative session. The other routes use sessionMiddleware.
				if route.name == "create" && input.serverOnly {
					writeLegacyKeyError(w, legacyServerOnly)
				} else if route.name == "create" || route.name == "update" {
					writeLegacyKeyError(w, legacyUnauthorized)
				} else {
					reject(w, http.StatusUnauthorized, "UNAUTHORIZED", "Unauthorized")
				}
				return
			}
			value, err := route.serve(r, identity.UserID, input)
			if err != nil {
				writeLegacyKeyError(w, err)
				return
			}
			now := s.now()
			last := lastExpirySweep.Load()
			if now.UnixMilli()-last >= (10*time.Second).Milliseconds() && lastExpirySweep.CompareAndSwap(last, now.UnixMilli()) {
				s.deleteExpiredLegacyKeys(r.Context(), now)
			}
			respond(w, http.StatusOK, value)
		})
	}
}

type legacyKeyError struct {
	status        int
	code, message string
}

func (e legacyKeyError) Error() string { return e.message }

var (
	legacyUnauthorized = legacyKeyError{401, "UNAUTHORIZED_SESSION", "Unauthorized or invalid session"}
	legacyServerOnly   = legacyKeyError{400, "SERVER_ONLY_PROPERTY", "The property you're trying to set can only be set from the server auth instance only."}
	legacyKeyNotFound  = legacyKeyError{404, "KEY_NOT_FOUND", "API Key not found"}
	legacyNameLength   = legacyKeyError{400, "INVALID_NAME_LENGTH", "The name length is either too large or too small."}
)

func writeLegacyKeyError(w http.ResponseWriter, err error) {
	var detail legacyKeyError
	if errors.As(err, &detail) {
		reject(w, detail.status, detail.code, detail.message)
		return
	}
	reject(w, http.StatusInternalServerError, "INTERNAL_SERVER_ERROR", "Internal server error")
}
