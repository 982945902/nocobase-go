package apikeys

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/database"
)

type grantableAction struct {
	Action    string              `json:"action"`
	Title     any                 `json:"title"`
	HumanOnly any                 `json:"humanOnly"`
	Risk      *string             `json:"risk"`
	Policy    json.RawMessage     `json:"policy,omitempty"`
	Scopes    map[string][]string `json:"scopes,omitempty"`
}

type grantableResource struct {
	Resource authorization.Resource `json:"resource"`
	Title    any                    `json:"title"`
	Actions  []grantableAction      `json:"actions"`
}

type recordView struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

func (s *Service) catalogDetail(w http.ResponseWriter, r *http.Request, who *actor) error {
	section, value := r.PathValue("section"), r.PathValue("value")
	switch section {
	case "objects":
		return failure(apierror.NotFoundStatus, "UNKNOWN_OBJECT_SOURCE", value+" cannot be limited to some records.")
	case "scopeObjects":
		return failure(apierror.NotFoundStatus, "UNKNOWN_SCOPE_GROUP", value+" has no records to choose from.")
	}
	if value != "catalog" {
		apierror.NotFound(w, r)
		return nil
	}
	r.SetPathValue("keyId", section)
	return s.catalog(w, r, who)
}

func (s *Service) catalog(w http.ResponseWriter, r *http.Request, who *actor) error {
	ctx := r.Context()
	switch {
	case strings.HasSuffix(r.URL.Path, "/scopeRecords"):
		return s.scopeRecords(w, r, who)
	}
	rules, err := s.rules(ctx)
	if err != nil {
		return err
	}
	maximum := rules.Max
	mayCreate := who.permissions.Can(ctx, personalCreate)
	if strings.HasSuffix(r.URL.Path, "/scopeOptions") {
		return writeData(w, http.StatusOK, map[string]any{"groups": []any{}, "presets": []any{}, "maxScopedKeyDays": maximum, "defaultExpiresInDays": rules.DefaultDays, "mayCreate": mayCreate})
	}
	var existing *keyPermissions
	if id := r.PathValue("keyId"); id != "" {
		key, err := lookupKey(ctx, s.db, who.principal.ID, id)
		if err != nil {
			return err
		}
		existing = decodePermissions(key.permissions)
	}
	grants, err := s.grantable(ctx, who.permissions, existing)
	if err != nil {
		return err
	}
	return writeData(w, http.StatusOK, map[string]any{"unrestricted": who.permissions.IsUnrestricted(), "grants": grants, "templates": []any{readOnlyTemplate(grants)}, "objectSources": []any{}, "maxScopedKeyDays": maximum, "defaultExpiresInDays": rules.DefaultDays, "mayCreate": mayCreate, "allowSameAsMe": rules.AllowSameAsMe})
}

func readOnlyTemplate(grants []grantableResource) map[string]any {
	permissions := keyPermissions{Grants: []authorization.Grant{}}
	for _, resource := range grants {
		grant := authorization.Grant{Resource: resource.Resource}
		for _, action := range resource.Actions {
			prefix, _, _ := strings.Cut(action.Action, ".")
			if action.HumanOnly == nil && action.Risk == nil && (prefix == "access" || prefix == "read" || prefix == "view") {
				grant.Actions = append(grant.Actions, authorization.GrantAction{Action: action.Action, Policy: action.Policy})
			}
		}
		if len(grant.Actions) > 0 {
			permissions.Grants = append(permissions.Grants, grant)
		}
	}
	return map[string]any{"id": "read-only", "title": authorization.Label{Key: "templates.readOnly", Namespace: "@nocobase/app-plugin-api-keys"}, "description": nil, "expiresInDays": nil, "permissions": permissions, "pick": []string{}}
}

