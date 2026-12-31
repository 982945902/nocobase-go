package approvals

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
)

func (s *service) managementSnapshot(ctx context.Context, path, key string, query url.Values, source *VersionFiles) (object, error) {
	if !keyPattern.MatchString(key) {
		return nil, errors.New("invalid approval key")
	}
	tx, err := s.host.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var current sql.NullInt64
	var enabled bool
	var revision int
	var updater, display sql.NullString
	var updated any
	err = tx.QueryRowContext(ctx, `SELECT f.current_version_id,COALESCE(s.enabled,false),COALESCE(s.revision,0),s.updated_by_id,s.updated_at,COALESCE(NULLIF(u.name,''),NULLIF(u.username,'')) FROM approval_flows f LEFT JOIN approval_flow_settings s ON s.key=f.key LEFT JOIN "user" u ON u.id=s.updated_by_id WHERE f.key=?`, key).Scan(&current, &enabled, &revision, &updater, &updated, &display)
	if errors.Is(err, sql.ErrNoRows) {
		return object{"key": key}, nil
	}
	if err != nil {
		return nil, err
	}
	flow := object{"key": key}
	if current.Valid {
		flow["currentVersionId"] = id(current.Int64)
	}
	settings := object{"enabled": enabled, "revision": revision}
	out := object{"key": key, "flow": flow, "settings": settings}
	people := map[string]string{}
	out["people"] = people
	if path == "/approvalFlows/:key/settings" {
		out["config"] = object{"mode": s.mode, "agent": false}
		if updater.Valid {
			settings["updatedById"] = updater.String
			settings["updatedAt"] = timestamp(updated)
			people[updater.String] = display.String
		}
	} else if path == "/approvalFlows/:key/fields" || path == "/approvalFlows/:key/initiators" {
		if err := selectedOptions(ctx, tx, key, path, current, query, out); err != nil {
			return nil, err
		}
	} else if path == "/approvalFlows/:key/deliveries" {
		page, size, err := managementPage(query)
		if err != nil {
			return nil, err
		}
		rows, total, err := deliveryPage(ctx, tx, key, page, size)
		if err != nil {
			return nil, err
		}
		out["deliveries"], out["total"] = rows, total
	} else if err := managementVersions(ctx, tx, key, path, query, out, people, source); err != nil {
		return nil, err
	} else if source != nil {
		if err := source.project(ctx, tx, key, out, people); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

func approvalInteger(raw string) (int, error) {
	n, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		value, e := strconv.ParseUint(strings.TrimSpace(raw), 0, 53)
		if e != nil {
			return 0, errors.New("invalid approval integer")
		}
		n = float64(value)
	}
	if n < 1 || n > 9007199254740991 || float64(int(n)) != n {
		return 0, errors.New("invalid approval integer")
	}
	return int(n), nil
}

func managementPage(query url.Values) (int, int, error) {
	page, size := 1, 20
	for name, dest := range map[string]*int{"page": &page, "pageSize": &size} {
		if !query.Has(name) {
			continue
		}
		n, err := approvalInteger(query.Get(name))
		if err != nil {
			return 0, 0, err
		}
		*dest = n
	}
	if size > 100 {
		return 0, 0, errors.New("invalid approval page size")
	}
	return page, size, nil
}

func selectedOptions(ctx context.Context, tx *sql.Tx, key, path string, current sql.NullInt64, query url.Values, out object) error {
	fields := path == "/approvalFlows/:key/fields"
	param := "from"
	if fields {
		param = "version"
	}
	where := "key=? AND id=?"
	args := []any{key, current}
	if raw := query.Get(param); raw != "" && raw != "current" {
		no, err := approvalInteger(raw)
		if err != nil {
			return err
		}
		where = "key=? AND no=?"
		args[1] = no
	} else if fields && !current.Valid {
		where = "key=? ORDER BY no DESC LIMIT 1"
		args = args[:1]
	}
	var no int
	var raw, env string
	projection := "COALESCE(CAST(files AS jsonb)->>'flow.json',''),COALESCE(CAST(jsonb_extract_path(CAST(env AS jsonb),'start') AS text),'')"
	if fields {
		projection = "COALESCE(CAST(files AS jsonb)->>'model.json',''),''"
	}
	err := tx.QueryRowContext(ctx, "SELECT no,"+projection+" FROM approval_flow_versions WHERE "+where, args...).Scan(&no, &raw, &env)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		out["selection"] = no
	}
	if fields {
		var model struct {
			Fields []json.RawMessage `json:"fields"`
		}
		if err == nil && json.Unmarshal([]byte(raw), &model) == nil && model.Fields != nil {
			out["model"] = model
		}
		return nil
	}
	page, size, e := managementPage(query)
	if e != nil {
		return e
	}
	out["rows"], out["total"] = []object{}, 0
	if err != nil {
		return nil
	}
	var audience flowAudience
	if err := audience.resolve(raw, env); err != nil {
		return nil
	}
	filter := `u.kind='person' AND u.disabled_at IS NULL AND u.deleted_at IS NULL`
	order := "u.id"
	args = nil
	if !audience.Start.AllUsers {
		ids, roles := audience.ids, audience.roles
		if len(ids) == 0 && len(roles) == 0 {
			return nil
		}
		filter += ` AND (u.id IN (SELECT jsonb_array_elements_text(CAST(? AS jsonb))) OR EXISTS (SELECT 1 FROM authorization_permission_set_assignments a WHERE a.subject_type='user' AND a.subject_id=u.id AND a.permission_set_key IN (SELECT jsonb_array_elements_text(CAST(? AS jsonb)))))`
		args = []any{jsonText(ids), jsonText(roles)}
		order = `length(u.id),u.id COLLATE "C"`
	}
	var total int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM "user" u WHERE `+filter, args...).Scan(&total); err != nil {
		return err
	}
	out["total"] = total
	if total == 0 || page-1 > (total-1)/size {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT u.id, COALESCE(NULLIF(u.name,''),u.username,'') FROM "user" u WHERE `+filter+" ORDER BY "+order+" LIMIT ? OFFSET ?", append(args, size, (page-1)*size)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	result := []object{}
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return err
		}
		result = append(result, object{"id": id, "name": name})
	}
	out["rows"] = result
	return rows.Err()
}

