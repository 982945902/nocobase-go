package authsettings

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"net/http"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/locales"
)

type Discovery func(*http.Request, string, *authorization.Permissions) (any, error)

func ProviderState(ctx context.Context, db *sql.DB, cfg config.Config, hooks Hooks, phase string) (map[string]any, error) {
	if phase == "boot" {
		hooks.SignInRegistry = nil
	}
	s := newService(db, cfg, []Hooks{hooks})
	state, err := s.load(ctx)
	if err != nil {
		return nil, err
	}
	if phase == "boot" {
		return map[string]any{"auth": map[string]any{"emailAndPassword": map[string]any{
			"enabled": s.setting(state, "passwordSignIn"), "disableSignUp": !flag(s.setting(state, "selfSignUp"), true), "autoSignIn": s.setting(state, "autoSignIn"), "requireEmailVerification": s.setting(state, "requireEmailVerification"),
		}}}, nil
	}
	var problems []map[string]string
	for _, entry := range s.compile(state) {
		if entry.status == "error" {
			problems = append(problems, map[string]string{"name": entry.name, "type": entry.kind, "status": entry.status, "diagnostic": entry.problem})
		}
	}
	return map[string]any{"problems": problems}, nil
}

func NewDiscovery(db *sql.DB, cfg config.Config, hooks func() Hooks) Discovery {
	return func(r *http.Request, path string, permissions *authorization.Permissions) (any, error) {
		h := hooks()
		switch path {
		case "/authentication/capabilities":
			return h.ExternalAuth.Capabilities(r.Context())
		case "/authentication/signIn":
			return newService(db, cfg, []Hooks{h}).directory(r.Context(), locales.Preference(r), false)
		case "/authentication/providers":
			if err := rejectScopedKey(permissions); err != nil {
				return nil, err
			}
			return newService(db, cfg, []Hooks{h}).directory(r.Context(), localeOf(r), true)
		case "/authentication/settings/authenticators", "/authentication/settings/authenticators/:name", "/authentication/settings/authenticators/:name/test":
			if err := h.requireBrowser(r, permissions.Principal(), permissions); err != nil {
				return nil, err
			}
			if !permissions.Can(r.Context(), authorization.ActionAccess("authentication.settings", "read")) || r.Method != http.MethodGet && !permissions.Can(r.Context(), authorization.ActionAccess("authentication.settings", "configure")) {
				return nil, apierror.New(apierror.Options{Status: apierror.PermissionDenied, Reason: "AUTHORIZATION_DENIED", Domain: "authorization", Message: "Authorization denied"})
			}
			s := newService(db, cfg, []Hooks{h})
			if path == "/authentication/settings/authenticators/:name/test" {
				counter, err := h.Caching.GetCounter("authenticator-connection-tests", "")
				if err != nil {
					return nil, err
				}
				s.testCounter = counter
				return s.prepareProbe(nil, r, permissions.Principal().ID)
			}
			switch r.Method {
			case http.MethodPost:
				return s.prepareAuthenticator(nil, r, "create")
			case http.MethodPatch:
				return s.prepareAuthenticator(nil, r, "patch")
			case http.MethodDelete:
				return s.prepareAuthenticator(nil, r, "delete")
			}
			return s.authenticatorCatalog(r, false, true)
		case "/authentication/settings":
			s := newService(db, cfg, []Hooks{h})
			if r.Method == http.MethodPatch {
				return s.prepareSettings(nil, r)
			}
			state, err := s.load(r.Context())
			if err != nil {
				return nil, err
			}
			return s.settingsView(r.Context(), state, false, true)
		default:
			return nil, errors.New("unsupported authentication discovery route")
		}
	}
}

