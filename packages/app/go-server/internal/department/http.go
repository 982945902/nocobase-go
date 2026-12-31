package department

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"golang.org/x/text/language"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/apikeys"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/locales"
)

type service struct {
	db       dbConnection
	writer   *sql.DB
	postgres bool
	mysql    bool
	oracle   bool
}

type object = map[string]any

type request struct {
	*http.Request
	actor  string
	policy authorization.RecordPolicy
}

type endpoint func(service, request) (any, error)

// Register installs the administration and signed-in directory routes.
func Register(mux *http.ServeMux, db *sql.DB, principal func(*http.Request) (authorization.Principal, error), authz *authorization.Service) error {
	return RegisterWithCredentials(mux, db, principal, authz, nil)
}

// RegisterWithCredentials also accepts API keys verified by the host application.
func RegisterWithCredentials(mux *http.ServeMux, db *sql.DB, principal func(*http.Request) (authorization.Principal, error), authz *authorization.Service, resolveKey func(*http.Request) (*apikeys.Credential, error)) error {
	if mux == nil || db == nil || principal == nil || authz == nil {
		return fmt.Errorf("department routes require a router, database, authentication, and authorization")
	}
	for _, action := range []string{"read", "manage"} {
		options := authorization.ActionOptions{CredentialAllowed: true, HighRisk: action == "manage"}
		if err := authz.Register(authorization.ActionAccess("department", action), options); err != nil {
			return err
		}
	}
	if err := authz.Register(authorization.PageAccess("settings.department"), authorization.ActionOptions{}); err != nil {
		return err
	}
	if err := registerRecordScopes(db, authz); err != nil {
		return err
	}
	postgres := database.IsPostgres(db)
	mysql := database.IsMySQL(db)
	oracle := database.IsOracle(db)
	register := func(pattern, action, key string, status int, run endpoint) {
		mux.HandleFunc(pattern, apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
			ctx := r.Context()
			picker := action == "" || action == "viewUsers"
			permissions, err := requestPermissions(r, principal, resolveKey, authz, picker)
			if err != nil {
				return err
			}
			req := request{Request: r, actor: permissions.Principal().ID}
			switch action {
			case "":
			case "viewUsers":
				req.policy, err = permissions.Policy(ctx, authorization.ActionAccess("users", "view"))
			default:
				if err := permissions.Require(ctx, authorization.ActionAccess("department", action)); err != nil {
					return apierror.New(apierror.Options{Status: apierror.PermissionDenied, Reason: "AUTHORIZATION_DENIED", Domain: "authorization", Message: "Authorization denied"})
				}
			}
			if err != nil {
				return err
			}
			if key != "" && !validID(r.PathValue(key)) {
				return invalidField(key, "Expected an identifier of 1 to 64 characters.")
			}
			if pattern == "POST /api/departments/{departmentId}/remove" {
				const limit = 4 * 1024 * 1024
				if r.ContentLength > limit {
					return localizeError(r, failure("BODY_TOO_LARGE", nil))
				}
				r.Body = http.MaxBytesReader(w, r.Body, limit)
			}
			s := service{db: dialectConnection(db, db), writer: db, postgres: postgres, mysql: mysql, oracle: oracle}
			var snapshot *sql.Tx
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				options := sql.TxOptions{ReadOnly: true}
				if postgres || mysql {
					options.Isolation = sql.LevelRepeatableRead
				}
				if oracle {
					snapshot, err = db.BeginTx(ctx, nil)
				} else {
					snapshot, err = db.BeginTx(ctx, &options)
				}
				if err != nil {
					return err
				}
				defer snapshot.Rollback()
				if oracle {
					if _, err := snapshot.ExecContext(ctx, `SET TRANSACTION READ ONLY`); err != nil {
						return err
					}
				}
				s.db = dialectConnection(db, snapshot)
			}
			result, err := run(s, req)
			if err != nil {
				return localizeError(r, err)
			}
			if snapshot != nil {
				if err := snapshot.Commit(); err != nil {
					return err
				}
			}
			if status == http.StatusNoContent {
				w.WriteHeader(status)
				return nil
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			return json.NewEncoder(w).Encode(result)
		}))
	}
	register("GET /api/departments/tree", "read", "", 200, service.tree)
	register("GET /api/departments/search", "read", "", 200, service.search)
	register("GET /api/departments/members", "read", "", 200, service.members)
	register("GET /api/departments/users/{userId}", "read", "userId", 200, service.getMember)
	register("GET /api/departments/people", "read", "", 200, service.people)
	register("GET /api/departments/job-titles", "read", "", 200, service.jobTitles)
	register("GET /api/departments/{departmentId}", "read", "departmentId", 200, service.getDepartment)
	register("POST /api/departments", "manage", "", 201, service.createDepartment)
	register("PATCH /api/departments/{departmentId}", "manage", "departmentId", 200, service.updateDepartment)
	register("POST /api/departments/{departmentId}/remove", "manage", "departmentId", 204, service.removeDepartment)
	register("POST /api/departments/{departmentId}/addMembers", "manage", "departmentId", 200, service.addMembers)
	register("POST /api/departments/users/{userId}/replaceAssignments", "manage", "userId", 200, service.replaceAssignments)
	register("POST /api/departments/job-titles", "manage", "", 201, service.createJobTitle)
	register("PATCH /api/departments/job-titles/{jobTitleId}", "manage", "jobTitleId", 200, service.updateJobTitle)
	register("DELETE /api/departments/job-titles/{jobTitleId}", "manage", "jobTitleId", 204, service.deleteJobTitle)
	register("POST /api/departments/users/syncPrimaryDepartments", "manage", "", 200, service.syncPrimaryDepartments)
	register("GET /api/departments/me", "", "", 200, service.myDepartments)
	register("GET /api/departments/options", "", "", 200, service.options)
	register("GET /api/departments/names", "", "", 200, service.names)
	register("GET /api/departments/candidates", "viewUsers", "", 200, service.candidates)
	return nil
}

