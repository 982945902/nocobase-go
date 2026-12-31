package department

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
)

func (m *mutation) save(ctx context.Context, db dbConnection, old *mutation, actor string) error {
	for _, id := range m.tree.order {
		n := m.tree.nodes[id]
		before, exists := old.tree.nodes[id]
		var err error
		if !exists {
			_, err = db.ExecContext(ctx, `INSERT INTO "departments" ("id","name","parent_id","sort","created_at","updated_at") VALUES (?,?,?,?,?,?)`, id, n.Name, n.Parent, n.Sort, m.databaseStamp, m.databaseStamp)
		} else if m.structure[id] || n.Name != before.Name {
			var deletedBy *string
			var deletedAt any = n.Deleted
			if n.Deleted != nil {
				deletedBy = &actor
				if oracleDirectory(db) {
					deletedAt = m.databaseStamp
				}
			}
			_, err = db.ExecContext(ctx, `UPDATE "departments" SET "name"=?,"parent_id"=?,"sort"=?,"deleted_at"=?,"deleted_by_id"=?,"records_disposition"=?,"records_transferred_to_id"=?,"updated_at"=? WHERE "id"=?`, n.Name, n.Parent, n.Sort, deletedAt, deletedBy, n.Disposition, n.Recipient, m.databaseStamp, id)
		}
		if err != nil {
			return err
		}
	}
	if err := m.saveScope(ctx, db); err != nil {
		return err
	}
	for id, title := range m.titles {
		before, exists := old.titles[id]
		var err error
		if !exists {
			_, err = db.ExecContext(ctx, `INSERT INTO "department_job_titles" ("id","name","enabled","created_at","updated_at") VALUES (?,?,?,?,?)`, id, title.Name, title.Enabled, m.databaseStamp, m.databaseStamp)
		} else if before != title {
			_, err = db.ExecContext(ctx, `UPDATE "department_job_titles" SET "name"=?,"enabled"=?,"updated_at"=? WHERE "id"=?`, title.Name, title.Enabled, m.databaseStamp, id)
		}
		if err != nil {
			var duplicate *mysql.MySQLError
			if errors.As(err, &duplicate) && duplicate.Number == 1062 {
				return failure("JOB_TITLE_NAME_TAKEN", object{"name": title.Name})
			}
			return err
		}
	}
	for id := range old.titles {
		if _, exists := m.titles[id]; exists {
			continue
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM "department_job_titles" WHERE "id"=?`, id); err != nil {
			return err
		}
	}
	changed, err := m.saveAssignments(ctx, db, old.assignments)
	if err != nil || len(changed) == 0 {
		return err
	}
	ids, err := json.Marshal(changed)
	if err != nil {
		return err
	}
	people, err := readPeople(ctx, db, ` AND u."id" IN (SELECT value FROM json_each(?))`, string(ids))
	if err != nil {
		return err
	}
	if len(people) != len(changed) {
		return failure("USER_NOT_ELIGIBLE", nil)
	}
	_, err = m.sync(ctx, db, people, false)
	return err
}

type scopeEntry struct{ department, ancestor, mode string }

func (m *mutation) saveScope(ctx context.Context, db dbConnection) error {
	if len(m.structure) == 0 {
		return nil
	}
	children := make(map[string][]string)
	for id, n := range m.tree.nodes {
		parent := n.Parent
		if n.Deleted != nil {
			parent = n.Recipient
		}
		if parent != nil {
			children[*parent] = append(children[*parent], id)
		}
	}
	ids := make([]string, 0, len(m.structure))
	seen := make(map[string]bool, len(m.structure))
	for id := range m.structure {
		seen[id] = true
		ids = append(ids, id)
	}
	for i := 0; i < len(ids); i++ {
		for _, id := range children[ids[i]] {
			if seen[id] {
				continue
			}
			seen[id] = true
			ids = append(ids, id)
		}
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	wanted := make(map[scopeEntry]bool)
	for _, id := range ids {
		visited := make(map[string]bool)
		n := m.tree.nodes[id]
		for n.Deleted != nil && value(n.Disposition) == "transfer" && !visited[n.ID] {
			visited[n.ID] = true
			n = m.tree.nodes[value(n.Recipient)]
		}
		mode := "self"
		for n.ID != "" && n.Deleted == nil && !visited[n.ID] {
			visited[n.ID] = true
			wanted[scopeEntry{id, n.ID, mode}] = true
			mode = "below"
			n = m.tree.nodes[value(n.Parent)]
		}
	}
	var remove []string
	err = selectRows(ctx, db, `SELECT "id","department_id","ancestor_id","mode" FROM "department_scope_entries" WHERE "department_id" IN (SELECT value FROM json_each(?))`, []any{string(encoded)}, func(rows *sql.Rows) error {
		var id string
		var e scopeEntry
		if err := rows.Scan(&id, &e.department, &e.ancestor, &e.mode); err != nil {
			return err
		}
		if wanted[e] {
			delete(wanted, e)
		} else {
			remove = append(remove, id)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(remove) > 0 {
		encoded, err := json.Marshal(remove)
		if err != nil {
			return err
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM "department_scope_entries" WHERE "id" IN (SELECT value FROM json_each(?))`, string(encoded)); err != nil {
			return err
		}
	}
	args := make([]any, 0, min(len(wanted), 200)*4)
	flush := func() error {
		if len(args) == 0 {
			return nil
		}
		values := strings.TrimSuffix(strings.Repeat("(?,?,?,?),", len(args)/4), ",")
		_, err := db.ExecContext(ctx, `INSERT INTO "department_scope_entries" ("id","department_id","ancestor_id","mode") VALUES `+values, args...)
		args = args[:0]
		return err
	}
	for e := range wanted {
		args = append(args, uuid.NewString(), e.department, e.ancestor, e.mode)
		if len(args) == 800 {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}

func (m *mutation) saveAssignments(ctx context.Context, db dbConnection, previous map[string][]assignment) ([]string, error) {
	changed := []string{}
	var ended []string
	var inserts []assignment
	type assignmentUpdate struct {
		title           string
		primary, leader bool
	}
	updates := make(map[assignmentUpdate][]string)
	for user, rows := range m.assignments {
		prior := make(map[string]assignment, len(previous[user]))
		for _, row := range previous[user] {
			prior[row.DepartmentID] = row
		}
		dirty := false
		for _, row := range rows {
			old, exists := prior[row.DepartmentID]
			delete(prior, row.DepartmentID)
			if !exists {
				inserts = append(inserts, row)
			} else if !sameID(old.JobTitleID, row.JobTitleID) || old.Primary != row.Primary || old.Leader != row.Leader {
				update := assignmentUpdate{title: value(row.JobTitleID), primary: row.Primary, leader: row.Leader}
				updates[update] = append(updates[update], old.ID)
			} else {
				continue
			}
			dirty = true
		}
		for _, row := range prior {
			ended = append(ended, row.ID)
			dirty = true
		}
		if dirty {
			changed = append(changed, user)
		}
	}
	if len(ended) > 0 {
		ids, err := json.Marshal(ended)
		if err != nil {
			return nil, err
		}
		if _, err := db.ExecContext(ctx, `UPDATE "department_assignments" SET "ended_at"=?,"is_primary"=FALSE,"is_leader"=FALSE,"updated_at"=? WHERE "id" IN (SELECT value FROM json_each(?))`, m.databaseStamp, m.databaseStamp, string(ids)); err != nil {
			return nil, err
		}
	}
	for update, ids := range updates {
		encoded, err := json.Marshal(ids)
		if err != nil {
			return nil, err
		}
		if _, err := db.ExecContext(ctx, `UPDATE "department_assignments" SET "job_title_id"=NULLIF(?,''),"is_primary"=?,"is_leader"=?,"updated_at"=? WHERE "id" IN (SELECT value FROM json_each(?))`, update.title, update.primary, update.leader, m.databaseStamp, string(encoded)); err != nil {
			return nil, err
		}
	}
	if len(inserts) > 0 {
		const batchSize = 90
		args := make([]any, 0, min(len(inserts), batchSize)*9)
		for batch := range slices.Chunk(inserts, batchSize) {
			for _, row := range batch {
				args = append(args, uuid.NewString(), row.UserID, row.DepartmentID, row.JobTitleID, row.Primary, row.Leader, m.databaseStamp, m.databaseStamp, m.databaseStamp)
			}
			values := strings.TrimSuffix(strings.Repeat("(?,?,?,?,?,?,?,?,?),", len(batch)), ",")
			if _, err := db.ExecContext(ctx, `INSERT INTO "department_assignments" ("id","user_id","department_id","job_title_id","is_primary","is_leader","started_at","created_at","updated_at") VALUES `+values, args...); err != nil {
				return nil, err
			}
			args = args[:0]
		}
	}
	return changed, nil
}

func (m *mutation) sync(ctx context.Context, db dbConnection, people []person, dry bool) (object, error) {
	groups := make(map[string][]string)
	updated := 0
	samples := []object{}
	for _, p := range people {
		var to *string
		rows := m.assignments[p.ID]
		if i := slices.IndexFunc(rows, func(a assignment) bool { return a.Primary }); i >= 0 {
			to = &rows[i].DepartmentID
		}
		if sameID(to, p.Department) {
			continue
		}
		updated++
		if len(samples) < 20 {
			samples = append(samples, object{"userId": p.ID, "from": p.Department, "to": to})
		}
		if !dry {
			groups[value(to)] = append(groups[value(to)], p.ID)
		}
	}
	for id, users := range groups {
		var department *string
		if id != "" {
			department = &id
		}
		ids, err := json.Marshal(users)
		if err != nil {
			return nil, err
		}
		if _, err := db.ExecContext(ctx, `UPDATE "user" SET "department_id"=? WHERE "kind"='person' AND "deleted_at" IS NULL AND "id" IN (SELECT value FROM json_each(?))`, department, string(ids)); err != nil {
			return nil, err
		}
	}
	return object{"updated": updated, "samples": samples}, nil
}
