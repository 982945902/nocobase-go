package authsettings

import (
	"cmp"
	"strings"

	"nocobase.local/server/internal/config"
)

type publicSignIn struct {
	Provider, Mode, Label  string
	CountsAsFallbackSignIn *bool
	InApp                  map[string]any
}

func (info *publicSignIn) fallback() bool {
	return info.CountsAsFallbackSignIn == nil || *info.CountsAsFallbackSignIn
}

func (p provider) visibleEntry() bool {
	if p.managed == nil {
		return false
	}
	if p.managed.built == nil {
		return true
	}
	info := p.managed.built.PublicSignIn
	return info != nil && cmp.Or(info.Provider, p.managed.name) == p.id
}

func (p provider) publicLabel(locale string) string {
	return localeLabel(locale, p.managed.label, p.managed.values)
}

func (g oauthGrant) valid(id string) bool {
	if g.Kind == "social" {
		_, ok := socials[id]
		return ok && g.AuthorizationURL == "" && g.TokenURL == "" && g.UserInfoURL == "" && g.DiscoveryURL == ""
	}
	if g.Kind != "oidc" {
		return false
	}
	for _, address := range []string{g.DiscoveryURL, g.AuthorizationURL, g.TokenURL, g.UserInfoURL} {
		if address != "" && !safeProviderURL(address) {
			return false
		}
	}
	return g.DiscoveryURL != "" || g.AuthorizationURL != "" && g.TokenURL != "" && g.UserInfoURL != ""
}

// A script can choose among deployment-bound providers, never the destination of an unsealed credential.
func (s *service) bindProviders(d *definition, a *authenticator, built *extensionBuild, owners map[string]string) string {
	if len(built.Providers) == 0 && built.PublicSignIn == nil {
		return ""
	}
	const invalid = "The authenticator provider is not available."
	grant := s.hooks.SignInRegistry.grants[d.extension.source.owner]
	var visible bool
	for _, values := range built.Providers {
		id, kind := text(values["id"]), text(values["kind"])
		g, ok := grant.OAuthProviders[id]
		if !ok || g.Type != a.kind || g.Entry != a.name || g.Kind != kind || reservedProvider(s.cfg, id) || owners["provider/"+id] != "" {
			return invalid
		}
		for _, p := range built.bound {
			if p.id == id {
				return invalid
			}
		}
		if text(values["authorizationUrl"]) != g.AuthorizationURL || text(values["tokenUrl"]) != g.TokenURL || text(values["userInfoUrl"]) != g.UserInfoURL || text(values["discoveryUrl"]) != g.DiscoveryURL {
			return invalid
		}
		if text(values["clientId"]) == "" || values["clientId"] != a.values["clientId"] || values["clientId"] == config.Redacted {
			return invalid
		}
		if values["secret"] == true {
			f := d.field("clientSecret")
			if f == nil || !f.secret || text(a.values["clientSecret"]) == "" {
				return invalid
			}
			values["clientSecret"] = a.values["clientSecret"]
		} else if values["tokenEndpointAuthMethod"] != "none" {
			return invalid
		}
		name := cmp.Or(text(values["name"]), id)
		if kind == "social" {
			name = cmp.Or(socialNames[id], id)
		}
		p := provider{id: id, kind: kind, name: name, values: values, missing: missingProvider(id, kind, values)}
		if !providerSupported(p) {
			return invalid
		}
		built.bound = append(built.bound, p)
		if info := built.PublicSignIn; info != nil && cmp.Or(info.Provider, a.name) == id {
			visible = true
		}
	}
	if info := built.PublicSignIn; info != nil {
		if !visible || info.Mode != "button" && info.Mode != "form" || info.InApp != nil && info.InApp["enabled"] != true && info.InApp["enabled"] != false {
			return invalid
		}
		if info.InApp != nil {
			for key := range info.InApp {
				if new(config.Inspection).IsSensitive(key) || strings.Contains(key, ".") {
					return invalid
				}
			}
		}
	}
	for _, p := range built.bound {
		owners["provider/"+p.id] = a.name
	}
	return ""
}
