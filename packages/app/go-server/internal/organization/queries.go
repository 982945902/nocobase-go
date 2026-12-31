package organization

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"

	goora "github.com/sijms/go-ora/v2"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"
	"nocobase.local/server/internal/migration"
)

type person struct {
	ID       string  `json:"id"`
	Nickname string  `json:"nickname"`
	Username *string `json:"username"`
	Email    string  `json:"email"`
}

type memberView struct {
	User person `json:"user"`
	memberFlags
	Departments []UserDepartment `json:"departments"`
}

type departmentView struct {
	Department
	Head *struct {
		ID       string `json:"id"`
		Nickname string `json:"nickname"`
	} `json:"head"`
	MemberCount      int  `json:"memberCount"`
	TotalMemberCount int  `json:"totalMemberCount"`
	HasAssignments   bool `json:"hasAssignments"`
}

type envelope struct {
	Data any    `json:"data"`
	Meta object `json:"meta,omitempty"`
}
type object = map[string]any

type paging struct{ page, size int }

func (p paging) meta(total int) object {
	return object{"total": total, "page": p.page, "pageSize": p.size}
}
func pageSlice[T any](list []T, p paging) []T {
	offset := min((p.page-1)*p.size, len(list))
	return list[offset:min(offset+p.size, len(list))]
}

var names = sync.Pool{New: func() any { return collate.New(language.English) }}

func compareNames(a, b string) int {
	c := names.Get().(*collate.Collator)
	result := c.CompareString(a, b)
	names.Put(c)
	return result
}

const livePeople = ` FROM "user" u WHERE u."kind"='person' AND u."deleted_at" IS NULL`
const personColumns = `SELECT u."id",u."name",u."username",u."email"`
const assignedPerson = `EXISTS (SELECT 1 FROM "organization_assignments" a JOIN "organization_positions" p ON p."id"=a."position_id" JOIN "organization_departments" d ON d."id"=p."department_id" WHERE a."user_id"=u."id" AND a."status"='active' AND p."status"='active' AND d."status"='active')`

func personList(ctx context.Context, conn migration.Conn, filter string, args ...any) ([]person, error) {
	out := []person{}
	err := walkRows(ctx, conn, personColumns+livePeople+filter, func(rows *sql.Rows) error {
		var p person
		if err := rows.Scan(&p.ID, &p.Nickname, &p.Username, &p.Email); err != nil {
			return err
		}
		out = append(out, p)
		return nil
	}, args...)
	return out, err
}

func findPeople(ctx context.Context, conn migration.Conn, ids []string, dialect sqlDialect) (map[string]person, error) {
	result := make(map[string]person, len(ids))
	if len(ids) == 0 {
		return result, nil
	}
	people, err := personList(ctx, conn, ` AND u."id" IN (`+textList(dialect)+`)`, bindTextList(dialect, ids))
	if err != nil {
		return nil, err
	}
	for _, p := range people {
		result[p.ID] = p
	}
	return result, nil
}

func bindTextList(dialect sqlDialect, values []string) any {
	encoded, _ := json.Marshal(values)
	if dialect == oracleDialect && len(encoded) > 4000 {
		return goora.Clob{String: string(encoded), Valid: true}
	}
	return string(encoded)
}

func textList(dialect sqlDialect) string {
	switch dialect {
	case postgresDialect:
		return `SELECT json_array_elements_text(CAST(? AS json))`
	case mysqlDialect:
		return `SELECT BINARY item_id FROM JSON_TABLE(?, '$[*]' COLUMNS (item_id VARCHAR(255) PATH '$')) AS items`
	case oracleDialect:
		return `SELECT item_id FROM JSON_TABLE(?, '$[*]' COLUMNS (item_id VARCHAR2(255) PATH '$'))`
	default:
		return `SELECT value FROM json_each(?)`
	}
}

func personFilter(q string) (string, []any) {
	if q == "" {
		return "", nil
	}
	pattern := "%" + strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(q) + "%"
	return ` AND (LOWER(u."name") LIKE LOWER(?) ESCAPE '!' OR LOWER(u."username") LIKE LOWER(?) ESCAPE '!' OR LOWER(u."email") LIKE LOWER(?) ESCAPE '!')`, []any{pattern, pattern, pattern}
}

func personCount(ctx context.Context, conn migration.Conn, filter string, args ...any) (int, error) {
	var count int
	err := conn.QueryRowContext(ctx, `SELECT COUNT(*)`+livePeople+filter, args...).Scan(&count)
	return count, err
}

func (d *directory) view(p person, flags memberFlags) memberView {
	return memberView{User: p, memberFlags: flags, Departments: d.memberships(p.ID)}
}

