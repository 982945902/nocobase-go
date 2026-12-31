package apikeys

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf16"

	"nocobase.local/server/internal/authorization"
)

type createInput struct {
	Name        string          `json:"name"`
	Description *string         `json:"description"`
	Days        json.RawMessage `json:"expiresInDays"`
	Permissions json.RawMessage `json:"permissions"`
	Scope       json.RawMessage `json:"scope"`
	OwnerID     *string         `json:"ownerId"`
}

func textValue(value string, max int) bool { return len(utf16.Encode([]rune(value))) <= max }

func readCreate(w http.ResponseWriter, r *http.Request, system bool) (createInput, *keyPermissions, int, error) {
	var in createInput
	if err := jsonBody(w, r, &in); err != nil {
		return in, nil, 0, err
	}
	return parseCreate(in, system)
}

func parseCreate(in createInput, system bool) (createInput, *keyPermissions, int, error) {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || !textValue(in.Name, 100) {
		return in, nil, 0, bad("INVALID_NAME", "Give the key a name of at most 100 characters.")
	}
	if in.Description != nil {
		description := *in.Description
		if !system {
			description = strings.TrimSpace(description)
			in.Description = &description
		}
		if !textValue(description, 500) {
			return in, nil, 0, bad("INVALID_DESCRIPTION", "The description is too long.")
		}
	}
	var days *int
	if len(in.Days) == 0 || json.Unmarshal(in.Days, &days) != nil || days != nil && (*days < 1 || *days > 365) {
		return in, nil, 0, bad("INVALID_EXPIRY", "Specify a positive lifetime in days or null.")
	}
	var scope *keyPermissions
	switch {
	case !system && len(in.Permissions) != 0 && len(in.Scope) != 0:
		return in, nil, 0, bad("INVALID_SCOPE", "Send either permissions or the deprecated scope, not both.")
	case !system && len(in.Permissions) == 0:
		if len(in.Scope) != 0 && string(in.Scope) != "null" {
			var legacy struct {
				Groups map[string]json.RawMessage `json:"groups"`
			}
			if json.Unmarshal(in.Scope, &legacy) != nil || legacy.Groups == nil {
				return in, nil, 0, bad("INVALID_SCOPE", "A scope must contain permission groups.")
			}
			if len(legacy.Groups) == 0 {
				return in, nil, 0, bad("EMPTY_SCOPE", "A scoped key needs at least one permission.")
			}
			// The stock provider has no deprecated permission groups registered.
			var first string
			found := false
			for group := range legacy.Groups {
				if !found || group < first {
					first, found = group, true
				}
			}
			return in, nil, 0, bad("UNKNOWN_SCOPE_GROUP", first+" is not a permission group.")
		}
	case len(in.Permissions) == 0 || json.Unmarshal(in.Permissions, &scope) != nil || system && scope == nil || scope != nil && scope.Grants == nil:
		return in, nil, 0, bad("INVALID_KEY_PERMISSIONS", "Specify the API key's permissions.")
	}
	if days == nil {
		return in, scope, 0, nil
	}
	return in, scope, *days, nil
}

