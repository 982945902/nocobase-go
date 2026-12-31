package users

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/scrypt"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authentication"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/submission"
)

func (h *handler) optionsRoute(w http.ResponseWriter, r request) error {
	ctx := r.Context()
	if _, err := r.policy("view"); err != nil {
		return err
	}
	roles, err := availableRoles(ctx, h.db, h.authz.RootPermissionSet())
	if err != nil {
		return err
	}
	var defaultAccess bool
	if err := h.db.QueryRowContext(ctx, h.booleanQuery(`EXISTS (SELECT 1 FROM "authorization_permission_set_assignments"
		WHERE "subject_type" = 'authenticated' AND "subject_id" = '*')`)).Scan(&defaultAccess); err != nil {
		return err
	}
	password, err := h.passwordPolicy(ctx)
	if err != nil {
		return err
	}
	return dataResponse(w, http.StatusOK, map[string]any{
		"deletionEnabled": false, "passwordPolicy": password,
		"roleScopes": []any{map[string]any{"key": "app", "label": "Roles", "labelI18nKey": "page.roles", "labelI18nNs": "@nocobase/app-plugin-users",
			"selection": "multiple", "defaultValue": []string{"member"}, "requiredOnCreate": false,
			"hasAuthenticatedDefaultAccess": defaultAccess, "options": roles}},
	})
}

func (h *handler) get(w http.ResponseWriter, r request) error {
	policy, err := r.policy("view")
	if err != nil {
		return err
	}
	id := r.PathValue("userId")
	if !policy.Allows(id) {
		return userNotFound(id)
	}
	user, err := h.fetchUser(r.Context(), h.db, id)
	if err != nil {
		return err
	}
	return dataResponse(w, http.StatusOK, userView(r, user))
}

func pagination(r *http.Request, key string, fallback int64) (int64, error) {
	if !r.URL.Query().Has(key) {
		return fallback, nil
	}
	value, err := strconv.ParseFloat(strings.TrimSpace(r.URL.Query().Get(key)), 64)
	if err != nil || math.IsNaN(value) || value < 1 || value > 9007199254740991 || math.Trunc(value) != value {
		return 0, invalid(key, "Expected a positive integer.")
	}
	return int64(value), nil
}

