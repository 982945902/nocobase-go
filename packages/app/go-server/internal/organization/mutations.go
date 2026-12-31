package organization

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
)

type change struct {
	ctx context.Context
	tx  *sql.Tx
	*directory
	now     time.Time
	dialect sqlDialect
	dirty   bool
	before  map[string]membershipState
}

type membershipState struct {
	primary  string
	subjects []string
}

func (c *change) remember(user string) {
	if _, seen := c.before[user]; !seen {
		c.before[user] = membershipState{c.primary(user), c.subjects(user)}
	}
}

func (s *Service) mutate(ctx context.Context, dryRun bool, run func(*change) (any, error)) (any, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	dialect := databaseDialect(s.db)
	if err = lockOrganization(ctx, tx, dialect); err != nil {
		return nil, err
	}
	d, err := loadDirectory(ctx, tx)
	if err != nil {
		return nil, err
	}
	problems := d.problems()
	change := &change{ctx: ctx, tx: tx, directory: d, now: time.Now(), dialect: dialect, before: map[string]membershipState{}}
	data, err := run(change)
	if err != nil || !change.dirty {
		return data, err
	}
	if err := validateChange(problems, d.problems()); err != nil {
		return nil, err
	}
	if dryRun {
		return data, nil
	}
	subjects, err := change.refresh()
	if err != nil {
		return nil, err
	}
	if err = bumpRevision(ctx, tx); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	s.authz.NotifyPermissionsChanged(ctx, subjects...)
	return data, nil
}

func (c *change) refresh() ([]authorization.Subject, error) {
	var subjects []authorization.Subject
	changes := make(map[string][]string)
	for user, old := range c.before {
		primary := c.primary(user)
		if primary != old.primary {
			changes[primary] = append(changes[primary], user)
		}
		if primary != old.primary || !slices.Equal(old.subjects, c.subjects(user)) {
			subjects = append(subjects, authorization.Subject{Type: authorization.UserPrincipal, ID: user})
		}
	}
	if err := projectPrimary(c.ctx, c.tx, c.dialect, changes); err != nil {
		return nil, err
	}
	if len(subjects) > 100 {
		subjects = []authorization.Subject{{Type: DepartmentSubject, ID: "*"}}
	}
	return subjects, nil
}

func projectPrimary(ctx context.Context, tx *sql.Tx, dialect sqlDialect, changes map[string][]string) error {
	if len(changes) == 0 {
		return nil
	}
	// The optional Users plugin owns this projected directory field.
	var installed bool
	document := `CAST("document" AS text)`
	if dialect == mysqlDialect {
		document = `"document"`
	}
	probe := `SELECT EXISTS (SELECT 1 FROM "__nocobase_collection_metadata" WHERE "name"='user' AND ` + document + ` LIKE '%"departmentId"%')`
	if dialect == oracleDialect {
		probe = `SELECT COUNT(*) FROM "__nocobase_collection_metadata" WHERE "name"='user' AND JSON_EXISTS("document", '$.fields.departmentId')`
	}
	if err := tx.QueryRowContext(ctx, probe).Scan(&installed); err != nil || !installed {
		return err
	}
	query := `UPDATE "user" SET "department_id"=? WHERE "kind"='person' AND "deleted_at" IS NULL AND "id" IN (` + textList(dialect) + `)`
	for id, users := range changes {
		var value any
		if id != "" {
			value = id
		}
		if _, err := tx.ExecContext(ctx, query, value, bindTextList(dialect, users)); err != nil {
			return err
		}
	}
	return nil
}

func (c *change) exec(query string, args ...any) error {
	if _, err := c.tx.ExecContext(c.ctx, query, args...); err != nil {
		return err
	}
	c.dirty = true
	return nil
}

func (c *change) currentTimestamp() any { return c.dialect.timestamp(c.now) }

func (dialect sqlDialect) timestamp(now time.Time) any {
	stamp := now.UTC().Truncate(time.Millisecond)
	if dialect == sqliteDialect {
		return stamp.Format(timestampFormat)
	}
	return stamp
}

func (dialect sqlDialect) date(now time.Time) any {
	if dialect == oracleDialect {
		year, month, day := now.Date()
		return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	}
	return now.Format(time.DateOnly)
}

