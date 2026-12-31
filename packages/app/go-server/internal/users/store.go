package users

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/sijms/go-ora/v2/network"
	"nocobase.local/server/internal/apierror"
)

type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type managedUser struct {
	ID            string              `json:"id"`
	Name          string              `json:"name"`
	Username      *string             `json:"username,omitempty"`
	Email         string              `json:"email"`
	EmailVerified bool                `json:"emailVerified"`
	DisabledAt    *string             `json:"disabledAt"`
	Kind          string              `json:"kind"`
	Description   *string             `json:"description"`
	CreatedAt     string              `json:"createdAt"`
	UpdatedAt     string              `json:"updatedAt"`
	RoleScopes    map[string][]string `json:"roleScopes"`
}

const livePeople = `u."kind" = 'person' AND u."deleted_at" IS NULL`
const userColumns = `u."id", u."name", u."username", u."email", u."email_verified", u."disabled_at",
 u."kind", u."description", u."created_at", u."updated_at"`
const directSet = `NOT EXISTS (SELECT 1 FROM "authorization_permission_set_assignments" d
 WHERE d."permission_set_key" = s."key" AND d."subject_type" = 'authenticated' AND d."subject_id" = '*')
 AND (substr(s."key", 1, 11) <> 'system-key-' OR EXISTS (SELECT 1 FROM "api_key_prefix_exemptions" e WHERE e."permission_set_key" = s."key"))`

func (h *handler) beginRead(ctx context.Context) (*sql.Tx, error) {
	if !h.oracle {
		return h.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	}
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `SET TRANSACTION READ ONLY`); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

func (h *handler) pageArgs(args []any, size, offset int64) (string, []any) {
	if h.oracle {
		return ` OFFSET ? ROWS FETCH NEXT ? ROWS ONLY`, append(args, offset, size)
	}
	return ` LIMIT ? OFFSET ?`, append(args, size, offset)
}

func (h *handler) booleanQuery(predicate string) string {
	if h.oracle {
		return `SELECT CASE WHEN ` + predicate + ` THEN 1 ELSE 0 END FROM dual`
	}
	return `SELECT ` + predicate
}

func (h *handler) profileUpdateSQL() string {
	if h.oracle {
		return `UPDATE "user" SET "name"=COALESCE(?, "name"), "username"=CASE WHEN ? = 1 THEN ? ELSE "username" END,
			"email"=COALESCE(?, "email"), "email_verified"=CASE WHEN ? = 1 THEN 0 ELSE "email_verified" END, "updated_at"=? WHERE "id"=?`
	}
	return `UPDATE "user" SET "name"=COALESCE(?, "name"), "username"=CASE WHEN ? THEN ? ELSE "username" END,
		"email"=COALESCE(?, "email"), "email_verified"=CASE WHEN ? THEN FALSE ELSE "email_verified" END, "updated_at"=? WHERE "id"=?`
}

func utcDate(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

func (h *handler) storedDate(t time.Time) any {
	if h.postgres || h.mysql || h.oracle {
		return t.UTC().Truncate(time.Millisecond)
	}
	return t.Local().Format("2006-01-02T15:04:05.000")
}

func (h *handler) instant(t time.Time) any {
	if h.postgres || h.mysql || h.oracle {
		return t.UTC().Truncate(time.Millisecond)
	}
	return utcDate(t)
}

// jsonList is a relation over one bound JSON array, retaining caller order.
func (h *handler) jsonList() string {
	if h.oracle {
		return `(SELECT value, position FROM JSON_TABLE(?, '$[*]' COLUMNS (value VARCHAR2(255) PATH '$', position FOR ORDINALITY)))`
	}
	if h.postgres {
		return `(SELECT value, ordinality AS position FROM jsonb_array_elements_text(NULLIF(CAST(? AS jsonb), 'null'::jsonb)) WITH ORDINALITY)`
	}
	if h.mysql {
		return `(SELECT CAST(value AS BINARY) AS value, position FROM JSON_TABLE(COALESCE(NULLIF(?, 'null'), '[]'), '$[*]' COLUMNS (value VARCHAR(255) PATH '$', position FOR ORDINALITY)) items)`
	}
	return `(SELECT value, CAST(key AS INTEGER) AS position FROM json_each(?))`
}

const searchPerson = ` AND (lower(u."name") LIKE lower(?) ESCAPE '!' OR lower(u."username") LIKE lower(?) ESCAPE '!' OR lower(u."email") LIKE lower(?) ESCAPE '!')`

var searchEscape = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")

func searchArgs(args []any, search string) []any {
	value := "%" + searchEscape.Replace(search) + "%"
	return append(args, value, value, value)
}

func dateValue(raw string) (string, error) {
	if ms, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return utcDate(time.UnixMilli(ms)), nil
	}
	for _, format := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05.999999999 -0700 MST"} {
		if t, err := time.ParseInLocation(format, raw, time.Local); err == nil {
			return utcDate(t), nil
		}
	}
	return "", errors.New("invalid users timestamp")
}

