package organization

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/migration"
)

const membershipQuery = `SELECT DISTINCT d."id",d."parent_id" FROM "organization_assignments" a
 JOIN "organization_positions" p ON p."id"=a."position_id" AND p."status"='active'
 JOIN "organization_departments" d ON d."id"=p."department_id" AND d."status"='active'
 WHERE a."user_id"=? AND a."status"='active'`

func (s *Service) registerPermissions() error {
	for _, id := range []string{"settings.organization.departments", "settings.organization.members"} {
		if err := s.authz.Register(authorization.PageAccess(id), authorization.ActionOptions{}); err != nil {
			return err
		}
	}
	for _, action := range []string{"read", "manage"} {
		if err := s.authz.Register(authorization.ActionAccess("organization", action), authorization.ActionOptions{HighRisk: action == "manage"}); err != nil {
			return err
		}
	}
	if err := s.authz.RegisterSubjectSource(DepartmentSubject, func(ctx context.Context, principal authorization.Principal) ([]string, error) {
		return ResolveDepartmentMemberships(ctx, s.db, principal.ID)
	}); err != nil {
		return err
	}
	for _, item := range []struct {
		key   string
		below bool
	}{{"organization.myDepartments", false}, {"organization.myDepartmentsAndBelow", true}} {
		if err := s.authz.RegisterRecordSelector(item.key, true, func(ctx context.Context, principal authorization.Principal, scope authorization.DataScope, _ json.RawMessage) (authorization.RecordLimit, error) {
			if principal.Type != authorization.UserPrincipal {
				return authorization.RecordLimit{}, nil
			}
			return s.recordScope(ctx, principal.ID, scope.Collection, item.below)
		}, "ownerId", "departmentId"); err != nil {
			return err
		}
	}
	return nil
}

func queryIDs(ctx context.Context, conn migration.Conn, query string, args ...any) ([]string, error) {
	ids := []string{}
	err := walkRows(ctx, conn, query, func(rows *sql.Rows) error {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
		return nil
	}, args...)
	return ids, err
}

func ScopeRecords(ctx context.Context, db *sql.DB, acl *authorization.Service, user, target string, departments []string) (authorization.RecordLimit, error) {
	if len(departments) == 0 {
		return authorization.RecordLimit{}, nil
	}
	catalog, err := acl.RecordCollections(ctx)
	if err != nil {
		return authorization.RecordLimit{}, err
	}
	entry, exists := catalog.Lookup(target)
	if !exists || len(entry.PrimaryKey) != 1 {
		return authorization.RecordLimit{}, fmt.Errorf("organization record access requires a managed collection with a single primary key")
	}
	owner, hasOwner := entry.Fields["ownerId"]
	department, hasDepartment := entry.Fields["departmentId"]
	if !hasOwner || !hasDepartment {
		return authorization.RecordLimit{}, fmt.Errorf("organization record access requires ownerId and departmentId on collection %s", target)
	}
	quote := func(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }

	primary := entry.Fields[entry.PrimaryKey[0]].Column
	query := `SELECT ` + quote(primary) + ` FROM ` + quote(entry.Table) + ` WHERE ` + quote(owner.Column) + `=? OR ` + quote(department.Column) + ` IN (` + textList(postgresDialect) + `)`
	ids, err := queryIDs(ctx, db, query, user, bindTextList(postgresDialect, departments))
	return authorization.RecordLimit{IDs: ids}, err
}

func (s *Service) recordScope(ctx context.Context, user, target string, below bool) (authorization.RecordLimit, error) {
	catalog, err := s.authz.RecordCollections(ctx)
	if err != nil {
		return authorization.RecordLimit{}, err
	}
	entry, exists := catalog.Lookup(target)
	if !exists || len(entry.PrimaryKey) != 1 {
		return authorization.RecordLimit{}, fmt.Errorf("organization record access requires a managed collection with a single primary key")
	}
	owner, hasOwner := entry.Fields["ownerId"]
	department, hasDepartment := entry.Fields["departmentId"]
	if !hasOwner || !hasDepartment {
		return authorization.RecordLimit{}, fmt.Errorf("organization record access requires ownerId and departmentId on collection %s", target)
	}
	quote := func(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }
	source := `SELECT "id" FROM membership`
	query := `WITH RECURSIVE membership("id","parent_id") AS (` + membershipQuery + `)`
	if databaseDialect(s.db) == oracleDialect {
		query = `WITH membership AS (` + membershipQuery + `)`
		if below {
			source = `SELECT "id" FROM "organization_departments" WHERE "status"='active'
 START WITH "id" IN (SELECT "id" FROM membership) CONNECT BY NOCYCLE PRIOR "id"="parent_id"`
		}
	} else if below {
		query += `, subtree("id") AS (SELECT "id" FROM membership UNION SELECT d."id" FROM "organization_departments" d JOIN subtree s ON d."parent_id"=s."id")`
		source = `SELECT d."id" FROM subtree s JOIN "organization_departments" d ON d."id"=s."id" WHERE d."status"='active'`
	}
	primary := entry.Fields[entry.PrimaryKey[0]].Column
	query += ` SELECT ` + quote(primary) + ` FROM ` + quote(entry.Table) + ` WHERE EXISTS (SELECT 1 FROM membership) AND (` + quote(owner.Column) + `=? OR ` + quote(department.Column) + ` IN (` + source + `))`
	ids, err := queryIDs(ctx, s.db, query, user, user)
	return authorization.RecordLimit{IDs: ids}, err
}

