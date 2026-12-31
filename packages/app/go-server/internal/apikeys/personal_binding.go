package apikeys

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/database"
)

func (s *Service) personalOperation(ctx context.Context, who *actor, op, id string, in json.RawMessage) (any, error) {
	if who == nil || who.principal.ID == "" {
		return nil, failure(apierror.Unauthenticated, "AUTHENTICATION_REQUIRED", "Authentication required.")
	}
	switch op {
	case "members.list":
		if err := who.permissions.Require(ctx, settingsRead); err != nil {
			return nil, err
		}
		var filter memberKeyFilter
		if len(in) != 0 && json.Unmarshal(in, &filter) != nil {
			return nil, bad("VALIDATION_FAILED", "Invalid member key filters.")
		}
		data, total, err := s.listMemberPersonalKeys(ctx, filter)
		if err != nil {
			return nil, err
		}
		return map[string]any{"data": data, "total": total}, nil
	case "members.revoke":
		if err := who.permissions.Require(ctx, settingsManage); err != nil {
			return nil, err
		}
		return nil, s.revoke(ctx, "", id)
	}
	if err := requirePersonalOwner(ctx, who); err != nil {
		return nil, err
	}
	switch op {
	case "create":
		rules, err := s.personalIssueRules(ctx, who)
		if err != nil {
			return nil, err
		}
		var input createInput
		if json.Unmarshal(in, &input) != nil {
			return nil, bad("VALIDATION_FAILED", "Invalid JSON request body.")
		}
		input, scope, days, err := parseCreate(input, false)
		if err != nil {
			return nil, err
		}
		key, err := s.createPersonalKey(ctx, who, input, scope, days, rules)
		if err != nil {
			return nil, err
		}
		return key, nil
	case "rotate":
		rules, err := s.personalIssueRules(ctx, who)
		if err != nil {
			return nil, err
		}
		key, err := s.rotatePersonalKey(ctx, who, id, rules)
		if err != nil {
			return nil, err
		}
		return key, nil
	case "revoke":
		return nil, s.revoke(ctx, who.principal.ID, id)
	default:
		return nil, bad("VALIDATION_FAILED", "Unknown personal key operation.")
	}
}

func requirePersonalOwner(ctx context.Context, who *actor) error {
	if who == nil || who.principal.ID == "" {
		return failure(apierror.Unauthenticated, "AUTHENTICATION_REQUIRED", "Authentication required.")
	}
	if who.credential != nil {
		if who.credential.System {
			return bad("PERSON_REQUIRED", "A service account has no personal API keys.")
		}
		return who.permissions.Require(ctx, personalCreate)
	}
	return nil
}

func (s *Service) personalIssueRules(ctx context.Context, who *actor) (ruleView, error) {
	if !who.permissions.Can(ctx, personalCreate) {
		return ruleView{}, forbidden("API_KEY_CREATION_FORBIDDEN", "You cannot create personal API keys.")
	}
	return s.rules(ctx)
}

func (s *Service) createPersonalKey(ctx context.Context, who *actor, in createInput, scope *keyPermissions, days int, rules ruleView) (issuedView, error) {
	var result issuedView
	scope, err := s.validateGrants(ctx, who, scope, false, false)
	if err != nil {
		return result, err
	}
	if scope == nil && !rules.AllowSameAsMe {
		return result, sameAsMeDisabled()
	}
	if scope != nil {
		if len(scope.Grants) == 0 {
			return result, bad("EMPTY_SCOPE", "A scoped key needs at least one permission.")
		}
		if rules.MaxDays > 0 && days == 0 {
			return result, bad("EXPIRY_REQUIRED", "Scoped keys must expire within the personal API key limit.")
		}
		if rules.MaxDays > 0 && days > rules.MaxDays {
			return result, bad("INVALID_EXPIRY", "The lifetime exceeds the personal API key limit.")
		}
	}
	owner, now := who.principal.ID, time.Now()
	err = s.transact(ctx, func(tx *sql.Tx) error {
		id, secret, err := s.issue(ctx, tx, now, owner, in.Name, in.Description, scope, days, rules.IdleDays)
		if err != nil {
			return err
		}
		key, err := lookupKey(ctx, tx, owner, id)
		if err != nil {
			return err
		}
		result = issuedView{key.view(), secret}
		return nil
	})
	return result, err
}

func (s *Service) rotatePersonalKey(ctx context.Context, who *actor, id string, rules ruleView) (issuedView, error) {
	var result issuedView
	owner := who.principal.ID
	key, err := lookupKey(ctx, s.db, owner, id)
	if err != nil {
		return result, err
	}
	scope := decodePermissions(key.permissions)
	if scope == nil && !rules.AllowSameAsMe {
		return result, sameAsMeDisabled()
	}
	if who.credential != nil {
		if !who.credential.PickerAllowed() && legacyPermissions(key.permissions) {
			return result, exceedsScope()
		}
		if _, err := s.validateGrants(ctx, who, scope, false, true); err != nil {
			return result, err
		}
	}
	maxDays := rules.MaxDays
	if scope == nil {
		maxDays = 0
	}
	now := time.Now()
	err = s.transact(ctx, func(tx *sql.Tx) error {
		var fresh keyRow
		if database.IsPostgres(s.db) {
			// Keep the owner and checked permission ceiling stable until the secret is replaced.
			err := tx.QueryRowContext(ctx, `SELECT `+keyColumns+`, k."key" FROM "apikey" k
				WHERE k."id"=? AND k."reference_id"=? AND k."config_id"='default' FOR UPDATE`, id, owner).
				Scan(append(fresh.fields(), &fresh.hash)...)
			if errors.Is(err, sql.ErrNoRows) {
				return noKey()
			}
			if err != nil {
				return err
			}
		} else {
			var err error
			fresh, err = lookupKey(ctx, tx, owner, id)
			if err != nil {
				return err
			}
		}
		if fresh.permissions != key.permissions {
			return exceedsScope()
		}
		if fresh.hash != key.hash {
			return failure(apierror.Aborted, "KEY_CHANGED", "The API key changed during rotation.")
		}
		secret, err := s.rotate(ctx, tx, now, fresh, maxDays, rules.IdleDays)
		if err != nil {
			return err
		}
		fresh, err = lookupKey(ctx, tx, owner, id)
		if err != nil {
			return err
		}
		result = issuedView{fresh.view(), secret}
		return nil
	})
	return result, err
}

