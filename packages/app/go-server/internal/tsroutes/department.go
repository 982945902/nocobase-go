package tsroutes

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"

	"nocobase.local/server/internal/audit"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/department"
)

//go:embed department.js
var departmentModule string

//go:embed department_query.js
var departmentQueryModule string

const DepartmentPlugin = "@nocobase/app-plugin-department"
const removeDepartmentPath = "/departments/:departmentId/remove"

var departmentRoutes = map[string]string{
	"GET /departments/tree":                              "read",
	"GET /departments/search":                            "read",
	"GET /departments/members":                           "read",
	"GET /departments/users/:userId":                     "read",
	"GET /departments/people":                            "read",
	"GET /departments/job-titles":                        "read",
	"GET /departments/:departmentId":                     "read",
	"POST /departments":                                  "manage",
	"PATCH /departments/:departmentId":                   "manage",
	"POST /departments/:departmentId/remove":             "manage",
	"POST /departments/:departmentId/addMembers":         "manage",
	"POST /departments/users/:userId/replaceAssignments": "manage",
	"POST /departments/job-titles":                       "manage",
	"PATCH /departments/job-titles/:jobTitleId":          "manage",
	"DELETE /departments/job-titles/:jobTitleId":         "manage",
	"POST /departments/users/syncPrimaryDepartments":     "manage",
	"GET /departments/me":                                "picker",
	"GET /departments/options":                           "picker",
	"GET /departments/names":                             "picker",
	"GET /departments/candidates":                        "viewUsers",
}

type departmentAudit struct{ OperationName, Resource, Action, Collection, Key string }

func (a *departmentAudit) wrap(next http.Handler) http.Handler {
	target := func(r *http.Request) audit.Targets {
		var key any
		if a.Key != "" {
			key = r.PathValue(a.Key)
		}
		return audit.Targets{Targets: []audit.Target{{Collection: a.Collection, Key: key}}}
	}
	return audit.DescribeAudit(audit.RouteOptions{Action: a.Action, Resource: a.Resource, OperationName: a.OperationName, Target: target, ResolveTargets: func(result audit.ExecutionResult, r *http.Request) audit.Targets {
		out := target(r)
		if a.Key == "" {
			out.Targets[0].Key = audit.RecordKey(result.Response, "data", "id")
		}
		return out
	}}, next.ServeHTTP)
}
func validateDepartmentRoutes(spec manifest, options Options) error {
	if !options.InspectSubscriptions && (options.Department == nil || options.DepartmentDirectory == nil || options.Authorization == nil || !options.Authorization.Department || options.Authorization.Service != options.Department.ACL) {
		return errors.New("invalid department binding")
	}
	seen := map[string]bool{}
	for _, r := range spec.Routes {
		key := r.Method + " " + r.Path
		action := departmentRoutes[key]
		managed := action == "read" || action == "manage"
		if action == "" || seen[key] || r.Scope != "api" || !r.Auth || !r.Authz || r.StandaloneAuth || r.ScopedKeys != managed || r.Repository != nil {
			return fmt.Errorf("invalid department route %s", key)
		}
		seen[key] = true
		a := r.DepartmentAudit
		if (a != nil) != (action == "manage") || a != nil && (a.Resource != "resource:department" || a.Action != "manage" || a.OperationName == "" || a.Key != "" && !strings.Contains(r.Path, ":"+a.Key)) {
			return fmt.Errorf("invalid department audit %s", key)
		}
	}
	if len(seen) != len(departmentRoutes) {
		return errors.New("incomplete department route set")
	}
	return nil
}

type departmentKey struct{}
type departmentPolicyKey struct{}
type departmentRequest struct {
	tx                        *sql.Tx
	acl                       *authorization.Service
	pending                   string
	locked, writing, complete bool
	action                    string
	notify                    []authorization.Subject
	collection, fieldType     string
	locale                    string
	order                     *collate.Collator
}

