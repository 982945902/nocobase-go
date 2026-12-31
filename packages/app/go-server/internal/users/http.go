// Package users implements the default application's user directory and lifecycle API.
package users

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
)

// Options configures integration with the default host.
type Options struct {
	AppName        string
	PublicOrigin   string
	PublicBasePath string
	DefaultLocale  string
	Locales        []string
	Departments    DepartmentDirectory
	// PasswordPolicy reads the application's current password length limits.
	PasswordPolicy func(context.Context) (min, max int, err error)
	// RevokeCachedSessions invalidates shared sessions within a user lifecycle transaction.
	RevokeCachedSessions func(context.Context, *sql.Tx, string) error
	// DisconnectUser ends a user's live connections after database commit.
	DisconnectUser func(string)
	// SendInvitation delivers email through the host mail provider. A configured
	// PublicOrigin is required before invitation credentials can be mailed.
	SendInvitation func(context.Context, InvitationMail) error
	// ResolveCredential returns scoped permissions for an authenticated API key,
	// or nil when the request did not supply a key.
	ResolveCredential func(*http.Request) (*authorization.Permissions, error)
	// VisitorPreferences optionally overlays presentation preferences for this request.
	VisitorPreferences func(http.ResponseWriter, *http.Request) (PreferenceOverlay, error)
}

type handler struct {
	db          *sql.DB
	postgres    bool
	mysql       bool
	oracle      bool
	principal   func(*http.Request) (authorization.Principal, error)
	authz       *authorization.Service
	options     Options
	lookupLimit invitationLimiter
	acceptLimit invitationLimiter
}

type request struct {
	*http.Request
	actor       string
	permissions *authorization.Permissions
}

func (r request) policy(action string) (authorization.RecordPolicy, error) {
	return r.permissions.Policy(r.Context(), authorization.ActionAccess("users", action))
}

// Register mounts the default users API. The optional host settings control
// invitation URLs and locales, password validation, and live session revocation.
func Register(mux *http.ServeMux, db *sql.DB, principal func(*http.Request) (authorization.Principal, error), authz *authorization.Service, settings ...Options) error {
	if mux == nil || db == nil || principal == nil || authz == nil || len(settings) > 1 {
		return errors.New("invalid users route configuration")
	}
	h := &handler{db: db, postgres: database.IsPostgres(db), mysql: database.IsMySQL(db), oracle: database.IsOracle(db), principal: principal, authz: authz}
	if len(settings) > 0 {
		h.options = settings[0]
	}
	if h.options.AppName == "" {
		h.options.AppName = "main"
	}
	if h.options.DefaultLocale == "" {
		h.options.DefaultLocale = "en-US"
	}
	if len(h.options.Locales) == 0 {
		h.options.Locales = []string{"en-US", "zh-CN", "ja-JP"}
	}
	h.route(mux, "GET /api/users", "view", h.list)
	h.route(mux, "POST /api/users", "create", h.create)
	h.route(mux, "GET /api/users/options", "view", h.optionsRoute)
	h.route(mux, "GET /api/users/{userId}", "view", h.get)
	h.route(mux, "PATCH /api/users/{userId}", "", h.update)
	h.route(mux, "DELETE /api/users/{userId}", "delete", h.remove)
	h.route(mux, "PUT /api/users/{userId}/roleScopes/{scope}", "assignRole", h.setRoleScope)
	for _, action := range []string{"enable", "disable", "resetPassword", "revokeSessions"} {
		h.route(mux, "POST /api/users/{userId}/"+action, action, func(w http.ResponseWriter, r request) error {
			return h.lifecycle(w, r, action)
		})
	}
	h.route(mux, "GET /api/users/invitations", "invite", h.listInvitations)
	h.route(mux, "POST /api/users/invitations", "invite", h.invite)
	h.route(mux, "POST /api/users/invitations/{invitationId}/resend", "invite", h.resend)
	h.route(mux, "DELETE /api/users/invitations/{invitationId}", "invite", h.revokeInvitation)
	mux.HandleFunc("POST /api/users/invitations/lookup", apierror.HandlerFunc(h.lookupInvitation))
	mux.HandleFunc("POST /api/users/invitations/accept", apierror.HandlerFunc(h.acceptInvitation))
	h.preferenceRoutes(mux)
	h.scopeRoutes(mux)
	return nil
}

