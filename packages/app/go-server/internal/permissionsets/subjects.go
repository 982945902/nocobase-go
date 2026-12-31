package permissionsets

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/organization"
)

type subjectOption struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
}

func (h *handler) secondSegment(w http.ResponseWriter, r request) error {
	first, second := r.PathValue("key"), r.PathValue("child")
	switch {
	case first == "subjects":
		r.SetPathValue("type", second)
		return h.listSubjects(w, r)
	case second == "assignments":
		return h.listAssignments(w, r)
	default:
		apierror.NotFound(w, r.Request)
		return nil
	}
}

// ListSubjects uses the workspace's user directory and its caller record policy.
func ListSubjects(w http.ResponseWriter, r *http.Request, db *sql.DB, permissions *authorization.Permissions, organizationEnabled ...bool) error {
	return (&handler{db: db, organization: enabled(organizationEnabled)}).listSubjects(w, request{Request: r, permissions: permissions})
}

// ResolveSubjects resolves labels using the same directory and record policy.
func ResolveSubjects(w http.ResponseWriter, r *http.Request, db *sql.DB, permissions *authorization.Permissions, organizationEnabled ...bool) error {
	return (&handler{db: db, organization: enabled(organizationEnabled)}).resolveSubjects(w, request{Request: r, permissions: permissions})
}

func enabled(flags []bool) bool { return len(flags) > 0 && flags[0] }

func (h *handler) listSubjects(w http.ResponseWriter, r request) error {
	kind := r.PathValue("type")
	if err := h.directoryType(kind); err != nil {
		return err
	}
	page, err := pageValue(r.Request, "page", 1, 0)
	if err != nil {
		return err
	}
	size, err := pageValue(r.Request, "pageSize", 20, 100)
	if err != nil {
		return err
	}
	return h.subjectDirectory(w, r, kind, page, size, nil)
}

func (h *handler) resolveSubjects(w http.ResponseWriter, r request) error {
	var input struct {
		IDs []string `json:"ids"`
	}
	if err := readInput(r.Body, &input); err != nil {
		return err
	}
	if input.IDs == nil || len(input.IDs) > 100 {
		return badField("ids", "Expected an array of up to 100 non-empty strings.")
	}
	for _, id := range input.IDs {
		if id == "" {
			return badField("ids", "Expected non-empty ids.")
		}
	}
	kind := r.PathValue("type")
	if err := h.directoryType(kind); err != nil {
		return err
	}
	return h.subjectDirectory(w, r, kind, 0, 0, input.IDs)
}

func (h *handler) directoryType(kind string) error {
	if kind == authorization.UserPrincipal || (h.organization && kind == organization.DepartmentSubject) {
		return nil
	}
	return fault(apierror.NotFoundStatus, "UNKNOWN_SUBJECT_TYPE", fmt.Sprintf("No subject directory is registered for subject type %s.", kind))
}

func pageValue(r *http.Request, key string, fallback, maximum int64) (int64, error) {
	query := r.URL.Query()
	if !query.Has(key) {
		return fallback, nil
	}
	value, err := strconv.ParseInt(query.Get(key), 10, 64)
	if err != nil || value < 1 || maximum != 0 && value > maximum {
		return 0, badField(key, "Expected a valid page or page size.")
	}
	return value, nil
}

func (h *handler) subjectDirectory(w http.ResponseWriter, r request, kind string, page, size int64, ids []string) error {
	data, total, err := Directory(r.Context(), h.db, r.permissions, h.organization, kind, r.URL.Query().Get("q"), page, size, ids)
	if err != nil {
		return err
	}
	var meta map[string]int64
	if ids == nil {
		meta = map[string]int64{"page": page, "pageSize": size, "total": total}
	}
	return respond(w, http.StatusOK, data, meta)
}

// Directory resolves a selection or lists one page under the caller's record policy.
func Directory(ctx context.Context, db *sql.DB, permissions *authorization.Permissions, org bool, kind, search string, page, size int64, ids []string) (any, int64, error) {
	h := &handler{db: db, organization: org}
	if err := h.directoryType(kind); err != nil {
		return nil, 0, err
	}
	if ids == nil && (page < 1 || size < 1 || size > 100) || len(ids) > 100 {
		return nil, 0, badField("ids", "Invalid subject selection.")
	}
	if kind == organization.DepartmentSubject {
		if ids != nil {
			items, err := organization.ResolveDepartmentSubjects(ctx, db, ids)
			return items, 0, err
		}
		items, n, err := organization.ListDepartmentSubjects(ctx, db, search, int(page), int(size))
		return items, int64(n), err
	}
	policy, err := permissions.Policy(ctx, authorization.ActionAccess("users", "view"))
	if err != nil {
		return nil, 0, err
	}
	where := ` WHERE "kind" = 'person' AND "deleted_at" IS NULL`
	var args []any
	addIDs := func(ids []string) error {
		encoded, err := json.Marshal(ids)
		if err != nil {
			return err
		}
		if database.IsMySQL(h.db) {
			where += ` AND CAST("id" AS BINARY) IN (SELECT CAST(value AS BINARY) FROM JSON_TABLE(?, '$[*]' COLUMNS (value VARCHAR(255) PATH '$')) AS entries)`
		} else if database.IsOracle(h.db) {
			where += ` AND "id" IN (SELECT value FROM JSON_TABLE(?, '$[*]' COLUMNS (value VARCHAR2(255) PATH '$')))`
		} else if database.IsPostgres(h.db) {
			where += ` AND "id" IN (SELECT value FROM jsonb_array_elements_text(CAST(? AS jsonb)))`
		} else {
			where += ` AND "id" IN (SELECT value FROM json_each(?))`
		}
		args = append(args, string(encoded))
		return nil
	}
	if !policy.All {
		if err := addIDs(policy.IDs); err != nil {
			return nil, 0, err
		}
	}
	if ids != nil {
		if err := addIDs(ids); err != nil {
			return nil, 0, err
		}
	} else {
		where += ` AND "disabled_at" IS NULL`
		if search := strings.TrimSpace(search); search != "" {
			if database.IsPostgres(h.db) {
				where += ` AND (strpos(lower("name"), lower(?)) > 0 OR strpos(lower("username"), lower(?)) > 0 OR strpos(lower("email"), lower(?)) > 0)`
			} else {
				where += ` AND (instr(lower("name"), lower(?)) > 0 OR instr(lower("username"), lower(?)) > 0 OR instr(lower("email"), lower(?)) > 0)`
			}
			args = append(args, search, search, search)
		}
	}
	tx, err := h.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: !database.IsOracle(h.db)})
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	data := make([]subjectOption, 0)
	var count int64
	stmt := `SELECT "id", "name", COALESCE(NULLIF("email", ''), "username", '') FROM "user"` + where + ` ORDER BY "created_at" DESC, "id"`
	if ids == nil {
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM "user"`+where, args...).Scan(&count); err != nil {
			return nil, 0, err
		}
		if count == 0 || page-1 > (count-1)/size {
			return data, count, nil
		}
		if database.IsOracle(h.db) {
			stmt += ` OFFSET ? ROWS FETCH NEXT ? ROWS ONLY`
			args = append(args, (page-1)*size, size)
		} else {
			stmt += ` LIMIT ? OFFSET ?`
			args = append(args, size, (page-1)*size)
		}
	}
	rows, err := tx.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var item subjectOption
		var description sql.NullString
		if err := rows.Scan(&item.ID, &item.Title, &description); err != nil {
			return nil, 0, err
		}
		item.Description = description.String
		data = append(data, item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	return data, count, nil
}