func (s *Service) grantable(ctx context.Context, acl *authorization.Permissions, existing *keyPermissions) ([]grantableResource, error) {
	unrestricted := acl.IsUnrestricted()
	held := map[authorization.Check]bool{}
	if !unrestricted {
		snapshot, err := acl.Snapshot(ctx)
		if err != nil {
			return nil, err
		}
		for _, resource := range snapshot.Permissions {
			for _, name := range resource.Actions {
				held[authorization.Check{Resource: resource.Resource, Action: name}] = true
			}
		}
	}
	named := map[authorization.Check]bool{}
	if existing != nil {
		for _, grant := range existing.Grants {
			for _, action := range grant.Actions {
				named[authorization.Check{Resource: grant.Resource, Action: action.Action}] = true
			}
		}
	}
	grants := []grantableResource{}
	positions := map[authorization.Resource]int{}
	for _, entry := range s.acl.CatalogActions() {
		check := entry.Check
		if check.Resource.Type == "page" || !unrestricted && !held[check] && !named[check] {
			continue
		}
		action := grantableAction{Action: check.Action}
		if entry.Title.Key != "" {
			action.Title = entry.Title
		}
		if entry.HumanOnly {
			action.HumanOnly = "This action requires a signed-in person."
		}
		if entry.HumanOnlyReason.Key != "" {
			action.HumanOnly = entry.HumanOnlyReason
		}
		if risk := entry.DisplayRisk(); risk != "" {
			action.Risk = &risk
		}
		if !unrestricted && held[check] && !acl.IsCredential() {
			selected, keys := acl.HeldDataScopes(check)
			if len(selected) > 0 {
				policy, err := json.Marshal(recordScope{Type: "composite", Scopes: selected})
				if err != nil {
					return nil, err
				}
				action.Policy, action.Scopes = policy, keys
			}
		} else if !unrestricted && held[check] {
			decision := acl.Authorize(ctx, check)
			selected := map[string]any{}
			for _, slot := range entry.RecordScopes() {
				if slot.Operation == "create" {
					continue
				}
				limit, ok := decision.Slots[slot.Key]
				if decision.Conditions != nil {
					limit, ok = *decision.Conditions, true
				}
				if !ok {
					continue
				}
				if action.Scopes == nil {
					action.Scopes = map[string][]string{}
				}
				if limit.All {
					action.Scopes[slot.Key] = []string{"allRecords"}
					selected[slot.Key] = map[string]any{"type": "all"}
				} else {
					action.Scopes[slot.Key] = []string{}
					selected[slot.Key] = map[string]any{"type": "records", "ids": limit.IDs}
				}
			}
			if len(selected) > 0 {
				policy, err := json.Marshal(map[string]any{"type": "composite", "scopes": selected})
				if err != nil {
					return nil, err
				}
				action.Policy = policy
			}
		}
		pos, found := positions[check.Resource]
		if !found {
			pos = len(grants)
			positions[check.Resource] = pos
			var title any
			if entry.ResourceTitle.Key != "" {
				title = entry.ResourceTitle
			}
			grants = append(grants, grantableResource{Resource: check.Resource, Title: title})
		}
		grants[pos].Actions = append(grants[pos].Actions, action)
	}
	return grants, nil
}

func (s *Service) scopeRecords(w http.ResponseWriter, r *http.Request, who *actor) error {
	q, ctx := r.URL.Query(), r.Context()
	resource, action, scope := q.Get("resource"), q.Get("action"), q.Get("scope")
	if resource == "" || action == "" || scope == "" {
		return bad("VALIDATION_FAILED", "Specify the resource, action and data scope.")
	}
	page, _, err := paging(r, 50)
	if err != nil {
		return err
	}
	result, hasMore, err := s.pickRecords(ctx, who, resource, action, scope, q.Get("q"), q["id"], page)
	if err != nil {
		return err
	}
	return writeList(w, result, map[string]any{"total": len(result), "hasMore": hasMore})
}

func (s *Service) pickRecords(ctx context.Context, who *actor, resource, action, scope, search string, ids []string, page int) ([]recordView, bool, error) {
	var err error
	if len(ids) > 100 {
		ids = ids[:100]
	}
	result := []recordView{}
	hasMore := false
	actions := s.acl.RegisteredActions()
	check, opts, ok := knownAction(actions, authorization.ActionAccess(resource, action))
	if !ok {
		check, opts, ok = knownAction(actions, authorization.Check{Resource: authorization.Resource{Type: "composite", ID: resource}, Action: action})
	}
	if ok {
		slots := opts.RecordScopes()
		if len(slots) == 1 && check.Resource.Type == "resource" && scope == check.Resource.ID {
			scope = slots[0].Key
		}
		if _, known := s.acl.RecordScope(check, scope); known {
			if limit, policyErr := who.permissions.SlotPolicy(ctx, check, scope); policyErr == nil {
				result, hasMore, err = s.recordPage(ctx, limit, ids, search, page)
				if err != nil {
					return nil, false, err
				}
			}
		}
	}
	return result, hasMore, nil
}

