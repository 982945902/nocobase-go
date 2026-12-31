package authsettings

import (
	"context"
	"slices"
	"strings"
)

func message(key, value string) map[string]string {
	return map[string]string{"key": "settings.methods." + key, "ns": "@nocobase/app-plugin-authentication", "defaultValue": value}
}

func (s *service) methods(ctx context.Context, state snapshot, password bool) ([]map[string]any, any, error) {
	entries := s.compile(state)
	all := providers(s.cfg, entries)
	method := func(id, title, description, configuration, status string, signIn bool) map[string]any {
		return map[string]any{"id": id, "title": message(id+".title", title), "description": message(id+".description", description), "config": configuration, "status": status, "signInEntry": signIn, "providers": []string{}}
	}
	selected := func(kind string) *authenticator {
		var first *authenticator
		for index := range entries {
			a := &entries[index]
			if a.kind == kind {
				if a.status == "active" {
					return a
				}
				if first == nil {
					first = a
				}
			}
		}
		return first
	}
	pathFor := func(kind, name string) string {
		if a := selected(kind); a != nil {
			name = a.name
		}
		return group + name
	}
	failures := func(view map[string]any, kinds ...string) {
		issues := []map[string]string{}
		for _, a := range entries {
			if a.status != "error" {
				continue
			}
			for _, kind := range kinds {
				if a.kind == kind {
					issues = append(issues, map[string]string{"name": a.name, "message": a.problem})
					break
				}
			}
		}
		if len(issues) > 0 {
			view["failedAuthenticators"] = issues
		}
	}
	attach := func(view map[string]any, kind string) {
		if a := selected(kind); a != nil {
			view["authenticator"] = a.name
			switch a.status {
			case "active":
				view["status"] = "enabled"
				view["origin"] = s.origin(state, group+a.name)
			default:
				view["status"] = a.status
			}
		}
		failures(view, kind)
	}
	passwordStatus := "disabled"
	if password {
		passwordStatus = "enabled"
	}
	base := method("password", "Password", "Email and a password", "auth.emailAndPassword", passwordStatus, true)
	base["description"] = message("password.descriptionEmail", "Email and a password")
	base["origin"] = s.origin(state, passwordPath+"enabled")
	var username any
	if a := selected("username"); a != nil {
		base["authenticator"], base["config"] = a.name, "auth.emailAndPassword · "+group+a.name
		if a.status == "active" {
			base["description"] = message("password.description", "Email or username and a password")
			username = map[string]any{"minLength": 3, "maxLength": 30, "origin": s.origin(state, group+a.name)}
		}
	}
	failures(base, "username")
	device := method("device", "Command line sign-in", "Approve a command-line tool’s sign-in in the browser (/device)", pathFor("device-authorization", "device"), "notConfigured", false)
	if selected("bearer") != nil {
		device["config"] = device["config"].(string) + " · " + pathFor("bearer", "bearer")
	}
	attach(device, "device-authorization")
	failures(device, "device-authorization", "bearer")
	result := []map[string]any{base, device}
	if s.cfg.HasPlugin("api-keys") || selected("api-key") != nil {
		apiKeys := method("api-key", "API keys", "Programs call the API without the sign-in page", pathFor("api-key", "api-key"), "notConfigured", false)
		apiKeys["title"] = message("apiKey.title", "API keys")
		apiKeys["description"] = message("apiKey.description", "Programs call the API without the sign-in page")
		attach(apiKeys, "api-key")
		result = append(result, apiKeys)
	}
	contributions, err := s.hooks.SignInRegistry.view(ctx, true)
	if err != nil {
		return nil, nil, err
	}
	for _, m := range contributions.Methods {
		view := map[string]any{"id": m.ID, "title": m.Title, "status": m.Status, "signInEntry": m.SignInEntry, "providers": []string{}}
		if m.Description != nil {
			view["description"] = m.Description
		}
		if m.DetailsPath != "" {
			view["detailsPath"] = m.DetailsPath
		}
		if m.EntryTitle != nil {
			view["entryTitle"] = m.EntryTitle
		}
		if m.EntryLabel != nil {
			view["entryLabel"] = m.EntryLabel
		}
		if m.AuthenticatorType != "" {
			view["config"] = pathFor(m.AuthenticatorType, m.ID)
			if a := selected(m.AuthenticatorType); a != nil {
				view["authenticator"] = a.name
				failures(view, m.AuthenticatorType)
				if m.Status == "notConfigured" {
					if view["failedAuthenticators"] != nil {
						view["status"] = "error"
					} else if a.status == "disabled" {
						view["status"] = "disabled"
					}
				}
			}
		} else if m.Config != "" {
			view["config"] = m.Config
		}
		if path := m.ConfigPath; path != "" {
			if path == "auth.authenticators" {
				path = "auth.plugins"
				if a := selected(m.ID); a != nil && a.status == "active" {
					path = group + a.name
				}
			}
			view["origin"] = s.origin(state, path)
		}
		result = append(result, view)
	}
	for _, kind := range []string{"oidc", "social"} {
		id, title, description, configPath := "sso", "Single sign-on (OIDC)", "Feishu, DingTalk, WeCom, Okta, Microsoft Entra ID and more", "auth.plugins"
		if kind == "social" {
			id, title, description, configPath = "social", "Social accounts", "Google, GitHub, Microsoft and more", "auth.socialProviders"
		}
		namedPath := group + "* (" + kind + ")"
		view := method(id, title, description, namedPath, "notConfigured", true)
		view["guide"] = id
		ids := []string{}
		incomplete := []map[string]any{}
		code := []map[string]string{}
		for _, p := range all {
			if p.kind != kind || slices.Contains(contributions.Hidden, p.id) {
				continue
			}
			ids = append(ids, p.id)
			if s.providerConfigured(p) {
				view["status"] = "enabled"
			} else if view["status"] != "enabled" {
				view["status"] = "incomplete"
			}
			if len(p.missing) > 0 {
				incomplete = append(incomplete, map[string]any{"id": p.id, "missing": p.missing})
			}
			if p.managed == nil {
				code = append(code, map[string]string{"id": p.id, "name": p.name})
			}
			if view["origin"] == nil {
				path := configPath
				if p.managed != nil {
					path = group + p.managed.name
				}
				view["origin"] = s.origin(state, path)
			}
		}
		if len(code) > 0 {
			view["codeProviders"] = code
			view["config"] = configPath
			if len(code) != len(ids) || selected(kind) != nil {
				view["config"] = configPath + ", " + namedPath
			}
		}
		if len(incomplete) > 0 {
			view["incompleteProviders"] = incomplete
		}
		if len(ids) == 0 {
			if a := selected(kind); a != nil {
				view["status"] = a.status
			}
		}
		failures(view, kind)
		view["providers"] = ids
		result = append(result, view)
	}
	two := method("twoFactor", "Two-factor authentication", "Enter a one-time code after the password", pathFor("two-factor", "two-factor"), "notConfigured", false)
	attach(two, "two-factor")
	passkey := method("passkey", "Passkeys", "Sign in with a fingerprint, face or security key", "passkey()", "notConfigured", true)
	passkey["guide"], passkey["configNote"] = "passkey", message("migration", "Database migration")
	return append(result, two, passkey), username, nil
}

func splitList(value any) []string {
	if strings, ok := value.([]string); ok {
		return strings
	}
	list, _ := value.([]any)
	values := make([]string, 0, len(list))
	for _, item := range list {
		if s := text(item); s != "" {
			values = append(values, s)
		}
	}
	return values
}

func localeLabel(locale, fallback string, values map[string]any) string {
	labels := record(values["labels"])
	language, _, _ := strings.Cut(locale, "-")
	secret := valueString(values["clientSecret"])
	for _, candidate := range []string{locale, language} {
		if value := text(labels[candidate]); value != "" && (secret == "" || !strings.Contains(value, secret)) {
			return value
		}
	}
	return fallback
}
