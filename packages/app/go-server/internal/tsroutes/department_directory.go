package tsroutes

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"sync/atomic"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/users"
)

//go:embed department_directory.js
var departmentDirectoryModule string

// DepartmentDirectory exposes the TS department queries to the Go users API.
// Its zero value can be passed to users before the department routes are prepared.
type DepartmentDirectory struct {
	runtime atomic.Pointer[serviceRuntime]
}

var _ users.DepartmentDirectory = (*DepartmentDirectory)(nil)

func (s *serviceRuntime) bindDepartmentDirectory(d *DepartmentDirectory) error {
	if d == nil {
		return errors.New("missing department directory")
	}
	if !d.runtime.CompareAndSwap(nil, s) {
		return errors.New("department directory is already bound")
	}
	return nil
}

func (d *DepartmentDirectory) read(ctx context.Context, input map[string]any, out any) error {
	s := d.runtime.Load()
	if s == nil {
		return errors.New("department directory is unavailable")
	}
	return s.departmentRead(ctx, map[string]any{"departmentDirectory": input}, out)
}

func (d *DepartmentDirectory) DepartmentsByID(ctx context.Context, ids []string) (map[string]users.DepartmentSummary, error) {
	var out map[string]users.DepartmentSummary
	err := d.read(ctx, map[string]any{"method": "departmentsById", "ids": ids}, &out)
	return out, err
}

func (d *DepartmentDirectory) DepartmentsOf(ctx context.Context, ids []string) (map[string][]users.UserDepartment, error) {
	var out map[string][]users.UserDepartment
	err := d.read(ctx, map[string]any{"method": "departmentsOf", "ids": ids}, &out)
	return out, err
}

func (d *DepartmentDirectory) MembersOf(ctx context.Context, ids []string, includeDescendants bool) ([]users.DepartmentPerson, error) {
	var out []users.DepartmentPerson
	err := d.read(ctx, map[string]any{
		"method":             "membersOf",
		"ids":                ids,
		"includeDescendants": includeDescendants,
	}, &out)
	return out, err
}

func (d *DepartmentDirectory) LeadersOf(ctx context.Context, ids []string) (map[string][]users.DepartmentPerson, error) {
	var out map[string][]users.DepartmentPerson
	err := d.read(ctx, map[string]any{"method": "leadersOf", "ids": ids}, &out)
	return out, err
}

func (d *DepartmentDirectory) SuperiorsOf(ctx context.Context, id string, levels int, direct bool) (users.DepartmentSuperiors, error) {
	typeName := "department"
	if direct {
		typeName = "direct"
	}
	var out users.DepartmentSuperiors
	err := d.read(ctx, map[string]any{
		"method": "superiorsOf",
		"userId": id,
		"levels": levels,
		"type":   typeName,
	}, &out)
	return out, err
}

// ResolveDepartmentCondition runs the registered TS resolver with the caller's
// user-record policy. UserScopeError details are included in the response so
// the Go handler can attach them to the original condition's index.
func (d *DepartmentDirectory) ResolveDepartmentCondition(ctx context.Context, condition string, params json.RawMessage, subject string, policy authorization.RecordPolicy) (json.RawMessage, error) {
	var out json.RawMessage
	err := d.read(context.WithValue(ctx, departmentPolicyKey{}, policy), map[string]any{
		"method":    "resolveCondition",
		"condition": map[string]any{"type": condition, "params": params},
		"subjectId": subject,
	}, &out)
	return out, err
}