func (d *directory) listDepartments(ctx context.Context, conn migration.Conn, revoked bool, dialect sqlDialect) (envelope, error) {
	people, err := findPeople(ctx, conn, slices.Collect(maps.Keys(d.byUser)), dialect)
	if err != nil {
		return envelope{}, err
	}
	counts := map[string]int{}
	totals := map[string]map[string]bool{}
	for user := range people {
		for id := range d.membershipFlags(user) {
			counts[id]++
			d.ancestors(id, func(dep Department) {
				if totals[dep.ID] == nil {
					totals[dep.ID] = map[string]bool{}
				}
				totals[dep.ID][user] = true
			})
		}
	}
	views := []departmentView{}
	for _, dep := range d.sortedDepartments() {
		if !revoked && dep.Status != "active" {
			continue
		}
		view := departmentView{Department: dep, MemberCount: counts[dep.ID], TotalMemberCount: len(totals[dep.ID])}
		if p, ok := people[d.head(dep.ID)]; ok {
			view.Head = &struct {
				ID       string `json:"id"`
				Nickname string `json:"nickname"`
			}{p.ID, p.Nickname}
		}
		for _, pos := range d.byDepartment[dep.ID] {
			if len(d.byPosition[pos.id]) > 0 {
				view.HasAssignments = true
				break
			}
		}
		views = append(views, view)
	}
	return envelope{Data: views, Meta: object{"total": len(views)}}, nil
}

func matchingPerson(p person, q string) bool {
	return q == "" || strings.Contains(strings.ToLower(p.Nickname), q) || strings.Contains(strings.ToLower(p.Email), q) || (p.Username != nil && strings.Contains(strings.ToLower(*p.Username), q))
}

func (d *directory) listMembers(ctx context.Context, conn migration.Conn, id, q string, page paging, descendants, peopleTotal bool, dialect sqlDialect) (envelope, error) {
	if _, err := d.department(id, false); err != nil {
		return envelope{}, err
	}
	own := d.members([]string{id})
	all := d.members(d.descendants([]string{id}, false))
	selected := own
	if descendants {
		selected = all
	}
	found, err := findPeople(ctx, conn, slices.Collect(maps.Keys(all)), dialect)
	if err != nil {
		return envelope{}, err
	}
	people := []person{}
	ownCount, subtreeCount := 0, 0
	for user, p := range found {
		if !matchingPerson(p, q) {
			continue
		}
		subtreeCount++
		if _, ok := own[user]; ok {
			ownCount++
		}
		if _, ok := selected[user]; ok {
			people = append(people, p)
		}
	}
	slices.SortFunc(people, func(a, b person) int {
		if order := compareNames(a.Nickname, b.Nickname); order != 0 {
			return order
		}
		return strings.Compare(a.ID, b.ID)
	})
	result := []memberView{}
	for _, p := range pageSlice(people, page) {
		result = append(result, d.view(p, selected[p.ID]))
	}
	meta := page.meta(len(people))
	meta["counts"] = object{"own": ownCount, "withDescendants": subtreeCount}
	if peopleTotal {
		count, err := personCount(ctx, conn, "")
		if err != nil {
			return envelope{}, err
		}
		meta["peopleTotal"] = count
	}
	return envelope{Data: result, Meta: meta}, nil
}

func (d *directory) allMembers(ctx context.Context, conn migration.Conn, q string, p paging, unassigned bool, dialect sqlDialect) (envelope, error) {
	filter, args := personFilter(q)
	all, err := personCount(ctx, conn, filter, args...)
	if err != nil {
		return envelope{}, err
	}
	none, err := personCount(ctx, conn, filter+" AND NOT "+assignedPerson, args...)
	if err != nil {
		return envelope{}, err
	}
	count := all
	if unassigned {
		filter += " AND NOT " + assignedPerson
		count = none
	}
	pageSQL, args := peoplePage(dialect, args, p)
	found, err := personList(ctx, conn, filter+pageSQL, args...)
	if err != nil {
		return envelope{}, err
	}
	items := []memberView{}
	for _, person := range found {
		item := d.view(person, memberFlags{})
		for _, dep := range item.Departments {
			item.Main = item.Main || dep.Main
			item.Head = item.Head || dep.Head
		}
		items = append(items, item)
	}
	meta := p.meta(count)
	meta["counts"] = object{"all": all, "unassigned": none}
	return envelope{Data: items, Meta: meta}, nil
}

func peoplePage(dialect sqlDialect, args []any, p paging) (string, []any) {
	const order = ` ORDER BY u."name",u."id"`
	offset := (p.page - 1) * p.size
	if dialect == oracleDialect {
		return order + ` OFFSET ? ROWS FETCH NEXT ? ROWS ONLY`, append(args, offset, p.size)
	}
	return order + ` LIMIT ? OFFSET ?`, append(args, p.size, offset)
}

func (d *directory) search(ctx context.Context, conn migration.Conn, q string, dialect sqlDialect) (envelope, error) {
	departments := []object{}
	for _, dep := range d.sortedDepartments() {
		if dep.Status == "active" && strings.Contains(strings.ToLower(dep.Name), q) {
			departments = append(departments, object{"id": dep.ID, "name": dep.Name, "path": d.path(dep.ID)})
			if len(departments) == 20 {
				break
			}
		}
	}
	filter, args := personFilter(q)
	pageSQL, args := peoplePage(dialect, args, paging{page: 1, size: 20})
	people, err := personList(ctx, conn, filter+pageSQL, args...)
	if err != nil {
		return envelope{}, err
	}
	users := make([]any, 0, len(people))
	for _, p := range people {
		users = append(users, struct {
			person
			Departments []UserDepartment `json:"departments"`
		}{p, d.memberships(p.ID)})
	}
	return envelope{Data: object{"departments": departments, "users": users}}, nil
}