func scanUser(s interface{ Scan(...any) error }) (u managedUser, err error) {
	err = s.Scan(&u.ID, &u.Name, &u.Username, &u.Email, &u.EmailVerified, &u.DisabledAt, &u.Kind, &u.Description, &u.CreatedAt, &u.UpdatedAt)
	if err != nil {
		return u, err
	}
	if u.Description != nil && *u.Description == "" {
		u.Description = nil
	}
	for _, field := range []*string{&u.CreatedAt, &u.UpdatedAt, u.DisabledAt} {
		if field != nil {
			*field, err = dateValue(*field)
			if err != nil {
				return u, err
			}
		}
	}
	return u, nil
}

func (h *handler) fetchUser(ctx context.Context, q queryer, id string) (managedUser, error) {
	u, err := scanUser(q.QueryRowContext(ctx, `SELECT `+userColumns+` FROM "user" u WHERE `+livePeople+` AND u."id" = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return u, userNotFound(id)
	}
	if err != nil {
		return u, err
	}
	if u.ID != id {
		return u, userNotFound(id)
	}
	roles, err := h.rolesFor(ctx, q, []string{id})
	u.RoleScopes = map[string][]string{"app": roles[id]}
	return u, err
}

func userNotFound(id string) error {
	return usersError(apierror.NotFoundStatus, "USER_NOT_FOUND", "Unknown user: "+id)
}

func (h *handler) rolesFor(ctx context.Context, q queryer, ids []string) (map[string][]string, error) {
	result := make(map[string][]string, len(ids))
	if len(ids) == 0 {
		return result, nil
	}
	for _, id := range ids {
		result[id] = []string{}
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT a."subject_id", a."permission_set_key"
		FROM "authorization_permission_set_assignments" a JOIN "authorization_permission_sets" s ON s."key" = a."permission_set_key"
		WHERE a."subject_type" = 'user' AND a."subject_id" IN (SELECT value FROM `+h.jsonList()+` ids) AND `+directSet+`
		ORDER BY a."id"`, string(encoded))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, role string
		if err := rows.Scan(&id, &role); err != nil {
			return nil, err
		}
		result[id] = append(result[id], role)
	}
	return result, rows.Err()
}

type roleOption struct {
	Value      string `json:"value"`
	Label      string `json:"label"`
	LabelKey   string `json:"labelI18nKey,omitempty"`
	LabelNS    string `json:"labelI18nNs,omitempty"`
	Assignable *bool  `json:"assignable,omitempty"`
	Removable  *bool  `json:"removable,omitempty"`
}

