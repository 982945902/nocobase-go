package approvals

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"

	"nocobase.local/server/internal/authorization"
)

type flowAudience struct {
	Start struct {
		AllUsers   bool     `json:"allUsers,omitempty"`
		Initiators []object `json:"initiators,omitempty"`
	} `json:"start"`
	ids, roles, assigned []string
}

func (a *flowAudience) resolve(raw, env string) error {
	if err := json.Unmarshal([]byte(raw), a); err != nil {
		return err
	}
	if a.Start.AllUsers {
		a.Start.Initiators = nil
		return nil
	}
	a.ids, a.roles = []string{}, []string{}
	useEnv := false
	for i, entry := range a.Start.Initiators {
		kind := asString(entry["type"])
		params := asObject(entry["params"])
		safe := object{"type": kind}
		switch kind {
		case "env":
			useEnv = true
		case "users":
			ids := stringsOf(params["userIds"])
			a.ids = append(a.ids, ids...)
			safe["params"] = object{"userIds": ids}
		case "role":
			roles := stringsOf(params["roles"])
			if scope := asString(params["scope"]); scope == "" || scope == "app" {
				a.roles = append(a.roles, roles...)
			}
			safe["params"] = object{"roles": roles}
		}
		a.Start.Initiators[i] = safe
	}
	if useEnv && env != "" {
		var stored object
		if err := decodeStoredJSON(env, &stored); err != nil {
			return err
		}
		a.assigned = stringsOf(stored["users"])
		a.ids = append(a.ids, a.assigned...)
	}
	return nil
}

func (a *flowAudience) includes(actor string, roles []string) bool {
	if a.Start.AllUsers || slices.Contains(a.ids, actor) {
		return true
	}
	for _, role := range a.roles {
		if slices.Contains(roles, role) {
			return true
		}
	}
	return false
}

func (s *service) flowCatalog(ctx context.Context, p *authorization.Permissions, cards bool) (object, error) {
	if !cards && !p.Can(ctx, authorization.ActionAccess(flowsResource, "view")) {
		return nil, denied()
	}
	tx, err := s.host.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	items := []object{}
	result := object{"items": items}
	actor := p.Principal().ID
	stmt := `SELECT f.key,f.current_version_id,COALESCE(s.enabled,false),COALESCE(s.revision,0),(SELECT jsonb_object_agg(path,content) FROM jsonb_each_text(CAST(v.files AS jsonb)) AS file(path,content) WHERE path IN ('approval.json','flow.json') OR path LIKE 'locales/%.json'),CAST(jsonb_extract_path(CAST(v.env AS jsonb),'start') AS text)
FROM approval_flows f LEFT JOIN approval_flow_settings s ON s.key=f.key LEFT JOIN approval_flow_versions v ON v.id=f.current_version_id AND v.key=f.key`
	var held []string
	if cards {
		var active bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM "user" WHERE id=? AND kind='person' AND disabled_at IS NULL AND deleted_at IS NULL)`, actor).Scan(&active); err != nil {
			return nil, err
		}
		if !active {
			return result, nil
		}
		held, err = stringRows(ctx, tx, `SELECT permission_set_key FROM authorization_permission_set_assignments WHERE subject_id=? AND subject_type='user'`, actor)
		if err != nil {
			return nil, err
		}
		stmt += " WHERE s.enabled AND v.state='ready'"
	}
	rows, err := tx.QueryContext(ctx, stmt+" ORDER BY f.key")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var flows map[string]object
	var refs []string
	if !cards {
		flows = map[string]object{}
	}
	for rows.Next() {
		var key string
		var current sql.NullInt64
		var enabled bool
		var revision int
		var raw []byte
		var env sql.NullString
		if err := rows.Scan(&key, &current, &enabled, &revision, &raw, &env); err != nil {
			return nil, err
		}
		item := object{"key": key}
		if raw != nil {
			var files map[string]string
			if err := json.Unmarshal(raw, &files); err != nil {
				return nil, err
			}
			var audience flowAudience
			if err := audience.resolve(files["flow.json"], env.String); err != nil {
				if cards {
					continue
				}
				return nil, err
			}
			if cards && !audience.includes(actor, held) {
				continue
			}
			labels, err := approvalLabels(files)
			if err != nil {
				return nil, err
			}
			item["labels"] = labels
			if !cards {
				refs = append(refs, audience.ids...)
				labels["flow.json"] = jsonText(audience)
				item["env"] = object{"start": object{"users": audience.assigned}}
			}
		}
		if !cards {
			flow := object{"key": key}
			if current.Valid {
				flow["currentVersionId"] = id(current.Int64)
			}
			item["flow"] = flow
			item["settings"] = object{"enabled": enabled, "revision": revision}
			flows[key] = item
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	result["items"] = items
	if !cards && len(items) != 0 {
		people := map[string]string{}
		result["people"] = people
		if err := readVersionSummaries(ctx, tx, versionSummaryQuery+" ORDER BY v.key,v.no DESC", []any{true, "", true, "", true, ""}, flows, people); err != nil {
			return nil, err
		}
		if err := approvalPeople(ctx, tx, refs, people); err != nil {
			return nil, err
		}
	}
	return result, tx.Commit()
}