func (s *serviceRuntime) departmentHost(ctx context.Context, method string, raw json.RawMessage) (json.RawMessage, error) {
	req, _ := ctx.Value(departmentKey{}).(*departmentRequest)
	if req == nil || req.pending != "" || req.tx == nil {
		return nil, errors.New("inactive department operation")
	}
	var result any
	var err error
	switch method {
	case "department.query":
		result, err = department.Query(ctx, req.tx, req.writing, raw)
	case "department.accounts":
		policy, ok := ctx.Value(departmentPolicyKey{}).(authorization.RecordPolicy)
		if !ok {
			return nil, errors.New("missing department account policy")
		}
		result, err = s.options.Department.Accounts(ctx, req.tx, policy, raw)
	case "department.collection":
		var input struct{ Name string }
		if json.Unmarshal(raw, &input) != nil || req.collection == "" || input.Name != req.collection {
			return nil, errors.New("invalid department collection")
		}
		result = map[string]any{"fields": []map[string]string{{"name": "departmentId", "type": req.fieldType}}}
	case "department.compare":
		var input struct{ Locale, A, B string }
		if json.Unmarshal(raw, &input) != nil {
			return nil, errors.New("invalid department comparison")
		}
		if req.order == nil || input.Locale != req.locale {
			req.locale = input.Locale
			req.order = collate.New(language.Make(input.Locale))
		}
		result = req.order.CompareString(input.A, input.B)
	case "department.lock":
		if req.action != "manage" || req.locked {
			return nil, errors.New("department lock denied")
		}
		req.pending = uuid.NewString()
		result = req.pending
	case "department.begin":
		if !req.locked || req.writing || req.complete {
			return nil, errors.New("invalid department transaction")
		}
		req.writing = true
	case "department.notify":
		var sub authorization.Subject
		if !req.writing || json.Unmarshal(raw, &sub) != nil || !(sub.Type == "user" && sub.ID != "" || sub.Type == "authenticated" && sub.ID == "*") {
			return nil, errors.New("invalid department notification")
		}
		req.notify = append(req.notify, sub)
	case "department.complete":
		if !req.writing {
			return nil, errors.New("inactive department transaction")
		}
		req.writing = false
		req.complete = true
	default:
		return nil, errors.New("unknown department operation")
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}
func (req *departmentRequest) open(ctx context.Context, db *sql.DB) error {
	var opts *sql.TxOptions
	if req.action != "manage" {
		opts = &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}
	}
	tx, err := db.BeginTx(ctx, opts)
	req.tx = tx
	return err
}
func (req *departmentRequest) execute(ctx context.Context, invoke invokeScript, payload json.RawMessage) (json.RawMessage, error) {
	out, err := invoke(ctx, payload)
	if req.pending == "" {
		return out, err
	}
	if err == nil {
		err = department.Lock(ctx, req.tx)
	}
	req.locked = err == nil
	resume, _ := json.Marshal(map[string]any{"departmentResume": map[string]any{"id": req.pending, "failed": err != nil}})
	req.pending = ""
	if err != nil {
		_, _ = invoke(context.WithoutCancel(ctx), resume)
		return nil, err
	}
	return invoke(ctx, resume)
}
func (req *departmentRequest) finish(ctx context.Context, status int) error {
	if status >= 300 || req.action != "manage" {
		return nil
	}
	if !req.complete {
		return errors.New("incomplete department mutation")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := req.tx.Commit(); err != nil {
		return err
	}
	if len(req.notify) > 0 {
		req.acl.NotifyPermissionsChanged(ctx, req.notify...)
	}
	return nil
}
func (s *serviceRuntime) departmentRead(ctx context.Context, input map[string]any, out any) error {
	req := &departmentRequest{}
	if in, ok := input["departmentDirectory"].(map[string]any); ok {
		req.collection, _ = in["collection"].(string)
		req.fieldType, _ = in["fieldType"].(string)
	}
	if err := req.open(ctx, s.options.Department.DB); err != nil {
		return err
	}
	defer req.tx.Rollback()
	return s.invokeJSON(context.WithValue(ctx, departmentKey{}, req), input, out)
}
func (s *serviceRuntime) registerDepartment() error {
	b := s.options.Department
	for _, key := range []string{"department.myDepartment", "department.myDepartmentAndBelow"} {
		if err := b.ACL.RegisterRecordSelector(key, true, func(ctx context.Context, p authorization.Principal, scope authorization.DataScope, _ json.RawMessage) (authorization.RecordLimit, error) {
			if p.Type != authorization.UserPrincipal || p.ID == "" {
				return authorization.RecordLimit{}, nil
			}
			return b.ScopeRecords(ctx, scope.Collection, func(fieldType string) ([]string, error) {
				var ids []string
				err := s.departmentRead(ctx, map[string]any{"departmentDirectory": map[string]any{"key": key, "user": p.ID, "collection": scope.Collection, "fieldType": fieldType}}, &ids)
				return ids, err
			})
		}, "departmentId"); err != nil {
			return err
		}
	}
	return s.bindDepartmentDirectory(s.options.DepartmentDirectory)
}
