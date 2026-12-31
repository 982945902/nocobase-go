package roster

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
)

type historyCursor struct {
	CreatedAt string `json:"createdAt"`
	Revision  int    `json:"revision"`
	ID        string `json:"id"`
}

func (s routes) history(w http.ResponseWriter, r *http.Request, _ *authorization.Permissions) error {
	ctx := r.Context()
	id := r.PathValue("agentId")
	if _, err := required(ctx, s.h.DB, id); err != nil {
		return err
	}
	query := r.URL.Query()
	limit := 50
	if query.Has("pageSize") {
		n, err := strconv.Atoi(query.Get("pageSize"))
		if err != nil || n < 1 || n > 100 {
			return input("pageSize", "Expected a number between 1 and 100")
		}
		limit = n
	}
	statement := `SELECT c."id",c."created_at",c."revision",c."action",c."actor_user_id",u."name",c."changes" FROM "ag_agent_changes" c LEFT JOIN "user" u ON u."id"=c."actor_user_id" WHERE c."agent_id"=?`
	args := []any{id}
	if query.Has("afterRevision") {
		rev, err := strconv.Atoi(query.Get("afterRevision"))
		if err != nil || rev < 0 {
			return input("afterRevision", "Expected a non-negative revision")
		}
		statement += ` AND c."revision">?`
		args = append(args, rev)
	}
	if query.Has("pageToken") {
		var cursor historyCursor
		raw, err := base64.RawURLEncoding.DecodeString(query.Get("pageToken"))
		if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.ID == "" || cursor.CreatedAt == "" || cursor.Revision < 1 {
			return invalid("Invalid page token.", nil)
		}
		statement += ` AND (c."created_at"<? OR (c."created_at"=? AND (c."revision"<? OR (c."revision"=? AND c."id"<?))))`
		at := database.UTCDateTime(cursor.CreatedAt)
		args = append(args, at, at, cursor.Revision, cursor.Revision, cursor.ID)
	}
	page := ` LIMIT ?`
	if database.IsOracle(s.h.DB) {
		page = ` FETCH FIRST ? ROWS ONLY`
	}
	rows, err := s.h.DB.QueryContext(ctx, statement+` ORDER BY c."created_at" DESC,c."revision" DESC,c."id" DESC`+page, append(args, limit+1)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	result := []map[string]any{}
	meta := map[string]any{}
	var last historyCursor
	for rows.Next() {
		if len(result) == limit {
			meta["nextPageToken"] = base64.RawURLEncoding.EncodeToString([]byte(jsonValue(last)))
			break
		}
		var action string
		var actor, name sql.NullString
		var changes []byte
		var created database.UTCDateTime
		if err = rows.Scan(&last.ID, &created, &last.Revision, &action, &actor, &name, &changes); err != nil {
			return err
		}
		last.CreatedAt = string(created)
		if !slices.Contains([]string{"created", "updated", "enabled", "disabled", "variables", "archived", "restored"}, action) {
			action = "updated"
		}
		result = append(result, map[string]any{"id": last.ID, "createdAt": last.CreatedAt, "revision": last.Revision, "agentId": id, "action": action, "actorUserId": nullable(actor), "actorName": nullable(name), "changes": jsonRows(changes)})
	}
	if err = rows.Err(); err != nil {
		return err
	}
	return render(w, http.StatusOK, result, meta)
}

func (s routes) runDirectory(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
	ctx := r.Context()
	user := p.Principal().ID
	personal := strings.HasPrefix(r.URL.Path, "/api/me/")
	names := strings.HasSuffix(r.URL.Path, "/agentNames")
	var where string
	var args []any
	if personal {
		where = ` WHERE (r."actor_user_id"=? OR r."owner_user_id"=?)`
		args = append(args, user, user)
	}
	if !names {
		kind, id := r.URL.Query().Get("subjectKind"), r.URL.Query().Get("subjectId")
		if kind == "" || len(kind) > 64 {
			return input("subjectKind", "Invalid subject kind")
		}
		if id == "" || len(id) > 64 {
			return input("subjectId", "Invalid subject identifier")
		}
		if !personal {
			where = ` WHERE (r."subject_kind"<>'conversation' OR r."actor_user_id"=? OR r."owner_user_id"=?)`
			args = append(args, user, user)
		}
		where += ` AND r."subject_kind"=? AND r."subject_id"=?`
		args = append(args, kind, id)
	}
	statement := `SELECT a."id",a."name",a."name_text",a."type",a."deleted_at" FROM "ag_agents" a`
	if personal || !names {
		statement += ` WHERE a."id" IN (SELECT r."agent_id" FROM "ag_runs" r` + where + `)`
	}
	rows, err := s.h.DB.QueryContext(ctx, statement+` ORDER BY a."name",a."id"`, args...)
	if err != nil {
		return err
	}
	result := []map[string]any{}
	known := map[string]bool{}
	for rows.Next() {
		var id, name, kind string
		var text []byte
		var deleted sql.NullString
		if err = rows.Scan(&id, &name, &text, &kind, &deleted); err != nil {
			rows.Close()
			return err
		}
		if kind == "online" {
			kind = "chat"
		} else {
			kind = "coding"
		}
		result = append(result, map[string]any{"id": id, "name": name, "nameText": i18n(text), "type": kind, "deleted": deleted.Valid, "hasPage": true})
		known[id] = true
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if !names {
		return listResponse(w, result)
	}
	all := !personal && p.Can(ctx, authorization.ActionAccess("agents.usage", "read"))
	statement = `SELECT DISTINCT r."agent_id",COALESCE(s."title",r."model_service",''),COALESCE(r."model",'') FROM "ag_runs" r LEFT JOIN "ag_model_services" s ON s."name"=r."model_service" WHERE r."agent_type"='online'`
	args = nil
	if !all {
		statement += ` AND (r."actor_user_id"=? OR r."owner_user_id"=?)`
		args = append(args, user, user)
	}
	statement += ` AND (r."subject_kind"<>'conversation' OR r."actor_user_id"=? OR r."owner_user_id"=?) ORDER BY 2,3,1`
	args = append(args, user, user)
	rows, err = s.h.DB.QueryContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var title, model sql.NullString
		if err = rows.Scan(&id, &title, &model); err != nil {
			return err
		}
		if id == "" || known[id] {
			continue
		}
		known[id] = true
		name := title.String
		if model.String != "" {
			if name != "" {
				name += " · "
			}
			name += model.String
		}
		result = append(result, map[string]any{"id": id, "name": name, "nameText": nil, "type": "chat", "deleted": false, "hasPage": false})
	}
	if err = rows.Err(); err != nil {
		return err
	}
	return listResponse(w, result)
}
