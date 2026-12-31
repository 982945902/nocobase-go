// Package accessrules serves the authorization rule settings APIs.
package accessrules

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/audit"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/permissionsets"
	"nocobase.local/server/internal/submission"
)

type ruleKind struct {
	name, label, table, assignments, foreignKey string
	auditPlugin, auditCollection, auditLabel    string
}

var kinds = []ruleKind{
	{name: "defaultAccess", label: "Default-access", table: `"authorization_default_access_rules"`, auditPlugin: "default-access", auditCollection: "authorizationDefaultAccessRules", auditLabel: "default access rule"},
	{name: "sharingRules", label: "Sharing", table: `"authorization_sharing_rules"`, assignments: `"authorization_sharing_rule_assignments"`, foreignKey: `"sharing_rule_id"`, auditPlugin: "sharing-rules", auditCollection: "authorizationSharingRules", auditLabel: "sharing rule"},
	{name: "restrictionRules", label: "Restriction", table: `"authorization_restriction_rules"`, assignments: `"authorization_restriction_rule_assignments"`, foreignKey: `"restriction_rule_id"`, auditPlugin: "restriction-rules", auditCollection: "authorizationRestrictionRules", auditLabel: "restriction rule"},
}

type handler struct {
	db           *sql.DB
	authz        *authorization.Service
	resolve      func(*http.Request) (*authorization.Permissions, error)
	app          string
	kind         ruleKind
	organization bool
}

type request struct {
	*http.Request
	permissions *authorization.Permissions
}

// Register installs each plugin's independently guarded administration routes.
func Register(mux *http.ServeMux, db *sql.DB, principal func(*http.Request) (authorization.Principal, error), permissions func(*http.Request) (*authorization.Permissions, error), authz *authorization.Service, cfg config.Config) error {
	if mux == nil || db == nil || authz == nil || (permissions == nil && principal == nil) {
		return fmt.Errorf("access rule administration requires a router, database and authentication")
	}
	if permissions == nil {
		permissions = func(r *http.Request) (*authorization.Permissions, error) {
			actor, err := principal(r)
			if err != nil {
				return nil, err
			}
			return authz.Resolve(r.Context(), actor)
		}
	}
	for _, kind := range kinds {
		h := &handler{db: db, authz: authz, resolve: permissions, app: cfg.App.Name, kind: kind, organization: cfg.HasPlugin("organization")}
		h.route(mux, "GET", "", "view", h.list)
		h.route(mux, "POST", "", "create", h.create)
		h.route(mux, "PATCH", "/{key}", "edit", h.update)
		h.route(mux, "DELETE", "/{key}", "delete", h.remove)
		h.route(mux, "GET", "/options", "view", h.options)
		h.route(mux, "GET", "/records/{collection}", "view", h.records)
		if kind.assignments != "" {
			h.route(mux, "GET", "/subjects/{type}", "view", func(w http.ResponseWriter, r request) error {
				return permissionsets.ListSubjects(w, r.Request, db, r.permissions, h.organization)
			})
			h.route(mux, "POST", "/subjects/{type}/resolve", "view", func(w http.ResponseWriter, r request) error {
				return permissionsets.ResolveSubjects(w, r.Request, db, r.permissions, h.organization)
			})
		}
	}
	return nil
}

func (h *handler) check(action string) authorization.Check {
	return authorization.ActionAccess("authorization."+h.kind.name, action)
}

func (h *handler) route(mux *http.ServeMux, method, path, action string, serve func(http.ResponseWriter, request) error) {
	handler := apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		permissions, err := h.resolve(r)
		if err != nil {
			return err
		}
		permissions.SetAuditScope(r.Context())
		if err := permissions.Require(r.Context(), h.check(action)); err != nil {
			return err
		}
		return serve(w, request{r, permissions})
	})
	if options, ok := h.kind.auditOptions(action); ok {
		handler = audit.DescribeAudit(options, handler)
	}
	mux.HandleFunc(method+" /api/authorization/"+h.kind.name+path, handler)
}

func (kind ruleKind) auditOptions(action string) (audit.RouteOptions, bool) {
	options := audit.RouteOptions{Action: action, Resource: "resource:authorization." + kind.name}
	var verb string
	switch action {
	case "create":
		verb = "Create"
	case "edit":
		options.Action, verb = "update", "Edit"
	case "delete":
		verb = "Delete"
	default:
		return options, false
	}
	options.OperationName = verb + " a " + kind.auditLabel
	options.OperationNameI18n = &audit.Translation{Namespace: "@nocobase/app-plugin-authz-" + kind.auditPlugin, Key: "audit.operations." + options.Action + "Rule"}
	options.Target, options.ResolveTargets = audit.RecordTargets(kind.auditCollection, action != "delete")
	return options, true
}

