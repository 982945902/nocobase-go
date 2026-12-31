package permissionsets

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/audit"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/submission"
)

const base = "/api/authorization/permissionSets"

type handler struct {
	db           *sql.DB
	authz        *authorization.Service
	app          string
	organization bool
	resolve      func(*http.Request) (*authorization.Permissions, error)
}

type request struct {
	*http.Request
	principal   authorization.Principal
	permissions *authorization.Permissions
}

// Register installs the default application's permission set management API.
func Register(mux *http.ServeMux, db *sql.DB, principal func(*http.Request) (authorization.Principal, error), authz *authorization.Service, cfg config.Config) error {
	return RegisterWithResolver(mux, db, principal, authz, cfg, nil)
}

// RegisterWithResolver also accepts verified scoped credentials for role actions.
func RegisterWithResolver(mux *http.ServeMux, db *sql.DB, principal func(*http.Request) (authorization.Principal, error), authz *authorization.Service, cfg config.Config, resolve func(*http.Request) (*authorization.Permissions, error)) error {
	if mux == nil || db == nil || principal == nil || authz == nil {
		return fmt.Errorf("permission set administration requires a router, database and authorization")
	}
	if resolve == nil {
		resolve = func(r *http.Request) (*authorization.Permissions, error) {
			actor, err := principal(r)
			if err != nil {
				return nil, err
			}
			return authz.Resolve(r.Context(), actor)
		}
	}
	h := &handler{db: db, authz: authz, app: cfg.App.Name, organization: cfg.HasPlugin("organization"), resolve: resolve}
	for _, route := range []struct {
		method, path, action string
		serve                func(http.ResponseWriter, request) error
	}{
		{"GET", "", "view", h.list},
		{"POST", "", "create", h.create},
		{"GET", "/options", "view", h.options},
		{"GET", "/grantableOptions", "", h.options},
		{"GET", "/{key}/{child}", "view", h.secondSegment},
		{"POST", "/subjects/{type}/resolve", "view", h.resolveSubjects},
		{"GET", "/{key}", "view", h.get},
		{"PATCH", "/{key}", "edit", h.update},
		{"DELETE", "/{key}", "delete", h.remove},
		{"POST", "/{key}/assignments", "assign", h.assign},
		{"DELETE", "/{key}/assignments/{assignmentId}", "assign", h.revoke},
	} {
		serve := apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
			permissions, err := resolve(r)
			if err != nil {
				return err
			}
			permissions.SetAuditScope(r.Context())
			if route.action == "" && permissions.IsCredential() {
				return fault(apierror.PermissionDenied, "API_KEY_SESSION_FORBIDDEN", "This operation requires a signed-in session.")
			}
			if route.action != "" {
				if err := requireRole(r, permissions, route.action); err != nil {
					return err
				}
			}
			return route.serve(w, request{r, permissions.Principal(), permissions})
		})
		mux.HandleFunc(route.method+" "+base+route.path, auditPermissionSet(route.method, route.path, serve))
	}
	return nil
}

func AuditWrite(method, path string, serve http.Handler) http.Handler {
	path = strings.TrimPrefix(path, "/authorization/permissionSets")
	path = strings.ReplaceAll(path, ":key", "{key}")
	path = strings.ReplaceAll(path, ":assignmentId", "{assignmentId}")
	return auditPermissionSet(method, path, serve.ServeHTTP)
}

