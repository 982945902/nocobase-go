package accessrules

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
)

type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func (k ruleKind) lock(ctx context.Context, db *sql.DB, tx *sql.Tx, key string) error {
	// SQLite's receipt insert already serializes writers. Keep conflict checks and
	// assignment replacement atomic on PostgreSQL and Oracle with a table lock.
	if database.IsPostgres(db) || database.IsOracle(db) {
		_, err := tx.ExecContext(ctx, `LOCK TABLE `+k.table+` IN SHARE ROW EXCLUSIVE MODE`)
		return err
	}
	if database.IsMySQL(db) && key != "" {
		var id string
		err := tx.QueryRowContext(ctx, `SELECT "id" FROM `+k.table+` WHERE "key" = ? FOR UPDATE`, key).Scan(&id)
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	return nil
}

func (k ruleKind) list(ctx context.Context, q queryer, key *string) ([]rule, error) {
	stmt := `SELECT r."id", r."key", r."resource_type", r."resource_id", r."actions"`
	from := ` FROM ` + k.table + ` r`
	order := ` ORDER BY r."key"`
	if k.assignments != "" {
		stmt += `, r."title", r."reason", a."subject_type", a."subject_id"`
		assignments := k.assignments
		if key == nil {
			assignments = `(SELECT ` + k.foreignKey + `, "subject_type", "subject_id", ROW_NUMBER() OVER (ORDER BY NULL) AS "position" FROM ` + k.assignments + `)`
			order += `, a."position"`
		}
		from += ` LEFT JOIN ` + assignments + ` a ON a.` + k.foreignKey + ` = r."id"`
	}
	var args []any
	if key != nil {
		from += ` WHERE r."key" = ?`
		args = append(args, *key)
	}
	rows, err := q.QueryContext(ctx, stmt+from+order, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]rule, 0)
	for rows.Next() {
		var item rule
		var raw string
		var title, reason, subjectType, subjectID sql.NullString
		columns := []any{&item.id, &item.Key, &item.Resource.Type, &item.Resource.ID, &raw}
		if k.assignments != "" {
			columns = append(columns, &title, &reason, &subjectType, &subjectID)
		}
		if err := rows.Scan(columns...); err != nil {
			return nil, err
		}
		if len(result) == 0 || result[len(result)-1].id != item.id {
			encoded := bytes.TrimSpace([]byte(raw))
			if len(encoded) != 0 && encoded[0] == '"' {
				var serialized string
				if err := json.Unmarshal(encoded, &serialized); err != nil {
					return nil, err
				}
				encoded = json.RawMessage(serialized)
			}
			if err := json.Unmarshal(encoded, &item.Actions); err != nil {
				return nil, err
			}
			if item.Actions == nil {
				item.Actions = []ruleAction{}
			}
			if k.assignments != "" {
				item.Subjects = []authorization.Subject{}
			}
			if title.Valid && title.String != "null" {
				if !json.Valid([]byte(title.String)) {
					return nil, fmt.Errorf("invalid title for authorization rule %q", item.Key)
				}
				item.Title = json.RawMessage(title.String)
			}
			if reason.Valid {
				item.Reason = &reason.String
			}
			result = append(result, item)
		}
		if subjectType.Valid && subjectID.Valid {
			current := &result[len(result)-1]
			current.Subjects = append(current.Subjects, authorization.Subject{Type: subjectType.String, ID: subjectID.String})
		}
	}
	return result, rows.Err()
}

func (k ruleKind) get(ctx context.Context, tx *sql.Tx, key string) (rule, error) {
	rules, err := k.list(ctx, tx, &key)
	if err != nil {
		return rule{}, err
	}
	if len(rules) == 0 {
		return rule{}, fault(apierror.NotFoundStatus, "RULE_NOT_FOUND", fmt.Sprintf("%s rule %s was not found.", k.label, key))
	}
	return rules[0], nil
}

