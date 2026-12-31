package department

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"slices"

	"nocobase.local/server/internal/users"
)

// Directory reads active department relationships for other plugins.
type Directory struct{ db dbConnection }

func NewDirectory(db *sql.DB) *Directory {
	return &Directory{db: dialectConnection(db, db)}
}

type Summary = users.DepartmentSummary
type UserDepartment = users.UserDepartment
type Person = users.DepartmentPerson
type Superiors = users.DepartmentSuperiors

func (h hierarchy) summary(id string) (Summary, error) {
	ancestors, err := h.ancestors(id)
	if err != nil {
		return Summary{}, err
	}
	return Summary{ID: id, Name: h.nodes[id].Name, AncestorIDs: ancestors}, nil
}

func (d *Directory) DepartmentsByID(ctx context.Context, ids []string) (map[string]Summary, error) {
	h, err := loadHierarchy(ctx, d.db)
	if err != nil {
		return nil, err
	}
	found := make(map[string]Summary)
	for _, id := range ids {
		if !h.active(id) {
			continue
		}
		entry, err := h.summary(id)
		if err != nil {
			return nil, err
		}
		found[id] = entry
	}
	return found, nil
}

func (d *Directory) DepartmentsOf(ctx context.Context, ids []string) (map[string][]UserDepartment, error) {
	if len(ids) == 0 {
		return map[string][]UserDepartment{}, nil
	}
	h, err := loadHierarchy(ctx, d.db)
	if err != nil {
		return nil, err
	}
	return d.departmentsOf(ctx, h, ids)
}

func (d *Directory) departmentsOf(ctx context.Context, h hierarchy, ids []string) (map[string][]UserDepartment, error) {
	result := make(map[string][]UserDepartment, len(ids))
	for _, id := range ids {
		result[id] = []UserDepartment{}
	}
	rows, err := d.assignments(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, a := range rows {
		entry, err := h.summary(a.DepartmentID)
		if err != nil {
			return nil, err
		}
		result[a.UserID] = append(result[a.UserID], UserDepartment{DepartmentSummary: entry, AssignmentID: a.ID, IsPrimary: a.Primary, IsLeader: a.Leader})
	}
	return result, nil
}

func (d *Directory) assignments(ctx context.Context, ids []string) ([]assignment, error) {
	return readAssignments(ctx, d.db, ` AND "user_id" IN (SELECT value FROM json_each(?))
		AND EXISTS (SELECT 1 FROM "user" u WHERE u."id" = "department_assignments"."user_id" AND u."kind"='person' AND u."deleted_at" IS NULL)
		AND EXISTS (SELECT 1 FROM "departments" d WHERE d."id" = "department_assignments"."department_id" AND d."deleted_at" IS NULL)
		ORDER BY "is_primary" DESC, "id"`, encodeIDs(ids))
}

func (d *Directory) LeadersOf(ctx context.Context, ids []string) (map[string][]Person, error) {
	return d.people(ctx, ids, true)
}

func (d *Directory) MembersOf(ctx context.Context, ids []string, includeDescendants bool) ([]Person, error) {
	if includeDescendants && len(ids) > 0 {
		h, err := loadHierarchy(ctx, d.db)
		if err != nil {
			return nil, err
		}
		selected := make(map[string]bool, len(ids))
		for _, id := range ids {
			selected[id] = true
		}
		ids = nil
		slices.SortFunc(h.order, func(a, b string) int {
			if n := cmp.Compare(h.nodes[a].Sort, h.nodes[b].Sort); n != 0 {
				return n
			}
			return cmp.Compare(a, b)
		})
		for _, id := range h.order {
			if !h.active(id) {
				continue
			}
			parents, err := h.ancestors(id)
			if err != nil {
				return nil, err
			}
			if selected[id] || slices.ContainsFunc(parents, func(id string) bool { return selected[id] }) {
				ids = append(ids, id)
			}
		}
	}
	groups, err := d.people(ctx, ids, false)
	if err != nil {
		return nil, err
	}
	items := []Person{}
	seen := make(map[string]bool)
	for _, id := range ids {
		for _, p := range groups[id] {
			if seen[p.ID] {
				continue
			}
			seen[p.ID] = true
			items = append(items, p)
		}
	}
	return items, nil
}

func (d *Directory) people(ctx context.Context, ids []string, leaders bool) (map[string][]Person, error) {
	result := make(map[string][]Person, len(ids))
	for _, id := range ids {
		result[id] = []Person{}
	}
	if len(ids) == 0 {
		return result, nil
	}
	err := selectRows(ctx, d.db, `SELECT a."department_id",u."id",u."name",u."username",CASE WHEN u."disabled_at" IS NOT NULL THEN 1 ELSE 0 END
		FROM "department_assignments" a JOIN "user" u ON u."id"=a."user_id" JOIN "departments" d ON d."id"=a."department_id"
		WHERE a."ended_at" IS NULL AND d."deleted_at" IS NULL AND u."kind"='person' AND u."deleted_at" IS NULL
		AND a."department_id" IN (SELECT value FROM json_each(?)) AND (NOT ? OR a."is_leader" IS TRUE) ORDER BY a."id"`, []any{encodeIDs(ids), leaders}, func(rows *sql.Rows) error {
		var department string
		var p Person
		var username sql.NullString
		if err := rows.Scan(&department, &p.ID, &p.Name, &username, &p.Disabled); err != nil {
			return err
		}
		p.Username = username.String
		result[department] = append(result[department], p)
		return nil
	})
	return result, err
}

// SuperiorsOf follows each person's nearest department leaders level by level.
func (d *Directory) SuperiorsOf(ctx context.Context, id string, levels int, direct bool) (Superiors, error) {
	if levels < 1 {
		return Superiors{}, fmt.Errorf("expected a positive number of levels")
	}
	h, err := loadHierarchy(ctx, d.db)
	if err != nil {
		return Superiors{}, err
	}
	result := Superiors{Levels: [][]Person{}}
	if direct {
		result.Fallback = "directSourceUnavailable"
	}
	frontier := []string{id}
	seen := map[string]bool{id: true}
	for range levels {
		if len(frontier) == 0 {
			break
		}
		jobs, err := d.departmentsOf(ctx, h, frontier)
		if err != nil {
			return Superiors{}, err
		}
		paths := make(map[string][]string, len(frontier))
		var departments []string
		for _, user := range frontier {
			if i := slices.IndexFunc(jobs[user], func(job UserDepartment) bool { return job.IsPrimary }); i >= 0 {
				job := jobs[user][i]
				path := slices.Clone(job.AncestorIDs)
				if !job.IsLeader {
					path = append(path, job.ID)
				}
				slices.Reverse(path)
				paths[user] = path
				departments = append(departments, path...)
			}
		}
		groups, err := d.LeadersOf(ctx, departments)
		if err != nil {
			return Superiors{}, err
		}
		var next []Person
		for _, user := range frontier {
			for _, department := range paths[user] {
				found := false
				for _, leader := range groups[department] {
					if leader.ID == user {
						continue
					}
					found = true
					if !seen[leader.ID] {
						seen[leader.ID] = true
						next = append(next, leader)
					}
				}
				if found {
					break
				}
			}
		}
		if len(next) == 0 {
			break
		}
		result.Levels = append(result.Levels, next)
		frontier = frontier[:0]
		for _, p := range next {
			frontier = append(frontier, p.ID)
		}
	}
	return result, nil
}