// DepartmentSubjectOption is the display information granted to role administrators.
type DepartmentSubjectOption struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

func subjectOption(d *directory, department Department) DepartmentSubjectOption {
	return DepartmentSubjectOption{department.ID, department.Name, strings.Join(d.path(department.ID), " / ")}
}

// ListDepartmentSubjects lists active directory entries with ancestral names.
func ListDepartmentSubjects(ctx context.Context, db *sql.DB, search string, page, pageSize int) ([]DepartmentSubjectOption, int, error) {
	rows := []DepartmentSubjectOption{}
	total := 0
	if page < 1 || pageSize < 1 || page > 1000000 || pageSize > 100 {
		return nil, 0, invalid("page", "Expected a valid page and page size.")
	}
	term := strings.ToLower(strings.TrimSpace(search))
	d, err := loadDepartments(ctx, db)
	if err == nil {
		for _, dep := range d.departments {
			if dep.Status != "active" {
				continue
			}
			option := subjectOption(d, dep)
			if strings.Contains(strings.ToLower(option.Description), term) {
				rows = append(rows, option)
			}
		}
		slices.SortFunc(rows, func(a, b DepartmentSubjectOption) int {
			if order := compareNames(a.Description, b.Description); order != 0 {
				return order
			}
			return strings.Compare(a.ID, b.ID)
		})
		total = len(rows)
		rows = pageSlice(rows, paging{page, pageSize})
	}
	return rows, total, err
}

// ResolveDepartmentSubjects resolves active entries in the caller's requested order.
func ResolveDepartmentSubjects(ctx context.Context, db *sql.DB, ids []string) ([]DepartmentSubjectOption, error) {
	rows := []DepartmentSubjectOption{}
	if len(ids) == 0 {
		return rows, nil
	}
	d, err := loadDepartments(ctx, db)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		if dep := d.departments[id]; dep.Status == "active" {
			rows = append(rows, subjectOption(d, dep))
		}
	}
	return rows, nil
}

// FilterActiveDepartmentSubjects validates assignments in the caller's transaction.
func FilterActiveDepartmentSubjects(ctx context.Context, conn migration.Conn, ids []string, postgres bool) ([]string, error) {
	result := []string{}
	if len(ids) == 0 {
		return result, nil
	}
	dialect := postgresDialect
	if !postgres {
		var err error
		dialect, err = connectionDialect(ctx, conn)
		if err != nil {
			return nil, err
		}
	}
	active, err := queryIDs(ctx, conn, `SELECT "id" FROM "organization_departments" WHERE "status"='active' AND "id" IN (`+textList(dialect)+`)`, bindTextList(dialect, ids))
	if err != nil {
		return nil, err
	}
	found := make(map[string]bool, len(active))
	for _, id := range active {
		found[id] = true
	}
	for _, id := range ids {
		if found[id] {
			result = append(result, id)
		}
	}
	return result, nil
}

// DepartmentMemberships resolves active memberships for another application service.
func DepartmentMemberships(ctx context.Context, db *sql.DB, user string) ([]UserDepartment, error) {
	var result []UserDepartment
	err := readDirectory(ctx, db, func(_ *sql.Tx, d *directory) error { result = d.memberships(user); return nil })
	return result, err
}

// ResolveDepartmentMemberships returns the effective roles-directory subjects.
func ResolveDepartmentMemberships(ctx context.Context, db *sql.DB, user string) ([]string, error) {
	query := `WITH RECURSIVE subject("id","parent_id") AS (` + membershipQuery + `
 UNION SELECT d."id",d."parent_id" FROM "organization_departments" d JOIN subject c ON d."id"=c."parent_id" WHERE d."status"='active') SELECT "id" FROM subject ORDER BY "id"`
	if databaseDialect(db) == oracleDialect {
		query = `WITH membership AS (` + membershipQuery + `)
 SELECT DISTINCT "id" FROM "organization_departments"
 START WITH "id" IN (SELECT "id" FROM membership)
 CONNECT BY NOCYCLE PRIOR "parent_id"="id" AND "status"='active' ORDER BY "id"`
	}
	return queryIDs(ctx, db, query, user)
}