func (s *Service) personalRows(ctx context.Context, who *actor, id string) (any, error) {
	if err := requirePersonalOwner(ctx, who); err != nil {
		return nil, err
	}
	query := `SELECT ` + keyColumns + ` FROM "apikey" k WHERE k."config_id"='default' AND k."reference_id"=?`
	args := []any{who.principal.ID}
	if id != "" {
		query += ` AND k."id"=?`
		args = append(args, id)
	}
	rows, err := s.db.QueryContext(ctx, query+` ORDER BY k."created_at" DESC,k."id"`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []map[string]any{}
	for rows.Next() {
		var key keyRow
		if err := rows.Scan(key.fields()...); err != nil {
			return nil, err
		}
		var permissions any
		if key.permissions.Valid {
			permissions = key.permissions.String
			if raw := json.RawMessage(key.permissions.String); json.Valid(raw) {
				permissions = raw
			}
		}
		var metadata map[string]any
		var safe struct {
			Description string `json:"description"`
		}
		if key.metadata.Valid && readJSON(key.metadata.String, &safe) == nil && safe.Description != "" {
			metadata = map[string]any{"description": safe.Description}
		}
		result = append(result, map[string]any{
			"id": key.ID, "referenceId": key.reference, "configId": "default",
			"name": key.Name, "start": key.Start, "enabled": key.Enabled,
			"createdAt": key.CreatedAt, "expiresAt": key.ExpiresAt, "lastRequest": key.LastUsedAt,
			"permissions": permissions, "metadata": metadata,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

type memberKeyFilter struct {
	Search       string `json:"search"`
	SameAsMember bool   `json:"sameAsMember"`
	IdleDays     *int   `json:"idleDays"`
	KeyID        string `json:"keyId"`
	Page         int    `json:"page"`
	PageSize     int    `json:"pageSize"`
}

type memberPersonalKey struct {
	keyView
	Member struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		Disabled bool   `json:"disabled"`
	} `json:"member"`
}

var memberSearchWildcards = strings.NewReplacer("%", "", "_", "", `\`, "")

func (s *Service) listMemberPersonalKeys(ctx context.Context, filter memberKeyFilter) ([]memberPersonalKey, int, error) {
	args := []any{}
	where := ` FROM "apikey" k JOIN "user" u ON u."id"=k."reference_id" WHERE k."config_id"='default' AND u."kind"='person' AND u."deleted_at" IS NULL`
	if search := strings.TrimSpace(filter.Search); search != "" {
		where += ` AND (lower(k."name") LIKE lower(?) ESCAPE '!' OR lower(u."name") LIKE lower(?) ESCAPE '!')`
		pattern := containsPattern(memberSearchWildcards.Replace(search))
		args = append(args, pattern, pattern)
	}
	if filter.KeyID != "" {
		where += ` AND k."id"=?`
		args = append(args, filter.KeyID)
	}
	if filter.SameAsMember {
		where += ` AND k."permissions" IS NULL`
	}
	if filter.IdleDays != nil {
		if *filter.IdleDays < 1 || *filter.IdleDays > 3650 {
			return nil, 0, bad("VALIDATION_FAILED", "Invalid idle days.")
		}
		switch {
		case database.IsMySQL(s.db), database.IsOracle(s.db):
			where += ` AND k."created_at" < ? AND (k."last_request" < ? OR k."last_request" IS NULL)`
		case database.IsPostgres(s.db):
			where += ` AND CAST(k."created_at" AS timestamptz) < CAST(? AS timestamptz)
				AND (CAST(k."last_request" AS timestamptz) < CAST(? AS timestamptz) OR k."last_request" IS NULL)`
		default:
			where += ` AND julianday(k."created_at") < julianday(?) AND (julianday(k."last_request") < julianday(?) OR k."last_request" IS NULL)`
		}
		cutoff := s.dateValue(time.Now().UTC().AddDate(0, 0, -*filter.IdleDays))
		args = append(args, cutoff, cutoff)
	}
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*)`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	page, size := max(filter.Page, 1), min(max(filter.PageSize, 1), 100)
	if filter.PageSize == 0 {
		size = 20
	}
	result := []memberPersonalKey{}
	if total == 0 || page-1 > (total-1)/size {
		return result, total, nil
	}
	pageSQL, args := s.page(args, size, (page-1)*size)
	rows, err := s.db.QueryContext(ctx, `SELECT `+keyColumns+`,u."name",u."disabled_at"`+where+` ORDER BY k."created_at" DESC,k."id" DESC`+pageSQL, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var key keyRow
		var name, disabled sql.NullString
		if err := rows.Scan(append(key.fields(), &name, &disabled)...); err != nil {
			return nil, 0, err
		}
		view := memberPersonalKey{keyView: key.view()}
		view.Member.ID = key.reference
		view.Member.Name = name.String
		view.Member.Disabled = disabled.Valid
		result = append(result, view)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return result, total, nil
}
