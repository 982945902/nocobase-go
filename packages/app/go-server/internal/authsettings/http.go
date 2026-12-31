// Package authsettings implements authentication configuration and discovery.
package authsettings

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authentication"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/caching"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/locales"
)

const resource = "authentication.settings"

var (
	readCheck      = authorization.ActionAccess(resource, "read")
	configureCheck = authorization.ActionAccess(resource, "configure")
)

// Hooks connects the browser session verifier and an installed external sign-in method.
type Hooks struct {
	Caching             *caching.Service
	BrowserPrincipal    func(*http.Request) (authorization.Principal, error)
	Credential          func(*http.Request) (authorization.Principal, *authorization.Permissions, error)
	SignInRegistry      *SignInRegistry
	Discovery           Discovery
	SignInMethod        func(context.Context, *sql.DB, config.Config, string) (map[string]any, error)
	ExternalAuth        *authentication.Service
	MailSettings        func(context.Context) (string, map[string]string, error)
	MailSenderAvailable func(context.Context) (bool, error)
	// ProviderAvailable reports whether the runtime can actually sign a person in through a provider.
	ProviderAvailable func(provider, kind string) bool
}

type service struct {
	db          *sql.DB
	authz       *authorization.Service
	cfg         config.Config
	hooks       Hooks
	testCounter caching.Counter
}

func newService(db *sql.DB, cfg config.Config, hooks []Hooks) *service {
	s := &service{db: db, cfg: cfg}
	if len(hooks) != 0 {
		s.hooks = hooks[0]
	}
	return s
}

// Register mounts authentication settings and provider discovery on mux.
func Register(mux *http.ServeMux, db *sql.DB, principal func(*http.Request) (authorization.Principal, error), permissions func(*http.Request) (*authorization.Permissions, error), authz *authorization.Service, cfg config.Config, hooks ...Hooks) error {
	s := newService(db, cfg, hooks)
	s.authz = authz
	if s.hooks.Discovery == nil {
		cache := s.hooks.Caching
		if cache == nil && s.hooks.ExternalAuth != nil {
			cache = s.hooks.ExternalAuth.Caching()
		}
		var err error
		if cache == nil {
			cache, err = caching.New(nil)
			if err != nil {
				return err
			}
		}
		s.testCounter, err = cache.GetCounter("authenticator-connection-tests", "")
		if err != nil {
			return err
		}
	}
	if authz != nil && s.hooks.Discovery == nil {
		legacy := func(action string) []authorization.Check {
			return []authorization.Check{{Resource: authorization.Resource{Type: "settings", ID: resource}, Action: action}}
		}
		if err := authz.Register(readCheck, authorization.ActionOptions{Aliases: legacy("read"), CredentialAllowed: true}); err != nil {
			return err
		}
		if err := authz.Register(configureCheck, authorization.ActionOptions{Aliases: legacy("configure"), Requires: []string{"read"}, CredentialAllowed: true, HighRisk: true}); err != nil {
			return err
		}
	}
	type handler func(http.ResponseWriter, *http.Request, string, bool) error
	mount := func(pattern string, settings, browser, write bool, handle handler) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			var actor authorization.Principal
			var p *authorization.Permissions
			var err error
			if s.hooks.Credential != nil {
				actor, p, err = s.hooks.Credential(r)
			}
			if err == nil && p == nil {
				actor, err = principal(r)
			}
			if err == nil && !settings {
				err = rejectScopedKey(p)
			}
			if err == nil && browser {
				err = s.hooks.requireBrowser(r, actor, p)
			}
			var canConfigure bool
			if err == nil && settings {
				if authz == nil || (p == nil && permissions == nil) {
					err = fault(apierror.PermissionDenied, "AUTHENTICATION_SETTINGS_FORBIDDEN", "Authentication settings require the authorization plugin.", nil)
				} else {
					if p == nil {
						p, err = permissions(r)
					}
					if err == nil {
						canRead := p.Can(r.Context(), readCheck)
						canConfigure = canRead && p.Can(r.Context(), configureCheck)
						if !canRead || write && !canConfigure {
							err = apierror.New(apierror.Options{Status: apierror.PermissionDenied, Reason: "AUTHORIZATION_DENIED", Domain: "authorization", Message: "Authorization denied"})
						}
					}
				}
			}
			if err == nil {
				err = handle(w, r, actor.ID, canConfigure)
			}
			if err != nil {
				apierror.Write(w, r, err)
			}
		})
	}
	if s.hooks.Discovery == nil {
		mount("GET /api/authentication/providers", false, false, false, s.getProviders)
		mount("GET /api/authentication/settings", true, false, false, s.getSettings)
		mount("PATCH /api/authentication/settings", true, false, true, s.patchSettings)
		const base = "/api/authentication/settings/authenticators"
		mount("GET "+base, true, true, false, s.getAuthenticators)
		mount("POST "+base, true, true, true, s.createAuthenticator)
		mount("PATCH "+base+"/{name}", true, true, true, s.patchAuthenticator)
		mount("DELETE "+base+"/{name}", true, true, true, s.deleteAuthenticator)
		mount("POST "+base+"/{name}/test", true, true, true, s.testAuthenticator)
	}
	s.registerOAuth(mux)
	return s.registerAuthenticatorEndpoints(mux)
}

