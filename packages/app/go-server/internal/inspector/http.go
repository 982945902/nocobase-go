// Package inspector exposes read-only authorization diagnostics to unrestricted sessions.
package inspector

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/apikeys"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/permissionsets"
)

const base = "/api/authorization/inspector"

type handler struct {
	db    *sql.DB
	authz *authorization.Service
	keys  *apikeys.Service
}

func Register(mux *http.ServeMux, db *sql.DB, principal func(*http.Request) (authorization.Principal, error), permissions func(*http.Request) (*authorization.Permissions, error), authz *authorization.Service, cfg config.Config) error {
	if mux == nil || db == nil || authz == nil || (principal == nil && permissions == nil) {
		return fmt.Errorf("permission inspector requires a router, database and authorization")
	}
	h := &handler{db: db, authz: authz, keys: apikeys.New(db, authz, cfg)}
	if permissions == nil {
		permissions = func(r *http.Request) (*authorization.Permissions, error) {
			credential, err := h.keys.Resolve(r)
			if err != nil {
				return nil, err
			}
			if credential != nil {
				return credential.ACL, nil
			}
			caller, err := principal(r)
			if err != nil {
				return nil, err
			}
			return authz.Resolve(r.Context(), caller)
		}
	}
	guard := func(pattern string, serve func(http.ResponseWriter, *http.Request, *authorization.Permissions) error) {
		mux.HandleFunc(pattern, apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
			caller, err := permissions(r)
			if err != nil {
				return err
			}
			if !caller.IsUnrestricted() {
				return apierror.New(apierror.Options{Status: apierror.PermissionDenied, Reason: "AUTHORIZATION_DENIED", Domain: "authorization", Message: "Only an unrestricted role can use the permission inspector."})
			}
			return serve(w, r, caller)
		}))
	}
	for _, route := range []struct {
		method string
		path   string
		serve  func(http.ResponseWriter, *http.Request) error
	}{
		{"POST", "/decide", h.decide},
		{"POST", "/batchDecide", h.batchDecide},
		{"POST", "/records", h.records},
		{"GET", "/configuredAccess", h.configured},
		{"GET", "/health", h.health},
	} {
		guard(route.method+" "+base+route.path, func(w http.ResponseWriter, r *http.Request, _ *authorization.Permissions) error {
			return route.serve(w, r)
		})
	}
	organizationEnabled := cfg.HasPlugin("organization")
	guard("GET "+base+"/options", func(w http.ResponseWriter, r *http.Request, caller *authorization.Permissions) error {
		data, err := permissionsets.Options(r.Context(), db, authz, caller, false, organizationEnabled)
		if err != nil {
			return err
		}
		return respond(w, data)
	})
	guard("GET "+base+"/subjects/{type}", func(w http.ResponseWriter, r *http.Request, caller *authorization.Permissions) error {
		return permissionsets.ListSubjects(w, r, db, caller, organizationEnabled)
	})
	guard("POST "+base+"/subjects/{type}/resolve", func(w http.ResponseWriter, r *http.Request, caller *authorization.Permissions) error {
		return permissionsets.ResolveSubjects(w, r, db, caller, organizationEnabled)
	})
	return nil
}

func respond(w http.ResponseWriter, data any) error {
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(struct {
		Data any `json:"data"`
	}{Data: data})
}

func invalid(field, description string) error {
	return apierror.InvalidInput([]apierror.InputIssue{{Path: []any{field}, Message: description}})
}

func parseBody(w http.ResponseWriter, r *http.Request, value any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return invalid("body", "Expected a JSON object matching the requested operation.")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return invalid("body", "Expected a single JSON object.")
	}
	return nil
}

func validateReference(field string, kind, id *string) error {
	*kind, *id = strings.TrimSpace(*kind), strings.TrimSpace(*id)
	if *kind == "" || *id == "" {
		return invalid(field, "Expected a type and id.")
	}
	return nil
}

func validateCheck(check *authorization.Check, field string) error {
	if err := validateReference(field+"resource", &check.Resource.Type, &check.Resource.ID); err != nil {
		return err
	}
	if check.Action == "" {
		return invalid(field+"action", "Expected a non-empty action.")
	}
	return nil
}

func (h *handler) key(ctx context.Context, subject authorization.Subject) (*apikeys.InspectedKey, error) {
	if subject.Type != "apiKey" {
		return nil, nil
	}
	key, err := h.keys.InspectKey(ctx, subject.ID)
	if err != nil || key != nil {
		return key, err
	}
	return nil, apierror.New(apierror.Options{Status: apierror.NotFoundStatus, Reason: "INSPECTOR_SUBJECT_NOT_FOUND", Domain: "authorization", Message: fmt.Sprintf("No %s %s to inspect.", subject.Type, subject.ID)})
}
