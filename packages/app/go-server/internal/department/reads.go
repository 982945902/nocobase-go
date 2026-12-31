package department

import (
	"cmp"
	"context"
	"database/sql"
	"net/http"
	"slices"
	"strings"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
	"nocobase.local/server/internal/locales"
)

func (s service) getDepartment(r request) (any, error) {
	return departmentDetail(r.Context(), s.db, r.PathValue("departmentId"))
}

func departmentDetail(ctx context.Context, db dbConnection, id string) (any, error) {
	h, err := loadHierarchy(ctx, db)
	if err != nil {
		return nil, err
	}
	if !h.active(id) {
		return nil, failure("NOT_FOUND", nil)
	}
	path, err := h.path(id, false)
	if err != nil {
		return nil, err
	}
	rows, err := readAssignments(ctx, db, ` AND "department_id" = ?`, id)
	if err != nil {
		return nil, err
	}
	heads, err := readLeaders(ctx, db, id)
	if err != nil {
		return nil, err
	}
	return data(object{"id": id, "name": h.nodes[id].Name, "parentId": h.nodes[id].Parent, "path": path, "leaders": leadersOf(heads, id), "memberCount": len(rows), "membersVersion": membersVersion(rows)}), nil
}

func readLeaders(ctx context.Context, db dbConnection, id string) (map[string][]person, error) {
	result := make(map[string][]person)
	var args []any
	where := ""
	if id != "" {
		where = ` AND a."department_id" = ?`
		args = append(args, id)
	}
	err := selectRows(ctx, db, `SELECT a."department_id", `+personColumns+` FROM "department_assignments" a JOIN "user" u ON u."id" = a."user_id"
		WHERE a."ended_at" IS NULL AND a."is_leader" IS TRUE AND u."kind" = 'person' AND u."deleted_at" IS NULL`+where, args, func(rows *sql.Rows) error {
		var key string
		var p person
		var username sql.NullString
		if err := rows.Scan(&key, &p.ID, &p.Name, &username, &p.Disabled, &p.Department); err != nil {
			return err
		}
		p.Username = username.String
		result[key] = append(result[key], p)
		return nil
	})
	return result, err
}

func leadersOf(heads map[string][]person, id string) []person {
	if list := heads[id]; list != nil {
		return list
	}
	return []person{}
}