func (k ruleKind) save(ctx context.Context, tx *sql.Tx, item, previous rule) error {
	if item.Key != previous.Key {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM `+k.table+` WHERE "key" = ?`, item.Key).Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			return ruleConflict(item.Key)
		}
	}
	if k.assignments == "" {
		var existing string
		stmt := `SELECT "key" FROM ` + k.table + ` WHERE "resource_type" = ? AND "resource_id" = ?`
		args := []any{item.Resource.Type, item.Resource.ID}
		if previous.id != "" {
			stmt += ` AND "id" <> ?`
			args = append(args, previous.id)
		}
		err := tx.QueryRowContext(ctx, stmt, args...).Scan(&existing)
		if err == nil {
			return defaultRuleConflict(item, existing)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	actions, err := json.Marshal(item.Actions)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	id := previous.id
	if id == "" {
		id = uuid.NewString()
		stmt := `INSERT INTO ` + k.table + ` ("id", "key", "resource_type", "resource_id", "actions", "created_at", "updated_at"`
		values := `) VALUES (?, ?, ?, ?, ?, ?, ?`
		args := []any{id, item.Key, item.Resource.Type, item.Resource.ID, string(actions), now, now}
		if k.assignments != "" {
			stmt += `, "title", "reason"`
			values += `, ?, ?`
			args = append(args, storedTitle(item.Title), item.Reason)
		}
		if _, err := tx.ExecContext(ctx, stmt+values+`)`, args...); err != nil {
			return k.writeError(ctx, tx, item, previous.id, err)
		}
	} else {
		stmt := `UPDATE ` + k.table + ` SET "key" = ?, "resource_type" = ?, "resource_id" = ?, "actions" = ?, "updated_at" = ?`
		args := []any{item.Key, item.Resource.Type, item.Resource.ID, string(actions), now}
		if k.assignments != "" {
			stmt += `, "title" = ?, "reason" = ?`
			args = append(args, storedTitle(item.Title), item.Reason)
		}
		if _, err := tx.ExecContext(ctx, stmt+` WHERE "id" = ?`, append(args, id)...); err != nil {
			return k.writeError(ctx, tx, item, previous.id, err)
		}
		if err := k.deleteAssignments(ctx, tx, id); err != nil {
			return err
		}
	}
	if len(item.Subjects) != 0 {
		stmt := `INSERT INTO ` + k.assignments + ` ("id", ` + k.foreignKey + `, "subject_type", "subject_id", "created_at") VALUES (?, ?, ?, ?, ?)`
		for _, subject := range item.Subjects {
			if _, err := tx.ExecContext(ctx, stmt, uuid.NewString(), id, subject.Type, subject.ID, now); err != nil {
				return err
			}
		}
	}
	return nil
}

func (k ruleKind) writeError(ctx context.Context, tx *sql.Tx, item rule, previousID string, err error) error {
	var duplicate *mysql.MySQLError
	if !errors.As(err, &duplicate) || duplicate.Number != 1062 {
		return err
	}
	var existing string
	lookupErr := tx.QueryRowContext(ctx, `SELECT "key" FROM `+k.table+` WHERE "key" = ? AND "id" <> ? LOCK IN SHARE MODE`, item.Key, previousID).Scan(&existing)
	if lookupErr == nil {
		return ruleConflict(item.Key)
	}
	if !errors.Is(lookupErr, sql.ErrNoRows) {
		return lookupErr
	}
	if k.assignments == "" {
		lookupErr := tx.QueryRowContext(ctx, `SELECT "key" FROM `+k.table+` WHERE "resource_type" = ? AND "resource_id" = ? AND "id" <> ? LOCK IN SHARE MODE`, item.Resource.Type, item.Resource.ID, previousID).Scan(&existing)
		if lookupErr == nil {
			return defaultRuleConflict(item, existing)
		}
		if !errors.Is(lookupErr, sql.ErrNoRows) {
			return lookupErr
		}
	}
	return err
}

func ruleConflict(key string) error {
	return apierror.New(apierror.Options{
		Status: apierror.AlreadyExists, Domain: "authorization", Reason: "RULE_ALREADY_EXISTS",
		Message: fmt.Sprintf("A rule with key %s already exists.", key), Metadata: map[string]any{"key": key},
	})
}

func defaultRuleConflict(item rule, existing string) error {
	return apierror.New(apierror.Options{
		Status: apierror.AlreadyExists, Domain: "authorization", Reason: "DEFAULT_ACCESS_CONFLICT",
		Message:  fmt.Sprintf("%s:%s already has a default-access rule: %s", item.Resource.Type, item.Resource.ID, existing),
		Metadata: map[string]any{"existing": existing},
	})
}

func storedTitle(title json.RawMessage) any {
	if len(title) == 0 {
		return nil
	}
	return string(title)
}

func (k ruleKind) deleteAssignments(ctx context.Context, tx *sql.Tx, id string) error {
	if k.assignments == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM `+k.assignments+` WHERE `+k.foreignKey+` = ?`, id)
	return err
}

func (k ruleKind) remove(ctx context.Context, tx *sql.Tx, item rule) error {
	if err := k.deleteAssignments(ctx, tx, item.id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM `+k.table+` WHERE "id" = ?`, item.id)
	return err
}

func (k ruleKind) affected(before, after rule) []authorization.Subject {
	if k.assignments == "" {
		return []authorization.Subject{{Type: "authenticated", ID: "*"}}
	}
	subjects := make([]authorization.Subject, 0, len(before.Subjects)+len(after.Subjects))
	subjects = append(subjects, before.Subjects...)
	return append(subjects, after.Subjects...)
}
