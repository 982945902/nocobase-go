package users

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/permissionsets"
)

type usersPermissionSet struct {
	Key      string          `json:"key"`
	Revision string          `json:"revision"`
	Title    json.RawMessage `json:"title,omitempty"`
	Grants   json.RawMessage `json:"grants"`
}

type usersAssignment struct {
	ID            string                `json:"id"`
	Subject       authorization.Subject `json:"subject"`
	PermissionSet string                `json:"permissionSet"`
}

type usersRoleInput struct {
	Key                   *string                 `json:"key"`
	Principal             authorization.Subject   `json:"principal"`
	Subjects              []authorization.Subject `json:"subjects"`
	Subject               authorization.Subject   `json:"subject"`
	ManagedPermissionSets []string                `json:"managedPermissionSets"`
	PermissionSets        []string                `json:"permissionSets"`
	IDs                   []string                `json:"ids"`
}

// Roles exposes the permission-set storage capabilities used by the Users role scope.
func (i *Invocation) Roles(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	if i.tx == nil {
		return nil, errors.New("user roles require an active transaction")
	}
	var input usersRoleInput
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &input); err != nil {
			return nil, err
		}
	}
	switch method {
	case "list":
		return i.listRoleSets(ctx)
	case "get":
		if input.Key == nil {
			return nil, errors.New("missing permission set key")
		}
		sets, err := i.readRoleSets(ctx, ` WHERE s."key" = ?`, *input.Key)
		if err != nil || len(sets) == 0 {
			return nil, err
		}
		return sets[0], nil
	case "protection":
		if input.Key == nil {
			return nil, errors.New("missing permission set key")
		}
		return i.roleProtection(ctx, *input.Key)
	case "listAssignments":
		if input.Key == nil {
			return i.readRoleAssignments(ctx, "")
		}
		return i.readRoleAssignments(ctx, ` WHERE "permission_set_key" = ?`, *input.Key)
	case "getEffective":
		return i.effectiveRoleSets(ctx, input.Principal, input.Subjects)
	case "replaceSubjectAssignments":
		return i.replaceRoleAssignments(ctx, input)
	case "assertSubjectRemovable":
		if (i.action != "disable" && i.action != "delete") || !invocationUserSubject(input.Subject, i.target) {
			return nil, userActionDenied()
		}
		return nil, i.assertRoleSubjectRemovable(ctx, input.Subject.ID)
	case "deleteUserAssignments":
		if i.action != "delete" || !invocationUserSubject(input.Subject, i.target) {
			return nil, userActionDenied()
		}
		if err := i.assertRoleSubjectRemovable(ctx, input.Subject.ID); err != nil {
			return nil, err
		}
		_, err := i.tx.ExecContext(ctx, `DELETE FROM "authorization_permission_set_assignments"
			WHERE "subject_type" = 'user' AND "subject_id" = ?`, input.Subject.ID)
		return nil, err
	case "liveUserIds":
		return i.liveRoleUserIDs(ctx, input.IDs)
	default:
		return nil, fmt.Errorf("unknown user roles operation %q", method)
	}
}

func invocationUserSubject(subject authorization.Subject, id string) bool {
	return subject.Type == authorization.UserPrincipal && id != "" && subject.ID == id
}