func (h *handler) route(mux *http.ServeMux, pattern, action string, next func(http.ResponseWriter, request) error) {
	mux.HandleFunc(pattern, apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		permissions, err := h.credential(r)
		if err != nil {
			return err
		}
		if permissions == nil {
			actor, err := h.signedIn(r)
			if err != nil {
				return err
			}
			permissions, err = h.authz.Resolve(r.Context(), actor)
			if err != nil {
				return err
			}
		}
		if action != "" && !permissions.Can(r.Context(), authorization.ActionAccess("users", action)) {
			return userActionDenied()
		}
		return next(w, request{Request: r, actor: permissions.Principal().ID, permissions: permissions})
	}))
}

func userActionDenied() error {
	return domainError(apierror.PermissionDenied, "authorization", "AUTHORIZATION_DENIED", "Authorization denied")
}

func (h *handler) credential(r *http.Request) (*authorization.Permissions, error) {
	if h.options.ResolveCredential == nil {
		return nil, nil
	}
	return h.options.ResolveCredential(r)
}

func (h *handler) rejectCredential(r *http.Request) error {
	credential, err := h.credential(r)
	if err != nil {
		return err
	}
	if credential != nil {
		return domainError(apierror.PermissionDenied, "authentication", "SCOPED_KEY_FORBIDDEN", "This endpoint does not accept API keys or scoped credentials.")
	}
	return nil
}

func (h *handler) signedIn(r *http.Request) (authorization.Principal, error) {
	actor, err := h.principal(r)
	if err == nil && (actor.Type != authorization.UserPrincipal || actor.ID == "") {
		err = domainError(apierror.Unauthenticated, "authentication", "AUTHENTICATION_REQUIRED", "Sign in to continue.")
	}
	return actor, err
}

func writeJSON(w http.ResponseWriter, status int, data any) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(data)
}

func dataResponse(w http.ResponseWriter, status int, data any) error {
	return writeJSON(w, status, map[string]any{"data": data})
}

func domainError(status apierror.Status, domain, reason, message string) error {
	return apierror.New(apierror.Options{Status: status, Domain: domain, Reason: reason, Message: message})
}

func usersError(status apierror.Status, reason, message string) error {
	return domainError(status, "users", reason, message)
}

func fieldError(status apierror.Status, domain, reason, field, message string) error {
	return apierror.New(apierror.Options{Status: status, Domain: domain, Reason: reason, Message: message,
		FieldViolations: []apierror.FieldViolation{{Field: field, Description: message}}})
}

func invalid(field, message string) error {
	var path []any
	if field != "" {
		for _, segment := range strings.Split(field, ".") {
			path = append(path, segment)
		}
	}
	return apierror.InvalidInput([]apierror.InputIssue{{Path: path, Message: message}})
}

func decodeObject(w http.ResponseWriter, r *http.Request, dst any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20))
	var raw json.RawMessage
	if err := decoder.Decode(&raw); err != nil || len(raw) == 0 || raw[0] != '{' {
		return invalid("", "Expected a JSON object.")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return invalid("", "Expected a single JSON object.")
	}
	return decodeFields(raw, dst)
}

// JavaScript string bounds use UTF-16 code units.
func stringLength(value string) int {
	length := 0
	for _, char := range value {
		length++
		if char > 0xffff {
			length++
		}
	}
	return length
}

func decodeFields(raw json.RawMessage, dst any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		var mismatch *json.UnmarshalTypeError
		if errors.As(err, &mismatch) {
			return invalid(mismatch.Field, fmt.Sprintf("Expected %s.", mismatch.Type))
		}
		return invalid("", err.Error())
	}
	return nil
}
