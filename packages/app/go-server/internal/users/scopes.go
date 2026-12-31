package users

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
)

type scopePerson struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Username *string `json:"username,omitempty"`
	Email    string  `json:"email"`
}

type scopeType struct {
	Key      string `json:"key"`
	Title    string `json:"title"`
	TitleKey string `json:"titleI18nKey"`
	TitleNS  string `json:"titleI18nNs"`
}

func (h *handler) scopeRoutes(mux *http.ServeMux) {
	h.route(mux, "GET /api/users/scopes/types", "view", h.scopeTypes)
	h.route(mux, "GET /api/users/scopes/candidates", "view", h.scopeCandidates)
	h.route(mux, "POST /api/users/scopes/resolve", "view", h.resolveScope)
}

func (h *handler) scopeTypes(w http.ResponseWriter, r request) error {
	if _, err := r.policy("view"); err != nil {
		return err
	}
	items := []scopeType{
		{"users", "Specific users", "userScopes.types.users", "@nocobase/app-plugin-users"},
		{"role", "Users with a role", "userScopes.types.role", "@nocobase/app-plugin-users"},
	}
	if h.options.Departments != nil {
		items = append(items, departmentScopeTypes...)
	}
	return writeJSON(w, http.StatusOK, map[string]any{"data": items, "meta": map[string]int{"total": len(items)}})
}