const versionSummaryQuery = `WITH refs AS (
 SELECT version_id,0 AS active FROM approval_flow_documents WHERE (? OR approval_key=?) AND version_id>0
 UNION ALL SELECT version_id, CASE WHEN latest AND status IN ('running','returned') THEN 1 ELSE 0 END FROM approval_flow_runs WHERE (? OR approval_key=?)
), totals AS (SELECT version_id,SUM(active) AS active FROM refs GROUP BY version_id)
SELECT v.key,v.id,v.no,v.hash,v.source,v.state,v.author_id,v.message,CAST(v.origin AS text),v.created_at,v.revision,v.first_used_at,v.needs_people,
 COALESCE(NULLIF(u.name,''),NULLIF(u.username,'')),t.active
FROM approval_flow_versions v LEFT JOIN "user" u ON u.id=v.author_id LEFT JOIN totals t ON t.version_id=v.id WHERE (? OR v.key=?)`

func managementVersions(ctx context.Context, tx *sql.Tx, key, path string, query url.Values, out object, people map[string]string, source *VersionFiles) error {
	stmt := versionSummaryQuery
	args := []any{false, key, false, key, false, key}
	if source != nil {
		stmt += " AND v.no=?"
		args = append(args, source.number)
	} else if path == "/approvalFlows/:key/versions" {
		var total int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM approval_flow_versions WHERE key=?", key).Scan(&total); err != nil {
			return err
		}
		out["total"] = total
		page, size, err := managementPage(query)
		if err != nil {
			return err
		}
		stmt += " ORDER BY v.no DESC LIMIT ? OFFSET ?"
		args = append(args, size, (page-1)*size)
	} else {
		stmt += " ORDER BY v.no DESC"
		var files []byte
		err := tx.QueryRowContext(ctx, `SELECT v.files FROM approval_flows f JOIN approval_flow_versions v ON v.id=f.current_version_id AND v.key=f.key WHERE f.key=?`, key).Scan(&files)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if files != nil {
			labels, err := approvalTitleFiles(files)
			if err != nil {
				return err
			}
			out["labels"] = labels
		}
	}
	return readVersionSummaries(ctx, tx, stmt, args, map[string]object{key: out}, people)
}

func readVersionSummaries(ctx context.Context, tx *sql.Tx, stmt string, args []any, flows map[string]object, people map[string]string) error {
	for _, out := range flows {
		out["versions"] = []object{}
		out["counts"] = map[string]int64{}
	}
	rows, err := tx.QueryContext(ctx, stmt, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var v version
		var name sql.NullString
		var active sql.NullInt64
		if err := rows.Scan(&v.Key, &v.ID, &v.No, &v.Hash, &v.Source, &v.State, &v.Author, &v.Message, &v.Origin, &v.Created, &v.Revision, &v.FirstUsed, &v.NeedsPeople, &name, &active); err != nil {
			return err
		}
		out := flows[v.Key]
		if out == nil {
			continue
		}
		row := object{"id": id(v.ID), "no": v.No, "hash": v.Hash, "source": v.Source, "state": v.State, "message": nullString(v.Message), "createdAt": timestamp(v.Created), "revision": v.Revision, "firstUsedAt": timestamp(v.FirstUsed), "needsPeople": v.NeedsPeople}
		if v.Author.Valid {
			row["authorId"] = v.Author.String
			people[v.Author.String] = name.String
		}
		if active.Valid {
			out["counts"].(map[string]int64)[id(v.ID)] = active.Int64
		}
		if v.Origin.Valid {
			var origin any
			if err := decodeStoredJSON(v.Origin.String, &origin); err != nil {
				return err
			}
			row["origin"] = origin
		}
		out["versions"] = append(out["versions"].([]object), row)
	}
	return rows.Err()
}

func approvalTitleFiles(files []byte) (map[string]string, error) {
	var bundle map[string]string
	if err := json.Unmarshal(files, &bundle); err != nil {
		return nil, err
	}
	return approvalLabels(bundle)
}

func approvalLabels(bundle map[string]string) (map[string]string, error) {
	var approval struct {
		Name        string  `json:"name"`
		Icon        *string `json:"icon,omitempty"`
		Category    string  `json:"category,omitempty"`
		Description string  `json:"description,omitempty"`
	}
	json.Unmarshal([]byte(bundle["approval.json"]), &approval)
	raw, err := json.Marshal(approval)
	if err != nil {
		return nil, err
	}
	result := map[string]string{"approval.json": string(raw)}
	for file, raw := range bundle {
		if !strings.HasPrefix(file, "locales/") || !strings.HasSuffix(file, ".json") {
			continue
		}
		var texts object
		if json.Unmarshal([]byte(raw), &texts) != nil {
			continue
		}
		labels := map[string]string{}
		for _, key := range []string{approval.Name, approval.Category, approval.Description} {
			if key == "" {
				continue
			}
			name, ok := texts[key].(string)
			if !ok {
				var value any = texts
				for _, part := range strings.Split(key, ".") {
					items, _ := value.(object)
					value = items[part]
				}
				name, ok = value.(string)
			}
			if ok {
				labels[key] = name
			}
		}
		if len(labels) > 0 {
			result[file] = jsonText(labels)
		}
	}
	return result, nil
}