func (c *change) normalizedName(name, parent, except string) (string, error) {
	name = strings.TrimSpace(name)
	for _, id := range c.children[parent] {
		if dep := c.departments[id]; id != except && dep.Status == "active" && dep.Name == name {
			return "", failure(apierror.AlreadyExists, "DEPARTMENT_NAME_TAKEN", "A department already has this name under the same parent.")
		}
	}
	return name, nil
}

func (c *change) nextSort(parent string) int {
	highest := -1
	for _, id := range c.children[parent] {
		highest = max(highest, c.departments[id].Sort)
	}
	return highest + 1
}

func (c *change) createDepartment(name string, parent *string, labels positionLabels) (Department, error) {
	key := parentKey(parent)
	if parent == nil {
		for _, id := range c.children[""] {
			if c.departments[id].Status == "active" {
				return Department{}, failure(apierror.AlreadyExists, "ROOT_DEPARTMENT_EXISTS", "The root department already exists.")
			}
		}
	} else if c.departments[key].Status != "active" {
		return Department{}, failure(apierror.InvalidArgument, "INVALID_PARENT", "Select an active parent department.")
	}
	name, err := c.normalizedName(name, key, "")
	if err != nil {
		return Department{}, err
	}
	dep := Department{ID: uuid.NewString(), Name: name, ParentID: parent, Sort: c.nextSort(key), Status: "active"}
	stamp := c.currentTimestamp()
	if err = c.exec(`INSERT INTO "organization_departments"("id","name","parent_id","sort","status","created_at","updated_at") VALUES (?,?,?,?,?,?,?)`, dep.ID, dep.Name, parent, dep.Sort, dep.Status, stamp, stamp); err != nil {
		return Department{}, err
	}
	for i, label := range []string{labels.head, labels.member} {
		pos := position{id: uuid.NewString(), department: dep.ID, name: label, status: "active", head: i == 0, standard: true}
		if err = c.exec(`INSERT INTO "organization_positions"("id","department_id","name","is_head","is_default","sort","status","created_at","updated_at") VALUES (?,?,?,?,?,?,'active',?,?)`, pos.id, dep.ID, label, pos.head, pos.standard, i, stamp, stamp); err != nil {
			return Department{}, err
		}
		c.positions[pos.id] = pos
		c.byDepartment[dep.ID] = append(c.byDepartment[dep.ID], pos)
	}
	c.departments[dep.ID] = dep
	c.children[key] = append(c.children[key], dep.ID)
	return dep, nil
}

func (c *change) rename(id, name string) (Department, error) {
	dep, err := c.department(id, true)
	if err != nil {
		return dep, err
	}
	name, err = c.normalizedName(name, parentKey(dep.ParentID), id)
	if err != nil || dep.Name == name {
		return dep, err
	}
	if err = c.exec(`UPDATE "organization_departments" SET "name"=?,"updated_at"=? WHERE "id"=?`, name, c.currentTimestamp(), id); err != nil {
		return dep, err
	}
	dep.Name = name
	c.departments[id] = dep
	return dep, nil
}

func (c *change) move(id, parent string) (Department, error) {
	dep, err := c.department(id, true)
	if err != nil {
		return dep, err
	}
	if dep.ParentID == nil {
		return dep, failure(apierror.InvalidArgument, "ROOT_DEPARTMENT_LOCKED", "The root department cannot be moved.")
	}
	invalid := c.departments[parent].Status != "active"
	c.ancestors(parent, func(row Department) { invalid = invalid || row.ID == id })
	if invalid {
		return dep, failure(apierror.InvalidArgument, "INVALID_PARENT", "Select an active parent outside this department and its descendants.")
	}
	old := *dep.ParentID
	if old == parent {
		return dep, nil
	}
	if _, err = c.normalizedName(dep.Name, parent, id); err != nil {
		return dep, err
	}
	for user := range c.members(c.descendants([]string{id}, true)) {
		c.remember(user)
	}
	dep.ParentID = &parent
	dep.Sort = c.nextSort(parent)
	if err = c.exec(`UPDATE "organization_departments" SET "parent_id"=?,"sort"=?,"updated_at"=? WHERE "id"=?`, parent, dep.Sort, c.currentTimestamp(), id); err != nil {
		return dep, err
	}
	c.departments[id] = dep
	c.children[old] = slices.DeleteFunc(c.children[old], func(child string) bool { return child == id })
	c.children[parent] = append(c.children[parent], id)
	return dep, nil
}

