package department

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
)

func (s service) myDepartments(r request) (any, error) {
	q := queryValues{values: r.URL.Query()}
	q.strict()
	if q.err != nil {
		return nil, q.err
	}
	ctx := r.Context()
	h, err := loadHierarchy(ctx, s.db)
	if err != nil {
		return nil, err
	}
	rows, err := readAssignments(ctx, s.db, ` AND "user_id" = ? AND EXISTS (SELECT 1 FROM "user" u WHERE u."id" = ? AND u."kind" = 'person' AND u."deleted_at" IS NULL) ORDER BY "is_primary" DESC, "id"`, r.actor, r.actor)
	if err != nil {
		return nil, err
	}
	titles, err := readTitles(ctx, s.db)
	if err != nil {
		return nil, err
	}
	items := []object{}
	for _, row := range rows {
		if !h.active(row.DepartmentID) {
			continue
		}
		path, err := h.path(row.DepartmentID, false)
		if err != nil {
			return nil, err
		}
		var title *string
		if t, exists := titles[value(row.JobTitleID)]; exists {
			title = &t.Name
		}
		items = append(items, object{"id": row.DepartmentID, "name": h.nodes[row.DepartmentID].Name, "path": path, "isPrimary": row.Primary, "isLeader": row.Leader, "jobTitleName": title})
	}
	return data(items), nil
}

func (s service) names(r request) (any, error) {
	q := queryValues{values: r.URL.Query()}
	q.strict("ids")
	ids := q.ids("ids", 200, true)
	if q.err != nil {
		return nil, q.err
	}
	keys, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	query := `WITH RECURSIVE history("id") AS (
		SELECT d."id" FROM "departments" d WHERE d."id" IN (SELECT value FROM json_each(?))
		UNION
		SELECT d."parent_id" FROM "departments" d JOIN history h ON h."id" = d."id" WHERE d."parent_id" IS NOT NULL
	) `+hierarchyColumns+` WHERE "id" IN (SELECT "id" FROM history)`
	if s.oracle {
		query = hierarchyColumns + ` START WITH "id" IN (SELECT value FROM json_each(?)) CONNECT BY NOCYCLE PRIOR "parent_id" = "id"`
	}
	h, err := readHierarchy(r.Context(), s.db, query, []any{string(keys)})
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(ids))
	items := []object{}
	for _, id := range ids {
		n, exists := h.nodes[id]
		if !exists || seen[id] {
			continue
		}
		seen[id] = true
		path, err := h.path(id, true)
		if err != nil {
			return nil, err
		}
		items = append(items, object{"id": id, "name": n.Name, "path": path, "deleted": n.Deleted != nil})
	}
	return data(items), nil
}

func (s service) options(r request) (any, error) {
	q := queryValues{values: r.URL.Query()}
	q.strict("source", "search")
	term := strings.ToLower(strings.TrimSpace(q.text("search", 200)))
	source := q.values.Get("source")
	if !q.values.Has("source") {
		source = "any"
	}
	if len(q.values["source"]) > 1 || source == "" {
		q.reject("source", "Expected one department source.")
	}
	if q.err != nil {
		return nil, q.err
	}
	ctx := r.Context()
	var selectable map[string]bool
	switch source {
	case "any":
	case "mine", "mineAndBelow":
		ids, err := visibleDepartmentIDs(ctx, s.db, r.actor, source == "mineAndBelow")
		if errors.Is(err, errScopeTooLarge) {
			return nil, apierror.New(apierror.Options{Status: apierror.Internal, Domain: "department", Reason: "DEPARTMENT_SCOPE_TOO_LARGE", Message: "Too many departments are visible to apply the department data scope (limit 20,000). Ask an administrator to check the department structure."})
		}
		if err != nil {
			return nil, err
		}
		selectable = make(map[string]bool, len(ids))
		for _, id := range ids {
			selectable[id] = true
		}
	default:
		return nil, failure("INVALID_INPUT", nil)
	}
	h, err := loadHierarchy(ctx, s.db)
	if err != nil {
		return nil, err
	}
	visible := make(map[string]bool)
	for _, id := range h.order {
		if !h.active(id) || (selectable != nil && !selectable[id]) || !strings.Contains(strings.ToLower(h.nodes[id].Name), term) {
			continue
		}
		visible[id] = true
		parents, err := h.ancestors(id)
		if err != nil {
			return nil, err
		}
		for _, parent := range parents {
			visible[parent] = true
		}
		if len(visible) > 2000 {
			return nil, failure("TOO_MANY_DEPARTMENT_OPTIONS", nil)
		}
	}
	items := make([]object, 0, len(visible))
	slices.SortFunc(h.order, func(a, b string) int {
		if n := cmp.Compare(h.nodes[a].Sort, h.nodes[b].Sort); n != 0 {
			return n
		}
		return cmp.Compare(a, b)
	})
	for _, id := range h.order {
		if !visible[id] {
			continue
		}
		n := h.nodes[id]
		path, err := h.path(id, false)
		if err != nil {
			return nil, err
		}
		items = append(items, object{"id": id, "name": n.Name, "path": path, "parentId": n.Parent, "selectable": selectable == nil || selectable[id]})
	}
	return object{"data": items, "meta": object{"total": len(items)}}, nil
}

