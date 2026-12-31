package authsettings

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"nocobase.local/server/internal/apierror"
)

var probeClient = &http.Client{
	Timeout:       10 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

type AuthenticatorProbe struct {
	draft                 AuthenticatorWrite
	actor                 string
	count                 int64
	entry, changes, saved map[string]any
}

func (s *service) testAuthenticator(w http.ResponseWriter, r *http.Request, actor string, _ bool) error {
	p, err := s.prepareProbe(w, r, actor)
	if err != nil {
		return err
	}
	if p.count > 10 {
		w.Header().Set("Retry-After", "60")
		return fault(apierror.ResourceExhausted, "AUTHENTICATION_AUTHENTICATOR_TEST_LIMITED", "Too many authenticator tests. Try again in a minute.", nil)
	}
	return dataResponse(w, 200, p.Run(r.Context()))
}

func (s *service) prepareProbe(w http.ResponseWriter, r *http.Request, actor string) (*AuthenticatorProbe, error) {
	count, err := s.testCounter.Increment(r.Context(), actor, 1, time.Minute)
	if err != nil {
		return nil, err
	}
	p := &AuthenticatorProbe{actor: actor, count: int64(count.Count)}
	if p.count > 10 {
		return p, nil
	}
	name := r.PathValue("name")
	if !namePattern.MatchString(name) || name == "credential" {
		return nil, badRequest("Invalid authenticator name.")
	}
	slog.InfoContext(r.Context(), "Authentication authenticator tested", "operation", "authenticationTestAuthenticator", "actor", actor, "authenticator", name)
	input, err := decode(w, r)
	if err != nil {
		return nil, err
	}
	if err := validateBody(input, []string{"type", "values"}); err != nil {
		return nil, err
	}
	state, err := s.load(r.Context())
	if err != nil {
		return nil, err
	}
	saved := s.entry(state, name)
	kind := text(input["type"])
	if kind == "" {
		kind = text(saved["type"])
	}
	if kind == "" {
		return nil, missingAuthenticator()
	}
	def := state.definition(kind)
	if !def.testable() {
		return nil, fault(apierror.FailedPrecondition, "AUTHENTICATION_AUTHENTICATOR_TEST_UNSUPPORTED", "This authenticator type has no connection test.", nil)
	}
	prefix := group + name + "."
	changes, err := draftValues(name, def, record(input["values"]))
	if err != nil {
		return nil, err
	}
	var entry map[string]any
	if text(saved["type"]) == kind {
		entry = s.entry(draft(state, changes), name)
	} else {
		entry = map[string]any{"type": kind}
		for key, value := range changes {
			entry[strings.TrimPrefix(key, prefix)] = value
		}
	}
	p.draft = AuthenticatorWrite{service: s, state: state, action: "probe", name: name, definition: def, input: input}
	p.entry, p.saved, p.changes = entry, saved, changes
	return p, nil
}

func (p *AuthenticatorProbe) Request(ctx context.Context) (map[string]any, string, error) {
	info := map[string]any{"actor": p.actor, "count": p.count}
	if p.count > 10 {
		return map[string]any{"browserSession": true, "probe": info}, "", nil
	}
	data, body, err := p.draft.Request(ctx)
	if err != nil {
		return nil, "", err
	}
	data["probe"] = info
	return data, body, nil
}

func (p *AuthenticatorProbe) Run(ctx context.Context) map[string]any {
	if p.entry == nil || p.count > 10 || ctx.Err() != nil {
		return failedProbe("FAILED", "Authenticator test unavailable.")
	}
	s, name, def, input := p.draft.service, p.draft.name, p.draft.definition, p.draft.input
	entry, saved, changes := p.entry, p.saved, p.changes
	p.entry = nil
	prefix := group + name + "."
	if requiresSecret(saved, entry, changes, prefix, s.cfg.Auth.Authenticators[name]) {
		return failedProbe("SECRET_REQUIRED", "Enter the client secret again for the changed address.")
	}
	entry["enabled"] = true
	if message := validateEntry(name, entry, def); message != "" {
		return failedProbe("INVALID_SETTINGS", message)
	}
	if def.extension != nil {
		if problem := s.checkType(def, name, record(input["values"])); problem != "" {
			return failedProbe("INVALID_SETTINGS", problem)
		}
		var result map[string]any
		if err := s.invokeType(def, "test", name, s.projected(def, name, entry), nil, "", &result); err != nil {
			return failedProbe("FAILED", "Authenticator test failed.")
		}
		return result
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return probeOIDC(ctx, entry, s.callback(name))
}

func failedProbe(code, message string) map[string]any {
	return map[string]any{"ok": false, "code": code, "message": message}
}

func probeOIDC(ctx context.Context, values map[string]any, callback string) map[string]any {
	tokenURL := text(values["tokenUrl"])
	discovery := text(values["discoveryUrl"])
	if discovery != "" {
		if !safeProviderURL(discovery) {
			return failedProbe("DISCOVERY_INVALID", "The discovery URL is invalid or insecure.")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, discovery, nil)
		if err != nil {
			return failedProbe("DISCOVERY_INVALID", "The discovery document is invalid.")
		}
		req.Header.Set("Accept", "application/json")
		res, err := probeClient.Do(req)
		if err != nil {
			return failedProbe("UNREACHABLE", "Could not reach the identity provider.")
		}
		var document struct {
			Authorization string `json:"authorization_endpoint"`
			Token         string `json:"token_endpoint"`
		}
		err = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&document)
		res.Body.Close()
		if _, ok := endpoint(document.Authorization); res.StatusCode != 200 || err != nil || !ok {
			return failedProbe("DISCOVERY_INVALID", "The discovery document is invalid.")
		}
		if tokenURL == "" {
			tokenURL = document.Token
		}
		if strings.HasPrefix(discovery, "https://") && !strings.HasPrefix(tokenURL, "https://") {
			return failedProbe("DISCOVERY_INVALID", "The token endpoint is insecure.")
		}
	}
	if !safeProviderURL(tokenURL) {
		return failedProbe("DISCOVERY_INVALID", "The token endpoint is invalid or insecure.")
	}
	body := url.Values{"grant_type": {"authorization_code"}, "code": {"nocobase-connection-test"}, "redirect_uri": {callback}, "client_id": {valueString(values["clientId"])}, "client_secret": {valueString(values["clientSecret"])}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(body.Encode()))
	if err != nil {
		return failedProbe("DISCOVERY_INVALID", "The token endpoint is invalid.")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := probeClient.Do(req)
	if err != nil {
		return failedProbe("UNREACHABLE", "Could not reach the identity provider.")
	}
	defer res.Body.Close()
	var answer struct {
		Error string `json:"error"`
	}
	_ = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&answer)
	switch {
	case res.StatusCode == http.StatusUnauthorized || answer.Error == "invalid_client":
		return failedProbe("CREDENTIALS_REJECTED", "The identity provider rejected the client credentials.")
	case res.StatusCode == http.StatusNotFound || res.StatusCode >= 500 || res.StatusCode >= 300 && res.StatusCode < 400:
		return failedProbe("TOKEN_ENDPOINT_FAILED", "The token endpoint did not accept the test request.")
	default:
		return map[string]any{"ok": true, "message": "Connected to the identity provider."}
	}
}
