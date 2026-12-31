package users

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authentication"
	"nocobase.local/server/internal/authorization"
)

// Accounts implements the person-account operations used by the Users service.
// The enclosing invocation owns the transaction and post-commit effects.
func (in *Invocation) Accounts(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	switch method {
	case "passwordPolicy":
		return in.h.passwordPolicy(ctx)
	case "list":
		var input accountListInput
		if err := json.Unmarshal(raw, &input); err != nil {
			return nil, err
		}
		return in.listAccounts(ctx, input)
	case "create":
		var input profileInput
		if err := json.Unmarshal(raw, &input); err != nil {
			return nil, err
		}
		return in.createAccount(ctx, input)
	}

	var input struct {
		UserID  string       `json:"userId"`
		Policy  string       `json:"policy"`
		ActorID string       `json:"actorId"`
		Profile profileInput `json:"profile"`
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		return nil, err
	}
	id := input.UserID
	switch method {
	case "get":
		if !in.accountReadPolicy(input.Policy).Allows(id) {
			return nil, nil
		}
		return in.readAccount(ctx, id)
	case "exists":
		if !in.accountReadPolicy(input.Policy).Allows(id) {
			return nil, nil
		}
		var found string
		err := in.tx.QueryRowContext(ctx, `SELECT u."id" FROM "user" u WHERE `+livePeople+` AND u."id"=?`, id).Scan(&found)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return map[string]string{"id": found}, nil
	case "lock":
		return nil, in.lockAccount(ctx, id)
	case "update":
		if err := in.authorizeAccountWrite("edit", id); err != nil {
			return nil, err
		}
		if err := in.requireAccount(ctx, id); err != nil {
			return nil, err
		}
		p, err := parseProfile(input.Profile, false)
		if err != nil {
			return nil, err
		}
		if err := in.h.updateProfile(ctx, in.tx, id, p); err != nil {
			return nil, err
		}
		return in.readAccount(ctx, id)
	case "disable", "enable", "revokeSessions", "resetPassword":
		return in.accountLifecycle(ctx, method, id)
	case "remove":
		if err := in.authorizeAccountWrite("delete", id); err != nil {
			return nil, err
		}
		if input.ActorID != in.actor {
			return nil, userActionDenied()
		}
		if id == in.actor {
			return nil, usersError(apierror.FailedPrecondition, "SELF_DELETE_NOT_ALLOWED", "You cannot delete your own account.")
		}
		if err := in.requireAccount(ctx, id); err != nil {
			return nil, err
		}
		return nil, in.removeAccount(ctx, id)
	default:
		return nil, fmt.Errorf("unknown users accounts operation %q", method)
	}
}

func (in *Invocation) accountReadPolicy(key string) authorization.RecordPolicy {
	if key == "" {
		return authorization.RecordPolicy{All: true}
	}
	return in.policies[key]
}