func availableRoles(ctx context.Context, q queryer, root string) ([]roleOption, error) {
	rows, err := q.QueryContext(ctx, `SELECT s."key", s."title" FROM "authorization_permission_sets" s WHERE `+directSet+` ORDER BY s."key"`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	roles := []roleOption{}
	for rows.Next() {
		var role roleOption
		var title sql.NullString
		if err := rows.Scan(&role.Value, &title); err != nil {
			return nil, err
		}
		role.Label = strings.TrimSpace(title.String)
		var text string
		if json.Unmarshal([]byte(title.String), &text) == nil {
			role.Label = strings.TrimSpace(text)
		}
		var descriptor struct {
			Key string
			NS  string
		}
		if json.Unmarshal([]byte(title.String), &descriptor) == nil && descriptor.Key != "" {
			role.Label, role.LabelKey, role.LabelNS = descriptor.Key, descriptor.Key, descriptor.NS
		}
		if role.Label == "" {
			role.Label = role.Value
		}
		if role.Value == root {
			assignable := false
			role.Assignable, role.Removable = &assignable, &assignable
		}
		roles = append(roles, role)
	}
	return roles, rows.Err()
}

func readRoleScopes(raw json.RawMessage) (map[string][]string, error) {
	if raw == nil {
		return nil, nil
	}
	var scopes map[string]json.RawMessage
	if json.Unmarshal(raw, &scopes) != nil || scopes == nil {
		return nil, invalid("roleScopes", "Expected a role scopes object.")
	}
	out := make(map[string][]string, len(scopes))
	for key, value := range scopes {
		if key != "app" {
			return nil, unknownScope(key, apierror.InvalidArgument)
		}
		roles, err := roleValue(value)
		if err != nil {
			return nil, err
		}
		out[key] = roles
	}
	return out, nil
}

func unknownScope(key string, status apierror.Status) error {
	return usersError(status, "ROLE_SCOPE_NOT_FOUND", "Unknown user role scope: "+key)
}

func roleValue(raw json.RawMessage) ([]string, error) {
	var roles []string
	seen := make(map[string]bool)
	if json.Unmarshal(raw, &roles) == nil && roles != nil {
		for _, role := range roles {
			if strings.TrimSpace(role) == "" || seen[role] {
				break
			}
			seen[role] = true
		}
		if len(seen) == len(roles) {
			return roles, nil
		}
	}
	return nil, usersError(apierror.InvalidArgument, "INVALID_ROLE_SCOPE_VALUE", `Role scope "app" requires a multiple selection`)
}

func validateRole(ctx context.Context, q queryer, role string) error {
	var found string
	err := q.QueryRowContext(ctx, `SELECT s."key" FROM "authorization_permission_sets" s WHERE s."key" = ? AND `+directSet, role).Scan(&found)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err != nil || found != role {
		return usersError(apierror.InvalidArgument, "INVALID_ROLE_SCOPE_VALUE", "Unknown application role: "+role)
	}
	return nil
}

func (h *handler) rootHolding(ctx context.Context, q queryer, id, root string) (bool, error) {
	var held bool
	err := q.QueryRowContext(ctx, h.booleanQuery(`EXISTS (SELECT 1 FROM "authorization_permission_set_assignments"
		WHERE "subject_type" = 'user' AND "subject_id" = ? AND "permission_set_key" = ?)`), id, root).Scan(&held)
	return held, err
}

func (h *handler) assertAdminister(ctx context.Context, q queryer, id, actor, action string) error {
	root := h.authz.RootPermissionSet()
	isRoot, err := h.rootHolding(ctx, q, actor, root)
	if err != nil || isRoot {
		return err
	}
	if id == actor {
		if action == "assignRole" {
			return usersError(apierror.PermissionDenied, "SELF_ROLE_CHANGE_DENIED", "You cannot change your own roles.")
		}
		return nil
	}
	protected, err := h.rootHolding(ctx, q, id, root)
	if err != nil {
		return err
	}
	if protected {
		return usersError(apierror.PermissionDenied, "PROTECTED_ACCOUNT", "Only unrestricted administrators can manage this account.")
	}
	return nil
}

func (h *handler) assertRoleChanges(ctx context.Context, q queryer, actor string, current, next []string) error {
	for _, role := range next {
		if err := validateRole(ctx, q, role); err != nil {
			return err
		}
	}
	actorRoles, err := h.rolesFor(ctx, q, []string{actor})
	if err != nil {
		return err
	}
	root := h.authz.RootPermissionSet()
	for _, role := range slices.Concat(current, next) {
		if slices.Contains(current, role) == slices.Contains(next, role) {
			continue
		}
		if role == root {
			return usersError(apierror.FailedPrecondition, "PROTECTED_ROLE_ASSIGNMENT", "The "+role+" role cannot be assigned or removed from User management")
		}
		if !slices.Contains(actorRoles[actor], root) && !slices.Contains(actorRoles[actor], role) {
			return usersError(apierror.PermissionDenied, "ROLE_ASSIGNMENT_DENIED", "You may only assign or remove roles you hold.")
		}
	}
	return nil
}

func (h *handler) replaceRoles(ctx context.Context, tx *sql.Tx, actor, id string, next []string) error {
	state, err := h.rolesFor(ctx, tx, []string{id})
	if err != nil {
		return err
	}
	current := state[id]
	if err := h.assertRoleChanges(ctx, tx, actor, current, next); err != nil {
		return err
	}
	for _, role := range current {
		if !slices.Contains(next, role) {
			if _, err := tx.ExecContext(ctx, `DELETE FROM "authorization_permission_set_assignments" WHERE "subject_type" = 'user' AND "subject_id" = ? AND "permission_set_key" = ?`, id, role); err != nil {
				return err
			}
		}
	}
	now := h.storedDate(time.Now())
	for _, role := range next {
		if !slices.Contains(current, role) {
			if _, err := tx.ExecContext(ctx, `INSERT INTO "authorization_permission_set_assignments"
				("id", "subject_type", "subject_id", "permission_set_key", "created_at", "updated_at") VALUES (?, 'user', ?, ?, ?, ?)`,
				"user:"+id+":"+role, id, role, now, now); err != nil {
				return err
			}
		}
	}
	return nil
}

type passwordPolicy struct {
	MinLength int `json:"minLength"`
	MaxLength int `json:"maxLength"`
}

func (h *handler) passwordPolicy(ctx context.Context) (passwordPolicy, error) {
	if h.options.PasswordPolicy == nil {
		return passwordPolicy{8, 128}, nil
	}
	minLen, maxLen, err := h.options.PasswordPolicy(ctx)
	return passwordPolicy{minLen, maxLen}, err
}

func (policy passwordPolicy) validate(password string) error {
	length := stringLength(password)
	if length < policy.MinLength {
		return domainError(apierror.InvalidArgument, "authentication", "PASSWORD_TOO_SHORT", fmt.Sprintf("Password must be at least %d characters", policy.MinLength))
	}
	if length > policy.MaxLength {
		return domainError(apierror.InvalidArgument, "authentication", "PASSWORD_TOO_LONG", fmt.Sprintf("Password must be at most %d characters", policy.MaxLength))
	}
	return nil
}

var usernamePattern = regexp.MustCompile(`^[a-z0-9_.]+$`)

func validateUsername(username string) error {
	var message string
	switch {
	case stringLength(username) < 3 || stringLength(username) > 30:
		message = "Username must be 3 to 30 characters long"
	case !usernamePattern.MatchString(username):
		message = "Username may contain only letters, digits, underscores and dots"
	default:
		return nil
	}
	return fieldError(apierror.InvalidArgument, "authentication", "INVALID_USERNAME", "username", message)
}

func (h *handler) checkIdentity(ctx context.Context, q queryer, field, value, excludeUser string) error {
	var exists bool
	predicate := `EXISTS (SELECT 1 FROM "user" WHERE lower("` + field + `") = lower(?)`
	args := []any{value}
	if excludeUser != "" {
		predicate += ` AND "id" <> ?`
		args = append(args, excludeUser)
	}
	err := q.QueryRowContext(ctx, h.booleanQuery(predicate+`)`), args...).Scan(&exists)
	if err != nil || !exists {
		return err
	}
	return domainError(apierror.AlreadyExists, "authentication", "USER_"+strings.ToUpper(field)+"_CONFLICT", "A user with this "+field+" already exists")
}

func (h *handler) insertUser(ctx context.Context, tx *sql.Tx, name, email string, username *string, hash string) (string, error) {
	if err := h.checkIdentity(ctx, tx, "email", email, ""); err != nil {
		return "", err
	}
	if username != nil {
		if err := h.checkIdentity(ctx, tx, "username", *username, ""); err != nil {
			return "", err
		}
	}
	id, now := uuid.NewString(), h.storedDate(time.Now())
	if _, err := tx.ExecContext(ctx, `INSERT INTO "user" ("id", "name", "username", "email", "email_verified", "kind", "created_at", "updated_at")
		VALUES (?, ?, ?, ?, ?, 'person', ?, ?)`, id, name, username, email, false, now, now); err != nil {
		return "", userWriteError(err)
	}
	if err := h.insertPassword(ctx, tx, id, hash); err != nil {
		return "", err
	}
	if err := h.authz.InitializePerson(ctx, tx, id, now); err != nil {
		return "", err
	}
	return id, nil
}

func userWriteError(err error) error {
	var pg interface{ SQLState() string }
	var sqlite interface{ Code() int }
	var duplicate *mysql.MySQLError
	var oracle *network.OracleError
	if (errors.As(err, &pg) && pg.SQLState() == "23505") || (errors.As(err, &sqlite) && sqlite.Code() == 2067) ||
		(errors.As(err, &duplicate) && duplicate.Number == 1062) || (errors.As(err, &oracle) && oracle.ErrCode == 1) {
		return domainError(apierror.AlreadyExists, "authentication", "USER_IDENTITY_CONFLICT", "A user with this email or username already exists")
	}
	return err
}

func (h *handler) insertPassword(ctx context.Context, tx *sql.Tx, id, hash string) error {
	now := h.storedDate(time.Now())
	_, err := tx.ExecContext(ctx, `INSERT INTO "account" ("id", "account_id", "provider_id", "user_id", "password", "created_at", "updated_at")
		VALUES (?, ?, 'credential', ?, ?, ?, ?)`, uuid.NewString(), id, id, hash, now, now)
	return err
}