func (c *change) deleteDepartment(id string) error {
	dep, err := c.department(id, false)
	if err != nil {
		return err
	}
	if dep.ParentID == nil {
		return failure(apierror.InvalidArgument, "ROOT_DEPARTMENT_LOCKED", "The root department cannot be deleted.")
	}
	if len(c.children[id]) > 0 {
		return notEmpty()
	}
	for _, pos := range c.byDepartment[id] {
		if len(c.byPosition[pos.id]) > 0 {
			return notEmpty()
		}
	}
	for _, query := range []string{
		`DELETE FROM "organization_assignments" WHERE "position_id" IN (SELECT "id" FROM "organization_positions" WHERE "department_id"=?)`,
		`DELETE FROM "organization_positions" WHERE "department_id"=?`,
		`DELETE FROM "organization_departments" WHERE "id"=?`,
	} {
		if err = c.exec(query, id); err != nil {
			return err
		}
	}
	for _, pos := range c.byDepartment[id] {
		delete(c.positions, pos.id)
	}
	delete(c.byDepartment, id)
	delete(c.departments, id)
	parent := parentKey(dep.ParentID)
	c.children[parent] = slices.DeleteFunc(c.children[parent], func(child string) bool { return child == id })
	return nil
}

func notEmpty() error {
	return failure(apierror.InvalidArgument, "DEPARTMENT_NOT_EMPTY", "Remove the members and child departments first.")
}

func (c *change) requirePosition(department string, head bool) (position, error) {
	for _, pos := range c.byDepartment[department] {
		if pos.status == "active" && pos.head == head && (head || pos.standard) {
			return pos, nil
		}
	}
	if head {
		return position{}, failure(apierror.InvalidArgument, "HEAD_POSITION_MISSING", "The department has no head position.")
	}
	return position{}, failure(apierror.InvalidArgument, "MEMBER_POSITION_MISSING", "The department has no member position.")
}

func (c *change) assign(user string, pos position, primary bool) error {
	c.remember(user)
	new := &assignment{id: uuid.NewString(), user: user, position: pos.id, primary: primary, start: c.now.Format(time.DateOnly), created: c.now.UTC().Format(timestampFormat)}
	stamp := c.currentTimestamp()
	if err := c.exec(`INSERT INTO "organization_assignments"("id","user_id","position_id","is_primary","start_date","status","created_at","updated_at") VALUES (?,?,?,?,?,'active',?,?)`, new.id, user, pos.id, primary, c.dialect.date(c.now), stamp, stamp); err != nil {
		return err
	}
	c.track(new)
	return nil
}

func (c *change) end(row *assignment) error {
	c.remember(row.user)
	if err := c.exec(`UPDATE "organization_assignments" SET "status"='ended',"end_date"=?,"updated_at"=? WHERE "id"=?`, c.dialect.date(c.now), c.currentTimestamp(), row.id); err != nil {
		return err
	}
	c.byUser[row.user] = slices.DeleteFunc(c.byUser[row.user], func(item *assignment) bool { return item == row })
	c.byPosition[row.position] = slices.DeleteFunc(c.byPosition[row.position], func(item *assignment) bool { return item == row })
	return nil
}

func (c *change) primaryFlag(row *assignment, primary bool) error {
	if row.primary == primary {
		return nil
	}
	c.remember(row.user)
	if err := c.exec(`UPDATE "organization_assignments" SET "is_primary"=?,"updated_at"=? WHERE "id"=?`, primary, c.currentTimestamp(), row.id); err != nil {
		return err
	}
	row.primary = primary
	return nil
}

func (c *change) add(department, user string) (bool, error) {
	if len(c.assignmentsIn(department, user)) > 0 {
		return false, nil
	}
	pos, err := c.requirePosition(department, false)
	if err != nil {
		return false, err
	}
	return true, c.assign(user, pos, len(c.byUser[user]) == 0)
}