func (h *handler) options(w http.ResponseWriter, r request) error {
	data, err := permissionsets.Options(r.Context(), h.db, h.authz, r.permissions, true, h.organization)
	if err != nil {
		return err
	}
	return respond(w, http.StatusOK, data, nil)
}

func (h *handler) list(w http.ResponseWriter, r request) error {
	data, err := h.kind.list(r.Context(), h.db, nil)
	if err != nil {
		return err
	}
	return respond(w, http.StatusOK, data, map[string]int64{"total": int64(len(data))})
}

func (h *handler) create(w http.ResponseWriter, r request) error {
	return h.write(w, r, http.StatusCreated)
}

func (h *handler) update(w http.ResponseWriter, r request) error {
	return h.write(w, r, http.StatusOK)
}

func (h *handler) write(w http.ResponseWriter, r request, status int) error {
	creating := status == http.StatusCreated
	input, err := h.kind.readInput(r.Body, creating)
	if err != nil {
		return err
	}
	ctx := r.Context()
	catalog, err := h.authz.RecordCollections(ctx)
	if err != nil {
		return err
	}
	var initial rule
	if creating {
		initial = input.apply(rule{})
		if err := h.validate(ctx, h.db, catalog, initial); err != nil {
			return err
		}
	}
	return h.submit(w, r, status, input, func(tx *sql.Tx) (rule, []authorization.Subject, error) {
		var previous rule
		current := initial
		if !creating {
			var err error
			previous, err = h.kind.get(ctx, tx, r.PathValue("key"))
			if err != nil {
				return rule{}, nil, err
			}
			current = input.apply(previous)
			if err := h.validate(ctx, tx, catalog, current); err != nil {
				return rule{}, nil, err
			}
		}
		if err := h.kind.save(ctx, tx, current, previous); err != nil {
			return rule{}, nil, err
		}
		return current, h.kind.affected(previous, current), nil
	})
}

func (h *handler) remove(w http.ResponseWriter, r request) error {
	ctx, key := r.Context(), r.PathValue("key")
	return h.submit(w, r, http.StatusNoContent, map[string]string{"key": key}, func(tx *sql.Tx) (rule, []authorization.Subject, error) {
		previous, err := h.kind.get(ctx, tx, key)
		if err != nil {
			return rule{}, nil, err
		}
		if err := h.kind.remove(ctx, tx, previous); err != nil {
			return rule{}, nil, err
		}
		return rule{}, h.kind.affected(previous, rule{}), nil
	})
}

func (h *handler) submit(w http.ResponseWriter, r request, status int, input any, run func(*sql.Tx) (rule, []authorization.Subject, error)) error {
	ctx := r.Context()
	key := r.Header.Get("Idempotency-Key")
	if key == "" {
		return fault(apierror.InvalidArgument, "OPERATION_KEY_REQUIRED", "Standard writes require an Idempotency-Key header.")
	}
	if r.permissions.IsCredential() {
		return fault(apierror.PermissionDenied, "PRINCIPAL_REQUIRED", "An authenticated principal is required.")
	}
	var affected []authorization.Subject
	data, replayed, err := submission.Execute(ctx, h.db, key, h.app+":"+r.permissions.Principal().ID, r.Method+" "+r.URL.EscapedPath(), input, func(rule) error {
		permissions, err := h.resolve(r.Request)
		if err != nil {
			return err
		}
		return permissions.Require(ctx, h.check("view"))
	}, func(tx *sql.Tx) (rule, error) {
		if err := h.kind.lock(ctx, h.db, tx, r.PathValue("key")); err != nil {
			return rule{}, err
		}
		var result rule
		var err error
		result, affected, err = run(tx)
		return result, err
	})
	if err != nil {
		return err
	}
	if !replayed {
		h.authz.NotifyPermissionsChanged(ctx, affected...)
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
	}{Data: data, Meta: meta})
}

func fault(status apierror.Status, reason, message string) *apierror.Error {
	return apierror.New(apierror.Options{Status: status, Domain: "authorization", Reason: reason, Message: message})
}