func (h *handler) list(w http.ResponseWriter, r request) error {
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
	size = min(size, 100)
	query := r.URL.Query()
	where := ` WHERE ` + livePeople
	var args []any
	if !policy.All {
		ids, err := json.Marshal(policy.IDs)
		if err != nil {
			return err
		}
		where += ` AND u."id" IN (SELECT value FROM ` + h.jsonList() + ` ids)`
		args = append(args, string(ids))
	}
	if search := strings.TrimSpace(query.Get("q")); search != "" {
		where += searchPerson
		args = searchArgs(args, search)
	}
	if query.Has("status") {
		switch query.Get("status") {
		case "enabled":
			where += ` AND u."disabled_at" IS NULL`
		case "disabled":
			where += ` AND u."disabled_at" IS NOT NULL`
		default:
			return invalid("status", "Expected enabled or disabled.")
		}
	}
	scope, role := query.Get("roleScope"), query.Get("role")
	if (query.Has("roleScope") && scope == "") || (query.Has("role") && role == "") {
		return invalid("role", "Expected a nonempty role scope or role.")
	}
	sortField, direction := `u."created_at"`, "DESC"
	if query.Has("order") && query.Get("order") != "asc" && query.Get("order") != "desc" {
		return invalid("order", "Expected asc or desc.")
	}
	if query.Has("sort") {
		switch query.Get("sort") {
		case "name":
			sortField, direction = `u."name"`, "ASC"
		case "email":
			sortField, direction = `u."email"`, "ASC"
		case "createdAt":
		default:
			return invalid("sort", "Expected name, email or createdAt.")
		}
		if query.Has("order") {
			direction = strings.ToUpper(query.Get("order"))
		}
	}
	ctx := r.Context()
	tx, err := h.beginRead(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if scope != "" || role != "" {
		if scope == "" || role == "" {
			return usersError(apierror.InvalidArgument, "INVALID_ROLE_SCOPE_VALUE", "Role filtering requires both roleScope and role")
		}
		if scope != "app" {
			return unknownScope(scope, apierror.InvalidArgument)
		}
		if err := validateRole(ctx, tx, role); err != nil {
			return err
		}
		where += ` AND EXISTS (SELECT 1 FROM "authorization_permission_set_assignments" a
		 WHERE a."subject_type"='user' AND a."subject_id"=u."id" AND a."permission_set_key"=?)`
		args = append(args, role)
	}
	var total int64
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM "user" u`+where, args...).Scan(&total); err != nil {
		return err
	}
	users := []managedUser{}
	if offset := (page - 1) * size; offset < total {
		limit, args := h.pageArgs(args, size, offset)
		rows, err := tx.QueryContext(ctx, `SELECT `+userColumns+` FROM "user" u`+where+` ORDER BY `+sortField+` `+direction+`, u."id" ASC`+limit, args...)
		if err != nil {
			return err
		}
		ids := make([]string, 0, size)
		for rows.Next() {
			u, err := scanUser(rows)
			if err != nil {
				rows.Close()
				return err
			}
			users, ids = append(users, u), append(ids, u.ID)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		roles, err := h.rolesFor(ctx, tx, ids)
		if err != nil {
			return err
		}
		for i := range users {
			users[i].RoleScopes = map[string][]string{"app": roles[users[i].ID]}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	var data any = users
	if r.permissions.IsCredential() {
		views := make([]any, 0, len(users))
		for _, user := range users {
			views = append(views, userView(r, user))
		}
		data = views
	}
	return writeJSON(w, http.StatusOK, map[string]any{"data": data, "meta": map[string]int64{"page": page, "pageSize": size, "total": total}})
}

func userView(r request, user managedUser) any {
	if !r.permissions.IsCredential() {
		return user
	}
	view := map[string]any{"id": user.ID, "name": user.Name, "email": user.Email, "emailVerified": user.EmailVerified,
		"disabledAt": user.DisabledAt, "createdAt": user.CreatedAt, "updatedAt": user.UpdatedAt, "roleScopes": user.RoleScopes}
	if user.Username != nil {
		view["username"] = *user.Username
	}
	return view
}

func submissionKey(r request) (string, error) {
	key := r.Header.Get("Idempotency-Key")
	if key == "" {
		return "", usersError(apierror.InvalidArgument, "OPERATION_KEY_REQUIRED", "Standard writes require an Idempotency-Key header.")
	}
	return key, nil
}

func jsonString(value any) ([]byte, error) {
	var text bytes.Buffer
	encoder := json.NewEncoder(&text)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(value)
	return bytes.TrimSuffix(text.Bytes(), []byte{'\n'}), err
}

func commitPassword(input map[string]any, key, principal, operation string) error {
	if password, ok := input["password"].(string); ok {
		salt, err := jsonString([]string{"users.password.v1", principal, operation, key})
		if err != nil {
			return err
		}
		encoded, err := jsonString(password)
		if err != nil {
			return err
		}
		commitment, err := scrypt.Key(encoded, salt, 16384, 8, 1, 32)
		if err != nil {
			return err
		}
		input["password"] = map[string]string{"scrypt": hex.EncodeToString(commitment)}
	}
	return nil
}

func (h *handler) submit(w http.ResponseWriter, r request, status int, input map[string]any, replay func(*managedUser) error, perform func(*sql.Tx) (*managedUser, error)) error {
	key, err := submissionKey(r)
	if err != nil {
		return err
	}
	if r.actor == "" || r.permissions.Principal().Type != authorization.UserPrincipal {
		return usersError(apierror.PermissionDenied, "PRINCIPAL_REQUIRED", "An authenticated principal is required.")
	}
	principal := h.options.AppName + ":" + r.actor
	operation := r.Method + " " + strings.TrimRight(h.options.PublicBasePath, "/") + r.URL.EscapedPath()
	if err := commitPassword(input, key, principal, operation); err != nil {
		return err
	}
	data, replayed, err := submission.Execute(r.Context(), h.db, key, principal, operation, input, replay, perform)
	if err != nil {
		return err
	}
	w.Header().Set("Idempotency-Replayed", strconv.FormatBool(replayed))
	if !replayed && data != nil {
		scopes, _ := input["roleScopes"].(map[string][]string)
		if len(scopes) > 0 || r.Method == http.MethodPut {
			h.authz.NotifyUserPermissionsChanged(data.ID)
		}
	}
	if !replayed && h.options.DisconnectUser != nil {
		path := r.URL.Path
		if strings.HasSuffix(path, "/disable") || strings.HasSuffix(path, "/revokeSessions") || strings.HasSuffix(path, "/resetPassword") {
			h.options.DisconnectUser(r.PathValue("userId"))
		}
	}
	if status == http.StatusNoContent {
		w.WriteHeader(status)
		return nil
	}
	return dataResponse(w, status, userView(r, *data))
}

func (h *handler) requireTarget(ctx context.Context, q queryer, id string, visibility authorization.RecordPolicy, policies ...authorization.RecordPolicy) error {
	query := `SELECT u."id" FROM "user" u WHERE ` + livePeople + ` AND u."id"=?`
	if _, writing := q.(*sql.Tx); writing && (h.postgres || h.mysql || h.oracle) {
		query += ` FOR UPDATE`
	}
	var found string
	err := q.QueryRowContext(ctx, query, id).Scan(&found)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if err == sql.ErrNoRows || found != id {
		return usersError(apierror.NotFoundStatus, "USER_NOT_FOUND", "User not found.")
	}
	for _, policy := range policies {
		if !policy.Allows(id) {
			if !visibility.Allows(id) {
				return usersError(apierror.NotFoundStatus, "USER_NOT_FOUND", "User not found.")
			}
			return domainError(apierror.PermissionDenied, "authorization", "USER_ACTION_DENIED", "You cannot perform this action on this account.")
		}
	}
	return nil
}

func (h *handler) replayTarget(r request, id string, view authorization.RecordPolicy, policies []authorization.RecordPolicy, actions ...string) error {
	if !view.Allows(id) {
		return userNotFound(id)
	}
	if err := h.requireTarget(r.Context(), h.db, id, authorization.RecordPolicy{}, policies...); err != nil {
		return err
	}
	for _, action := range actions {
		if err := h.assertAdminister(r.Context(), h.db, id, r.actor, action); err != nil {
			return err
		}
	}
	return nil
}

type profileInput struct {
	Name       json.RawMessage `json:"name"`
	Username   json.RawMessage `json:"username"`
	Email      json.RawMessage `json:"email"`
	RoleScopes json.RawMessage `json:"roleScopes"`
}

type createInput struct {
	profileInput
	Password json.RawMessage `json:"password"`
}

type profile struct {
	name, username, email *string
	usernameSet           bool
	roles                 map[string][]string
	input                 map[string]any
}

func textField(raw json.RawMessage, field string, trim bool) (string, error) {
	var text *string
	if json.Unmarshal(raw, &text) != nil || text == nil {
		return "", invalid(field, "Expected a string.")
	}
	if trim {
		*text = strings.TrimSpace(*text)
		if *text == "" {
			return "", apierror.InvalidInput([]apierror.InputIssue{{Path: []any{field}, Code: "too_small", Message: "Too small: expected string to have >=1 characters"}})
		}
	}
	return *text, nil
}

func parseProfile(body profileInput, creating bool) (profile, error) {
	p := profile{usernameSet: body.Username != nil, input: make(map[string]any)}
	for _, field := range []struct {
		name string
		raw  json.RawMessage
		into **string
	}{
		{"name", body.Name, &p.name}, {"email", body.Email, &p.email}, {"username", body.Username, &p.username},
	} {
		if field.raw == nil && (!creating || field.name == "username") {
			continue
		}
		if field.name == "username" && !creating && string(field.raw) == "null" {
			p.input[field.name] = nil
			continue
		}
		text, err := textField(field.raw, field.name, true)
		if err != nil {
			return p, err
		}
		p.input[field.name] = text
		if field.name != "name" {
			text = strings.ToLower(text)
		}
		*field.into = &text
	}
	roles, err := readRoleScopes(body.RoleScopes)
	if err != nil {
		return p, err
	}
	p.roles = roles
	if roles != nil {
		p.input["roleScopes"] = roles
	}
	return p, nil
}

func (h *handler) create(w http.ResponseWriter, r request) error {
	if _, err := r.policy("create"); err != nil {
		return err
	}
	assign, err := r.policy("assignRole")
	if err != nil {
		return err
	}
	var body createInput
	if err := decodeObject(w, r.Request, &body); err != nil {
		return err
	}
	p, err := parseProfile(body.profileInput, true)
	if err != nil {
		return err
	}
	password, err := textField(body.Password, "password", true)
	if err != nil {
		return err
	}
	p.input["password"] = password
	passwordLimits, err := h.passwordPolicy(r.Context())
	if err != nil {
		return err
	}
	view, _ := r.policy("view")
	return h.submit(w, r, http.StatusCreated, p.input, func(saved *managedUser) error {
		if saved == nil {
			return fmt.Errorf("user creation receipt has no account")
		}
		var checks []authorization.RecordPolicy
		if len(p.roles) != 0 {
			checks = append(checks, assign)
		}
		return h.replayTarget(r, saved.ID, view, checks)
	}, func(tx *sql.Tx) (*managedUser, error) {
		ctx := r.Context()
		if err := passwordLimits.validate(password); err != nil {
			return nil, err
		}
		if p.username != nil {
			if err := validateUsername(*p.username); err != nil {
				return nil, err
			}
		}
		hash, err := authentication.HashPassword(password)
		if err != nil {
			return nil, err
		}
		id, err := h.insertUser(ctx, tx, *p.name, *p.email, p.username, hash)
		if err != nil {
			return nil, err
		}
		if roles, ok := p.roles["app"]; ok {
			if !assign.Allows(id) {
				return nil, domainError(apierror.PermissionDenied, "authorization", "USER_ACTION_DENIED", "You cannot perform this action on this account.")
			}
			if err := h.replaceRoles(ctx, tx, r.actor, id, roles); err != nil {
				return nil, err
			}
		}
		u, err := h.fetchUser(ctx, tx, id)
		return &u, err
	})
}

func (h *handler) update(w http.ResponseWriter, r request) error {
	ctx, id := r.Context(), r.PathValue("userId")
	if !r.permissions.Can(ctx, authorization.ActionAccess("users", "edit")) && !r.permissions.Can(ctx, authorization.ActionAccess("users", "assignRole")) {
		return userActionDenied()
	}
	var body profileInput
	if err := decodeObject(w, r.Request, &body); err != nil {
		return err
	}
	p, err := parseProfile(body, false)
	if err != nil {
		return err
	}
	var acts []string
	editProfile := p.roles == nil || p.name != nil || p.usernameSet || p.email != nil
	if editProfile {
		acts = append(acts, "edit")
	}
	if p.roles != nil {
		acts = append(acts, "assignRole")
	}
	var policies []authorization.RecordPolicy
	for _, action := range acts {
		policy, err := r.policy(action)
		if err != nil {
			return err
		}
		policies = append(policies, policy)
	}
	view, _ := r.policy("view")
	return h.submit(w, r, http.StatusOK, p.input, func(*managedUser) error {
		return h.replayTarget(r, id, view, policies, acts...)
	}, func(tx *sql.Tx) (*managedUser, error) {
		if err := h.requireTarget(ctx, tx, id, view, policies...); err != nil {
			return nil, err
		}
		if editProfile {
			if err := h.assertAdminister(ctx, tx, id, r.actor, "edit"); err != nil {
				return nil, err
			}
			if err := h.updateProfile(ctx, tx, id, p); err != nil {
				return nil, err
			}
		}
		if roles, ok := p.roles["app"]; ok {
			if err := h.assertAdminister(ctx, tx, id, r.actor, "assignRole"); err != nil {
				return nil, err
			}
			if err := h.replaceRoles(ctx, tx, r.actor, id, roles); err != nil {
				return nil, err
			}
		}
		u, err := h.fetchUser(ctx, tx, id)
		return &u, err
	})
}

func (h *handler) updateProfile(ctx context.Context, tx *sql.Tx, id string, p profile) error {
	var username, email *string
	if err := tx.QueryRowContext(ctx, `SELECT "username", "email" FROM "user" WHERE "id" = ?`, id).Scan(&username, &email); err != nil {
		return err
	}
	if p.usernameSet && p.username != nil && (username == nil || *p.username != *username) {
		if err := validateUsername(*p.username); err != nil {
			return err
		}
		if err := h.checkIdentity(ctx, tx, "username", *p.username, id); err != nil {
			return err
		}
	}
	emailChanged := p.email != nil && *p.email != *email
	if p.email != nil {
		if err := h.checkIdentity(ctx, tx, "email", *p.email, id); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, h.profileUpdateSQL(),
		p.name, p.usernameSet, p.username, p.email, emailChanged, h.storedDate(time.Now()), id)
	return userWriteError(err)
}

func (h *handler) remove(w http.ResponseWriter, r request) error {
	policy, err := r.policy("delete")
	if err != nil {
		return err
	}
	if r.URL.Query().Get("confirm") != "true" {
		return invalid("confirm", "Confirm user deletion with confirm=true.")
	}
	view, _ := r.policy("view")
	return h.submit(w, r, http.StatusNoContent, map[string]any{"confirm": "true"}, nil, func(tx *sql.Tx) (*managedUser, error) {
		if err := h.requireTarget(r.Context(), tx, r.PathValue("userId"), view, policy); err != nil {
			return nil, err
		}
		return nil, usersError(apierror.FailedPrecondition, "USER_DELETION_NOT_CONFIGURED", "User deletion is not configured for this application.")
	})
}

func (h *handler) setRoleScope(w http.ResponseWriter, r request) error {
	policy, err := r.policy("assignRole")
	if err != nil {
		return err
	}
	view, _ := r.policy("view")
	var body struct {
		Value json.RawMessage `json:"value"`
	}
	if err := decodeObject(w, r.Request, &body); err != nil {
		return err
	}
	if body.Value == nil {
		return invalid("value", "Expected a role or role list.")
	}
	scope, id := r.PathValue("scope"), r.PathValue("userId")
	return h.submit(w, r, http.StatusOK, map[string]any{"scope": scope, "value": body.Value}, func(*managedUser) error {
		return h.replayTarget(r, id, view, []authorization.RecordPolicy{policy}, "assignRole")
	}, func(tx *sql.Tx) (*managedUser, error) {
		ctx := r.Context()
		if scope != "app" {
			return nil, unknownScope(scope, apierror.NotFoundStatus)
		}
		roles, err := roleValue(body.Value)
		if err != nil {
			return nil, err
		}
		if err := h.requireTarget(ctx, tx, id, view, policy); err != nil {
			return nil, err
		}
		if err := h.assertAdminister(ctx, tx, id, r.actor, "assignRole"); err != nil {
			return nil, err
		}
		if err := h.replaceRoles(ctx, tx, r.actor, id, roles); err != nil {
			return nil, err
		}
		u, err := h.fetchUser(ctx, tx, id)
		return &u, err
	})
}

func (h *handler) lifecycle(w http.ResponseWriter, r request, action string) error {
	policy, err := r.policy(action)
	if err != nil {
		return err
	}
	view, _ := r.policy("view")
	ctx, id := r.Context(), r.PathValue("userId")
	var input map[string]any
	var password string
	var passwordLimits passwordPolicy
	status := http.StatusNoContent
	if action == "resetPassword" {
		var body struct {
			Password json.RawMessage `json:"password"`
		}
		if err := decodeObject(w, r.Request, &body); err != nil {
			return err
		}
		password, err = textField(body.Password, "password", true)
		if err != nil {
			return err
		}
		input = map[string]any{"password": password}
		passwordLimits, err = h.passwordPolicy(ctx)
		if err != nil {
			return err
		}
	} else if action == "enable" || action == "disable" {
		status = http.StatusOK
	}
	return h.submit(w, r, status, input, func(*managedUser) error {
		return h.replayTarget(r, id, view, []authorization.RecordPolicy{policy}, action)
	}, func(tx *sql.Tx) (*managedUser, error) {
		if (h.postgres || h.mysql || h.oracle) && action == "disable" {
			// Match permission-set revocation's lock order before removing an active holder.
			var root string
			if err := tx.QueryRowContext(ctx, `SELECT "key" FROM "authorization_permission_sets" WHERE "key"=? FOR UPDATE`, h.authz.RootPermissionSet()).Scan(&root); err != nil {
				return nil, err
			}
		}
		if err := h.requireTarget(ctx, tx, id, view, policy); err != nil {
			return nil, err
		}
		if err := h.assertAdminister(ctx, tx, id, r.actor, action); err != nil {
			return nil, err
		}
		now := h.storedDate(time.Now())
		switch action {
		case "enable":
			_, err = tx.ExecContext(ctx, `UPDATE "user" SET "disabled_at"=NULL, "updated_at"=? WHERE "id"=?`, now, id)
		case "disable":
			if err := h.checkLastRoot(ctx, tx, id, h.authz.RootPermissionSet()); err != nil {
				return nil, err
			}
			_, err = tx.ExecContext(ctx, `UPDATE "user" SET "disabled_at"=?, "last_disabled_at"=?, "updated_at"=? WHERE "id"=?`, now, now, now, id)
		case "resetPassword":
			err = h.resetPassword(ctx, tx, id, password, passwordLimits)
		}
		if err != nil {
			return nil, err
		}
		if action != "enable" {
			if revoke := h.options.RevokeCachedSessions; revoke != nil {
				if err := revoke(ctx, tx, id); err != nil {
					return nil, err
				}
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM "session" WHERE "user_id"=?`, id); err != nil {
				return nil, err
			}
		}
		if action == "disable" || action == "resetPassword" {
			predicate := `"value"=?`
			if h.oracle {
				predicate = `DBMS_LOB.COMPARE("value", TO_CLOB(?)) = 0`
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM "verification" WHERE `+predicate, id); err != nil {
				return nil, err
			}
		}
		if status == http.StatusNoContent {
			return nil, nil
		}
		u, err := h.fetchUser(ctx, tx, id)
		return &u, err
	})
}

func (h *handler) checkLastRoot(ctx context.Context, tx *sql.Tx, id, root string) error {
	var last bool
	err := tx.QueryRowContext(ctx, h.booleanQuery(`EXISTS (SELECT 1 FROM "authorization_permission_set_assignments" a
		JOIN "user" u ON u."id" = a."subject_id" WHERE a."subject_type" = 'user' AND a."permission_set_key" = ?
		AND a."subject_id" = ? AND `+livePeople+` AND u."disabled_at" IS NULL)
		AND NOT EXISTS (SELECT 1 FROM "authorization_permission_set_assignments" a
		JOIN "user" u ON u."id" = a."subject_id" WHERE a."subject_type" = 'user' AND a."permission_set_key" = ?
		AND a."subject_id" <> ? AND `+livePeople+` AND u."disabled_at" IS NULL)`), root, id, root, id).Scan(&last)
	if err != nil {
		return err
	}
	if last {
		return domainError(apierror.FailedPrecondition, "authorization", "LAST_ASSIGNMENT", "The last active assignment of the "+root+" Permission Set cannot be removed.")
	}
	return nil
}

func (h *handler) resetPassword(ctx context.Context, tx *sql.Tx, id, password string, limits passwordPolicy) error {
	if err := limits.validate(password); err != nil {
		return err
	}
	hash, err := authentication.HashPassword(password)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE "account" SET "password"=?, "updated_at"=? WHERE "user_id"=? AND "provider_id"='credential'`, hash, h.storedDate(time.Now()), id)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil || count != 0 {
		return err
	}
	return h.insertPassword(ctx, tx, id, hash)
}