func (h *handler) scopePeople(ctx context.Context, q queryer, policy authorization.RecordPolicy, enabled bool, ids []string) ([]scopePerson, error) {
	if len(ids) == 0 {
		return []scopePerson{}, nil
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	where := ` WHERE ` + livePeople
	if enabled {
		where += ` AND u."disabled_at" IS NULL`
	}
	args := []any{string(encoded)}
	if !policy.All {
		visible, err := json.Marshal(policy.IDs)
		if err != nil {
			return nil, err
		}
		args = append(args, string(visible))
		where += ` AND u."id" IN (SELECT value FROM ` + h.jsonList() + ` visible_ids)`
	}
	return queryScopePeople(ctx, q, ` FROM `+h.jsonList()+` ids JOIN "user" u ON u."id"=ids.value`+where+` ORDER BY ids.position`, args...)
}

func queryScopePeople(ctx context.Context, q queryer, suffix string, args ...any) ([]scopePerson, error) {
	rows, err := q.QueryContext(ctx, `SELECT u."id",u."name",u."username",u."email"`+suffix, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	people := []scopePerson{}
	for rows.Next() {
		var person scopePerson
		if err := rows.Scan(&person.ID, &person.Name, &person.Username, &person.Email); err != nil {
			return nil, err
		}
		people = append(people, person)
	}
	return people, rows.Err()
}

func (h *handler) scopeCandidates(w http.ResponseWriter, r request) error {
	policy, err := r.policy("view")
	if err != nil {
		return err
	}
	page, err := pagination(r.Request, "page", 1)
	if err != nil {
		return err
	}
	size, err := pagination(r.Request, "pageSize", 20)
	if err != nil {
		return err
	}
	if size > 100 {
		return invalid("pageSize", "Expected at most 100.")
	}
	query := r.URL.Query()
	search, rawIDs := strings.TrimSpace(query.Get("q")), query.Get("ids")
	if stringLength(search) > 200 {
		return invalid("q", "Expected at most 200 characters.")
	}
	if stringLength(rawIDs) > 4000 {
		return invalid("ids", "Expected at most 4000 characters.")
	}
	ctx := r.Context()
	people := []scopePerson{}
	var total int64
	if query.Has("ids") {
		ids := make([]string, 0, 100)
		seen := make(map[string]bool)
		for _, item := range strings.Split(rawIDs, ",") {
			id := strings.TrimSpace(item)
			if id != "" && !seen[id] {
				seen[id] = true
				ids = append(ids, id)
				if len(ids) == 100 {
					break
				}
			}
		}
		people, err = h.scopePeople(ctx, h.db, policy, true, ids)
		if err != nil {
			return err
		}
		page, size, total = 1, 100, int64(len(people))
	} else {
		where := ` FROM "user" u WHERE ` + livePeople + ` AND u."disabled_at" IS NULL`
		var args []any
		if !policy.All {
			ids, err := json.Marshal(policy.IDs)
			if err != nil {
				return err
			}
			where += ` AND u."id" IN (SELECT value FROM ` + h.jsonList() + ` visible_ids)`
			args = append(args, string(ids))
		}
		if search != "" {
			where += searchPerson
			args = searchArgs(args, search)
		}
		tx, err := h.beginRead(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := tx.QueryRowContext(ctx, `SELECT count(*)`+where, args...).Scan(&total); err != nil {
			return err
		}
		if offset := (page - 1) * size; offset < total {
			limit, args := h.pageArgs(args, size, offset)
			people, err = queryScopePeople(ctx, tx, where+` ORDER BY u."name", u."id"`+limit, args...)
			if err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return writeJSON(w, http.StatusOK, map[string]any{"data": people, "meta": map[string]int64{"page": page, "pageSize": size, "total": total}})
}

type scopeCondition struct {
	Type   string          `json:"type"`
	Params json.RawMessage `json:"params"`
}

type scopeTraceStep struct {
	Label   scopeTraceText  `json:"label"`
	Note    *scopeTraceText `json:"note,omitempty"`
	Users   *[]namedPerson  `json:"users,omitempty"`
	userIDs []string
}

type scopeTraceText struct {
	Text   string          `json:"text"`
	Key    string          `json:"i18nKey,omitempty"`
	NS     string          `json:"i18nNs,omitempty"`
	Values *map[string]any `json:"values,omitempty"`
}

type namedPerson struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type scopeAnswer struct {
	ids   []string
	trace []scopeTraceStep
}

func scopeError(index int, reason, field, message string) error {
	return fieldError(apierror.InvalidArgument, "users", reason, fmt.Sprintf("conditions.%d.%s", index, field), message)
}

func validStrings(values []string, limit int) bool {
	if len(values) == 0 || len(values) > limit {
		return false
	}
	for _, v := range values {
		if v == "" {
			return false
		}
	}
	return true
}

func (h *handler) resolveCondition(ctx context.Context, q queryer, index int, cond scopeCondition, subject string, policy authorization.RecordPolicy) (scopeAnswer, error) {
	var result scopeAnswer
	params := cond.Params
	if params == nil || string(params) == "null" {
		params = json.RawMessage(`{}`)
	}
	wrongParams := func(field string) error {
		return scopeError(index, "INVALID_USER_SCOPE_PARAMS", field, fmt.Sprintf("Invalid parameters for user scope type %q.", cond.Type))
	}
	switch cond.Type {
	case "users":
		var input struct {
			IDs []string `json:"userIds"`
		}
		if decodeFields(params, &input) != nil || !validStrings(input.IDs, 500) {
			return result, wrongParams("params.userIds")
		}
		result.ids = input.IDs
	case "role":
		var input struct {
			Scope    string          `json:"scope"`
			Roles    []string        `json:"roles"`
			Multiple json.RawMessage `json:"multiple"`
		}
		if decodeFields(params, &input) != nil || input.Scope == "" {
			return result, wrongParams("params.scope")
		}
		if !validStrings(input.Roles, 100) || (string(input.Multiple) == "false" && len(input.Roles) != 1) {
			return result, wrongParams("params.roles")
		}
		if input.Multiple != nil && string(input.Multiple) != "false" && string(input.Multiple) != "true" {
			return result, wrongParams("params.multiple")
		}
		if input.Scope != "app" {
			return result, scopeError(index, "USER_SCOPE_REFERENCE_NOT_FOUND", "params.scope", fmt.Sprintf("Role scope %q does not exist.", input.Scope))
		}
		for i, role := range input.Roles {
			if err := validateRole(ctx, q, role); err != nil {
				if apierror.ToError(err).HTTPStatus() == http.StatusBadRequest {
					return result, scopeError(index, "USER_SCOPE_REFERENCE_NOT_FOUND", fmt.Sprintf("params.roles.%d", i), fmt.Sprintf("Role %q no longer exists.", role))
				}
				return result, err
			}
		}
		roleIDs, err := json.Marshal(input.Roles)
		if err != nil {
			return result, err
		}
		rows, err := q.QueryContext(ctx, `SELECT a."subject_id" FROM `+h.jsonList()+` roles
			JOIN "authorization_permission_set_assignments" a ON a."permission_set_key"=roles.value AND a."subject_type"='user'
			ORDER BY roles.position, a."id"`, string(roleIDs))
		if err != nil {
			return result, err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return result, err
			}
			result.ids = append(result.ids, id)
		}
		return result, rows.Err()
	default:
		if h.options.Departments != nil && strings.HasPrefix(cond.Type, "department.") {
			if directory, ok := h.options.Departments.(interface {
				ResolveDepartmentCondition(context.Context, string, json.RawMessage, string, authorization.RecordPolicy) (json.RawMessage, error)
			}); ok {
				raw, err := directory.ResolveDepartmentCondition(ctx, cond.Type, params, subject, policy)
				if err != nil {
					return result, err
				}
				var answer struct {
					UserIDs []string
					Problem *struct{ Code, Field, Message string }
					Trace   []struct {
						Label   scopeTraceText
						Note    *scopeTraceText
						UserIDs []string
					}
				}
				if err := json.Unmarshal(raw, &answer); err != nil {
					return result, err
				}
				if p := answer.Problem; p != nil {
					return result, scopeError(index, p.Code, p.Field, p.Message)
				}
				result.ids = answer.UserIDs
				for _, step := range answer.Trace {
					result.trace = append(result.trace, scopeTraceStep{Label: step.Label, Note: step.Note, userIDs: step.UserIDs})
				}
				return result, nil
			}
			return h.departmentCondition(ctx, index, cond.Type, params, subject, wrongParams)
		}
		return result, scopeError(index, "USER_SCOPE_TYPE_NOT_FOUND", "type", fmt.Sprintf("User scope type %q is not registered.", cond.Type))
	}
	return result, nil
}

func (h *handler) resolveScope(w http.ResponseWriter, r request) error {
	view, err := r.policy("view")
	if err != nil {
		return err
	}
	var body struct {
		Conditions  []scopeCondition `json:"conditions"`
		PreviewSize json.RawMessage  `json:"previewSize"`
		SubjectID   json.RawMessage  `json:"subjectId"`
	}
	if err := decodeObject(w, r.Request, &body); err != nil {
		return err
	}
	if body.Conditions == nil || len(body.Conditions) > 50 {
		return invalid("conditions", "Expected an array of at most 50 conditions.")
	}
	preview := 20
	if body.PreviewSize != nil {
		if string(body.PreviewSize) == "null" || json.Unmarshal(body.PreviewSize, &preview) != nil || preview < 0 || preview > 100 {
			return invalid("previewSize", "Expected an integer between 0 and 100.")
		}
	}
	ctx, subject := r.Context(), r.actor
	if body.SubjectID != nil {
		subject, err = textField(body.SubjectID, "subjectId", false)
		if err != nil {
			return err
		}
		if subject == "" {
			return invalid("subjectId", "Expected a nonempty string.")
		}
		if !view.Allows(subject) {
			return usersError(apierror.NotFoundStatus, "USER_NOT_FOUND", "User not found.")
		}
		var found string
		err := h.db.QueryRowContext(ctx, `SELECT u."id" FROM "user" u WHERE `+livePeople+` AND u."id"=?`, subject).Scan(&found)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err != nil || found != subject {
			return usersError(apierror.NotFoundStatus, "USER_NOT_FOUND", "User not found.")
		}
		if subject != r.actor {
			edit, err := r.policy("edit")
			if err != nil {
				return err
			}
			if !edit.Allows(subject) {
				return domainError(apierror.PermissionDenied, "authorization", "USER_ACTION_DENIED", "You cannot perform this action on this account.")
			}
		}
	}
	answers := make([]scopeAnswer, len(body.Conditions))
	seen := make(map[string]bool)
	var ordered []string
	for i, cond := range body.Conditions {
		if cond.Type == "" {
			return invalid(fmt.Sprintf("conditions.%d.type", i), "Expected a nonempty string.")
		}
		answer, err := h.resolveCondition(ctx, h.db, i, cond, subject, view)
		if err != nil {
			return err
		}
		answers[i] = answer
		for _, id := range answer.ids {
			if !seen[id] {
				seen[id] = true
				ordered = append(ordered, id)
			}
		}
	}
	people, err := h.scopePeople(ctx, h.db, view, true, ordered)
	if err != nil {
		return err
	}
	byID := make(map[string]scopePerson, len(people))
	ids := make([]string, 0, len(people))
	for _, person := range people {
		byID[person.ID] = person
		ids = append(ids, person.ID)
	}
	var namedSubject *namedPerson
	if view.Allows(subject) {
		var person namedPerson
		err := h.db.QueryRowContext(ctx, `SELECT u."id",u."name" FROM "user" u WHERE `+livePeople+` AND u."id"=?`, subject).Scan(&person.ID, &person.Name)
		if err == nil {
			namedSubject = &person
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	traces := []map[string]any{}
	for i, answer := range answers {
		if len(answer.trace) == 0 {
			continue
		}
		found := namesOf(answer.ids, byID)
		if !view.All && len(found) == 0 {
			traces = append(traces, map[string]any{"condition": i, "steps": []scopeTraceStep{}, "total": 0, "users": []namedPerson{}, "withheld": true})
			continue
		}
		for j := range answer.trace {
			if traceIDs := answer.trace[j].userIDs; traceIDs != nil {
				named, err := h.scopePeople(ctx, h.db, view, false, traceIDs)
				if err != nil {
					return err
				}
				list := make([]namedPerson, 0, len(named))
				for _, p := range named {
					list = append(list, namedPerson{p.ID, p.Name})
				}
				answer.trace[j].Users = &list
			}
		}
		traces = append(traces, map[string]any{"condition": i, "steps": answer.trace, "total": len(found), "users": found[:min(preview, len(found))]})
	}
	return dataResponse(w, http.StatusOK, map[string]any{"userIds": ids, "total": len(ids), "users": people[:min(preview, len(people))], "subject": namedSubject, "traces": traces})
}

func namesOf(ids []string, visible map[string]scopePerson) []namedPerson {
	out := []namedPerson{}
	seen := make(map[string]bool)
	for _, id := range ids {
		if person, ok := visible[id]; ok && !seen[id] {
			seen[id] = true
			out = append(out, namedPerson{person.ID, person.Name})
		}
	}
	return out
}
