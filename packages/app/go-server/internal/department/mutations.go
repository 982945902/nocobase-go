package department

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/sijms/go-ora/v2/network"
)

type mutationTarget struct {
	users      []string
	department string
	all        bool
}

type mutation struct {
	tree          hierarchy
	titles        map[string]jobTitle
	assignments   map[string][]assignment
	transferred   map[string]bool
	structure     map[string]bool
	rows          []assignment
	stamp         string
	databaseStamp any
}

// mutate serializes directory writes before reading the state used for validation.
func (s service) mutate(r request, target mutationTarget, change func(dbConnection, *mutation) (any, error)) (any, error) {
	ctx := r.Context()
	lockCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if s.postgres || s.oracle {
		tx, err := s.writer.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		lock := `SELECT pg_advisory_xact_lock(hashtext('nocobase.department:directory'))`
		if s.oracle {
			lock = `LOCK TABLE "departments" IN EXCLUSIVE MODE WAIT 10`
		}
		if _, err := tx.ExecContext(lockCtx, lock); err != nil {
			if ctx.Err() == nil && (lockCtx.Err() != nil || oracleDirectoryLockTimeout(err)) {
				return nil, failure("LOCK_TIMEOUT", nil)
			}
			return nil, err
		}
		result, err := s.runMutation(ctx, dialectConnection(s.writer, tx), r.actor, target, change)
		if err != nil {
			return nil, err
		}
		return result, tx.Commit()
	}
	if s.mysql {
		return s.mutateMySQL(ctx, lockCtx, r.actor, target, change)
	}
	db, err := s.writer.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	for {
		_, err = db.ExecContext(lockCtx, `BEGIN IMMEDIATE`)
		if err == nil {
			break
		}
		var sqliteError interface{ Code() int }
		if !errors.As(err, &sqliteError) || sqliteError.Code()&255 != 5 {
			if ctx.Err() == nil && lockCtx.Err() != nil {
				return nil, failure("LOCK_TIMEOUT", nil)
			}
			return nil, err
		}
		select {
		case <-lockCtx.Done():
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, failure("LOCK_TIMEOUT", nil)
		case <-time.After(25 * time.Millisecond):
		}
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = db.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`)
		}
	}()
	result, err := s.runMutation(ctx, db, r.actor, target, change)
	if err != nil {
		return nil, err
	}
	if _, err := db.ExecContext(ctx, `COMMIT`); err != nil {
		return nil, err
	}
	committed = true
	return result, nil
}

func oracleDirectoryLockTimeout(err error) bool {
	var oracle *network.OracleError
	return errors.As(err, &oracle) && (oracle.ErrCode == 54 || oracle.ErrCode == 30006)
}

func (s service) mutateMySQL(ctx, lockCtx context.Context, actor string, target mutationTarget, change func(dbConnection, *mutation) (any, error)) (any, error) {
	conn, err := s.writer.Conn(lockCtx)
	if err != nil {
		if ctx.Err() == nil && lockCtx.Err() != nil {
			return nil, failure("LOCK_TIMEOUT", nil)
		}
		return nil, err
	}
	defer conn.Close()
	// MySQL advisory locks are session-scoped. Keep the connection until the
	// transaction is finished and release the database-specific lock before pooling it.
	const lockName = `SHA2(CONCAT(LOWER(DATABASE()), ':nocobase.department'), 256)`
	var locked sql.NullInt64
	err = conn.QueryRowContext(lockCtx, `SELECT GET_LOCK(`+lockName+`, 10)`).Scan(&locked)
	if err != nil {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		if ctx.Err() == nil && lockCtx.Err() != nil {
			return nil, failure("LOCK_TIMEOUT", nil)
		}
		return nil, err
	}
	if !locked.Valid || locked.Int64 != 1 {
		return nil, failure("LOCK_TIMEOUT", nil)
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		var released sql.NullInt64
		if err := conn.QueryRowContext(releaseCtx, `SELECT RELEASE_LOCK(`+lockName+`)`).Scan(&released); err != nil || !released.Valid || released.Int64 != 1 {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	result, err := s.runMutation(ctx, dialectConnection(s.writer, tx), actor, target, change)
	if err != nil {
		return nil, err
	}
	return result, tx.Commit()
}

func (s service) runMutation(ctx context.Context, db dbConnection, actor string, target mutationTarget, change func(dbConnection, *mutation) (any, error)) (any, error) {
	old, err := readMutation(ctx, db, target)
	if err != nil {
		return nil, err
	}
	if err := old.validateHierarchy(); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	stamp := timestamp(now)
	if s.mysql {
		stamp = now.Format("2006-01-02 15:04:05.000")
	}
	var databaseStamp any = stamp
	if s.oracle {
		databaseStamp = now.Truncate(time.Millisecond)
	}
	plan := &mutation{
		tree:   hierarchy{order: slices.Clone(old.tree.order), nodes: maps.Clone(old.tree.nodes)},
		titles: maps.Clone(old.titles), assignments: make(map[string][]assignment, len(old.assignments)),
		rows: old.rows, transferred: make(map[string]bool), structure: make(map[string]bool), stamp: stamp, databaseStamp: databaseStamp,
	}
	for id, rows := range old.assignments {
		plan.assignments[id] = slices.Clone(rows)
	}
	result, err := change(db, plan)
	if err != nil {
		return nil, err
	}
	if err := plan.normalize(); err != nil {
		return nil, err
	}
	if err := plan.validateAssignments(old.assignments); err != nil {
		return nil, err
	}
	if err := validateReporting(ctx, db, old, plan); err != nil {
		return nil, err
	}
	if err := plan.save(ctx, db, old, actor); err != nil {
		return nil, err
	}
	return result, nil
}

func readMutation(ctx context.Context, db dbConnection, target mutationTarget) (*mutation, error) {
	h, err := loadHierarchy(ctx, db)
	if err != nil {
		return nil, err
	}
	titles, err := readTitles(ctx, db)
	if err != nil {
		return nil, err
	}
	where := ""
	var args []any
	if !target.all {
		where = ` AND "user_id" IN (SELECT value FROM json_each(?) UNION SELECT "user_id" FROM "department_assignments" WHERE "ended_at" IS NULL AND ("is_leader" IS TRUE OR "department_id" = ?))`
		args = []any{encodeIDs(target.users), target.department}
	}
	rows, err := readAssignments(ctx, db, where, args...)
	if err != nil {
		return nil, err
	}
	return &mutation{tree: h, titles: titles, rows: rows, assignments: assignmentsByUser(rows)}, nil
}

func (m *mutation) nextSort(parent *string) int {
	n := 0
	for _, row := range m.tree.nodes {
		if row.Deleted == nil && sameID(parent, row.Parent) {
			n = max(n, row.Sort)
		}
	}
	return n + 1
}

func (m *mutation) validateHierarchy() error {
	for _, id := range m.tree.order {
		if !m.tree.active(id) {
			continue
		}
		if _, err := m.tree.ancestors(id); err != nil {
			return err
		}
	}
	return nil
}

func (m *mutation) normalize() error {
	type sibling struct{ parent, name string }
	siblings := make(map[sibling]bool)
	for _, id := range m.tree.order {
		n := m.tree.nodes[id]
		if n.Deleted != nil {
			continue
		}
		name := strings.TrimSpace(n.Name)
		if name == "" || textLength(name) > 100 || strings.Contains(name, "/") {
			return failure("DEPARTMENT_NAME_INVALID", nil)
		}
		key := sibling{parent: value(n.Parent), name: name}
		if siblings[key] {
			return failure("DEPARTMENT_NAME_TAKEN", object{"name": name})
		}
		siblings[key] = true
		if name != n.Name {
			n.Name = name
			m.tree.nodes[id] = n
		}
	}
	if err := m.validateHierarchy(); err != nil {
		return err
	}
	names := make(map[string]bool, len(m.titles))
	for id, title := range m.titles {
		name := strings.TrimSpace(title.Name)
		if name == "" || textLength(name) > 50 {
			return failure("INVALID_INPUT", nil)
		}
		if names[name] {
			return failure("JOB_TITLE_NAME_TAKEN", object{"name": name})
		}
		names[name] = true
		if name != title.Name {
			title.Name = name
			m.titles[id] = title
		}
	}
	return nil
}

func (m *mutation) setDepartment(n node) error {
	if n.Parent != nil && *n.Parent != n.ID && !m.tree.active(*n.Parent) {
		return failure("REFERENCED_RESOURCE_NOT_FOUND", nil)
	}
	old, exists := m.tree.nodes[n.ID]
	if !exists {
		m.tree.order = append(m.tree.order, n.ID)
	}
	if !exists || !sameID(old.Parent, n.Parent) {
		n.Sort = m.nextSort(n.Parent)
		m.structure[n.ID] = true
	}
	m.tree.nodes[n.ID] = n
	return nil
}

func (m *mutation) validateAssignments(previous map[string][]assignment) error {
	for user, rows := range m.assignments {
		departments := make(map[string]bool, len(rows))
		primary := 0
		for _, a := range rows {
			if !m.tree.active(a.DepartmentID) {
				return failure("REFERENCED_RESOURCE_NOT_FOUND", nil)
			}
			if departments[a.DepartmentID] {
				return failure("ASSIGNMENT_DUPLICATED", nil)
			}
			departments[a.DepartmentID] = true
			if a.Primary {
				primary++
			}
			if a.JobTitleID == nil {
				continue
			}
			title, exists := m.titles[*a.JobTitleID]
			if !exists {
				return failure("REFERENCED_RESOURCE_NOT_FOUND", nil)
			}
			if !title.Enabled && !m.transferred[user] && !slices.ContainsFunc(previous[user], func(old assignment) bool {
				return old.DepartmentID == a.DepartmentID && sameID(old.JobTitleID, a.JobTitleID)
			}) {
				return failure("JOB_TITLE_DISABLED", object{"name": title.Name})
			}
		}
		if len(rows) > 0 && primary != 1 {
			return failure("PRIMARY_DEPARTMENT_REQUIRED", nil)
		}
	}
	return nil
}

func (s service) createDepartment(r request) (any, error) {
	in, err := readBody[createDepartmentInput](r, false)
	if err != nil {
		return nil, err
	}
	if err := validName("name", &in.Name, 100); err != nil {
		return nil, err
	}
	if !in.Parent.present {
		return nil, invalidField("parentId", "Expected a department identifier or null.")
	}
	id := uuid.NewString()
	_, err = s.mutate(r, mutationTarget{}, func(_ dbConnection, m *mutation) (any, error) {
		return nil, m.setDepartment(node{ID: id, Name: in.Name, Parent: in.Parent.value})
	})
	if err != nil {
		return nil, err
	}
	return departmentDetail(r.Context(), s.db, id)
}

func (s service) updateDepartment(r request) (any, error) {
	in, err := readBody[updateDepartmentInput](r, true)
	if err != nil {
		return nil, err
	}
	if in.Name.present {
		if err := validName("name", &in.Name.value, 100); err != nil {
			return nil, err
		}
	}
	if len(in.Leaders.value) > 50 {
		return nil, invalidField("leaderIds", "Expected up to 50 user identifiers.")
	}
	for i, id := range in.Leaders.value {
		if !validID(id) {
			return nil, invalidField(fmt.Sprintf("leaderIds.%d", i), "Expected a user identifier.")
		}
	}
	id := r.PathValue("departmentId")
	_, err = s.mutate(r, mutationTarget{users: in.Leaders.value}, func(_ dbConnection, m *mutation) (any, error) {
		if !m.tree.active(id) {
			return nil, failure("NOT_FOUND", nil)
		}
		n := m.tree.nodes[id]
		if in.Name.present {
			n.Name = in.Name.value
		}
		if in.Parent.present {
			n.Parent = in.Parent.value
		}
		if err := m.setDepartment(n); err != nil {
			return nil, err
		}
		if in.Leaders.present {
			leaders := make(map[string]bool, len(in.Leaders.value))
			for _, user := range in.Leaders.value {
				leaders[user] = true
			}
			for user, rows := range m.assignments {
				for i := range rows {
					if rows[i].DepartmentID == id {
						rows[i].Leader = leaders[user]
						delete(leaders, user)
					}
				}
			}
			for user := range leaders {
				rows := m.assignments[user]
				m.assignments[user] = append(rows, assignment{UserID: user, DepartmentID: id, Primary: len(rows) == 0, Leader: true})
			}
		}
		return nil, nil
	})
	if err != nil {
		return nil, err
	}
	return departmentDetail(r.Context(), s.db, id)
}

func (s service) addMembers(r request) (any, error) {
	in, err := readBody[addInput](r, false)
	if err != nil {
		return nil, err
	}
	if len(in.Members) < 1 || len(in.Members) > 500 {
		return nil, invalidField("members", "Expected 1 to 500 members.")
	}
	users := make([]string, 0, len(in.Members))
	for i, m := range in.Members {
		key := fmt.Sprintf("members.%d.", i)
		if !validID(m.UserID) {
			return nil, invalidField(key+"userId", "Expected a user identifier.")
		}
		if !m.JobTitle.present {
			return nil, invalidField(key+"jobTitleId", "Expected a job title identifier or null.")
		}
		if !m.Leader.present {
			return nil, invalidField(key+"isLeader", "Expected a boolean.")
		}
		users = append(users, m.UserID)
	}
	id := r.PathValue("departmentId")
	return s.mutate(r, mutationTarget{users: users}, func(_ dbConnection, m *mutation) (any, error) {
		if !m.tree.active(id) {
			return nil, failure("NOT_FOUND", nil)
		}
		for _, member := range in.Members {
			rows := m.assignments[member.UserID]
			m.assignments[member.UserID] = append(rows, assignment{UserID: member.UserID, DepartmentID: id, JobTitleID: member.JobTitle.value, Primary: len(rows) == 0, Leader: member.Leader.value})
		}
		return data(object{"added": len(in.Members)}), nil
	})
}

func (s service) replaceAssignments(r request) (any, error) {
	in, err := readBody[replaceInput](r, false)
	if err != nil {
		return nil, err
	}
	if !in.Assignments.present || len(in.Assignments.value) > 100 {
		return nil, invalidField("assignments", "Expected up to 100 assignments.")
	}
	id := r.PathValue("userId")
	rows := make([]assignment, 0, len(in.Assignments.value))
	for i, a := range in.Assignments.value {
		key := fmt.Sprintf("assignments.%d.", i)
		if !validID(a.DepartmentID) {
			return nil, invalidField(key+"departmentId", "Expected a department identifier.")
		}
		if !a.JobTitle.present {
			return nil, invalidField(key+"jobTitleId", "Expected a job title identifier or null.")
		}
		if !a.Primary.present {
			return nil, invalidField(key+"isPrimary", "Expected a boolean.")
		}
		if !a.Leader.present {
			return nil, invalidField(key+"isLeader", "Expected a boolean.")
		}
		rows = append(rows, assignment{UserID: id, DepartmentID: a.DepartmentID, JobTitleID: a.JobTitle.value, Primary: a.Primary.value, Leader: a.Leader.value})
	}
	_, err = s.mutate(r, mutationTarget{users: []string{id}}, func(db dbConnection, m *mutation) (any, error) {
		people, err := readPeople(r.Context(), db, ` AND u."id" = ?`, id)
		if err != nil {
			return nil, err
		}
		if len(people) == 0 {
			return nil, failure("NOT_FOUND", nil)
		}
		if len(in.Extensions.value) != 0 {
			return nil, failure("INVALID_INPUT", nil)
		}
		m.assignments[id] = rows
		return nil, nil
	})
	if err != nil {
		return nil, err
	}
	return memberEditor(r.Context(), s.db, id)
}

func (s service) createJobTitle(r request) (any, error) {
	in, err := readBody[createTitleInput](r, false)
	if err != nil {
		return nil, err
	}
	if err := validName("name", &in.Name, 50); err != nil {
		return nil, err
	}
	title := jobTitle{ID: uuid.NewString(), Name: in.Name, Enabled: true}
	return s.mutate(r, mutationTarget{}, func(_ dbConnection, m *mutation) (any, error) {
		m.titles[title.ID] = title
		return data(title), nil
	})
}

func (s service) updateJobTitle(r request) (any, error) {
	in, err := readBody[updateTitleInput](r, true)
	if err != nil {
		return nil, err
	}
	if in.Name.present {
		if err := validName("name", &in.Name.value, 50); err != nil {
			return nil, err
		}
	}
	id := r.PathValue("jobTitleId")
	return s.mutate(r, mutationTarget{}, func(_ dbConnection, m *mutation) (any, error) {
		title, exists := m.titles[id]
		if !exists {
			return nil, failure("NOT_FOUND", nil)
		}
		if in.Name.present {
			title.Name = in.Name.value
		}
		if in.Enabled.present {
			title.Enabled = in.Enabled.value
		}
		m.titles[id] = title
		return data(title), nil
	})
}

func (s service) deleteJobTitle(r request) (any, error) {
	id := r.PathValue("jobTitleId")
	return s.mutate(r, mutationTarget{}, func(db dbConnection, m *mutation) (any, error) {
		if _, exists := m.titles[id]; !exists {
			return nil, failure("NOT_FOUND", nil)
		}
		var used bool
		if err := db.QueryRowContext(r.Context(), `SELECT CASE WHEN COUNT(*) > 0 THEN 1 ELSE 0 END FROM "department_assignments" WHERE "job_title_id" = ?`, id).Scan(&used); err != nil {
			return nil, err
		}
		if used {
			return nil, failure("JOB_TITLE_IN_USE", nil)
		}
		delete(m.titles, id)
		return nil, nil
	})
}

func (s service) syncPrimaryDepartments(r request) (any, error) {
	in, err := readBody[syncInput](r, true)
	if err != nil {
		return nil, err
	}
	return s.mutate(r, mutationTarget{all: true}, func(db dbConnection, m *mutation) (any, error) {
		people, err := readPeople(r.Context(), db, "")
		if err != nil {
			return nil, err
		}
		result, err := m.sync(r.Context(), db, people, in.DryRun.value)
		return data(result), err
	})
}