func (s *service) settingsMethods(ctx context.Context, state snapshot) (map[string]any, error) {
	view, err := s.hooks.SignInRegistry.view(ctx, true)
	if err != nil {
		return nil, err
	}
	origins := map[string]any{}
	for _, path := range []string{"auth.plugins", "auth.socialProviders", "app.publicOrigin", "auth.advanced.defaultCookieAttributes", "auth.account.encryptOAuthTokens", "mailers.default", "auth.email"} {
		origins[path] = s.origin(state, path)
	}
	entries := s.compile(state)
	compiled := make([]map[string]any, 0, len(entries))
	byName := make(map[string]map[string]any, len(entries))
	apiKey := s.cfg.HasPlugin("api-keys")
	apiStatus := "notConfigured"
	for _, e := range entries {
		origins[group+e.name] = s.origin(state, group+e.name)
		ids := []string{}
		if e.kind == "api-key" {
			apiKey = true
			if e.status == "active" {
				apiStatus = "enabled"
			}
		}
		if e.status == "active" && !isProvider(e.kind) {
			ids = append(ids, e.kind)
		}
		item := map[string]any{"name": e.name, "type": e.kind, "status": e.status, "diagnostic": e.problem, "pluginIds": ids, "providerIds": []string{}}
		compiled = append(compiled, item)
		byName[e.name] = item
	}
	configured := []map[string]any{}
	for _, p := range providers(s.cfg, entries) {
		if p.managed != nil {
			e := byName[p.managed.name]
			e["providerIds"] = append(e["providerIds"].([]string), p.id)
		}
		configured = append(configured, map[string]any{"name": p.name, "id": p.id, "type": p.kind, "missing": p.missing})
	}
	methods := make([]map[string]any, 0, len(view.Methods)+1)
	if apiKey {
		m := map[string]any{"id": "api-key", "title": message("apiKey.title", "API keys"), "description": message("apiKey.description", "Programs call the API without the sign-in page"), "authenticatorType": "api-key", "status": apiStatus}
		if apiStatus == "enabled" {
			m["configPath"] = "auth.authenticators"
		}
		methods = append(methods, m)
	}
	for _, m := range view.Methods {
		if m.ConfigPath != "" && m.ConfigPath != "auth.authenticators" {
			origins[m.ConfigPath] = s.origin(state, m.ConfigPath)
		}
		methods = append(methods, map[string]any{"id": m.ID, "title": m.Title, "description": m.Description, "entryTitle": m.EntryTitle, "entryLabel": m.EntryLabel, "detailsPath": m.DetailsPath, "authenticatorType": m.AuthenticatorType, "config": m.Config, "configPath": m.ConfigPath, "signInEntry": m.SignInEntry, "status": m.Status})
	}
	return map[string]any{"entries": compiled, "methods": methods, "origins": origins, "providers": configured, "hidden": view.Hidden}, nil
}

type directoryEntry struct {
	Name        string   `json:"name"`
	Type        string   `json:"type"`
	Label       string   `json:"label"`
	Status      string   `json:"status"`
	ProviderIDs []string `json:"providerIds"`
}

type directory struct {
	Hidden    []string          `json:"hidden"`
	Public    []map[string]any  `json:"publicSignIn"`
	Entries   []*directoryEntry `json:"entries,omitempty"`
	Providers []map[string]any  `json:"providers,omitempty"`
}

func (s *service) directory(ctx context.Context, locale string, authenticated bool) (*directory, error) {
	state, err := s.load(ctx)
	if err != nil {
		return nil, err
	}
	contributions, err := s.hooks.SignInRegistry.view(ctx, false)
	if err != nil {
		return nil, err
	}
	entries := s.compile(state)
	d := &directory{Hidden: contributions.Hidden, Public: []map[string]any{}}
	var byName map[string]*directoryEntry
	if authenticated {
		byName = make(map[string]*directoryEntry, len(entries))
		labels := catalogFor(locale)
		for _, entry := range entries {
			label := entry.label
			if def := typeOf(entry.kind); def != nil && !isProvider(entry.kind) {
				label = cmp.Or(labels.Types[entry.kind], def.label)
			}
			item := &directoryEntry{Name: entry.name, Type: entry.kind, Label: label, Status: entry.status, ProviderIDs: []string{}}
			d.Entries = append(d.Entries, item)
			byName[item.Name] = item
		}
	}
	for _, p := range providers(s.cfg, entries) {
		if (!authenticated && !p.visibleEntry()) || !s.providerConfigured(p) {
			continue
		}
		if authenticated {
			d.Providers = append(d.Providers, map[string]any{"id": p.id, "name": p.name, "type": p.kind, "missing": p.missing})
			if p.managed != nil {
				entry := byName[p.managed.name]
				entry.ProviderIDs = append(entry.ProviderIDs, p.id)
			}
		}
		if !p.visibleEntry() {
			continue
		}
		view := map[string]any{"name": p.managed.name, "type": p.managed.kind, "label": p.publicLabel(locale), "mode": "button", "provider": p.id}
		if p.managed.built != nil {
			info := p.managed.built.PublicSignIn
			view["mode"] = info.Mode
			if info.Provider == "" {
				delete(view, "provider")
			}
			if info.InApp != nil {
				view["inApp"] = info.InApp
			}
		}
		d.Public = append(d.Public, view)
	}
	if !authenticated && s.hooks.SignInMethod != nil {
		item, err := s.hooks.SignInMethod(ctx, s.db, s.cfg, locale)
		if err != nil {
			return nil, err
		}
		if item != nil {
			d.Public = append(d.Public, item)
		}
	}
	return d, nil
}