func ident(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }

func (s *Service) recordPage(ctx context.Context, limit authorization.RecordPolicy, ids []string, search string, page int) ([]recordView, bool, error) {
	result := []recordView{}
	dialect, schema, textType := "sqlite", "main", "TEXT"
	idList := `SELECT value FROM json_each(?)`
	if database.IsMySQL(s.db) {
		dialect, schema, textType = "mysql", "", "CHAR"
		idList = `SELECT CAST(value AS BINARY) FROM JSON_TABLE(?, '$[*]' COLUMNS (value VARCHAR(255) PATH '$')) AS entries`
	} else if database.IsPostgres(s.db) {
		dialect, schema = "postgres", ""
		idList = `SELECT jsonb_array_elements_text(CAST(? AS jsonb))`
	} else if database.IsOracle(s.db) {
		dialect, schema, textType = "oracle", "", "VARCHAR2(4000)"
		idList = `SELECT value FROM JSON_TABLE(?, '$[*]' COLUMNS (value VARCHAR2(4000) PATH '$'))`
	}
	tableName, idColumn, titleColumn := "user", "id", "name"
	if limit.Collection != "user" {
		catalog, err := collection.LoadDialect(ctx, s.db, dialect, schema)
		if err != nil {
			return nil, false, err
		}
		c, ok := catalog.Lookup(limit.Collection)
		if !ok || len(c.PrimaryKey) != 1 {
			return result, false, nil
		}
		tableName, idColumn, titleColumn = c.Table, c.Fields[c.PrimaryKey[0]].Column, ""
		for _, key := range []string{"title", "name"} {
			if field, ok := c.Fields[key]; ok && (field.Type == "string" || field.Type == "text") {
				titleColumn = field.Column
				break
			}
		}
	}
	id := `CAST(` + ident(idColumn) + ` AS ` + textType + `)`
	filterID := id
	if dialect == "mysql" {
		filterID = `CAST(` + id + ` AS BINARY)`
	}
	title := id
	if titleColumn != "" {
		column := ident(titleColumn)
		if dialect == "oracle" {
			// Managed text fields may be CLOBs. Keep full titles and search them directly.
			title = `COALESCE(TO_CLOB(` + column + `),TO_CLOB(` + id + `))`
		} else {
			title = `COALESCE(NULLIF(` + column + `,''),` + id + `)`
		}
	}
	table := ident(tableName)
	if schema != "" {
		table = ident(schema) + "." + table
	}
	where := ` FROM ` + table + ` WHERE 1=1`
	if limit.Collection == "user" {
		where += ` AND "deleted_at" IS NULL AND "kind"='person'`
	}
	args := []any{}
	if !limit.All {
		raw, err := json.Marshal(limit.IDs)
		if err != nil {
			return nil, false, err
		}
		where += ` AND ` + filterID + ` IN (` + idList + `)`
		args = append(args, string(raw))
	}
	if len(ids) > 0 {
		raw, err := json.Marshal(ids)
		if err != nil {
			return nil, false, err
		}
		where += ` AND ` + filterID + ` IN (` + idList + `)`
		args = append(args, string(raw))
	}
	if search = strings.TrimSpace(search); search != "" {
		where += ` AND (lower(` + id + `) LIKE lower(?) ESCAPE '!' OR lower(` + title + `) LIKE lower(?) ESCAPE '!')`
		text := containsPattern(search)
		args = append(args, text, text)
	}
	count, offset := 51, (page-1)*50
	if len(ids) > 0 {
		count, offset = len(ids), 0
	}
	pageSQL, args := s.page(args, count, offset)
	rows, err := s.db.QueryContext(ctx, `SELECT `+id+` AS record_id,`+title+` AS record_title`+where+` ORDER BY `+id+pageSQL, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var row recordView
		if err := rows.Scan(&row.ID, &row.Title); err != nil {
			return nil, false, err
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	hasMore := len(ids) == 0 && len(result) > 50
	if hasMore {
		result = result[:50]
	}
	return result, hasMore, nil
}
