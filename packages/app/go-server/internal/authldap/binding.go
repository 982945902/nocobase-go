package authldap

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/authentication"
)

const PackageName = "@nocobase/app-plugin-auth-ldap"

type Binding struct{ service *service }

func NewBinding(h *host.Host, auth *authentication.Service) (*Binding, error) {
	s, err := newService(h, auth, false)
	if err != nil {
		return nil, err
	}
	return &Binding{s}, nil
}

func (b *Binding) RegisterSignIn(mux *http.ServeMux) {
	s := b.service
	if s.endpointInstalled {
		s.auth.RegisterExternalSignIn(mux, "POST /api/auth/sign-in/ldap", s.signIn)
	}
}

func (b *Binding) Config() map[string]any {
	s := b.service.settings
	cfg := map[string]any{
		"enabled": s.Enabled, "directoryType": s.DirectoryType, "providerId": s.ProviderID, "url": s.urls,
		"startTls": s.StartTLS, "allowInsecureTransport": s.AllowInsecureTransport,
		"connectTimeout": s.ConnectTimeout, "timeout": s.Timeout, "deadline": s.Deadline,
		"userSearch": s.UserSearch, "users": s.Users,
	}
	if s.Label != "" {
		cfg["label"] = s.Label
	}
	if s.Labels != nil {
		cfg["labels"] = s.Labels
	}
	if s.BindDN != "" {
		cfg["bindDn"] = s.BindDN
	}
	if s.UserDNTemplate != "" {
		cfg["userDnTemplate"] = s.UserDNTemplate
	}
	attr := s.Attributes
	if attr.Phone == nil {
		attr.Phone = new(string)
	}
	cfg["attributes"] = attr
	g := s.Groups
	groups := map[string]any{"mode": g.Mode, "attribute": g.Attribute, "nested": g.Nested, "searchFilter": g.SearchFilter, "matchByName": g.MatchByName, "mappings": g.Mappings}
	if g.SearchBase != nil {
		groups["searchBase"] = *g.SearchBase
	}
	cfg["groups"] = groups
	tls := map[string]any{"rejectUnauthorized": s.TLS.RejectUnauthorized}
	if s.TLS.ServerName != "" {
		tls["serverName"] = s.TLS.ServerName
	}
	cfg["tls"] = tls
	return map[string]any{"ldap": cfg, "endpointInstalled": b.service.endpointInstalled, "bindConfigured": s.BindPassword != "", "caConfigured": s.TLS.CA != "", "clientConfigured": s.TLS.Cert != "" && s.TLS.Key != ""}
}

const SettingsPath = "/authLdap/settings"
const ConnectionPath = "/authLdap/connection/test"

type Invocation struct {
	*Binding
	UserID                          string
	test, counted, admitted, probed bool
	sets                            json.RawMessage
}

func (b *Binding) Open(r *http.Request, test bool) (*Invocation, error) {
	check, reason := readSettings, "AUTHENTICATION_SETTINGS_FORBIDDEN"
	if test {
		check, reason = testConnection, "AUTH_LDAP_CONNECTION_TEST_FORBIDDEN"
	}
	p, err := b.service.authorize(r, check, reason)
	if err != nil {
		return nil, err
	}
	return &Invocation{Binding: b, UserID: p.ID, test: test}, nil
}

func (i *Invocation) Call(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
	s := i.service
	switch method {
	case "ldap.access":
		var a struct{ ID, Action string }
		if json.Unmarshal(payload, &a) != nil {
			break
		}
		if i.test {
			return json.Marshal(a.ID == testConnection.Resource.ID && a.Action == testConnection.Action)
		}
		return json.Marshal(a.ID == readSettings.Resource.ID && a.Action == readSettings.Action)
	case "ldap.count":
		var args struct {
			Actor  string
			Window int
		}
		if !i.test || i.counted || json.Unmarshal(payload, &args) != nil || args.Actor != i.UserID || args.Window != 60000 {
			break
		}
		i.counted = true
		count, err := s.testCounter.Increment(ctx, i.UserID, 1, time.Minute)
		if err != nil {
			return nil, err
		}
		i.admitted = count.Count <= 6
		return json.Marshal(count.Count)
	case "ldap.permissionSets":
		if i.test && !i.admitted {
			break
		}
		if i.sets != nil {
			return i.sets, nil
		}
		sets, _, err := s.describeSets(ctx, s.settings)
		if err != nil {
			return nil, err
		}
		i.sets, err = json.Marshal(sets)
		return i.sets, err
	case "ldap.probe":
		var args struct{ Username string }
		if !i.test || !i.admitted || i.probed || json.Unmarshal(payload, &args) != nil || textLength(strings.TrimSpace(args.Username)) > maxUsername {
			break
		}
		i.probed = true
		settings, issues := configSettings(s.host.Config, true)
		if firstError(issues) != nil {
			result := testResult{}
			for _, issue := range issues {
				if issue.Level == "error" {
					issue.Params["path"] = issue.Path
					result.Stages = append(result.Stages, testStage{"config", "failed", issue.Code, issue.Params, "ldap." + issue.Path + " " + issue.Message})
				}
			}
			return json.Marshal(result)
		}
		var groups []string
		result := (directory{settings}).probeDirectory(ctx, args.Username, &groups)
		return json.Marshal(map[string]any{"url": result.URL, "ok": result.OK, "stages": result.Stages, "groups": groups})
	}
	return nil, errors.New("invalid LDAP operation")
}