func jsonResponse(w http.ResponseWriter, status int, body any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(data)
	return nil
}

func dataResponse(w http.ResponseWriter, status int, data any) error {
	return jsonResponse(w, status, map[string]any{"data": data})
}

func decode(w http.ResponseWriter, r *http.Request) (map[string]any, error) {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10))
	var body map[string]any
	if err := decoder.Decode(&body); err != nil || body == nil || !errors.Is(decoder.Decode(new(any)), io.EOF) {
		return nil, badRequest("A JSON object is required.")
	}
	return body, nil
}

func fault(status apierror.Status, reason, message string, metadata map[string]any) error {
	return apierror.New(apierror.Options{Status: status, Reason: reason, Domain: "authentication", Message: message, Metadata: metadata})
}

func rejectScopedKey(permissions *authorization.Permissions) error {
	if permissions != nil && permissions.IsCredential() && !permissions.CredentialFollowsPerson() {
		return fault(apierror.PermissionDenied, "SCOPED_KEY_FORBIDDEN", "This endpoint does not accept scoped API keys or service-account keys.", nil)
	}
	return nil
}

func (h Hooks) requireBrowser(r *http.Request, actor authorization.Principal, permissions *authorization.Permissions) error {
	if err := rejectScopedKey(permissions); err != nil {
		return err
	}
	if permissions != nil && permissions.IsCredential() || actor.Type != authorization.UserPrincipal || h.BrowserPrincipal == nil {
		return browserRequired()
	}
	if h.ExternalAuth != nil && r.Header.Get("Authorization") != "" {
		current, err := h.ExternalAuth.Required(r)
		if err != nil {
			return err
		}
		browser, err := h.ExternalAuth.BrowserOnly(r)
		if err != nil || *current != *browser || current.UserID != actor.ID {
			return browserRequired()
		}
		return nil
	}
	browser, err := h.BrowserPrincipal(r)
	if err != nil || actor != browser {
		return browserRequired()
	}
	return nil
}

func browserRequired() error {
	return fault(apierror.PermissionDenied, "AUTHENTICATION_BROWSER_SESSION_REQUIRED", "This operation requires a person signed in with the browser.", nil)
}

func badRequest(message string) error {
	return fault(apierror.InvalidArgument, "VALIDATION_ERROR", message, nil)
}

func configInvalid(path, message string) error {
	return apierror.New(apierror.Options{Status: apierror.InvalidArgument, Reason: "CONFIG_INVALID", Domain: "config", Message: message,
		Metadata: map[string]any{"paths": []map[string]string{{"path": path, "reason": "invalid", "message": message}}}})
}

func lastMethod(r *http.Request) error {
	options := apierror.Options{
		Status: apierror.FailedPrecondition, Reason: "AUTHENTICATION_LAST_SIGN_IN_METHOD", Domain: "authentication",
		Message: catalogFor("en-US").LastSignInMethod,
	}
	if locale := locales.FromContext(r.Context()); locale != "" {
		options.LocalizedMessage = &apierror.LocalizedMessage{Locale: locale, Message: catalogFor(locale).LastSignInMethod}
	}
	return apierror.New(options)
}

func (s *service) checkStore() error {
	if !s.cfg.StoreEnabled() {
		return fault(apierror.FailedPrecondition, "AUTHENTICATION_SETTINGS_READ_ONLY", "This application cannot change its configuration at runtime.", nil)
	}
	return nil
}

func (s *service) writable(paths ...string) error {
	for _, path := range paths {
		if s.cfg.Setting(path).Locked {
			return apierror.New(apierror.Options{Status: apierror.FailedPrecondition, Reason: "CONFIG_PATH_NOT_WRITABLE", Domain: "config", Message: "The deployment locks this setting.", Metadata: map[string]any{"paths": []map[string]string{{"path": path, "reason": "locked"}}}})
		}
	}
	return nil
}

func localeOf(r *http.Request) string {
	locale, _, _ := strings.Cut(locales.Preference(r), ",")
	locale, _, _ = strings.Cut(locale, ";")
	return strings.TrimSpace(locale)
}
