package apikeys

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
)

type actor struct {
	principal   authorization.Principal
	permissions *authorization.Permissions
	credential  *Credential
}

var (
	personalCreate = authorization.ActionAccess("personalApiKeys", "create")
	settingsRead   = authorization.ActionAccess("apiKeys", "read")
	settingsManage = authorization.ActionAccess("apiKeys", "manage")
)

func (s *Service) Register(mux *http.ServeMux, session func(*http.Request) (authorization.Principal, error)) error {
	registered := s.acl.RegisteredActions()
	for _, check := range []authorization.Check{personalCreate, settingsRead, settingsManage} {
		if _, exists := registered[check]; exists {
			continue
		}
		options := authorization.ActionOptions{CredentialAllowed: true, HighRisk: check != settingsRead, Aliases: []authorization.Check{{Resource: authorization.Resource{Type: "settings", ID: check.Resource.ID}, Action: check.Action}}}
		if err := s.acl.Register(check, options); err != nil {
			return err
		}
	}
	mount := func(pattern string, check authorization.Check, next func(http.ResponseWriter, *http.Request, *actor) error) {
		mux.Handle(pattern, apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
			who, err := s.authenticate(r, session, check)
			if err != nil {
				return err
			}
			return next(w, r, who)
		}))
	}
	for _, method := range []string{"GET", "POST"} {
		mount(method+" /api/apiKeys", personalCreate, s.personal)
	}
	for _, method := range []string{"GET", "DELETE"} {
		mount(method+" /api/apiKeys/{keyId}", personalCreate, s.personal)
	}
	mount("POST /api/apiKeys/{keyId}/rotate", personalCreate, s.personal)
	for _, path := range []string{"grantable", "scopeOptions", "scopeRecords"} {
		mount("GET /api/apiKeys/"+path, personalCreate, s.catalog)
	}
	mount("GET /api/apiKeys/{section}/{value}", personalCreate, s.catalogDetail)
	if !s.routeDisabled("keyAdministrationRoutes") {
		mount("GET /api/apiKeys/members", settingsRead, s.members)
		mount("DELETE /api/apiKeys/members/{keyId}", settingsManage, s.members)
		mount("GET /api/apiKeys/rules", settingsRead, s.rulesRoute)
		mount("PATCH /api/apiKeys/rules", settingsManage, s.rulesRoute)
	}
	if !s.routeDisabled("systemApiKeyRoutes") {
		mount("GET /api/systemApiKeys", settingsRead, s.system)
		mount("POST /api/systemApiKeys", settingsManage, s.system)
		mount("GET /api/systemApiKeys/{identityId}", settingsRead, s.system)
		for _, method := range []string{"PATCH", "DELETE"} {
			mount(method+" /api/systemApiKeys/{identityId}", settingsManage, s.system)
		}
		mount("PUT /api/systemApiKeys/{identityId}/permissions", settingsManage, s.system)
		for _, path := range []string{"rotate", "enable", "disable"} {
			mount("POST /api/systemApiKeys/{identityId}/"+path, settingsManage, s.system)
		}
		mount("GET /api/systemApiKeys/{identityId}/events", settingsRead, s.events)
	}
	return nil
}

func (s *Service) routeDisabled(name string) bool {
	value, ok := s.config.Setting("apiKeys." + name).Value.(bool)
	return ok && !value
}

func (s *Service) authenticate(r *http.Request, session func(*http.Request) (authorization.Principal, error), check authorization.Check) (*actor, error) {
	credential, err := s.Resolve(r)
	if err != nil {
		return nil, err
	}
	return s.authorize(r, session, check, credential)
}

func (s *Service) authorize(r *http.Request, session func(*http.Request) (authorization.Principal, error), check authorization.Check, credential *Credential) (*actor, error) {
	ctx := r.Context()
	if credential != nil {
		if check == personalCreate && credential.System {
			return nil, bad("PERSON_REQUIRED", "A service account has no personal API keys.")
		}
		if err := credential.ACL.Require(ctx, check); err != nil {
			return nil, err
		}
		return &actor{credential.Principal, credential.ACL, credential}, nil
	}
	if session == nil {
		return nil, failure(apierror.Unauthenticated, "AUTHENTICATION_REQUIRED", "Authentication required.")
	}
	principal, err := session(r)
	if err != nil {
		return nil, err
	}
	acl, err := s.acl.Resolve(ctx, principal)
	if err != nil {
		return nil, err
	}
	if check != personalCreate {
		if err := acl.Require(ctx, check); err != nil {
			return nil, err
		}
	}
	return &actor{principal, acl, nil}, nil
}

func jsonBody(w http.ResponseWriter, r *http.Request, dest any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := decoder.Decode(dest); err != nil || !errors.Is(decoder.Decode(new(any)), io.EOF) {
		return bad("VALIDATION_FAILED", "Invalid JSON request body.")
	}
	return nil
}

func writeData(w http.ResponseWriter, status int, data any) error {
	return writeJSON(w, status, map[string]any{"data": data})
}

func writeList(w http.ResponseWriter, data any, meta map[string]any) error {
	return writeJSON(w, http.StatusOK, map[string]any{"data": data, "meta": meta})
}

func writeJSON(w http.ResponseWriter, status int, value any) error {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(value)
}

func reading(r *http.Request) bool { return r.Method == http.MethodGet || r.Method == http.MethodHead }

var likeEscapes = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")

func containsPattern(text string) string { return "%" + likeEscapes.Replace(text) + "%" }

func operation(r *http.Request) string {
	prefix := "/api/apiKeys/" + r.PathValue("keyId")
	if identity := r.PathValue("identityId"); identity != "" {
		prefix = "/api/systemApiKeys/" + identity
	}
	return strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, prefix), "/")
}
