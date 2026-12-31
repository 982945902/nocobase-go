package tsroutes

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/organization"
)

//go:embed organization.js
var organizationModule string

const OrganizationPlugin = "@nocobase/app-plugin-organization"

func validateOrganizationRoutes(spec manifest, options Options) error {
	if !options.InspectSubscriptions && (options.Organization == nil || options.Authorization == nil || options.Authorization.Service == nil) {
		return errors.New("organization requires a PostgreSQL and authorization binding")
	}
	expected := map[string]bool{
		"POST /organization/departments/:departmentId/members":           true,
		"POST /organization/departments":                                 true,
		"DELETE /organization/departments/:departmentId":                 true,
		"DELETE /organization/departments/:departmentId/members/:userId": true,
		"POST /organization/departmentSources/:source/resolveNames":      true,
		"GET /organization/departmentSources/:source/options":            true,
		"GET /organization/members":                                      true,
		"GET /organization/departments":                                  true,
		"GET /organization/departments/:departmentId/members":            true,
		"POST /organization/departments/:departmentId/move":              true,
		"PATCH /organization/departments/:departmentId":                  true,
		"GET /organization/search":                                       true,
		"POST /organization/members/transfer":                            true,
		"PATCH /organization/departments/:departmentId/members/:userId":  true,
		"PUT /organization/users/:userId/departments":                    true,
		"GET /organization/users/:userId/departments":                    true,
	}
	for _, r := range spec.Routes {
		key := r.Method + " " + r.Path
		if !expected[key] || r.Scope != "api" || !r.Auth || !r.Authz || r.ScopedKeys || r.StandaloneAuth || r.Repository != nil {
			return fmt.Errorf("invalid organization route %s", key)
		}
		delete(expected, key)
	}
	if len(expected) != 0 {
		return errors.New("missing organization routes")
	}
	return nil
}

type organizationKey struct{}
type organizationRequest struct {
	ctx                                       context.Context
	db                                        *sql.DB
	tx                                        *sql.Tx
	acl                                       *authorization.Service
	source                                    bool
	write, locked, completed, changed, bumped bool
	pending                                   string
	notify                                    []authorization.Subject
}

func (c *organizationRequest) call(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	var conn migration.Conn = c.db
	if c.tx != nil {
		conn = c.tx
	}
	if c.completed || c.pending != "" {
		return nil, errors.New("inactive organization operation")
	}
	switch method {
	case "begin":
		if c.ctx != nil && c.tx == nil && !c.source {
			var err error
			c.tx, err = c.db.BeginTx(c.ctx, &sql.TxOptions{ReadOnly: !c.write})
			return nil, err
		}
	case "lock":
		if c.tx != nil && c.write && !c.locked {
			c.pending = uuid.NewString()
			return c.pending, nil
		}
	case "complete":
		if c.tx != nil && (!c.write || c.locked) && c.changed == c.bumped {
			c.completed = true
			return nil, nil
		}
	case "revision", "load":
		return organization.Storage(ctx, conn, method, raw)
	case "findPeopleByIds", "listPeople", "countPeople", "list":
		if c.ctx != nil && !c.source {
			return organization.People(ctx, conn, method, raw)
		}
	case "create", "update", "delete", "bump", "primary":
		if !c.locked || (method == "primary") != c.bumped || method == "bump" && !c.changed {
			break
		}
		result, err := organization.Storage(ctx, c.tx, method, raw)
		if err == nil {
			c.changed = true
			if method == "bump" {
				c.bumped = true
			}
		}
		return result, err
	case "notify":
		var subject authorization.Subject
		if c.bumped && json.Unmarshal(raw, &subject) == nil && (subject.Type == authorization.UserPrincipal && subject.ID != "" || subject.Type == organization.DepartmentSubject && subject.ID == "*") {
			c.notify = append(c.notify, subject)
			return nil, nil
		}
	}
	return nil, errors.New("invalid organization operation")
}

func organizationHost(ctx context.Context, method string, raw json.RawMessage) (json.RawMessage, error) {
	c, _ := ctx.Value(organizationKey{}).(*organizationRequest)
	if c == nil {
		return nil, errors.New("organization context required")
	}
	value, err := c.call(ctx, strings.TrimPrefix(method, "organization."), raw)
	if err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

func (req *organizationRequest) close() {
	if req.tx != nil {
		req.tx.Rollback()
	}
}
func (req *organizationRequest) execute(ctx context.Context, invoke invokeScript, payload json.RawMessage) (json.RawMessage, error) {
	if !req.source {
		permissions, _ := ctx.Value(permissionsKey{}).(*authorization.Permissions)
		action := "read"
		if req.write {
			action = "manage"
		}
		if err := permissions.Require(ctx, authorization.ActionAccess("organization", action)); err != nil {
			return nil, err
		}
	}
	output, err := invoke(ctx, payload)
	if req.pending == "" {
		return output, err
	}
	// The row lock may outlive a script turn. Resume only the requesting generation.
	if err == nil {
		err = organization.Lock(ctx, req.tx)
	}
	req.locked = err == nil
	resume, _ := json.Marshal(map[string]any{"organizationResume": map[string]any{"id": req.pending, "failed": err != nil}})
	req.pending = ""
	if err != nil {
		_, _ = invoke(context.WithoutCancel(ctx), resume)
		return nil, err
	}
	return invoke(ctx, resume)
}

func (req *organizationRequest) finish(ctx context.Context, reply response) error {
	if reply.Status >= 300 {
		return nil
	}
	if req.tx == nil && req.source {
		return nil
	}
	if !req.completed || req.tx == nil {
		return errors.New("incomplete organization transaction")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := req.tx.Commit(); err != nil {
		return err
	}
	req.tx = nil
	req.acl.NotifyPermissionsChanged(ctx, req.notify...)
	return nil
}

func (s *serviceRuntime) organizationIDs(ctx context.Context, key, user string) ([]string, error) {
	ctx = context.WithValue(ctx, organizationKey{}, &organizationRequest{db: s.options.Organization})
	var ids []string
	err := s.invokeJSON(ctx, map[string]any{"organizationResolve": map[string]string{"key": key, "id": user}}, &ids)
	return ids, err
}

func (s *serviceRuntime) registerOrganization() error {
	acl := s.options.Authorization.Service
	if err := acl.RegisterSubjectSource(organization.DepartmentSubject, func(ctx context.Context, p authorization.Principal) ([]string, error) {
		if p.Type != authorization.UserPrincipal {
			return nil, nil
		}
		return s.organizationIDs(ctx, organization.DepartmentSubject, p.ID)
	}); err != nil {
		return err
	}
	for _, key := range []string{"organization.myDepartments", "organization.myDepartmentsAndBelow"} {
		if err := acl.RegisterRecordSelector(key, true, func(ctx context.Context, p authorization.Principal, scope authorization.DataScope, _ json.RawMessage) (authorization.RecordLimit, error) {
			if p.Type != authorization.UserPrincipal {
				return authorization.RecordLimit{}, nil
			}
			departments, err := s.organizationIDs(ctx, key, p.ID)
			if err != nil {
				return authorization.RecordLimit{}, err
			}
			return organization.ScopeRecords(ctx, s.options.Organization, acl, p.ID, scope.Collection, departments)
		}, "ownerId", "departmentId"); err != nil {
			return err
		}
	}
	return nil
}