func (in *Invocation) readAccount(ctx context.Context, id string) (*managedUser, error) {
	user, err := scanUser(in.tx.QueryRowContext(ctx, `SELECT `+userColumns+` FROM "user" u WHERE `+livePeople+` AND u."id"=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &user, nil
}

type accountListInput struct {
	Page     int64    `json:"page"`
	PageSize int64    `json:"pageSize"`
	Search   string   `json:"search"`
	Status   string   `json:"status"`
	UserIDs  []string `json:"userIds"`
	Sort     string   `json:"sort"`
	Order    string   `json:"order"`
	Policy   string   `json:"policy"`
}

type accountListPage struct {
	Items    []managedUser `json:"items"`
	Total    int64         `json:"total"`
	Page     int64         `json:"page"`
	PageSize int64         `json:"pageSize"`
}

func (in *Invocation) listAccounts(ctx context.Context, input accountListInput) (accountListPage, error) {
	page, size := input.Page, input.PageSize
	const maxSafeInteger = 1<<53 - 1
	if page < 1 || page > maxSafeInteger {
		page = 1
	}
	if size < 1 || size > maxSafeInteger {
		size = 20
	}
	size = min(size, 100)
	result := accountListPage{Items: []managedUser{}, Page: page, PageSize: size}
	policy := in.accountReadPolicy(input.Policy)
	if (!policy.All && len(policy.IDs) == 0) || (input.UserIDs != nil && len(input.UserIDs) == 0) {
		return result, nil
	}

	where := ` WHERE ` + livePeople
	var args []any
	policyIDs := policy.IDs
	if policy.All {
		policyIDs = nil
	}
	for _, ids := range [][]string{policyIDs, input.UserIDs} {
		if ids == nil {
			continue
		}
		encoded, err := json.Marshal(ids)
		if err != nil {
			return result, err
		}
		where += ` AND u."id" IN (SELECT value FROM ` + in.h.jsonList() + ` ids)`
		args = append(args, string(encoded))
	}
	if search := strings.TrimSpace(input.Search); search != "" {
		where += searchPerson
		args = searchArgs(args, search)
	}
	switch input.Status {
	case "enabled":
		where += ` AND u."disabled_at" IS NULL`
	case "disabled":
		where += ` AND u."disabled_at" IS NOT NULL`
	}

	field, direction := `u."created_at"`, "DESC"
	switch input.Sort {
	case "name":
		field, direction = `u."name"`, "ASC"
	case "email":
		field, direction = `u."email"`, "ASC"
	}
	if input.Sort != "" {
		switch input.Order {
		case "asc":
			direction = "ASC"
		case "desc":
			direction = "DESC"
		}
	}

	if err := in.tx.QueryRowContext(ctx, `SELECT count(*) FROM "user" u`+where, args...).Scan(&result.Total); err != nil {
		return result, err
	}
	offset := (page - 1) * size
	if offset >= result.Total {
		return result, nil
	}
	limit, args := in.h.pageArgs(args, size, offset)
	rows, err := in.tx.QueryContext(ctx, `SELECT `+userColumns+` FROM "user" u`+where+` ORDER BY `+field+` `+direction+`, u."id" ASC`+limit, args...)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		user, err := scanUser(rows)
		if err != nil {
			return result, err
		}
		result.Items = append(result.Items, user)
	}
	return result, rows.Err()
}

func (in *Invocation) createAccount(ctx context.Context, input profileInput) (*managedUser, error) {
	if in.created != "" || (in.action != "create" && in.action != "accept") || (in.action == "create" && in.actor == "") {
		return nil, userActionDenied()
	}
	limits, err := in.h.passwordPolicy(ctx)
	if err != nil {
		return nil, err
	}
	if err := limits.validate(in.password); err != nil {
		return nil, err
	}
	p, err := parseProfile(input, true)
	if err != nil {
		return nil, err
	}
	accepting := in.action == "accept"
	if accepting && (in.invite == nil || in.invite.acceptEmail == "" || *p.email != in.invite.acceptEmail) {
		return nil, userActionDenied()
	}
	if p.username != nil {
		if err := validateUsername(*p.username); err != nil {
			return nil, err
		}
		if accepting {
			if err := in.h.checkIdentity(ctx, in.tx, "email", *p.username, ""); err != nil {
				return nil, accountInvitationConflict(err)
			}
		}
	}
	hash, err := authentication.HashPassword(in.password)
	if err != nil {
		return nil, err
	}
	id, err := in.h.insertUser(ctx, in.tx, *p.name, *p.email, p.username, hash)
	if err != nil {
		if accepting {
			err = accountInvitationConflict(err)
		}
		return nil, err
	}
	in.created = id
	return in.readAccount(ctx, id)
}

func accountInvitationConflict(err error) error {
	if apierror.ToError(err).HTTPStatus() == http.StatusConflict {
		return invitationConflict()
	}
	return err
}

func (in *Invocation) authorizeAccountWrite(action, id string) error {
	if in.action != action || in.actor == "" || id == "" || id != in.target {
		return userActionDenied()
	}
	if policy, ok := in.policies[action]; ok && !policy.Allows(id) {
		return userActionDenied()
	}
	return nil
}

func (in *Invocation) lockAccount(ctx context.Context, id string) error {
	if id == "" {
		return userActionDenied()
	}
	switch in.action {
	case "edit", "delete", "disable", "enable", "resetPassword", "revokeSessions", "assignRole":
		if in.actor == "" || id != in.target {
			return userActionDenied()
		}
	case "preferences":
		if id != in.actor {
			return userActionDenied()
		}
	case "create", "accept":
		if id != in.created {
			return userActionDenied()
		}
	default:
		return userActionDenied()
	}
	// The service checks existence and record access after taking the lock.
	err := in.selectAccountLock(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

func (in *Invocation) selectAccountLock(ctx context.Context, id string) error {
	var found string
	return in.tx.QueryRowContext(ctx, `SELECT u."id" FROM "user" u WHERE `+livePeople+` AND u."id"=? FOR UPDATE`, id).Scan(&found)
}

func (in *Invocation) requireAccount(ctx context.Context, id string) error {
	err := in.selectAccountLock(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return domainError(apierror.NotFoundStatus, "authentication", "USER_NOT_FOUND", "Unknown user: "+id)
	}
	return err
}

func (in *Invocation) accountLifecycle(ctx context.Context, action, id string) (any, error) {
	if err := in.authorizeAccountWrite(action, id); err != nil {
		return nil, err
	}
	if err := in.requireAccount(ctx, id); err != nil {
		return nil, err
	}
	var err error
	switch action {
	case "enable":
		_, err = in.tx.ExecContext(ctx, `UPDATE "user" SET "disabled_at"=NULL, "updated_at"=? WHERE "id"=?`, in.h.storedDate(time.Now()), id)
		if err == nil {
			return in.readAccount(ctx, id)
		}
		return nil, err
	case "disable":
		now := in.h.storedDate(time.Now())
		_, err = in.tx.ExecContext(ctx, `UPDATE "user" SET "disabled_at"=?, "last_disabled_at"=?, "updated_at"=? WHERE "id"=?`, now, now, now, id)
	case "resetPassword":
		var limits passwordPolicy
		limits, err = in.h.passwordPolicy(ctx)
		if err == nil {
			err = in.h.resetPassword(ctx, in.tx, id, in.password, limits)
		}
	}
	if err != nil {
		return nil, err
	}
	if err := in.endAccountSessions(ctx, id); err != nil {
		return nil, err
	}
	if action != "revokeSessions" {
		if _, err := in.tx.ExecContext(ctx, `DELETE FROM "verification" WHERE "value"=?`, id); err != nil {
			return nil, err
		}
	}
	if action == "disable" {
		return in.readAccount(ctx, id)
	}
	return nil, nil
}

func (in *Invocation) endAccountSessions(ctx context.Context, id string) error {
	if revoke := in.h.options.RevokeCachedSessions; revoke != nil {
		if err := revoke(ctx, in.tx, id); err != nil {
			return err
		}
	}
	if _, err := in.tx.ExecContext(ctx, `DELETE FROM "session" WHERE "user_id"=?`, id); err != nil {
		return err
	}
	in.disconnect = id
	return nil
}

func (in *Invocation) removeAccount(ctx context.Context, id string) error {
	now := in.h.storedDate(time.Now())
	if _, err := in.tx.ExecContext(ctx, `UPDATE "user" SET "disabled_at"=?, "deleted_at"=?, "deleted_by"=?, "updated_at"=? WHERE "id"=?`, now, now, in.actor, now, id); err != nil {
		return err
	}
	if err := in.endAccountSessions(ctx, id); err != nil {
		return err
	}
	for _, statement := range []string{
		`DELETE FROM "account" WHERE "user_id"=?`,
		`DELETE FROM "verification" WHERE "value"=?`,
	} {
		if _, err := in.tx.ExecContext(ctx, statement, id); err != nil {
			return err
		}
	}
	// Better Auth credential collections exist only for enabled plugins.
	for _, table := range []string{"passkey", "two_factor", "device_code"} {
		var exists bool
		if err := in.tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_attribute
			WHERE attrelid=to_regclass(?) AND attname='user_id' AND NOT attisdropped)`, table).Scan(&exists); err != nil {
			return err
		}
		if exists {
			if _, err := in.tx.ExecContext(ctx, `DELETE FROM "`+table+`" WHERE "user_id"=?`, id); err != nil {
				return err
			}
		}
	}
	return nil
}