func (s *Service) personal(w http.ResponseWriter, r *http.Request, who *actor) error {
	ctx, owner, id := r.Context(), who.principal.ID, r.PathValue("keyId")
	switch {
	case reading(r) && id == "":
		rules, err := s.rules(ctx)
		if err != nil {
			return err
		}
		rows, err := s.db.QueryContext(ctx, `SELECT `+keyColumns+` FROM "apikey" k WHERE k."config_id"='default' AND k."reference_id"=? ORDER BY k."created_at" DESC,k."id"`, owner)
		if err != nil {
			return err
		}
		defer rows.Close()
		views := []keyView{}
		for rows.Next() {
			var row keyRow
			if err := rows.Scan(row.fields()...); err != nil {
				return err
			}
			views = append(views, row.view())
		}
		if err := rows.Err(); err != nil {
			return err
		}
		return writeList(w, views, map[string]any{"total": len(views), "mayCreate": who.permissions.Can(ctx, personalCreate), "allowSameAsMe": rules.AllowSameAsMe})
	case reading(r):
		row, err := lookupKey(ctx, s.db, owner, id)
		if err != nil {
			return err
		}
		view := row.view()
		lapsed := []authorization.Grant{}
		acl, err := s.acl.Resolve(ctx, who.principal)
		if err != nil {
			return err
		}
		if view.Permissions != nil {
			for _, grant := range view.Permissions.Grants {
				denied := authorization.Grant{Resource: grant.Resource}
				for _, item := range grant.Actions {
					if !acl.Can(ctx, authorization.Check{Resource: grant.Resource, Action: item.Action}) {
						denied.Actions = append(denied.Actions, item)
					}
				}
				if len(denied.Actions) > 0 {
					lapsed = append(lapsed, denied)
				}
			}
		}
		return writeData(w, http.StatusOK, struct {
			keyView
			Lapsed []authorization.Grant `json:"lapsed"`
		}{view, lapsed})
	case r.Method == http.MethodDelete:
		if err := s.revoke(ctx, owner, id); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	rules, err := s.personalIssueRules(ctx, who)
	if err != nil {
		return err
	}
	if id == "" {
		in, scope, days, err := readCreate(w, r, false)
		if err != nil {
			return err
		}
		result, err := s.createPersonalKey(ctx, who, in, scope, days, rules)
		if err != nil {
			return err
		}
		return writeData(w, http.StatusCreated, result)
	}
	result, err := s.rotatePersonalKey(ctx, who, id, rules)
	if err != nil {
		return err
	}
	return writeData(w, http.StatusOK, result)
}

type issuedView struct {
	Key    any    `json:"key"`
	Secret string `json:"secret"`
}

func sameAsMeDisabled() error {
	return forbidden("SAME_AS_ME_DISABLED", "Choose permissions because same-as-me keys are disabled.")
}

func (s *Service) revoke(ctx context.Context, owner, id string) error {
	query := `DELETE FROM "apikey" WHERE "id"=? AND "config_id"='default' AND EXISTS
		(SELECT 1 FROM "user" u WHERE u."id"="apikey"."reference_id" AND u."kind"='person')`
	args := []any{id}
	if owner != "" {
		query += ` AND "reference_id"=?`
		args = append(args, owner)
	}
	result, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return noKey()
	}
	return nil
}

func paging(r *http.Request, defaultSize int) (int, int, error) {
	read := func(key string, fallback, max int) (int, error) {
		raw := r.URL.Query().Get(key)
		if raw == "" {
			return fallback, nil
		}
		value, err := strconv.Atoi(raw)
		if err != nil || value < 1 || value > max {
			return 0, bad("VALIDATION_FAILED", "Invalid pagination.")
		}
		return value, nil
	}
	page, err := read("page", 1, 1000000)
	if err != nil {
		return 0, 0, err
	}
	size, err := read("pageSize", defaultSize, 100)
	return page, size, err
}

func (s *Service) members(w http.ResponseWriter, r *http.Request, _ *actor) error {
	ctx := r.Context()
	if r.Method == http.MethodDelete {
		if err := s.revoke(ctx, "", r.PathValue("keyId")); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	page, size, err := paging(r, 20)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	filter := memberKeyFilter{Search: q.Get("q"), KeyID: q.Get("keyId"), Page: page, PageSize: size}
	switch q.Get("sameAsMember") {
	case "true":
		filter.SameAsMember = true
	case "", "false":
	default:
		return bad("VALIDATION_FAILED", "Invalid same-as-member filter.")
	}
	if raw := q.Get("idleDays"); raw != "" {
		days, err := strconv.Atoi(raw)
		if err != nil || days < 1 || days > 3650 {
			return bad("VALIDATION_FAILED", "Invalid idle days.")
		}
		filter.IdleDays = &days
	}
	result, total, err := s.listMemberPersonalKeys(ctx, filter)
	if err != nil {
		return err
	}
	return writeList(w, result, map[string]any{"total": total})
}