func (s service) candidates(r request) (any, error) {
	q := queryValues{values: r.URL.Query()}
	q.strict("departmentId", "includeDescendants", "q", "ids", "page", "pageSize")
	departmentID := q.id("departmentId")
	descendants := q.enum("includeDescendants", "true", "false") != "false"
	term := strings.TrimSpace(q.single("q"))
	if textLength(term) > 200 {
		q.reject("q", "Expected up to 200 characters.")
	}
	ids := q.ids("ids", 50, false)
	page := q.paging(false)
	if q.err != nil {
		return nil, q.err
	}
	if ids != nil {
		page = paging{1, 50}
	}
	ctx := r.Context()
	where := strings.Builder{}
	where.WriteString(` AND u."disabled_at" IS NULL`)
	var args []any
	if departmentID != "" {
		var exists bool
		if err := s.db.QueryRowContext(ctx, `SELECT CASE WHEN COUNT(*) > 0 THEN 1 ELSE 0 END FROM "departments" WHERE "id" = ? AND "deleted_at" IS NULL`, departmentID).Scan(&exists); err != nil {
			return nil, err
		}
		if !exists {
			return nil, apierror.New(apierror.Options{Status: apierror.NotFoundStatus, Domain: "department", Reason: "NOT_FOUND", Message: "The department was not found."})
		}
		where.WriteString(` AND EXISTS (SELECT 1 FROM "department_assignments" a JOIN "departments" d ON d."id" = a."department_id" AND d."deleted_at" IS NULL WHERE a."ended_at" IS NULL AND a."user_id" = u."id" AND `)
		if descendants && s.oracle {
			where.WriteString(`a."department_id" IN (SELECT "id" FROM "departments"
				START WITH "id" = ? AND "deleted_at" IS NULL
				CONNECT BY NOCYCLE PRIOR "id" = "parent_id" AND "deleted_at" IS NULL))`)
		} else if descendants {
			where.WriteString(`a."department_id" IN (
				WITH RECURSIVE subtree("id") AS (
					SELECT "id" FROM "departments" WHERE "id" = ?
					UNION SELECT child."id" FROM "departments" child JOIN subtree parent ON child."parent_id" = parent."id" WHERE child."deleted_at" IS NULL
				) SELECT "id" FROM subtree))`)
		} else {
			where.WriteString(`a."department_id" = ?)`)
		}
		args = append(args, departmentID)
	}
	if ids != nil {
		where.WriteString(` AND u."id" IN (` + placeholders(len(ids)) + `)`)
		for _, id := range ids {
			args = append(args, id)
		}
	}
	items, total, err := candidatePage(ctx, s.db, r.policy, term, page, &where, args)
	if err != nil {
		return nil, err
	}
	return object{"data": items, "meta": page.meta(total)}, nil
}

func candidatePage(ctx context.Context, conn dbConnection, policy authorization.RecordPolicy, term string, page paging, where *strings.Builder, args []any) ([]object, int, error) {
	if !policy.All {
		where.WriteString(` AND u."id" IN (SELECT value FROM json_each(?))`)
		args = append(args, encodeIDs(policy.IDs))
	}
	if term != "" {
		term = "%" + strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(term) + "%"
		where.WriteString(` AND (LOWER(u."name") LIKE LOWER(?) ESCAPE '!' OR LOWER(u."username") LIKE LOWER(?) ESCAPE '!' OR LOWER(u."email") LIKE LOWER(?) ESCAPE '!')`)
		args = append(args, term, term, term)
	}
	condition := activePeople + where.String()
	var total int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*)`+condition, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	start, end := page.bounds(total)
	items := []object{}
	if start != end {
		limit, args := directoryPage(conn, args, end-start, start)
		err := selectRows(ctx, conn, `SELECT u."id",u."name",u."username"`+condition+` ORDER BY u."name",u."id"`+limit, args, func(rows *sql.Rows) error {
			var id, name string
			var username *string
			if err := rows.Scan(&id, &name, &username); err != nil {
				return err
			}
			item := object{"id": id, "name": name}
			if value(username) != "" {
				item["username"] = *username
			}
			items = append(items, item)
			return nil
		})
		if err != nil {
			return nil, 0, err
		}
	}
	return items, total, nil
}