func auditPermissionSet(method, path string, serve http.HandlerFunc) http.HandlerFunc {
	const sets = "authorizationPermissionSets"
	const assignments = "authorizationPermissionSetAssignments"
	var operation, label string
	options := audit.RouteOptions{Resource: "settings:authorization.permission-sets"}
	switch method + " " + path {
	case "POST ":
		options.Action, operation, label = "create", "createPermissionSet", "Create a permission set"
	case "PATCH /{key}":
		options.Action, operation, label = "update", "updatePermissionSet", "Edit a permission set"
	case "DELETE /{key}":
		options.Action, operation, label = "delete", "deletePermissionSet", "Delete a permission set"
	case "POST /{key}/assignments":
		options.Action, operation, label = "assign", "assignPermissionSet", "Assign a permission set"
	case "DELETE /{key}/assignments/{assignmentId}":
		options.Action, operation, label = "assign", "unassignPermissionSet", "Remove a permission set assignment"
	default:
		return serve
	}
	options.OperationName = label
	options.OperationNameI18n = &audit.Translation{Namespace: "@nocobase/app-plugin-authorization", Key: "audit.operations." + operation}
	if options.Action != "assign" {
		options.Target, options.ResolveTargets = audit.RecordTargets(sets, options.Action != "delete")
	} else {
		assignmentTargets := func(r *http.Request, key any) audit.Targets {
			return audit.Targets{Source: &audit.Target{Collection: sets, Key: r.PathValue("key")}, Targets: []audit.Target{{Collection: assignments, Key: key}}}
		}
		options.Target = func(r *http.Request) audit.Targets {
			var key any
			if id := r.PathValue("assignmentId"); id != "" {
				key = id
			}
			return assignmentTargets(r, key)
		}
		if method == http.MethodPost {
			options.ResolveTargets = func(result audit.ExecutionResult, r *http.Request) audit.Targets {
				return assignmentTargets(r, audit.RecordKey(result.Response, "data", "id"))
			}
		}
	}
	return audit.DescribeAudit(options, serve)
}

func requireRole(r *http.Request, p *authorization.Permissions, action string) error {
	err := p.Require(r.Context(), authorization.ActionAccess("authorization.roles", action))
	if err != nil {
		if deniedAction, ok := strings.CutPrefix(err.Error(), "No grant allows resource:authorization.roles."); ok {
			return fault(apierror.PermissionDenied, "AUTHORIZATION_DENIED", "No grant allows authorization.roles."+deniedAction)
		}
	}
	return err
}

func submit[T any](h *handler, w http.ResponseWriter, r request, status int, input any, affected *[]authorization.Subject, run func(*sql.Tx) (T, error)) error {
	key := r.Header.Get("Idempotency-Key")
	if key != "" && r.permissions.IsCredential() {
		return fault(apierror.PermissionDenied, "PRINCIPAL_REQUIRED", "An authenticated principal is required.")
	}
	replay := func(T) error {
		p, err := h.resolve(r.Request)
		if err != nil {
			return err
		}
		return requireRole(r.Request, p, "view")
	}
	data, replayed, err := submission.Execute(r.Context(), h.db, key, h.app+":"+r.principal.ID, r.Method+" "+r.URL.EscapedPath(), input, replay, run)
	if err != nil {
		return err
	}
	if !replayed && affected != nil {
		h.authz.NotifyPermissionsChanged(r.Context(), (*affected)...)
	}
	w.Header().Set("Idempotency-Replayed", strconv.FormatBool(replayed))
	return respond(w, status, data, nil)
}

func respond(w http.ResponseWriter, status int, data any, meta map[string]int64) error {
	if status == http.StatusNoContent {
		w.WriteHeader(status)
		return nil
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(struct {
		Data any              `json:"data"`
		Meta map[string]int64 `json:"meta,omitempty"`
	}{data, meta})
}

func fault(status apierror.Status, reason, message string) *apierror.Error {
	return apierror.New(apierror.Options{Status: status, Reason: reason, Domain: "authorization", Message: message})
}

func missing(key string) error {
	return fault(apierror.NotFoundStatus, "PERMISSION_SET_NOT_FOUND", fmt.Sprintf("Permission Set %s was not found.", key))
}

func conflict(message string) error {
	return fault(apierror.AlreadyExists, "PERMISSION_SET_CONFLICT", message)
}

func invalid(field, message string) error {
	return apierror.New(apierror.Options{Status: apierror.InvalidArgument, Reason: "INVALID_AUTHORIZATION_INPUT", Domain: "authorization", Message: message, FieldViolations: []apierror.FieldViolation{{Field: field, Description: message}}})
}