func (s service) tree(r request) (any, error) {
	ctx := r.Context()
	h, err := loadHierarchy(ctx, s.db)
	if err != nil {
		return nil, err
	}
	paths := make(map[string][]string)
	for _, id := range h.order {
		if !h.active(id) {
			continue
		}
		ancestors, err := h.ancestors(id)
		if err != nil {
			return nil, err
		}
		paths[id] = append(ancestors, id)
	}
	counts := make(map[string]map[string]struct{})
	assigned := make(map[string]struct{})
	err = selectRows(ctx, s.db, `SELECT "user_id", "department_id" FROM "department_assignments" WHERE "ended_at" IS NULL`, nil, func(rows *sql.Rows) error {
		var user, id string
		if err := rows.Scan(&user, &id); err != nil {
			return err
		}
		assigned[user] = struct{}{}
		for _, ancestor := range paths[id] {
			if counts[ancestor] == nil {
				counts[ancestor] = make(map[string]struct{})
			}
			counts[ancestor][user] = struct{}{}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	heads, err := readLeaders(ctx, s.db, "")
	if err != nil {
		return nil, err
	}
	var all int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*)`+activePeople).Scan(&all); err != nil {
		return nil, err
	}
	slices.SortStableFunc(h.order, func(a, b string) int { return cmp.Compare(h.nodes[a].Sort, h.nodes[b].Sort) })
	departments := make([]object, 0, len(paths))
	for _, id := range h.order {
		if !h.active(id) {
			continue
		}
		n := h.nodes[id]
		departments = append(departments, object{"id": id, "name": n.Name, "parentId": n.Parent, "sort": n.Sort, "headcount": len(counts[id]), "leaders": leadersOf(heads, id)})
	}
	return object{"data": object{"departments": departments, "totals": object{"all": all, "assigned": len(assigned), "unassigned": all - len(assigned)}}, "meta": object{"total": len(departments)}}, nil
}

type assignmentView struct {
	assignment
	Path            string  `json:"departmentPath"`
	JobTitleName    *string `json:"jobTitleName"`
	JobTitleEnabled *bool   `json:"jobTitleEnabled"`
}

type memberView struct {
	User        person           `json:"user"`
	Assignments []assignmentView `json:"assignments"`
}

func memberViews(ctx context.Context, db dbConnection, h hierarchy, people []person, scope map[string]bool) ([]memberView, error) {
	result := make([]memberView, 0, len(people))
	if len(people) == 0 {
		return result, nil
	}
	args := make([]any, 0, len(people))
	for _, p := range people {
		args = append(args, p.ID)
	}
	rows, err := readAssignments(ctx, db, ` AND "user_id" IN (`+placeholders(len(args))+`)`, args...)
	if err != nil {
		return nil, err
	}
	titles, err := readTitles(ctx, db)
	if err != nil {
		return nil, err
	}
	byUser := assignmentsByUser(rows)
	order := collate.New(language.English)
	for _, p := range people {
		views := []assignmentView{}
		for _, a := range byUser[p.ID] {
			if scope != nil && !scope[a.DepartmentID] {
				continue
			}
			path, err := h.path(a.DepartmentID, false)
			if err != nil {
				return nil, err
			}
			v := assignmentView{assignment: a, Path: path}
			if title, exists := titles[value(a.JobTitleID)]; exists {
				v.JobTitleName, v.JobTitleEnabled = &title.Name, &title.Enabled
			}
			views = append(views, v)
		}
		slices.SortStableFunc(views, func(a, b assignmentView) int {
			if a.Primary != b.Primary {
				if a.Primary {
					return -1
				}
				return 1
			}
			return order.CompareString(a.Path, b.Path)
		})
		result = append(result, memberView{User: p, Assignments: views})
	}
	return result, nil
}

func (s service) getMember(r request) (any, error) {
	return memberEditor(r.Context(), s.db, r.PathValue("userId"))
}

func memberEditor(ctx context.Context, db dbConnection, id string) (any, error) {
	people, err := readPeople(ctx, db, ` AND u."id" = ?`, id)
	if err != nil {
		return nil, err
	}
	if len(people) == 0 {
		return nil, failure("NOT_FOUND", nil)
	}
	h, err := loadHierarchy(ctx, db)
	if err != nil {
		return nil, err
	}
	members, err := memberViews(ctx, db, h, people, nil)
	if err != nil {
		return nil, err
	}
	return data(object{"user": members[0].User, "assignments": members[0].Assignments, "extensions": object{}}), nil
}

type peopleFilter struct {
	paging
	departmentID, userID, search, scope, assignment, order string
	descendants                                            bool
}

func (s service) members(r request) (any, error) { return s.listPeople(r, false) }
func (s service) people(r request) (any, error)  { return s.listPeople(r, true) }

func (s service) listPeople(r request, candidates bool) (any, error) {
	q := queryValues{values: r.URL.Query()}
	f := peopleFilter{paging: q.paging(!candidates), departmentID: q.id("departmentId"), descendants: q.enum("includeDescendants", "true", "false") == "true"}
	if candidates {
		f.search = q.text("search", 100)
		f.scope = q.enum("scope", "all", "department", "unassigned")
	} else {
		f.userID = q.id("userId")
		f.assignment = q.enum("assignment", "assigned", "unassigned", "all")
		f.order = q.enum("orderBy", "name", "name desc")
	}
	if q.err != nil {
		return nil, q.err
	}
	ctx := r.Context()
	h, err := loadHierarchy(ctx, s.db)
	if err != nil {
		return nil, err
	}
	return peoplePage(ctx, s.db, h, f, candidates, collator(r.Request))
}

func peoplePage(ctx context.Context, db dbConnection, h hierarchy, f peopleFilter, candidates bool, order *collate.Collator) (object, error) {
	if f.scope == "department" && f.departmentID == "" {
		return nil, failure("INVALID_INPUT", nil)
	}
	if f.departmentID != "" && !h.active(f.departmentID) {
		return nil, failure("NOT_FOUND", nil)
	}
	where := strings.Builder{}
	var args []any
	var scope map[string]bool
	if f.departmentID != "" && (!candidates || f.scope == "department") {
		scope = map[string]bool{f.departmentID: true}
		where.WriteString(` AND EXISTS (SELECT 1 FROM "department_assignments" a WHERE a."user_id" = u."id" AND a."ended_at" IS NULL AND `)
		if f.descendants {
			where.WriteString(`EXISTS (SELECT 1 FROM "department_scope_entries" e WHERE e."department_id" = a."department_id" AND e."ancestor_id" = ?))`)
			for _, id := range h.order {
				if !h.active(id) {
					continue
				}
				path, err := h.ancestors(id)
				if err != nil {
					return nil, err
				}
				if slices.Contains(path, f.departmentID) {
					scope[id] = true
				}
			}
		} else {
			where.WriteString(`a."department_id" = ?)`)
		}
		args = append(args, f.departmentID)
	}
	if f.userID != "" {
		where.WriteString(` AND u."id" = ?`)
		args = append(args, f.userID)
	}
	if f.search != "" {
		where.WriteString(` AND (u."name" LIKE ? OR u."username" LIKE ?)`)
		term := "%" + f.search + "%"
		args = append(args, term, term)
	}
	if f.assignment == "unassigned" || f.scope == "unassigned" {
		where.WriteString(` AND u."department_id" IS NULL`)
	}
	if f.assignment == "assigned" {
		where.WriteString(` AND u."department_id" IS NOT NULL`)
	}
	var people []person
	var total int
	var err error
	if f.order == "" {
		people, total, err = peopleByDepartment(ctx, db, h, where.String(), args, f.paging)
	} else {
		people, total, err = peopleByName(ctx, db, where.String(), args, f.paging, order, f.order == "name desc")
	}
	if err != nil {
		return nil, err
	}
	if candidates {
		scope = nil
	}
	views, err := memberViews(ctx, db, h, people, scope)
	if err != nil {
		return nil, err
	}
	var items any = views
	if candidates {
		list := make([]object, 0, len(views))
		for _, v := range views {
			item := object{"id": v.User.ID, "name": v.User.Name, "username": v.User.Username, "disabled": v.User.Disabled, "primaryDepartmentPath": nil, "jobTitleName": nil}
			if f.departmentID != "" {
				item["inDepartment"] = false
			}
			for _, a := range v.Assignments {
				if a.Primary {
					item["primaryDepartmentPath"], item["jobTitleName"] = a.Path, a.JobTitleName
				}
				if a.DepartmentID == f.departmentID {
					item["inDepartment"] = true
				}
			}
			list = append(list, item)
		}
		items = list
	}
	return object{"data": items, "meta": f.meta(total)}, nil
}

func peopleByDepartment(ctx context.Context, db dbConnection, h hierarchy, where string, args []any, page paging) ([]person, int, error) {
	type bucket struct {
		department *string
		path       string
		count      int
	}
	var buckets []bucket
	total := 0
	err := selectRows(ctx, db, `SELECT u."department_id", COUNT(*)`+activePeople+where+` GROUP BY u."department_id"`, args, func(rows *sql.Rows) error {
		var b bucket
		if err := rows.Scan(&b.department, &b.count); err != nil {
			return err
		}
		path, err := h.path(value(b.department), false)
		if err != nil {
			return err
		}
		b.path = path
		buckets = append(buckets, b)
		total += b.count
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	start, end := page.bounds(total)
	people := make([]person, 0, end-start)
	if start == end {
		return people, total, nil
	}
	order := collate.New(language.English)
	slices.SortStableFunc(buckets, func(a, b bucket) int {
		return order.CompareString(a.path, b.path)
	})
	remaining := end - start
	for _, b := range buckets {
		if start >= b.count {
			start -= b.count
			continue
		}
		limit, pageArgs := directoryPage(db, append(args, b.department), remaining, start)
		part, err := readPeople(ctx, db, where+` AND u."department_id" IS NOT DISTINCT FROM ? ORDER BY u."name", u."id"`+limit, pageArgs...)
		if err != nil {
			return nil, 0, err
		}
		people = append(people, part...)
		remaining -= len(part)
		start = 0
		if remaining == 0 {
			break
		}
	}
	return people, total, nil
}

func peopleByName(ctx context.Context, db dbConnection, where string, args []any, page paging, order *collate.Collator, descending bool) ([]person, int, error) {
	type label struct{ id, name string }
	var matches []label
	err := selectRows(ctx, db, `SELECT u."id", u."name"`+activePeople+where, args, func(rows *sql.Rows) error {
		var l label
		if err := rows.Scan(&l.id, &l.name); err != nil {
			return err
		}
		matches = append(matches, l)
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	total := len(matches)
	start, end := page.bounds(total)
	if start == end {
		return nil, total, nil
	}
	slices.SortFunc(matches, func(a, b label) int {
		n := order.CompareString(a.name, b.name)
		if descending {
			n = -n
		}
		if n == 0 {
			return cmp.Compare(a.id, b.id)
		}
		return n
	})
	ids := make([]any, 0, end-start)
	for _, l := range matches[start:end] {
		ids = append(ids, l.id)
	}
	people, err := readPeople(ctx, db, ` AND u."id" IN (`+placeholders(len(ids))+`)`, ids...)
	if err != nil {
		return nil, 0, err
	}
	indexes := make(map[string]int, len(ids))
	for i, l := range matches[start:end] {
		indexes[l.id] = i
	}
	slices.SortFunc(people, func(a, b person) int { return cmp.Compare(indexes[a.ID], indexes[b.ID]) })
	return people, total, nil
}

func (s service) search(r request) (any, error) {
	q := queryValues{values: r.URL.Query()}
	term := q.text("q", 100)
	if term == "" {
		return nil, invalidField("q", "Expected a search term.")
	}
	limit := q.number("limit", 5, 50)
	if q.err != nil {
		return nil, q.err
	}
	ctx := r.Context()
	h, err := loadHierarchy(ctx, s.db)
	if err != nil {
		return nil, err
	}
	items := []object{}
	total := 0
	match := strings.ToLower(term)
	for _, id := range h.order {
		n := h.nodes[id]
		if !h.active(id) || !strings.Contains(strings.ToLower(n.Name), match) {
			continue
		}
		total++
		if len(items) == limit {
			continue
		}
		path, err := h.path(id, false)
		if err != nil {
			return nil, err
		}
		items = append(items, object{"id": id, "name": n.Name, "path": path})
	}
	page, err := peoplePage(ctx, s.db, h, peopleFilter{paging: paging{page: 1, size: limit}, search: term}, true, collate.New(language.English))
	if err != nil {
		return nil, err
	}
	return data(object{"departments": object{"items": items, "total": total}, "people": object{"items": page["data"], "total": page["meta"].(object)["total"]}}), nil
}

type titleUsage struct {
	jobTitle
	ActiveCount     int  `json:"activeCount"`
	DepartmentCount int  `json:"departmentCount"`
	EverUsed        bool `json:"everUsed"`
}

func (s service) jobTitles(r request) (any, error) {
	q := queryValues{values: r.URL.Query()}
	page, term, status := q.paging(true), strings.ToLower(q.text("search", 100)), q.enum("status", "enabled", "disabled")
	order := q.enum("orderBy", "name", "name desc", "activeCount", "activeCount desc", "departmentCount", "departmentCount desc")
	if q.err != nil {
		return nil, q.err
	}
	items := []titleUsage{}
	all, enabled := 0, 0
	err := selectRows(r.Context(), s.db, `SELECT j."id", j."name", j."enabled", COUNT(DISTINCT CASE WHEN a."ended_at" IS NULL THEN a."user_id" END),
		COUNT(DISTINCT CASE WHEN a."ended_at" IS NULL THEN a."department_id" END), COUNT(a."id") > 0
		FROM "department_job_titles" j LEFT JOIN "department_assignments" a ON a."job_title_id" = j."id" GROUP BY j."id", j."name", j."enabled"`, nil, func(rows *sql.Rows) error {
		var item titleUsage
		if err := rows.Scan(&item.ID, &item.Name, &item.Enabled, &item.ActiveCount, &item.DepartmentCount, &item.EverUsed); err != nil {
			return err
		}
		all++
		if item.Enabled {
			enabled++
		}
		if (status == "" || item.Enabled == (status == "enabled")) && strings.Contains(strings.ToLower(item.Name), term) {
			items = append(items, item)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	ordering := collator(r.Request)
	field, desc := strings.CutSuffix(order, " desc")
	slices.SortStableFunc(items, func(a, b titleUsage) int {
		name := ordering.CompareString(a.Name, b.Name)
		var result int
		switch field {
		case "activeCount":
			result = cmp.Compare(a.ActiveCount, b.ActiveCount)
		case "departmentCount":
			result = cmp.Compare(a.DepartmentCount, b.DepartmentCount)
		default:
			result, name = name, 0
		}
		if desc {
			result = -result
		}
		if result == 0 {
			result = name
		}
		return result
	})
	meta := page.meta(len(items))
	meta["counts"] = object{"all": all, "enabled": enabled, "disabled": all - enabled}
	start, end := page.bounds(len(items))
	return object{"data": items[start:end], "meta": meta}, nil
}

func collator(r *http.Request) *collate.Collator {
	tags, _, err := language.ParseAcceptLanguage(locales.Preference(r))
	if err == nil && len(tags) != 0 {
		return collate.New(tags[0])
	}
	return collate.New(language.English)
}

func placeholders(count int) string { return strings.TrimSuffix(strings.Repeat("?,", count), ",") }
