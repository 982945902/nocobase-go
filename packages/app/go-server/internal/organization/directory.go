package organization

import (
	"context"
	"database/sql"
	"maps"
	"slices"

	"nocobase.local/server/internal/migration"
)

type OrganizationPerson struct {
	UserID   string
	Disabled bool
}
type ManagerLevel struct {
	DepartmentID string
	People       []OrganizationPerson
}
type Membership struct {
	DepartmentID   string
	IsMain, IsHead bool
	AncestorIDs    []string
}
type DepartmentInfo struct {
	ID, Name, Status           string
	AncestorIDs, DescendantIDs []string
}

// ManagementLine can override the next reporting position. The supplied default
// computes the next head position from the current directory snapshot.
type ManagementLine func(positionID string, nextDefault func(string) string) string

// DirectoryQueries is a transaction-bound organization snapshot for other server services.
// The consuming service authorizes access before sending any results to a client.
type DirectoryQueries struct {
	directory     *directory
	revision      string
	tx            migration.Conn
	dialect       sqlDialect
	reportingLine ManagementLine
}

// WithDirectory runs queries against a single live snapshot. A caller already in
// a transaction can instead call LoadDirectoryQueries with that transaction.
func WithDirectory(ctx context.Context, db *sql.DB, line ManagementLine, visit func(*DirectoryQueries) error) error {
	dialect := databaseDialect(db)
	return readDirectory(ctx, db, func(tx *sql.Tx, d *directory) error {
		query, err := newDirectoryQueries(ctx, tx, d, dialect, line)
		if err != nil {
			return err
		}
		return visit(query)
	})
}

func LoadDirectoryQueries(ctx context.Context, tx *sql.Tx, postgres bool, line ManagementLine) (*DirectoryQueries, error) {
	d, err := loadDirectory(ctx, tx)
	if err != nil {
		return nil, err
	}
	dialect := postgresDialect
	if !postgres {
		dialect, err = connectionDialect(ctx, tx)
		if err != nil {
			return nil, err
		}
	}
	return newDirectoryQueries(ctx, tx, d, dialect, line)
}

func newDirectoryQueries(ctx context.Context, tx *sql.Tx, d *directory, dialect sqlDialect, line ManagementLine) (*DirectoryQueries, error) {
	query := &DirectoryQueries{directory: d, tx: tx, dialect: dialect, reportingLine: line}
	if err := tx.QueryRowContext(ctx, `SELECT "revision" FROM "organization_revision" WHERE "id"=1`).Scan(&query.revision); err != nil {
		return nil, err
	}
	return query, nil
}

func (q *DirectoryQueries) Revision() string { return q.revision }

func (d *directory) activeAncestors(id string) []string {
	out := []string{}
	seen := map[string]bool{id: true}
	for id = parentKey(d.departments[id].ParentID); id != "" && !seen[id]; id = parentKey(d.departments[id].ParentID) {
		if d.departments[id].Status != "active" {
			break
		}
		out = append(out, id)
		seen[id] = true
	}
	slices.Reverse(out)
	return out
}

func (q *DirectoryQueries) MembershipsOf(users []string) map[string][]Membership {
	result := make(map[string][]Membership, len(users))
	for _, user := range unique(users) {
		memberships := q.directory.memberships(user)
		items := make([]Membership, 0, len(memberships))
		for _, item := range memberships {
			items = append(items, Membership{item.ID, item.Main, item.Head, q.directory.activeAncestors(item.ID)})
		}
		result[user] = items
	}
	return result
}

func (q *DirectoryQueries) MembersOf(departments []string, includeDescendants bool) map[string][]string {
	result := make(map[string][]string, len(departments))
	d := q.directory
	for _, id := range unique(departments) {
		members := []string{}
		if d.departments[id].Status == "active" {
			ids := []string{id}
			if includeDescendants {
				ids = d.descendants(ids, false)
			}
			members = append(members, slices.Sorted(maps.Keys(d.members(ids)))...)
		}
		result[id] = members
	}
	return result
}

func (q *DirectoryQueries) DepartmentsByID(departments []string) map[string]*DepartmentInfo {
	result := make(map[string]*DepartmentInfo, len(departments))
	d := q.directory
	for _, id := range unique(departments) {
		result[id] = nil
		if dep, ok := d.departments[id]; ok {
			ids := d.descendants([]string{id}, false)[1:]
			ids = slices.DeleteFunc(ids, func(child string) bool { return d.departments[child].Status != "active" })
			result[id] = &DepartmentInfo{dep.ID, dep.Name, dep.Status, d.activeAncestors(id), ids}
		}
	}
	return result
}