func (c *change) remove(department, user string) error {
	hadPrimary := false
	for _, row := range c.assignmentsIn(department, user) {
		hadPrimary = hadPrimary || row.primary
		if err := c.end(row); err != nil {
			return err
		}
	}
	if !hadPrimary {
		return nil
	}
	remaining := c.byUser[user]
	slices.SortFunc(remaining, func(a, b *assignment) int {
		if order := strings.Compare(a.start, b.start); order != 0 {
			return order
		}
		if order := strings.Compare(a.created, b.created); order != 0 {
			return order
		}
		return strings.Compare(a.id, b.id)
	})
	for i, row := range remaining {
		if err := c.primaryFlag(row, i == 0); err != nil {
			return err
		}
	}
	return nil
}

func (c *change) relocate(user string, source *assignment, target position) error {
	primary := source != nil && source.primary
	if source != nil {
		if err := c.end(source); err != nil {
			return err
		}
	}
	for _, row := range c.byPosition[target.id] {
		if row.user == user {
			return c.primaryFlag(row, row.primary || primary)
		}
	}
	return c.assign(user, target, primary)
}

func (c *change) setHead(department, user string, head bool) error {
	current := c.assignmentsIn(department, user)
	if len(current) == 0 {
		return notMember()
	}
	headPos, err := c.requirePosition(department, true)
	if err != nil {
		return err
	}
	heads := c.byPosition[headPos.id]
	for _, row := range heads {
		if row.user != user {
			continue
		}
		if head {
			return nil
		}
		member, err := c.requirePosition(department, false)
		if err != nil {
			return err
		}
		return c.relocate(user, row, member)
	}
	if !head {
		return nil
	}
	for _, row := range slices.Clone(heads) {
		member, err := c.requirePosition(department, false)
		if err != nil {
			return err
		}
		if err = c.relocate(row.user, row, member); err != nil {
			return err
		}
	}
	for _, row := range current {
		if pos := c.positions[row.position]; pos.standard && !pos.head && pos.status == "active" {
			return c.relocate(user, row, headPos)
		}
	}
	return c.relocate(user, nil, headPos)
}

func (c *change) setMain(department, user string) error {
	var chosen *assignment
	for _, row := range c.assignmentsIn(department, user) {
		if row.primary {
			return nil
		}
		if chosen == nil || (!c.positions[chosen.position].head && c.positions[row.position].head) {
			chosen = row
		}
	}
	if chosen == nil {
		return notMember()
	}
	for _, row := range c.byUser[user] {
		if err := c.primaryFlag(row, row == chosen); err != nil {
			return err
		}
	}
	return nil
}

func notMember() error {
	return failure(apierror.InvalidArgument, "NOT_A_MEMBER", "The user does not belong to this department.")
}

// EndUserAssignments is the pre-removal hook. The caller owns the transaction and
// must publish permission changes only after its commit.
func EndUserAssignments(ctx context.Context, tx *sql.Tx, userID string) error {
	dialect, err := connectionDialect(ctx, tx)
	if err != nil {
		return err
	}
	if err := lockOrganization(ctx, tx, dialect); err != nil {
		return err
	}
	now := time.Now()
	result, err := tx.ExecContext(ctx, `UPDATE "organization_assignments" SET "status"='ended',"end_date"=?,"updated_at"=? WHERE "user_id"=? AND "status"='active'`, dialect.date(now), dialect.timestamp(now), userID)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil || count == 0 {
		return err
	}
	if err = projectPrimary(ctx, tx, dialect, map[string][]string{"": {userID}}); err != nil {
		return err
	}
	return bumpRevision(ctx, tx)
}

func requirePerson(people map[string]person, id string) (person, error) {
	p, ok := people[id]
	if !ok {
		return p, failure(apierror.NotFoundStatus, "USER_NOT_FOUND", "A user was not found.")
	}
	return p, nil
}

func requirePeople(people map[string]person, ids []string) error {
	for _, id := range ids {
		if _, err := requirePerson(people, id); err != nil {
			return err
		}
	}
	return nil
}

func unique(ids []string) []string {
	result := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			result = append(result, id)
		}
	}
	return result
}
