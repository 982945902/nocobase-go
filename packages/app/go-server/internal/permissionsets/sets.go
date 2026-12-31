package permissionsets

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
)

type protection struct {
	Owner                   string   `json:"owner"`
	Allow                   []string `json:"allow"`
	AssignableTo            []string `json:"assignableTo,omitempty"`
	RequireActiveAssignment bool     `json:"requireActiveAssignment,omitempty"`
	Unrestricted            bool     `json:"unrestricted,omitempty"`
	Hidden                  bool     `json:"hidden,omitempty"`
}

type permissionSet struct {
	Key          string                `json:"key"`
	Revision     string                `json:"revision"`
	Title        json.RawMessage       `json:"title,omitempty"`
	Grants       []authorization.Grant `json:"grants"`
	Protection   *protection           `json:"protection,omitempty"`
	Unrestricted bool                  `json:"unrestricted,omitempty"`
}

type setInput struct {
	Key              json.RawMessage `json:"key,omitempty"`
	ExpectedRevision json.RawMessage `json:"expectedRevision,omitempty"`
	Title            json.RawMessage `json:"title,omitempty"`
	Grants           json.RawMessage `json:"grants,omitempty"`
}

type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (h *handler) protection(ctx context.Context, q queryer, key string) (*protection, error) {
	switch key {
	case h.authz.RootPermissionSet():
		return &protection{Owner: "@nocobase/authorization/permission-sets", Allow: []string{"updateTitle", "assign", "revoke"}, AssignableTo: []string{"user"}, RequireActiveAssignment: true, Unrestricted: true}, nil
	case authorization.MemberSet:
		return &protection{Owner: "@nocobase/app-plugin-authorization", Allow: []string{"update", "assign", "revoke"}, AssignableTo: []string{"user"}}, nil
	}
	if !strings.HasPrefix(key, "system-key-") {
		return nil, nil
	}
	var exempt int
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM "api_key_prefix_exemptions" WHERE "permission_set_key" = ?`, key).Scan(&exempt)
	if err != nil || exempt != 0 {
		return nil, err
	}
	return &protection{Owner: "@nocobase/app-plugin-api-keys", Allow: []string{}, AssignableTo: []string{"user"}, Hidden: true}, nil
}

func protected(key string, p *protection) error {
	return fault(apierror.FailedPrecondition, "PROTECTED_PERMISSION_SET", fmt.Sprintf("The %s Permission Set and its assignments are protected by %s.", key, p.Owner))
}

func assertWritable(key, action string, p *protection) error {
	if p != nil && !slices.Contains(p.Allow, action) {
		return protected(key, p)
	}
	return nil
}

func (set *permissionSet) summarize(p *protection) {
	set.Protection = p
	set.Unrestricted = p != nil && p.Unrestricted
}

func DecodeTitle(title sql.NullString) json.RawMessage {
	if !title.Valid {
		return nil
	}
	raw := strings.TrimSpace(title.String)
	if len(raw) != 0 && (raw[0] == '"' || raw[0] == '{') && json.Valid([]byte(raw)) {
		return json.RawMessage(raw)
	}
	value, _ := json.Marshal(title.String)
	return value
}

func readSet(row interface{ Scan(...any) error }) (permissionSet, error) {
	var set permissionSet
	var grants string
	var title sql.NullString
	if err := row.Scan(&set.Key, &set.Revision, &title, &grants); err != nil {
		return set, err
	}
	set.Title = DecodeTitle(title)
	raw := strings.TrimSpace(grants)
	if strings.HasPrefix(raw, `"`) {
		if err := json.Unmarshal([]byte(raw), &raw); err != nil {
			return set, err
		}
	}
	if err := json.Unmarshal([]byte(raw), &set.Grants); err != nil {
		return set, err
	}
	if set.Grants == nil {
		set.Grants = []authorization.Grant{}
	}
	return set, nil
}

func lookupSet(ctx context.Context, q queryer, key string) (permissionSet, error) {
	return readSet(q.QueryRowContext(ctx, `SELECT "key", "revision", "title", "grants" FROM "authorization_permission_sets" WHERE "key" = ?`, key))
}

func findSet(ctx context.Context, q queryer, key string) (permissionSet, error) {
	set, err := lookupSet(ctx, q, key)
	if errors.Is(err, sql.ErrNoRows) {
		return set, missing(key)
	}
	return set, err
}

func (h *handler) get(w http.ResponseWriter, r request) error {
	ctx, key := r.Context(), r.PathValue("key")
	set, err := findSet(ctx, h.db, key)
	if err != nil {
		return err
	}
	p, err := h.protection(ctx, h.db, key)
	if err != nil {
		return err
	}
	set.summarize(p)
	return respond(w, http.StatusOK, set, nil)
}

