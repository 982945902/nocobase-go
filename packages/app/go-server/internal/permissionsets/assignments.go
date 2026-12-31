package permissionsets

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/go-sql-driver/mysql"
	"github.com/sijms/go-ora/v2/network"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
)

type assignment struct {
	ID            string                `json:"id"`
	Subject       authorization.Subject `json:"subject"`
	PermissionSet string                `json:"permissionSet"`
}

func queryAssignments(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, key string) ([]assignment, error) {
	rows, err := q.QueryContext(ctx, `SELECT "id", "subject_type", "subject_id" FROM "authorization_permission_set_assignments" WHERE "permission_set_key" = ? ORDER BY "id"`, key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]assignment, 0)
	for rows.Next() {
		item := assignment{PermissionSet: key}
		if err := rows.Scan(&item.ID, &item.Subject.Type, &item.Subject.ID); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (h *handler) listAssignments(w http.ResponseWriter, r request) error {
	ctx, key := r.Context(), r.PathValue("key")
	tx, err := h.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: !database.IsOracle(h.db)})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := requireSet(ctx, tx, key, missing); err != nil {
		return err
	}
	items, err := queryAssignments(ctx, tx, key)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return respond(w, http.StatusOK, items, total(len(items)))
}

func requireSet(ctx context.Context, q queryer, key string, notFound func(string) error) error {
	var count int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM "authorization_permission_sets" WHERE "key" = ?`, key).Scan(&count); err != nil {
		return err
	}
	if count == 0 {
		return notFound(key)
	}
	return nil
}

func assignmentSetMissing(key string) error {
	return fault(apierror.NotFoundStatus, "PERMISSION_SET_NOT_FOUND", "Unknown Permission Set: "+key)
}

func (h *handler) insertAssignment(ctx context.Context, tx *sql.Tx, item assignment) error {
	key := item.PermissionSet
	now := h.timestamp()
	stmt := `INSERT INTO "authorization_permission_set_assignments" ("id", "subject_type", "subject_id", "permission_set_key", "created_at", "updated_at")
		SELECT ?, ?, ?, "key", ?, ? FROM "authorization_permission_sets" WHERE "key" = ?`
	if database.IsPostgres(h.db) {
		stmt += ` ON CONFLICT ("subject_type", "subject_id", "permission_set_key") DO NOTHING`
	} else if !database.IsMySQL(h.db) && !database.IsOracle(h.db) {
		stmt += ` ON CONFLICT DO NOTHING`
	}
	result, err := tx.ExecContext(ctx, stmt, item.ID, item.Subject.Type, item.Subject.ID, now, now, key)
	if duplicateKey(err) {
		return assignmentConflict(ctx, tx, item)
	}
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		if err := requireSet(ctx, tx, key, assignmentSetMissing); err != nil {
			return err
		}
		return assignmentConflict(ctx, tx, item)
	}
	return nil
}
func (h *handler) deleteAssignment(ctx context.Context, tx *sql.Tx, key, id string, p *protection) (authorization.Subject, error) {
	var subject authorization.Subject
	where := ` FROM "authorization_permission_set_assignments" WHERE "permission_set_key" = ? AND "id" = ?`
	args := []any{key, id}
	if p != nil && p.RequireActiveAssignment {
		// Require a different active person to hold the protected set.
		where += ` AND EXISTS (SELECT 1 FROM "authorization_permission_set_assignments" other JOIN "user" u ON u."id" = other."subject_id"
			WHERE other."permission_set_key" = ? AND other."id" <> ? AND other."subject_type" = 'user'
			AND u."kind" = 'person' AND u."disabled_at" IS NULL AND u."deleted_at" IS NULL)`
		args = append(args, key, id)
	}
	readBeforeDelete := database.IsMySQL(h.db) || database.IsOracle(h.db)
	stmt := `DELETE` + where + ` RETURNING "subject_type", "subject_id"`
	if readBeforeDelete {
		// The set row serializes assignment changes while the transaction reads the row to revoke.
		stmt = `SELECT "subject_type", "subject_id"` + where
	}
	err := tx.QueryRowContext(ctx, stmt, args...).Scan(&subject.Type, &subject.ID)
	if errors.Is(err, sql.ErrNoRows) {
		exists, err := hasAssignment(ctx, tx, key, id)
		if err != nil {
			return subject, err
		}
		if !exists {
			return subject, assignmentMissing(key, id)
		}
		return subject, fault(apierror.FailedPrecondition, "LAST_ASSIGNMENT", fmt.Sprintf("The last active assignment of the %s Permission Set cannot be removed.", key))
	}
	if err != nil {
		return subject, err
	}
	if readBeforeDelete {
		if _, err := tx.ExecContext(ctx, `DELETE FROM "authorization_permission_set_assignments" WHERE "permission_set_key" = ? AND "id" = ?`, key, id); err != nil {
			return subject, err
		}
	}
	return subject, nil
}

func (h *handler) assign(w http.ResponseWriter, r request) error {
	ctx, key := r.Context(), r.PathValue("key")
	var input struct {
		ID      json.RawMessage       `json:"id"`
		Subject authorization.Subject `json:"subject"`
	}
	if err := readInput(r.Body, &input); err != nil {
		return err
	}
	if input.Subject.Type == "" {
		return badField("subject.type", "Expected a non-empty string.")
	}
	if input.Subject.ID == "" {
		return badField("subject.id", "Expected a non-empty string.")
	}
	item := assignment{Subject: input.Subject, PermissionSet: key}
	if len(input.ID) == 0 {
		item.ID = item.Subject.Type + ":" + item.Subject.ID + ":" + key
	} else {
		id, err := nonempty(input.ID, "id")
		if err != nil {
			return err
		}
		item.ID = id
	}
	p, err := h.protection(ctx, h.db, key)
	if err != nil {
		return err
	}
	if err := assertWritable(key, "assign", p); err != nil {
		return err
	}
	if p != nil && len(p.AssignableTo) > 0 && !slices.Contains(p.AssignableTo, item.Subject.Type) {
		if err := requireSet(ctx, h.db, key, assignmentSetMissing); err != nil {
			return err
		}
		return fault(apierror.InvalidArgument, "PERMISSION_SET_SUBJECT_NOT_ALLOWED", fmt.Sprintf("The %s Permission Set cannot be assigned to a %s subject.", key, item.Subject.Type))
	}
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := h.lockSet(ctx, tx, key); err != nil {
		return err
	}
	if err := h.insertAssignment(ctx, tx, item); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	h.authz.NotifyPermissionsChanged(ctx, item.Subject)
	return respond(w, http.StatusCreated, item, nil)
}

func duplicateKey(err error) bool {
	var mysqlErr *mysql.MySQLError
	var oracleErr *network.OracleError
	return errors.As(err, &mysqlErr) && mysqlErr.Number == 1062 || errors.As(err, &oracleErr) && oracleErr.ErrCode == 1
}

func assignmentConflict(ctx context.Context, tx *sql.Tx, item assignment) error {
	var count int
	err := tx.QueryRowContext(ctx, `SELECT count(*) FROM "authorization_permission_set_assignments" WHERE "subject_type" = ? AND "subject_id" = ? AND "permission_set_key" = ?`,
		item.Subject.Type, item.Subject.ID, item.PermissionSet).Scan(&count)
	if err != nil {
		return err
	}
	if count != 0 {
		return conflict(fmt.Sprintf("Permission Set %s is already assigned to this subject.", item.PermissionSet))
	}
	return conflict(fmt.Sprintf("Permission Set %s is already assigned to this subject or the assignment id is in use.", item.PermissionSet))
}

func assignedSubjects(ctx context.Context, tx *sql.Tx, key string) ([]authorization.Subject, error) {
	rows, err := tx.QueryContext(ctx, `SELECT "subject_type", "subject_id" FROM "authorization_permission_set_assignments" WHERE "permission_set_key" = ?`, key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var subjects []authorization.Subject
	for rows.Next() {
		var subject authorization.Subject
		if err := rows.Scan(&subject.Type, &subject.ID); err != nil {
			return nil, err
		}
		subjects = append(subjects, subject)
	}
	return subjects, rows.Err()
}

func (h *handler) revoke(w http.ResponseWriter, r request) error {
	ctx, key, id := r.Context(), r.PathValue("key"), r.PathValue("assignmentId")
	p, err := h.protection(ctx, h.db, key)
	if err != nil {
		return err
	}
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := assertWritable(key, "revoke", p); err != nil {
		if exists, readErr := hasAssignment(ctx, tx, key, id); readErr != nil {
			return readErr
		} else if exists {
			return err
		}
		return assignmentMissing(key, id)
	}
	if err := h.lockSet(ctx, tx, key); err != nil {
		return err
	}
	subject, err := h.deleteAssignment(ctx, tx, key, id, p)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	h.authz.NotifyPermissionsChanged(ctx, subject)
	return respond(w, http.StatusNoContent, nil, nil)
}

func hasAssignment(ctx context.Context, q queryer, key, id string) (bool, error) {
	var count int
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM "authorization_permission_set_assignments" WHERE "permission_set_key" = ? AND "id" = ?`, key, id).Scan(&count)
	return count != 0, err
}

func assignmentMissing(key, id string) error {
	return fault(apierror.NotFoundStatus, "ASSIGNMENT_NOT_FOUND", fmt.Sprintf("Assignment %s of Permission Set %s was not found.", id, key))
}