func (q *DirectoryQueries) people(ctx context.Context, ids []string) (map[string]OrganizationPerson, error) {
	result := make(map[string]OrganizationPerson, len(ids))
	if len(ids) == 0 {
		return result, nil
	}
	err := walkRows(ctx, q.tx, `SELECT u."id",CASE WHEN u."disabled_at" IS NOT NULL THEN 1 ELSE 0 END`+livePeople+` AND u."id" IN (`+textList(q.dialect)+`)`, func(rows *sql.Rows) error {
		var person OrganizationPerson
		if err := rows.Scan(&person.UserID, &person.Disabled); err != nil {
			return err
		}
		result[person.UserID] = person
		return nil
	}, bindTextList(q.dialect, ids))
	return result, err
}

func (q *DirectoryQueries) HeadsOf(ctx context.Context, departments []string) (map[string]*OrganizationPerson, error) {
	heads := make(map[string]string, len(departments))
	var userIDs []string
	for _, id := range unique(departments) {
		head := ""
		if q.directory.departments[id].Status == "active" {
			head = q.directory.head(id)
			if head != "" {
				userIDs = append(userIDs, head)
			}
		}
		heads[id] = head
	}
	people, err := q.people(ctx, userIDs)
	if err != nil {
		return nil, err
	}
	result := make(map[string]*OrganizationPerson, len(heads))
	for id, head := range heads {
		result[id] = nil
		if person, ok := people[head]; ok {
			result[id] = &person
		}
	}
	return result, nil
}

func (d *directory) activePosition(id string) position {
	pos := d.positions[id]
	if pos.status != "active" || d.departments[pos.department].Status != "active" {
		return position{}
	}
	return pos
}

func (d *directory) startingPosition(user, department string) position {
	var chosen position
	for _, row := range d.byUser[user] {
		if department == "" {
			if row.primary {
				return d.activePosition(row.position)
			}
			continue
		}
		pos := d.activePosition(row.position)
		if pos.department != department {
			continue
		}
		if pos.head {
			return pos
		}
		if chosen.id == "" {
			chosen = pos
		}
	}
	return chosen
}

type candidateLevel struct {
	department string
	users      []string
}

func (q *DirectoryQueries) ManagementChainsOf(ctx context.Context, users []string, department string) (map[string][]ManagerLevel, error) {
	d := q.directory
	heads := make(map[string]string, len(d.departments))
	for id, positions := range d.byDepartment {
		if d.departments[id].Status != "active" {
			continue
		}
		for _, pos := range positions {
			if pos.status == "active" && pos.head {
				heads[id] = pos.id
				break
			}
		}
	}
	nextDefault := func(position string) string {
		source := d.activePosition(position)
		seen := map[string]bool{}
		for id := source.department; id != "" && !seen[id]; id = parentKey(d.departments[id].ParentID) {
			seen[id] = true
			if head := heads[id]; head != "" && head != position {
				return head
			}
		}
		return ""
	}
	next := nextDefault
	if q.reportingLine != nil {
		next = func(position string) string { return q.reportingLine(position, nextDefault) }
	}
	candidates := make(map[string][]candidateLevel, len(users))
	required := map[string]bool{}
	for _, user := range unique(users) {
		var levels []candidateLevel
		start := d.startingPosition(user, department)
		if start.id != "" {
			seenPositions := map[string]bool{start.id: true}
			seenUsers := map[string]bool{user: true}
			for id := next(start.id); id != "" && !seenPositions[id]; id = next(id) {
				pos := d.activePosition(id)
				if pos.id == "" {
					break
				}
				seenPositions[id] = true
				level := candidateLevel{department: pos.department}
				for _, row := range d.byPosition[id] {
					if !seenUsers[row.user] {
						seenUsers[row.user] = true
						required[row.user] = true
						level.users = append(level.users, row.user)
					}
				}
				if len(level.users) > 0 {
					levels = append(levels, level)
					required[user] = true
				}
			}
		}
		candidates[user] = levels
	}
	people, err := q.people(ctx, slices.Collect(maps.Keys(required)))
	if err != nil {
		return nil, err
	}
	result := make(map[string][]ManagerLevel, len(candidates))
	for user, levels := range candidates {
		chain := []ManagerLevel{}
		if _, exists := people[user]; exists {
			for _, level := range levels {
				row := ManagerLevel{DepartmentID: level.department}
				for _, id := range level.users {
					if person, ok := people[id]; ok {
						row.People = append(row.People, person)
					}
				}
				if len(row.People) > 0 {
					chain = append(chain, row)
				}
			}
		}
		result[user] = chain
	}
	return result, nil
}

func (q *DirectoryQueries) ManagersOf(ctx context.Context, users []string, department string) (map[string][]OrganizationPerson, error) {
	chains, err := q.ManagementChainsOf(ctx, users, department)
	if err != nil {
		return nil, err
	}
	result := make(map[string][]OrganizationPerson, len(chains))
	for id, chain := range chains {
		result[id] = []OrganizationPerson{}
		if len(chain) > 0 {
			result[id] = chain[0].People
		}
	}
	return result, nil
}