func (h *handler) querySets(ctx context.Context, kind, id string) ([]permissionSet, error) {
	stmt := `SELECT s."key", s."revision", s."title", s."grants" FROM "authorization_permission_sets" s`
	var args []any
	if kind != "" {
		subjects, err := h.authz.SubjectsFor(ctx, authorization.Principal{Type: kind, ID: id})
		if err != nil {
			return nil, err
		}
		encoded, err := json.Marshal(subjects)
		if err != nil {
			return nil, err
		}
		stmt = `WITH holders AS (` + subjectRows(h.db) + `) ` + stmt + `
			WHERE EXISTS (SELECT 1 FROM "authorization_permission_set_assignments" a JOIN holders h ON ` + subjectMatch(h.db) + `
			WHERE a."permission_set_key" = s."key" AND (s."key" <> ? OR a."subject_type" = 'user'))`
		args = []any{string(encoded), h.authz.RootPermissionSet()}
	}
	rows, err := h.db.QueryContext(ctx, stmt+` ORDER BY s."key"`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sets := make([]permissionSet, 0)
	for rows.Next() {
		set, err := readSet(rows)
		if err != nil {
			return nil, err
		}
		sets = append(sets, set)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return sets, nil
}

func (h *handler) list(w http.ResponseWriter, r request) error {
	ctx, query := r.Context(), r.URL.Query()
	kind, id := query.Get("subjectType"), query.Get("subjectId")
	if query.Has("subjectType") && kind == "" {
		return badField("subjectType", "Expected a non-empty string.")
	}
	if query.Has("subjectId") && id == "" {
		return badField("subjectId", "Expected a non-empty string.")
	}
	if query.Has("subjectType") != query.Has("subjectId") {
		field := "subjectId"
		if kind == "" {
			field = "subjectType"
		}
		return apierror.New(apierror.Options{Status: apierror.InvalidArgument, Reason: "INVALID_INPUT", Domain: "authorization", Message: "subjectType and subjectId are given together.", FieldViolations: []apierror.FieldViolation{{Field: field, Description: "Required when the other subject field is given."}}})
	}
	sets, err := h.querySets(ctx, kind, id)
	if err != nil {
		return err
	}
	visible := sets[:0]
	for _, set := range sets {
		p, err := h.protection(ctx, h.db, set.Key)
		if err != nil {
			return err
		}
		if p != nil && p.Hidden {
			continue
		}
		set.summarize(p)
		visible = append(visible, set)
	}
	return respond(w, http.StatusOK, visible, total(len(visible)))
}

func total(n int) map[string]int64 { return map[string]int64{"total": int64(n)} }

func (h *handler) insertSet(ctx context.Context, tx *sql.Tx, set permissionSet) (permissionSet, error) {
	grants, err := json.Marshal(set.Grants)
	if err != nil {
		return set, err
	}
	now := h.timestamp()
	stmt := `INSERT INTO "authorization_permission_sets" ("id", "key", "title", "grants", "revision", "created_at", "updated_at") VALUES (?, ?, ?, ?, ?, ?, ?)`
	if !database.IsMySQL(h.db) && !database.IsOracle(h.db) {
		stmt += ` ON CONFLICT("key") DO NOTHING`
	}
	result, err := tx.ExecContext(ctx, stmt, uuid.NewString(), set.Key, nullableTitle(set.Title), string(grants), set.Revision, now, now)
	if duplicateKey(err) {
		err = conflict("Permission Set already exists: " + set.Key)
	}
	if err != nil {
		return set, err
	}
	count, err := result.RowsAffected()
	if err == nil && count == 0 {
		err = conflict("Permission Set already exists: " + set.Key)
	}
	return set, err
}

func (h *handler) updateSet(ctx context.Context, tx *sql.Tx, key string, set permissionSet, input setInput, title json.RawMessage, newKey, expected string, affected *[]authorization.Subject) (permissionSet, error) {
	var err error
	if len(input.Grants) != 0 {
		if set.Grants, err = h.grants(ctx, tx, input.Grants); err != nil {
			return set, err
		}
	}
	p, err := h.protection(ctx, tx, key)
	if err != nil {
		return set, err
	}
	action := "update"
	if len(input.Title) != 0 && len(input.Grants) == 0 && len(input.Key) == 0 && p != nil && slices.Contains(p.Allow, "updateTitle") {
		action = "updateTitle"
	}
	if err := assertWritable(key, action, p); err != nil {
		return set, err
	}
	if newKey != key {
		if p != nil {
			return set, protected(key, p)
		}
		target, err := h.protection(ctx, tx, newKey)
		if err != nil {
			return set, err
		}
		if target != nil {
			return set, protected(newKey, target)
		}
		var taken int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM "authorization_permission_sets" WHERE "key" = ?`, newKey).Scan(&taken); err != nil {
			return set, err
		}
		if taken != 0 {
			return set, conflict("Permission Set already exists: " + newKey)
		}
	}
	if expected != "" && expected != set.Revision {
		return set, conflict("The Permission Set changed. Reload it before saving.")
	}
	*affected, err = assignedSubjects(ctx, tx, key)
	if err != nil {
		return set, err
	}
	if len(input.Title) != 0 {
		set.Title = title
	}
	set.Key, set.Revision = newKey, uuid.NewString()
	set.summarize(p)
	grants, err := json.Marshal(set.Grants)
	if err != nil {
		return set, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE "authorization_permission_sets" SET "key" = ?, "revision" = ?, "title" = ?, "grants" = ?, "updated_at" = ? WHERE "key" = ?`, newKey, set.Revision, nullableTitle(set.Title), string(grants), h.timestamp(), key); err != nil {
		if duplicateKey(err) {
			err = conflict("Permission Set already exists: " + newKey)
		}
		return set, err
	}
	if newKey != key {
		_, err = tx.ExecContext(ctx, `UPDATE "authorization_permission_set_assignments" SET "permission_set_key" = ? WHERE "permission_set_key" = ?`, newKey, key)
	}
	return set, err
}

func (h *handler) deleteSet(ctx context.Context, tx *sql.Tx, key string, affected *[]authorization.Subject) (*struct{}, error) {
	result, err := tx.ExecContext(ctx, `DELETE FROM "authorization_permission_sets" WHERE "key" = ?`, key)
	if err != nil {
		return nil, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, missing(key)
	}
	*affected, err = assignedSubjects(ctx, tx, key)
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM "authorization_permission_set_assignments" WHERE "permission_set_key" = ?`, key)
	return nil, err
}

func (h *handler) create(w http.ResponseWriter, r request) error {
	var input setInput
	if err := readInput(r.Body, &input); err != nil {
		return err
	}
	if len(input.ExpectedRevision) != 0 {
		return badField("expectedRevision", "Unrecognized field.")
	}
	ctx := r.Context()
	set := permissionSet{Revision: uuid.NewString()}
	var err error
	if set.Key, err = nonempty(input.Key, "key"); err != nil {
		return err
	}
	if set.Title, err = titleInput(input.Title); err != nil {
		return err
	}
	if set.Grants, err = h.grants(ctx, h.db, input.Grants); err != nil {
		return err
	}
	p, err := h.protection(ctx, h.db, set.Key)
	if err != nil {
		return err
	}
	if err := assertWritable(set.Key, "create", p); err != nil {
		return err
	}
	return submit(h, w, r, http.StatusCreated, input, nil, func(tx *sql.Tx) (permissionSet, error) {
		return h.insertSet(ctx, tx, set)
	})
}

func (h *handler) update(w http.ResponseWriter, r request) error {
	var input setInput
	if err := readInput(r.Body, &input); err != nil {
		return err
	}
	ctx, key := r.Context(), r.PathValue("key")
	newKey, expected := key, ""
	var err error
	if len(input.Key) != 0 {
		if newKey, err = nonempty(input.Key, "key"); err != nil {
			return err
		}
	}
	if len(input.ExpectedRevision) != 0 {
		if expected, err = nonempty(input.ExpectedRevision, "expectedRevision"); err != nil {
			return err
		}
	}
	title, err := titleInput(input.Title)
	if err != nil {
		return err
	}
	var affected []authorization.Subject
	return submit(h, w, r, http.StatusOK, input, &affected, func(tx *sql.Tx) (permissionSet, error) {
		if err := h.lockSet(ctx, tx, key); err != nil {
			return permissionSet{}, err
		}
		set, err := findSet(ctx, tx, key)
		if err != nil {
			return set, err
		}
		return h.updateSet(ctx, tx, key, set, input, title, newKey, expected, &affected)
	})
}

func (h *handler) remove(w http.ResponseWriter, r request) error {
	ctx, key := r.Context(), r.PathValue("key")
	p, err := h.protection(ctx, h.db, key)
	if err != nil {
		return err
	}
	if err := assertWritable(key, "delete", p); err != nil {
		return err
	}
	var affected []authorization.Subject
	return submit(h, w, r, http.StatusNoContent, map[string]string{"key": key}, &affected, func(tx *sql.Tx) (*struct{}, error) {
		return h.deleteSet(ctx, tx, key, &affected)
	})
}

func (h *handler) timestamp() any {
	now := time.Now().UTC().Truncate(time.Millisecond)
	if database.IsPostgres(h.db) || database.IsMySQL(h.db) || database.IsOracle(h.db) {
		return now
	}
	return now.Format("2006-01-02T15:04:05.000")
}

func (h *handler) lockSet(ctx context.Context, tx *sql.Tx, key string) error {
	if !database.IsPostgres(h.db) && !database.IsMySQL(h.db) && !database.IsOracle(h.db) {
		return nil
	}
	var locked string
	err := tx.QueryRowContext(ctx, `SELECT "key" FROM "authorization_permission_sets" WHERE "key" = ? FOR UPDATE`, key).Scan(&locked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

func nullableTitle(title json.RawMessage) any {
	if title == nil {
		return nil
	}
	return string(title)
}
