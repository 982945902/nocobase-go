package permissionsets

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"

	"nocobase.local/server/internal/authorization"
)

type AssignmentWrite struct {
	h           *handler
	ctx         context.Context
	tx          *sql.Tx
	key, id     string
	body        []byte
	protection  *protection
	assignments []assignment
	written     *assignment
	notified    bool
}

func (reader *Reader) Assignment(ctx context.Context, r *http.Request, body []byte) *AssignmentWrite {
	return &AssignmentWrite{h: reader.h, ctx: ctx, key: r.PathValue("key"), id: r.PathValue("assignmentId"), body: body}
}

func (w *AssignmentWrite) Close() {
	if w.tx != nil {
		w.tx.Rollback()
	}
}

func (w *AssignmentWrite) open(ctx context.Context) error {
	if w.tx != nil {
		return nil
	}
	tx, err := w.h.db.BeginTx(w.ctx, nil)
	if err != nil {
		return err
	}
	w.tx = tx
	if err = w.h.lockSet(ctx, tx, w.key); err != nil {
		return err
	}
	w.protection, err = w.h.protection(ctx, tx, w.key)
	return err
}

func (w *AssignmentWrite) Call(ctx context.Context, input json.RawMessage) (any, error) {
	var in struct {
		Op, Key, ID string
		Item        assignment
		Subject     authorization.Subject
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, err
	}
	if err := w.open(ctx); err != nil {
		return nil, err
	}
	if in.Op == "changed" && w.written != nil && !w.notified && in.Subject == w.written.Subject {
		w.notified = true
		return true, nil
	}
	if w.written != nil {
		return nil, errors.New("assignment already changed")
	}
	switch in.Op {
	case "open":
		return map[string]any{"key": w.key, "protection": w.protection}, nil
	case "assignments":
		if w.id != "" && (in.Key == w.key || in.Key == "") {
			if w.assignments == nil {
				items, err := queryAssignments(ctx, w.tx, w.key)
				if err != nil {
					return nil, err
				}
				w.assignments = items
			}
			return w.assignments, nil
		}
	case "get":
		if w.id == "" && in.Key == w.key {
			var key string
			err := w.tx.QueryRowContext(ctx, `SELECT "key" FROM "authorization_permission_sets" WHERE "key"=?`, w.key).Scan(&key)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, nil
			}
			return map[string]string{"key": key}, err
		}
	case "active":
		if w.id != "" && w.protection != nil && w.protection.RequireActiveAssignment {
			rows, err := w.tx.QueryContext(ctx, `SELECT u."id" FROM "authorization_permission_set_assignments" a JOIN "user" u ON u."id"=a."subject_id" WHERE a."permission_set_key"=? AND a."id"<>? AND a."subject_type"='user' AND u."kind"='person' AND u."disabled_at" IS NULL AND u."deleted_at" IS NULL`, w.key, w.id)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			ids := []string{}
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					return nil, err
				}
				ids = append(ids, id)
			}
			return ids, rows.Err()
		}
	case "assign":
		if w.id == "" {
			var body struct {
				ID      *string
				Subject authorization.Subject
			}
			if err := json.Unmarshal(w.body, &body); err != nil {
				return nil, err
			}
			expected := assignment{ID: body.Subject.Type + ":" + body.Subject.ID + ":" + w.key, Subject: body.Subject, PermissionSet: w.key}
			if body.ID != nil {
				expected.ID = *body.ID
			}
			if in.Item != expected || expected.ID == "" || expected.Subject.Type == "" || expected.Subject.ID == "" {
				return nil, errors.New("assignment does not match request")
			}
			if err := assertWritable(w.key, "assign", w.protection); err != nil {
				return nil, err
			}
			if w.protection != nil && len(w.protection.AssignableTo) > 0 && !slices.Contains(w.protection.AssignableTo, expected.Subject.Type) {
				return nil, errors.New("invalid assignment subject")
			}
			if err := w.h.insertAssignment(ctx, w.tx, expected); err != nil {
				return nil, err
			}
			w.written = &expected
			return expected, nil
		}
	case "revoke":
		if w.id != "" && w.id == in.ID {
			if err := assertWritable(w.key, "revoke", w.protection); err != nil {
				return nil, err
			}
			subject, err := w.h.deleteAssignment(ctx, w.tx, w.key, w.id, w.protection)
			if err != nil {
				return nil, err
			}
			w.written = &assignment{ID: w.id, PermissionSet: w.key, Subject: subject}
			return true, nil
		}
	}
	return nil, errors.New("unexpected role assignment operation")
}

func (w *AssignmentWrite) Finish(ctx context.Context, status int, body *string) error {
	if status >= 400 {
		return nil
	}
	if w.written == nil || !w.notified {
		return errors.New("missing assignment change")
	}
	if w.id == "" {
		var out struct{ Data assignment }
		if status != http.StatusCreated || body == nil || json.Unmarshal([]byte(*body), &out) != nil || out.Data != *w.written {
			return errors.New("invalid assignment response")
		}
	} else if status != http.StatusNoContent || body != nil && *body != "" {
		return errors.New("invalid revoke response")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := w.tx.Commit(); err != nil {
		return err
	}
	w.h.authz.NotifyPermissionsChanged(ctx, w.written.Subject)
	return nil
}