func requestPermissions(r *http.Request, principal func(*http.Request) (authorization.Principal, error), resolveKey func(*http.Request) (*apikeys.Credential, error), authz *authorization.Service, picker bool) (*authorization.Permissions, error) {
	var session authorization.Principal
	var sessionError error
	checkedSession := resolveKey != nil && r.Header.Get("Cookie") != "" && r.Method != http.MethodGet && r.Method != http.MethodHead
	if checkedSession {
		session, sessionError = principal(r)
		if rejected := apierror.Recognize(sessionError); rejected != nil && rejected.Payload("").Reason == "INVALID_CSRF_ORIGIN" {
			return nil, sessionError
		}
	}
	if resolveKey != nil {
		key, err := resolveKey(r)
		if err != nil {
			return nil, err
		}
		if key != nil {
			if picker && !key.PickerAllowed() {
				return nil, apierror.New(apierror.Options{Status: apierror.PermissionDenied, Reason: "SCOPED_KEY_FORBIDDEN", Domain: "authentication", Message: "This endpoint does not accept scoped API keys or service-account keys."})
			}
			if key.ACL == nil {
				return nil, fmt.Errorf("department credential has no authorization context")
			}
			return key.ACL, nil
		}
	}
	if !checkedSession {
		session, sessionError = principal(r)
	}
	if sessionError != nil {
		return nil, sessionError
	}
	if session.Type != authorization.UserPrincipal || session.ID == "" {
		return nil, apierror.New(apierror.Options{Status: apierror.Unauthenticated, Reason: "AUTHENTICATION_REQUIRED", Domain: "authentication", Message: "Authentication required."})
	}
	return authz.Resolve(r.Context(), session)
}

func data(value any) object { return object{"data": value} }

func failure(reason string, metadata object) error {
	if metadata == nil {
		metadata = object{}
	}
	status := apierror.FailedPrecondition
	switch {
	case reason == "NOT_FOUND":
		status = apierror.NotFoundStatus
	case strings.HasSuffix(reason, "_TAKEN"):
		status = apierror.AlreadyExists
	case reason == "LOCK_TIMEOUT" || reason == "MEMBERS_CHANGED":
		status = apierror.Aborted
	case reason == "INVALID_INPUT" || reason == "TOO_MANY_DEPARTMENT_OPTIONS":
		status = apierror.InvalidArgument
	}
	options := apierror.Options{Status: status, Domain: "department", Reason: reason, Message: messages["en-US"][reason], Metadata: metadata}
	if reason == "BODY_TOO_LARGE" {
		options.HTTPStatus = http.StatusRequestEntityTooLarge
	}
	return apierror.New(options)
}

func localizeError(r *http.Request, err error) error {
	known := apierror.Recognize(err)
	if known == nil {
		return err
	}
	payload := known.Payload("")
	english := messages["en-US"][payload.Reason]
	if payload.Domain != "department" || english == "" {
		return err
	}
	locale := "en-US"
	if tags, _, err := language.ParseAcceptLanguage(locales.Preference(r)); err == nil {
		for _, tag := range tags {
			if messages[tag.String()] != nil {
				locale = tag.String()
				break
			}
		}
	}
	message := messages[locale][payload.Reason]
	if chain, ok := payload.Metadata["chain"].([]string); ok {
		message += " " + strings.Join(chain, " → ")
	}
	return apierror.New(apierror.Options{Status: payload.Status, Domain: payload.Domain, Reason: payload.Reason,
		Message: english, Metadata: payload.Metadata, HTTPStatus: payload.Code, LocalizedMessage: &apierror.LocalizedMessage{Locale: locale, Message: message}})
}

func invalidField(field, message string) error {
	return apierror.New(apierror.Options{Status: apierror.InvalidArgument, Domain: apierror.AppDomain, Reason: "INVALID_INPUT", Message: "The request contains invalid fields.", FieldViolations: []apierror.FieldViolation{{Field: field, Description: message}}})
}