// Take this lock before locking a user row in an administrative transaction.
// Permission-set revocation and LDAP also serialize through this row.
func (i *Invocation) lockRoleRoot(ctx context.Context) error {
	var root string
	err := i.tx.QueryRowContext(ctx, `SELECT "key" FROM "authorization_permission_sets" WHERE "key" = ? FOR UPDATE`,
		i.h.authz.RootPermissionSet()).Scan(&root)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

func (i *Invocation) listRoleSets(ctx context.Context) ([]usersPermissionSet, error) {
	if i.replay {
		return i.readRoleSets(ctx, ` ORDER BY s."key"`)
	}
	switch i.action {
	case "create", "accept", "edit", "assignRole":
		// Keep the scope's view of role definitions and assignments stable through
		// replacement, including concurrent changes to authenticated defaults.
		if err := i.lockRoleRoot(ctx); err != nil {
			return nil, err
		}
		return i.readRoleSets(ctx, ` ORDER BY s."key" FOR UPDATE`)
	default:
		return i.readRoleSets(ctx, ` ORDER BY s."key"`)
	}
}

func (i *Invocation) readRoleSets(ctx context.Context, suffix string, args ...any) ([]usersPermissionSet, error) {
	rows, err := i.tx.QueryContext(ctx, `SELECT s."key", s."revision", s."title", s."grants"
		FROM "authorization_permission_sets" s`+suffix, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sets := []usersPermissionSet{}
	for rows.Next() {
		var set usersPermissionSet
		var title, storedGrants sql.NullString
		if err := rows.Scan(&set.Key, &set.Revision, &title, &storedGrants); err != nil {
			return nil, err
		}
		set.Title = permissionsets.DecodeTitle(title)
		grants := strings.TrimSpace(storedGrants.String)
		if !storedGrants.Valid || grants == "null" {
			grants = "[]"
		}
		if strings.HasPrefix(grants, `"`) {
			if err := json.Unmarshal([]byte(grants), &grants); err != nil {
				return nil, err
			}
		}
		if !json.Valid([]byte(grants)) {
			return nil, fmt.Errorf("invalid grants for permission set %q", set.Key)
		}
		set.Grants = json.RawMessage(grants)
		sets = append(sets, set)
	}
	return sets, rows.Err()
}

func (i *Invocation) readRoleAssignments(ctx context.Context, suffix string, args ...any) ([]usersAssignment, error) {
	rows, err := i.tx.QueryContext(ctx, `SELECT "id", "subject_type", "subject_id", "permission_set_key"
		FROM "authorization_permission_set_assignments"`+suffix+` ORDER BY "id"`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	assignments := []usersAssignment{}
	for rows.Next() {
		var assignment usersAssignment
		if err := rows.Scan(&assignment.ID, &assignment.Subject.Type, &assignment.Subject.ID, &assignment.PermissionSet); err != nil {
			return nil, err
		}
		assignments = append(assignments, assignment)
	}
	return assignments, rows.Err()
}

func (i *Invocation) roleProtection(ctx context.Context, key string) (any, error) {
	switch key {
	case i.h.authz.RootPermissionSet():
		return map[string]any{
			"owner": "@nocobase/authorization/permission-sets", "allow": []string{"updateTitle", "assign", "revoke"},
			"assignableTo": []string{"user"}, "requireActiveAssignment": true, "unrestricted": true,
		}, nil
	case authorization.MemberSet:
		return map[string]any{
			"owner": "@nocobase/app-plugin-authorization", "allow": []string{"update", "assign", "revoke"},
			"assignableTo": []string{"user"},
		}, nil
	}
	if !strings.HasPrefix(key, "system-key-") {
		return nil, nil
	}
	var exempt bool
	if err := i.tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM "api_key_prefix_exemptions" WHERE "permission_set_key" = ?)`, key).Scan(&exempt); err != nil {
		return nil, err
	}
	if exempt {
		return nil, nil
	}
	return map[string]any{
		"owner": "@nocobase/app-plugin-api-keys", "allow": []string{}, "assignableTo": []string{"user"}, "hidden": true,
	}, nil
}

func (i *Invocation) effectiveRoleSets(ctx context.Context, principal authorization.Subject, subjects []authorization.Subject) ([]usersPermissionSet, error) {
	if len(subjects) == 0 {
		return i.readRoleSets(ctx, ` WHERE EXISTS (
			SELECT 1 FROM "authorization_permission_set_assignments" a WHERE a."permission_set_key" = s."key"
			AND a."subject_type" = ? AND a."subject_id" = ?
		) ORDER BY s."key"`, principal.Type, principal.ID)
	}
	encoded, err := json.Marshal(slices.Concat([]authorization.Subject{principal}, subjects))
	if err != nil {
		return nil, err
	}
	return i.readRoleSets(ctx, ` WHERE EXISTS (
		SELECT 1 FROM "authorization_permission_set_assignments" a
		JOIN jsonb_to_recordset(CAST(? AS jsonb)) AS subject(type text, id text)
		ON subject.type = a."subject_type" AND subject.id = a."subject_id"
		WHERE a."permission_set_key" = s."key"
	) ORDER BY s."key"`, string(encoded))
}

func (i *Invocation) replaceRoleAssignments(ctx context.Context, input usersRoleInput) ([]usersAssignment, error) {
	var id string
	switch i.action {
	case "create", "accept":
		id = i.created
	case "edit", "assignRole":
		id = i.target
	}
	if !invocationUserSubject(input.Subject, id) {
		return nil, userActionDenied()
	}
	if err := i.lockRoleRoot(ctx); err != nil {
		return nil, err
	}
	managed := make(map[string]bool, len(input.ManagedPermissionSets))
	for _, key := range input.ManagedPermissionSets {
		managed[key] = true
	}
	requested := make(map[string]bool, len(input.PermissionSets))
	for _, key := range input.PermissionSets {
		if !managed[key] {
			return nil, errors.New("replacement permission sets must belong to the managed scope")
		}
		requested[key] = true
	}
	assignments, err := i.readRoleAssignments(ctx, ` WHERE "subject_type" = 'user' AND "subject_id" = ?`, id)
	if err != nil {
		return nil, err
	}
	root := i.h.authz.RootPermissionSet()
	existing := make(map[string]bool, len(assignments))
	for _, assignment := range assignments {
		existing[assignment.PermissionSet] = true
	}
	if managed[root] && existing[root] != requested[root] {
		return nil, usersError(apierror.Aborted, "PROTECTED_ROLE_ASSIGNMENT", "The "+root+" role cannot be assigned or removed from User management")
	}
	result := make([]usersAssignment, 0, len(requested))
	for _, assignment := range assignments {
		key := assignment.PermissionSet
		if !managed[key] {
			continue
		}
		if requested[key] {
			result = append(result, assignment)
			continue
		}
		if _, err := i.tx.ExecContext(ctx, `DELETE FROM "authorization_permission_set_assignments" WHERE "id" = ?`, assignment.ID); err != nil {
			return nil, err
		}
	}
	now := i.h.storedDate(time.Now())
	for _, key := range input.PermissionSets {
		if existing[key] {
			continue
		}
		assignment := usersAssignment{ID: "user:" + id + ":" + key, Subject: input.Subject, PermissionSet: key}
		if _, err := i.tx.ExecContext(ctx, `INSERT INTO "authorization_permission_set_assignments"
			("id", "subject_type", "subject_id", "permission_set_key", "created_at", "updated_at")
			VALUES (?, 'user', ?, ?, ?, ?)`, assignment.ID, id, key, now, now); err != nil {
			return nil, err
		}
		existing[key] = true
		result = append(result, assignment)
	}
	return result, nil
}

func (i *Invocation) assertRoleSubjectRemovable(ctx context.Context, id string) error {
	if err := i.lockRoleRoot(ctx); err != nil {
		return err
	}
	root := i.h.authz.RootPermissionSet()
	held, err := i.h.rootHolding(ctx, i.tx, id, root)
	if err != nil || !held {
		return err
	}
	var otherActive bool
	err = i.tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM "authorization_permission_set_assignments" a
		JOIN "user" u ON u."id" = a."subject_id" WHERE a."subject_type" = 'user' AND a."permission_set_key" = ?
		AND a."subject_id" <> ? AND `+livePeople+` AND u."disabled_at" IS NULL)`, root, id).Scan(&otherActive)
	if err != nil {
		return err
	}
	if !otherActive {
		return domainError(apierror.FailedPrecondition, "authorization", "LAST_ASSIGNMENT", "The last active assignment of the "+root+" Permission Set cannot be removed.")
	}
	return nil
}

func (i *Invocation) liveRoleUserIDs(ctx context.Context, ids []string) ([]map[string]string, error) {
	result := []map[string]string{}
	if len(ids) == 0 {
		return result, nil
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := i.tx.QueryContext(ctx, `SELECT "id" FROM "user" WHERE "deleted_at" IS NULL
		AND "id" IN (SELECT value FROM `+i.h.jsonList()+` ids)`, string(encoded))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		result = append(result, map[string]string{"id": id})
	}
	return result, rows.Err()
}
