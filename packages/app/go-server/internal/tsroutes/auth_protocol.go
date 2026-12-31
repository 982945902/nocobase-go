package tsroutes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/audit"
	"nocobase.local/server/internal/locales"
)

const protocolPath = "/auth/*"

type AuthProtocol struct {
	Mux           *http.ServeMux
	ClientAddress func(*http.Request) string
	ProviderState func(context.Context, string) (map[string]any, error)
}

func protocolRequest(r *http.Request) *http.Request {
	if !strings.HasSuffix(r.URL.Path, "/") || r.URL.Path == "/api/auth/" || !strings.HasSuffix(r.URL.EscapedPath(), "/") {
		return r
	}
	request := r.WithContext(r.Context())
	u := *r.URL
	u.Path = strings.TrimSuffix(u.Path, "/")
	u.RawPath = strings.TrimSuffix(u.RawPath, "/")
	request.URL = &u
	return request
}

// Only the route template crosses the VM boundary. Wildcards can contain reset tokens.
func (p *AuthProtocol) request(r *http.Request) requestInput {
	_, pattern := p.Mux.Handler(r)
	_, route, ok := strings.Cut(pattern, " ")
	if !ok || !strings.HasPrefix(route, "/api/auth/") {
		route = "/api/auth/"
	}
	return requestInput{Method: r.Method, Path: route, URL: "http://localhost" + route, Params: map[string]string{}, Headers: map[string]string{}, Query: url.Values{}, Locale: locales.FromContext(r.Context()), DefaultLocale: locales.DefaultFromContext(r.Context()), Protocol: &protocolInput{ClientAddress: p.ClientAddress(r), Observed: audit.Observed(r.Context())}}
}

type protocolInput struct {
	Observed      bool   `json:"observed"`
	ClientAddress string `json:"clientAddress"`
}

type protocolDispatch struct {
	Method, Path string
	Observed     bool
	Audit        *struct {
		Resource, Action      string
		AuthenticationAttempt bool
		CaptureBody           *bool
		OperationName         protocolLabel
	}
}

func (p *AuthProtocol) dispatch(w http.ResponseWriter, r *http.Request, input requestInput, out json.RawMessage) error {
	var result struct{ Protocol *protocolDispatch }
	if err := json.Unmarshal(out, &result); err != nil {
		return err
	}
	cmd := result.Protocol
	if cmd == nil || cmd.Method != r.Method || cmd.Path != input.Path || cmd.Observed != (input.Protocol.Observed && cmd.Audit != nil) {
		return errors.New("invalid authentication protocol dispatch")
	}
	next := apierror.ServeMux(p.Mux).ServeHTTP
	if spec := cmd.Audit; spec != nil {
		label := spec.OperationName
		if spec.CaptureBody == nil || *spec.CaptureBody || !strings.HasPrefix(spec.Action, "auth:") || (spec.Resource != "user" && spec.Resource != "apikey") || label.NS != AuthenticationPlugin || !strings.HasPrefix(label.Key, "audit.operations.") || label.DefaultValue == "" {
			return errors.New("invalid authentication audit metadata")
		}
		target := func(key any) audit.Targets {
			return audit.Targets{Targets: []audit.Target{{Collection: spec.Resource, Key: key}}}
		}
		next = audit.DescribeAudit(audit.RouteOptions{Action: spec.Action, Resource: spec.Resource, OperationName: label.DefaultValue, OperationNameI18n: &audit.Translation{Namespace: label.NS, Key: label.Key}, CaptureBody: spec.CaptureBody, AuthenticationAttempt: spec.AuthenticationAttempt,
			Target: func(*http.Request) audit.Targets { return target(nil) }, ResolveTargets: func(result audit.ExecutionResult, r *http.Request) audit.Targets {
				if spec.Resource == "apikey" {
					return target(result.Value)
				}
				if scope := audit.ScopeFrom(r.Context()); scope != nil && scope.Actor.UserID != "" {
					return target(scope.Actor.UserID)
				}
				return target(nil)
			}}, next)
	}
	next(w, r)
	return nil
}

type protocolLabel struct{ NS, Key, DefaultValue string }

func (label *protocolLabel) probe(handler http.Handler) (http.Handler, error) {
	if label == nil || label.NS != AuthenticationPlugin || label.Key != "audit.operations.testAuthenticator" || label.DefaultValue == "" {
		return nil, errors.New("invalid authenticator test audit descriptor")
	}
	capture := false
	return audit.DescribeAudit(audit.RouteOptions{Action: "authentication:testAuthenticator", Resource: "authenticator", OperationName: label.DefaultValue, OperationNameI18n: &audit.Translation{Namespace: label.NS, Key: label.Key}, CaptureBody: &capture, Target: func(r *http.Request) audit.Targets {
		return audit.Targets{Targets: []audit.Target{{Collection: "authenticator", Key: r.PathValue("name")}}}
	}}, handler.ServeHTTP), nil
}
