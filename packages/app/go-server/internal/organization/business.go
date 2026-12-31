package organization

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/migration"
)

// DepartmentScopeRequest carries the caller and its current organization context.
// RecordID and RequestedIDs are inputs that a resolver must check against its policy.
type DepartmentScopeRequest struct {
	Permissions   *authorization.Permissions
	UserID        string
	MembershipIDs []string
	Connection    migration.Conn
	RecordID      string
	RequestedIDs  []string
}

type DepartmentAccess struct{ IDs, LabelIDs []string }

type DepartmentSource struct {
	Action   authorization.Check
	Scenario string // admin, filter, create, transfer
	Scope    string // memberships or membershipsAndBelow for filters
	Resolve  func(context.Context, DepartmentScopeRequest) (DepartmentAccess, error)
}

var sourceName = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9._-]{0,99}$`)

func (s *Service) RegisterSource(name string, definition DepartmentSource) error {
	if !sourceName.MatchString(name) || definition.Action.Resource.Type != "resource" || definition.Action.Resource.ID == "" || definition.Action.Action == "" {
		return fmt.Errorf("invalid organization department source %q", name)
	}
	if _, exists := s.sources[name]; exists {
		return fmt.Errorf("duplicate organization department source %q", name)
	}
	switch definition.Scenario {
	case "admin", "create":
	case "filter":
		if definition.Resolve == nil && definition.Scope != "memberships" && definition.Scope != "membershipsAndBelow" {
			return fmt.Errorf("filter source %q requires a scope", name)
		}
	case "transfer":
		if definition.Resolve == nil {
			return fmt.Errorf("transfer source %q requires a resolver", name)
		}
	default:
		return fmt.Errorf("invalid scenario for organization department source %q", name)
	}
	s.sources[name] = definition
	return nil
}

func denied() error {
	return failure(apierror.PermissionDenied, "DEPARTMENT_ACCESS_DENIED", "This department operation is not allowed.")
}

func (s *Service) authorizeSource(ctx context.Context, permissions *authorization.Permissions, name string) (DepartmentSource, error) {
	source, ok := s.sources[name]
	if !ok || permissions.IsCredential() || permissions.Principal().Type != authorization.UserPrincipal || !permissions.Can(ctx, source.Action) {
		return source, denied()
	}
	return source, nil
}

func sourceAccess(ctx context.Context, connection migration.Conn, d *directory, permissions *authorization.Permissions, source DepartmentSource, record string, requested []string) (map[string]bool, map[string]bool, map[string]memberFlags, error) {
	user := permissions.Principal().ID
	memberships := d.membershipFlags(user)
	membershipIDs := slices.Sorted(maps.Keys(memberships))
	var access DepartmentAccess
	switch {
	case source.Scenario == "admin":
		access.IDs = slices.Collect(maps.Keys(d.departments))
	case source.Resolve != nil:
		var err error
		access, err = source.Resolve(ctx, DepartmentScopeRequest{permissions, user, membershipIDs, connection, record, requested})
		if err != nil {
			return nil, nil, nil, err
		}
	case source.Scope == "membershipsAndBelow":
		access.IDs = d.descendants(membershipIDs, true)
	default:
		access.IDs = membershipIDs
	}
	ids := make(map[string]bool, len(access.IDs))
	labels := make(map[string]bool, len(access.LabelIDs))
	for _, id := range access.IDs {
		_, member := memberships[id]
		if d.departments[id].Status == "active" && (source.Scenario != "create" || member) {
			ids[id] = true
		}
	}
	for _, id := range access.LabelIDs {
		labels[id] = true
	}
	return ids, labels, memberships, nil
}

func departmentLabel(d *directory, dep Department) object {
	return object{"id": dep.ID, "name": dep.Name, "status": dep.Status, "path": d.path(dep.ID)}
}

func withRevision(ctx context.Context, tx *sql.Tx, meta object) error {
	var revision string
	if err := tx.QueryRowContext(ctx, `SELECT "revision" FROM "organization_revision" WHERE "id"=1`).Scan(&revision); err != nil {
		return err
	}
	meta["revision"] = revision
	return nil
}

func recordID(value string, specified bool) error {
	if specified && (value == "" || textLength(value) > 128) {
		return invalid("recordId", "Expected a record ID from 1 to 128 characters.")
	}
	return nil
}

func (s *Service) departmentOptions(r *http.Request, permissions *authorization.Permissions) (envelope, error) {
	ctx := r.Context()
	source, err := s.authorizeSource(ctx, permissions, r.PathValue("source"))
	if err != nil {
		return envelope{}, err
	}
	query := r.URL.Query()
	for key := range query {
		switch key {
		case "recordId", "q", "page", "pageSize":
		default:
			return envelope{}, invalid(key, "Unrecognized parameter.")
		}
	}
	if err = recordID(query.Get("recordId"), query.Has("recordId")); err != nil {
		return envelope{}, err
	}
	p, q, err := listInput(query, true)
	if err != nil {
		return envelope{}, err
	}
	var result envelope
	err = readDirectory(ctx, s.db, func(tx *sql.Tx, d *directory) error {
		ids, _, memberships, err := sourceAccess(ctx, tx, d, permissions, source, query.Get("recordId"), nil)
		if err != nil {
			return err
		}
		matches := []Department{}
		for id := range ids {
			row := d.departments[id]
			if strings.Contains(strings.ToLower(row.Name), q) {
				matches = append(matches, row)
			}
		}
		slices.SortFunc(matches, departmentOrder)
		items := []object{}
		for _, dep := range pageSlice(matches, p) {
			item := departmentLabel(d, dep)
			item["parentId"] = nil
			if dep.ParentID != nil && ids[*dep.ParentID] {
				item["parentId"] = *dep.ParentID
			}
			flags, isMember := memberships[dep.ID]
			item["isMember"], item["isMain"] = isMember, flags.Main
			items = append(items, item)
		}
		result = envelope{Data: items, Meta: p.meta(len(matches))}
		return withRevision(ctx, tx, result.Meta)
	})
	return result, err
}

func (s *Service) departmentNames(r *http.Request, permissions *authorization.Permissions) (envelope, error) {
	ctx := r.Context()
	source, err := s.authorizeSource(ctx, permissions, r.PathValue("source"))
	if err != nil {
		return envelope{}, err
	}
	var input struct {
		RecordID json.RawMessage
		IDs      []string
	}
	if err = decodeBody(r, &input); err != nil {
		return envelope{}, err
	}
	var record string
	if input.RecordID != nil {
		if err := json.Unmarshal(input.RecordID, &record); err != nil {
			return envelope{}, invalid("recordId", "Expected a record ID from 1 to 128 characters.")
		}
		if err := recordID(record, true); err != nil {
			return envelope{}, err
		}
	}
	if input.IDs == nil || len(input.IDs) > 500 {
		return envelope{}, invalid("ids", "Expected an array of up to 500 department IDs.")
	}
	for _, id := range input.IDs {
		if !validUUID(id) {
			return envelope{}, invalid("ids", "Expected UUIDs.")
		}
	}
	requested := unique(input.IDs)
	var result envelope
	err = readDirectory(ctx, s.db, func(tx *sql.Tx, d *directory) error {
		ids, labels, _, err := sourceAccess(ctx, tx, d, permissions, source, record, requested)
		if err != nil {
			return err
		}
		items := []object{}
		for _, id := range requested {
			if dep, ok := d.departments[id]; ok && (ids[id] || labels[id]) {
				item := departmentLabel(d, dep)
				item["selectable"] = ids[id]
				items = append(items, item)
			}
		}
		result = envelope{Data: items, Meta: object{"total": len(items)}}
		return withRevision(ctx, tx, result.Meta)
	})
	return result, err
}

// RequireSelection rechecks authorization against the organization in the caller's
// current write transaction. Create sources default to the primary department.
func RequireSelection(ctx context.Context, tx *sql.Tx, permissions *authorization.Permissions, source DepartmentSource, department, record string) (string, error) {
	if source.Scenario == "filter" || permissions.IsCredential() || permissions.Principal().Type != authorization.UserPrincipal || !permissions.Can(ctx, source.Action) {
		return "", denied()
	}
	d, err := loadDirectory(ctx, tx)
	if err != nil {
		return "", err
	}
	ids, _, _, err := sourceAccess(ctx, tx, d, permissions, source, record, nil)
	if err != nil {
		return "", err
	}
	if department == "" && source.Scenario == "create" {
		department = d.primary(permissions.Principal().ID)
	}
	if !ids[department] {
		return "", denied()
	}
	return department, nil
}

// FilterSelection returns the selected department IDs to intersect with a business
// record filter. An unavailable root makes the entire selection empty.
func FilterSelection(ctx context.Context, tx *sql.Tx, permissions *authorization.Permissions, source DepartmentSource, selection []string, includeDescendants bool) ([]string, error) {
	if source.Scenario != "filter" || permissions.IsCredential() || permissions.Principal().Type != authorization.UserPrincipal || !permissions.Can(ctx, source.Action) {
		return nil, denied()
	}
	if selection == nil {
		return nil, nil
	}
	if len(selection) > 5000 {
		return nil, invalid("departmentIds", "Expected at most 5000 department IDs.")
	}
	for _, id := range selection {
		if !validUUID(id) {
			return nil, invalid("departmentIds", "Expected UUIDs.")
		}
	}
	d, err := loadDirectory(ctx, tx)
	if err != nil {
		return nil, err
	}
	ids, _, _, err := sourceAccess(ctx, tx, d, permissions, source, "", nil)
	if err != nil {
		return nil, err
	}
	for _, id := range selection {
		if !ids[id] {
			return []string{}, nil
		}
	}
	selected := unique(selection)
	if includeDescendants {
		selected = d.descendants(selected, true)
		selected = slices.DeleteFunc(selected, func(id string) bool { return !ids[id] })
	}
	return selected, nil
}
