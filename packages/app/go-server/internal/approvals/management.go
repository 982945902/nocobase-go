package approvals

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/migration"
)

func respondList(w http.ResponseWriter, data any, meta object) error {
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(object{"data": data, "meta": meta})
}

func (s *service) listFlows(w http.ResponseWriter, r *http.Request, v viewer) error {
	ctx, db := r.Context(), s.db()
	startable := r.URL.Query().Get("startable") == "true"
	if !startable {
		if err := v.flowAccess(ctx, "view"); err != nil {
			return err
		}
	} else if !v.personal {
		return denied()
	}
	keys, err := stringRows(ctx, db, `SELECT key FROM approval_flows ORDER BY key`)
	if err != nil {
		return err
	}
	data := []object{}
	q := strings.ToLower(r.URL.Query().Get("q"))
	category := r.URL.Query().Get("category")
	for _, key := range keys {
		flow, err := findFlow(ctx, db, key)
		if err != nil {
			return err
		}
		if startable && (!flow.Enabled || !flow.Current.Valid) {
			continue
		}
		var def version
		if flow.Current.Valid {
			def, err = findVersion(ctx, db, "id=?", flow.Current.Int64)
		} else {
			def, err = findVersion(ctx, db, "key=? ORDER BY no DESC LIMIT 1", key)
		}
		if err != nil {
			if flow.Last == 0 {
				continue
			}
			return err
		}
		model, err := def.model()
		if err != nil {
			if startable {
				continue
			}
			return err
		}
		item := model.card(key, v.locale)
		if startable {
			allowed, err := s.startable(ctx, db, v, model, def)
			if err != nil {
				return err
			}
			if !allowed {
				continue
			}
		} else {
			if q != "" && !strings.Contains(strings.ToLower(key+" "+asString(item["name"])), q) || category != "" && asString(item["category"]) != category {
				continue
			}
			overview, err := s.overview(ctx, db, v, key, flow)
			if err != nil {
				return err
			}
			for field, value := range overview {
				item[field] = value
			}
			audience, err := initiatorAudience(ctx, db, model, def)
			if err != nil {
				return err
			}
			item["initiators"] = audience
		}
		data = append(data, item)
	}
	return respondList(w, data, object{"total": len(data)})
}

func versionView(ctx context.Context, db migration.Conn, def version, flow flowRow) (object, error) {
	var count, inFlight int
	if err := db.QueryRowContext(ctx, `SELECT count(*),COALESCE(SUM(CASE WHEN status IN ('running','returned') THEN 1 ELSE 0 END),0) FROM approval_flow_documents WHERE version_id=?`, def.ID).Scan(&count, &inFlight); err != nil {
		return nil, err
	}
	var author object
	var err error
	if def.Author.Valid {
		author, err = person(ctx, db, def.Author.String)
		if err != nil {
			return nil, err
		}
	}
	var origin any
	if def.Origin.Valid {
		if err := decodeStoredJSON(def.Origin.String, &origin); err != nil {
			return nil, err
		}
	}
	return object{"id": id(def.ID), "no": def.No, "hash": def.Hash, "revision": def.Revision, "firstUsedAt": timestamp(def.FirstUsed), "frozen": def.FirstUsed != nil, "source": def.Source, "state": def.State, "current": flow.Current.Valid && def.ID == flow.Current.Int64, "author": author, "viaAgent": false, "message": nullString(def.Message), "publishTest": nil, "origin": origin, "createdAt": timestamp(def.Created), "referenced": count > 0, "inFlight": inFlight}, nil
}

func (s *service) overview(ctx context.Context, db migration.Conn, v viewer, key string, flow flowRow) (object, error) {
	ids, err := stringRows(ctx, db, `SELECT CAST(id AS text) FROM approval_flow_versions WHERE key=? ORDER BY no DESC`, key)
	if err != nil {
		return nil, err
	}
	versions := []object{}
	var current object
	var name string
	missing := 0
	inFlight := 0
	for _, versionID := range ids {
		def, err := findVersion(ctx, db, "id=?", versionID)
		if err != nil {
			return nil, err
		}
		if name == "" || def.ID == flow.Current.Int64 {
			model, err := def.model()
			if err != nil {
				return nil, err
			}
			name = asString(model.card(key, v.locale)["name"])
		}
		view, err := versionView(ctx, db, def, flow)
		if err != nil {
			return nil, err
		}
		inFlight += asInt(view["inFlight"])
		if def.NeedsPeople && missing == 0 {
			missing = def.No
		}
		if def.ID == flow.Current.Int64 {
			current = view
		} else {
			versions = append(versions, view)
		}
	}
	settings, err := settingsView(ctx, db, key, s.mode)
	if err != nil {
		return nil, err
	}
	result := object{"key": key, "name": name, "enabled": flow.Enabled, "settingsRevision": settings["revision"], "currentVersion": current, "otherVersions": versions, "missingPeople": missing > 0, "uiBroken": nil, "inFlight": inFlight}
	if missing > 0 {
		result["missingPeopleVersion"] = missing
	}
	return result, nil
}

func approvalMode(cfg config.Config) string {
	if cfg.Setting("approvals.import.enabled").Value == false {
		return "online"
	}
	only := cfg.Setting("approvals.import.only").Value
	if only == "all" {
		return "mixed"
	}
	development := cfg.NodeEnv() == "development"
	if cfg.NodeEnv() == "" {
		var pkg struct{ Nocobase struct{ BuildTarget json.RawMessage } }
		data, err := os.ReadFile(filepath.Join(cfg.Paths.Root, "package.json"))
		development = err == nil && json.Unmarshal(data, &pkg) == nil && pkg.Nocobase.BuildTarget == nil
	}
	if development {
		return "development"
	}
	if only == "new" {
		return "online"
	}
	return "mixed"
}

func settingsView(ctx context.Context, db migration.Conn, key, mode string) (object, error) {
	var enabled bool
	var revision int
	var updatedBy sql.NullString
	var updated any
	err := db.QueryRowContext(ctx, `SELECT enabled,revision,updated_by_id,updated_at FROM approval_flow_settings WHERE key=?`, key).Scan(&enabled, &revision, &updatedBy, &updated)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var who object
	if updatedBy.Valid {
		who, err = person(ctx, db, updatedBy.String)
		if err != nil {
			return nil, err
		}
	} else {
		updated = nil
	}
	return object{"key": key, "mode": mode, "agent": false, "enabled": enabled, "revision": revision, "updatedBy": who, "updatedAt": timestamp(updated)}, nil
}

func (s *service) management(w http.ResponseWriter, r *http.Request, v viewer, key string, parts []string) error {
	if !s.standalone && r.Method == http.MethodDelete {
		return unavailable()
	}
	if !s.standalone && r.Method == http.MethodPatch && len(parts) == 1 && parts[0] == "settings" {
		return unavailable()
	}
	if !s.standalone && r.Method == http.MethodGet && len(parts) == 2 && parts[0] == "versions" {
		return unavailable()
	}
	if !s.standalone && r.Method == http.MethodGet && len(parts) == 1 {
		switch parts[0] {
		case "settings", "overview", "versions", "deliveries", "fields", "initiators":
			return unavailable()
		}
	}
	ctx, db := r.Context(), s.db()
	action := "view"
	if r.Method == http.MethodDelete {
		action = "delete"
	}
	if r.Method == http.MethodPost || r.Method == http.MethodPatch {
		action = "manage"
	}
	if len(parts) == 3 && parts[2] == "env" {
		action = "configure"
	}
	if err := v.flowAccess(ctx, action); err != nil {
		return err
	}
	if action == "manage" && !v.personal {
		return denied()
	}
	flow, err := findFlow(ctx, db, key)
	if err != nil {
		return err
	}
	if len(parts) == 0 && r.Method == http.MethodDelete {
		err := s.mutate(ctx, func(tx migration.Conn) error {
			if err := s.lockRow(ctx, tx, "approval_flows", flow.ID); err != nil {
				return err
			}
			var count int
			if err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM approval_flow_documents WHERE approval_key=? AND version_id IS NOT NULL)+(SELECT count(*) FROM approval_flow_runs WHERE approval_key=?)`, key, key).Scan(&count); err != nil {
				return err
			}
			if count != 0 {
				return state("HAS_DOCUMENTS", "The approval has documents.")
			}
			if _, err := tx.ExecContext(ctx, `UPDATE approval_flow_attachments SET document_id=NULL WHERE document_id IN (SELECT id FROM approval_flow_documents WHERE approval_key=? AND status='draft')`, key); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM approval_flow_documents WHERE approval_key=? AND status='draft'`, key); err != nil {
				return err
			}
			for _, table := range []string{"approval_flow_deliveries", "approval_flow_versions", "approval_flow_settings", "approval_flows"} {
				if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE key=?", key); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		w.WriteHeader(204)
		return nil
	}
	if len(parts) == 1 {
		switch parts[0] {
		case "overview":
			if r.Method != http.MethodGet {
				break
			}
			data, err := s.overview(ctx, db, v, key, flow)
			if err != nil {
				return err
			}
			return respond(w, 200, data)
		case "settings":
			if r.Method == http.MethodPatch {
				input, err := body(w, r)
				if err != nil {
					return err
				}
				enabled, ok := input["enabled"].(bool)
				if !ok || !validRevision(input["revision"]) {
					return invalid("INVALID_ARGUMENT", "Enabled and revision are required.")
				}
				err = s.mutate(ctx, func(tx migration.Conn) error {
					if err := s.lockRow(ctx, tx, "approval_flows", flow.ID); err != nil {
						return err
					}
					actual, err := findFlow(ctx, tx, key)
					if err != nil {
						return err
					}
					if expected := asString(input["currentVersionId"]); expected != "" && expected != id(actual.Current.Int64) {
						return conflict("SETTINGS_CHANGED", "The live approval version changed.")
					}
					if enabled {
						if !actual.Current.Valid {
							return state("NO_CURRENT_VERSION", "Enable an approval version first.")
						}
						def, err := findVersion(ctx, tx, "id=?", actual.Current.Int64)
						if err != nil {
							return err
						}
						if def.State != "ready" {
							return state("NO_CURRENT_VERSION", "Enable an approval version first.")
						}
					}
					return setEnabled(ctx, tx, key, v.id, enabled, input["revision"])
				})
				if err != nil {
					return err
				}
			} else if r.Method != http.MethodGet {
				break
			}
			data, err := settingsView(ctx, db, key, s.mode)
			if err != nil {
				return err
			}
			return respond(w, 200, data)
		case "versions", "deliveries":
			if r.Method != http.MethodGet {
				break
			}
			return s.managementList(w, r, key, flow, parts[0])
		case "fields", "initiators":
			if r.Method != http.MethodGet {
				break
			}
			return s.definitionOptions(w, r, v, key, parts[0], flow)
		}
	}
	if len(parts) < 2 || len(parts) > 3 || parts[0] != "versions" || !validID(parts[1]) {
		return unavailable()
	}
	def, err := findVersion(ctx, db, "key=? AND no=?", key, parts[1])
	if err != nil {
		return err
	}
	if len(parts) == 2 && r.Method == http.MethodGet {
		data, err := s.versionDetail(ctx, db, def, flow)
		if err != nil {
			return err
		}
		return respond(w, 200, data)
	}
	if len(parts) == 2 && r.Method == http.MethodDelete {
		err := s.mutate(ctx, func(tx migration.Conn) error {
			if err := s.lockRow(ctx, tx, "approval_flows", flow.ID); err != nil {
				return err
			}
			current, err := findFlow(ctx, tx, key)
			if err != nil {
				return err
			}
			var count int
			if err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM approval_flow_runs WHERE version_id=?)+(SELECT count(*) FROM approval_flow_documents WHERE version_id=?)`, def.ID, def.ID).Scan(&count); err != nil {
				return err
			}
			if count != 0 {
				return state("HAS_DOCUMENTS", "This version is referenced by a document or run.")
			}
			if current.Current.Int64 == def.ID {
				return state("VERSION_IS_CURRENT", "Use another version before deleting the current version.")
			}
			if _, err := tx.ExecContext(ctx, `UPDATE approval_flow_versions SET parent_id=NULL WHERE key=? AND parent_id=?`, key, def.ID); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `DELETE FROM approval_flow_versions WHERE id=?`, def.ID)
			return err
		})
		if err != nil {
			return err
		}
		s.versionChanged(ctx, "deleted", def)
		w.WriteHeader(204)
		return nil
	}
	if len(parts) == 3 && ((parts[2] == "enable" && r.Method == http.MethodPost) || (parts[2] == "env" && r.Method == http.MethodPatch)) {
		input, err := body(w, r)
		if err != nil {
			return err
		}
		if !validRevision(input["revision"]) {
			return invalid("INVALID_ARGUMENT", "Revision is required.")
		}
		err = s.mutate(ctx, func(tx migration.Conn) error {
			if err := s.lockRow(ctx, tx, "approval_flows", flow.ID); err != nil {
				return err
			}
			current, err := findVersion(ctx, tx, "id=?", def.ID)
			if err != nil {
				return err
			}
			if current.Revision != asInt(input["revision"]) {
				return conflict("DRAFT_CHANGED", "The approval version changed. Reload it before editing.")
			}
			model, err := current.model()
			if err != nil {
				return err
			}
			if parts[2] == "env" {
				if current.FirstUsed != nil {
					return conflict("VERSION_FROZEN", "A used version cannot be edited.")
				}
				if current.Env == nil {
					current.Env = object{}
				}
				start := asObject(current.Env["start"])
				nodes := asObject(current.Env["nodes"])
				if changes, ok := input["start"].(object); ok {
					if err := mergePeople(ctx, tx, start, changes); err != nil {
						return err
					}
					current.Env["start"] = start
				}
				if changes, ok := input["nodes"].(object); ok {
					for name, raw := range changes {
						if model.Places[name] == nil {
							return invalid("DEFINITION_INVALID", "Unknown approval node: "+name)
						}
						owner := asObject(nodes[name])
						if err := mergePeople(ctx, tx, owner, asObject(raw)); err != nil {
							return err
						}
						nodes[name] = owner
					}
					current.Env["nodes"] = nodes
				}
				current.Env = importAssignments(model, current.Env, nil)
				raw := jsonText(current.Env)
				_, err = tx.ExecContext(ctx, `UPDATE approval_flow_versions SET env=?,env_hash=?,revision=revision+1,needs_people=?,updated_by_id=?,updated_at=? WHERE id=?`, raw, sha(raw), missingPeople(model, current.Env), v.id, now(), def.ID)
				return err
			}
			if problems := s.versionProblems(ctx, current); len(problems) != 0 {
				return definitionIssues(problems)
			}
			if missingPeople(model, current.Env) {
				return state("ENV_MISSING", "The approval version still needs people.")
			}
			if _, err := tx.ExecContext(ctx, `UPDATE approval_flows SET current_version_id=?,revision=revision+1,updated_at=? WHERE id=?`, def.ID, now(), flow.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE approval_flow_versions SET state='ready' WHERE id=?`, def.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE approval_flow_deliveries SET applied=true,hash=?,env_hash=? WHERE key=? AND version_no=?`, current.Hash, sha(jsonText(importAssignments(model, current.Env, nil))), key, def.No); err != nil {
				return err
			}
			if input["enableFlow"] != false {
				return setEnabled(ctx, tx, key, v.id, true, nil)
			}
			return nil
		})
		if err != nil {
			return err
		}
		def, err = findVersion(ctx, db, "id=?", def.ID)
		if err != nil {
			return err
		}
		flow, err = findFlow(ctx, db, key)
		if err != nil {
			return err
		}
		var data object
		if parts[2] == "env" {
			s.versionChanged(ctx, "updated", def, "env")
			data, err = s.versionEditor(ctx, db, def)
		} else {
			s.versionChanged(ctx, "activated", def)
			data, err = versionView(ctx, db, def, flow)
		}
		if err != nil {
			return err
		}
		return respond(w, 200, data)
	}
	return unavailable()
}

func setEnabled(ctx context.Context, db migration.Conn, key, actor string, enabled bool, expected any) error {
	return setEnabledAt(ctx, db, key, actor, enabled, expected, now())
}

func setEnabledAt(ctx context.Context, db migration.Conn, key, actor string, enabled bool, expected any, at time.Time) error {
	if _, err := db.ExecContext(ctx, `INSERT INTO approval_flow_settings (key,updated_at) VALUES (?,?) ON CONFLICT (key) DO NOTHING`, key, at); err != nil {
		return err
	}
	var revision int
	var current bool
	if err := db.QueryRowContext(ctx, `SELECT enabled,revision FROM approval_flow_settings WHERE key=?`, key).Scan(&current, &revision); err != nil {
		return err
	}
	if expected != nil && revision != asInt(expected) {
		return conflict("SETTINGS_CHANGED", "Approval settings changed. Refresh before editing.")
	}
	if current == enabled {
		return nil
	}
	_, err := db.ExecContext(ctx, `UPDATE approval_flow_settings SET enabled=?,revision=revision+1,updated_by_id=?,updated_at=? WHERE key=?`, enabled, actor, at, key)
	return err
}

func mergePeople(ctx context.Context, db migration.Conn, owner, changes object) error {
	for key, value := range changes {
		if value == nil {
			delete(owner, key)
			continue
		}
		if asList(value) == nil {
			return invalid("INVALID_ARGUMENT", "An environment people list must be an array.")
		}
		list := stringsOf(value)
		for _, id := range list {
			var personID string
			err := db.QueryRowContext(ctx, `SELECT id FROM "user" WHERE id=? AND kind='person' AND disabled_at IS NULL AND deleted_at IS NULL`, id).Scan(&personID)
			if errors.Is(err, sql.ErrNoRows) {
				return invalid("INVALID_ASSIGNEE", "The selected person is unavailable.")
			}
			if err != nil {
				return err
			}
		}
		owner[key] = value
	}
	return nil
}

func deliveryPage(ctx context.Context, db migration.Conn, key string, page, size int) ([]object, int, error) {
	var total int
	data := []object{}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM approval_flow_deliveries WHERE key=?`, key).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := db.QueryContext(ctx, `SELECT id,channel,reference,outcome,version_no,created_at FROM approval_flow_deliveries WHERE key=? ORDER BY id DESC LIMIT ? OFFSET ?`, key, size, (page-1)*size)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var rowID int64
		var channel, outcome string
		var ref sql.NullString
		var no sql.NullInt64
		var created any
		if err := rows.Scan(&rowID, &channel, &ref, &outcome, &no, &created); err != nil {
			return nil, 0, err
		}
		if channel == "startup" && filepath.IsAbs(ref.String) {
			ref = sql.NullString{}
		}
		var versionNo any
		if no.Valid {
			versionNo = no.Int64
		}
		data = append(data, object{"id": id(rowID), "channel": channel, "reference": nullString(ref), "outcome": outcome, "versionNo": versionNo, "createdAt": timestamp(created)})
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return data, total, nil
}

func (s *service) managementList(w http.ResponseWriter, r *http.Request, key string, flow flowRow, kind string) error {
	ctx, db := r.Context(), s.db()
	page, size := queryInt(r, "page", 1, 1000000), queryInt(r, "pageSize", 20, 100)
	data := []object{}
	var total int
	if kind == "versions" {
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM approval_flow_versions WHERE key=?`, key).Scan(&total); err != nil {
			return err
		}
		ids, err := stringRows(ctx, db, `SELECT CAST(id AS text) FROM approval_flow_versions WHERE key=? ORDER BY no DESC LIMIT ? OFFSET ?`, key, size, (page-1)*size)
		if err != nil {
			return err
		}
		for _, versionID := range ids {
			def, err := findVersion(ctx, db, "id=?", versionID)
			if err != nil {
				return err
			}
			view, err := versionView(ctx, db, def, flow)
			if err != nil {
				return err
			}
			data = append(data, view)
		}
	} else {
		var err error
		data, total, err = deliveryPage(ctx, db, key, page, size)
		if err != nil {
			return err
		}
	}
	meta := object{"total": total, "page": page, "pageSize": size}
	if kind == "versions" {
		meta["enabled"] = flow.Enabled
	}
	return respondList(w, data, meta)
}

func environmentView(ctx context.Context, db migration.Conn, env object) (object, error) {
	view := object{"nodes": object{}}
	convert := func(raw object) (object, error) {
		out := object{}
		for key, values := range raw {
			people := []object{}
			for _, personID := range stringsOf(values) {
				ref, err := person(ctx, db, personID)
				if err != nil {
					return nil, err
				}
				if ref == nil {
					ref = object{"id": personID, "nickname": personID}
				}
				people = append(people, ref)
			}
			out[key] = people
		}
		return out, nil
	}
	if input, ok := env["start"].(object); ok {
		start, err := convert(input)
		if err != nil {
			return nil, err
		}
		view["start"] = start
	}
	for name, raw := range asObject(env["nodes"]) {
		node, err := convert(asObject(raw))
		if err != nil {
			return nil, err
		}
		asObject(view["nodes"])[name] = node
	}
	return view, nil
}

func (s *service) versionDetail(ctx context.Context, db migration.Conn, def version, flow flowRow) (object, error) {
	view, err := versionView(ctx, db, def, flow)
	if err != nil {
		return nil, err
	}
	env, err := environmentView(ctx, db, def.Env)
	if err != nil {
		return nil, err
	}
	view["env"], view["files"] = env, def.Files
	view["missing"], view["problems"], view["dataAccess"] = []object{}, s.versionProblems(ctx, def), []object{}
	view["latestTest"] = object{"runId": nil, "status": "notRun", "revision": def.Revision, "passed": 0, "failed": 0, "incomplete": false}
	return view, nil
}

func (s *service) versionEditor(ctx context.Context, db migration.Conn, def version) (object, error) {
	env, err := environmentView(ctx, db, def.Env)
	if err != nil {
		return nil, err
	}
	files := []object{}
	paths := []string{}
	for name := range def.Files {
		paths = append(paths, name)
	}
	slices.Sort(paths)
	for _, path := range paths {
		files = append(files, object{"path": path, "hash": sha(def.Files[path]), "updatedBy": nil, "viaAgent": false, "at": nil})
	}
	return object{"key": def.Key, "mode": s.mode, "agent": false, "version": object{"id": id(def.ID), "no": def.No}, "revision": def.Revision, "hash": def.Hash, "files": def.Files, "fileList": files, "env": env, "envUpdatedBy": nil, "editable": false, "problems": s.versionProblems(ctx, def), "imports": []string{}, "nodeWrites": object{}}, nil
}

func (s *service) definitionOptions(w http.ResponseWriter, r *http.Request, v viewer, key, kind string, flow flowRow) error {
	ctx, db := r.Context(), s.db()
	var def version
	var err error
	selected := r.URL.Query().Get("version")
	if kind == "initiators" {
		selected = r.URL.Query().Get("from")
	}
	if no := selected; no != "" && no != "current" {
		def, err = findVersion(ctx, db, "key=? AND no=?", key, no)
	} else if flow.Current.Valid {
		def, err = findVersion(ctx, db, "id=?", flow.Current.Int64)
	} else {
		def, err = findVersion(ctx, db, "key=? ORDER BY no DESC LIMIT 1", key)
	}
	if err != nil {
		return err
	}
	model, err := def.model()
	if err != nil {
		return err
	}
	data := []object{}
	if kind == "fields" {
		for _, field := range model.Fields {
			name := asString(field["name"])
			title := asString(field["title"])
			if title == "" {
				title = name
			}
			data = append(data, object{"name": name, "title": model.text(title, v.locale), "type": field["type"], "relation": field["relation"] != nil, "system": false, "facts": field})
		}
	} else {
		var ids []string
		if asBool(model.Start["allUsers"]) {
			ids, err = stringRows(ctx, db, `SELECT id FROM "user" WHERE kind='person' AND disabled_at IS NULL AND deleted_at IS NULL ORDER BY id`)
		} else {
			ids, err = resolvePeople(ctx, db, def.Env, "start", model.Start["initiators"], v.id)
		}
		if err != nil {
			return err
		}
		page, size := queryInt(r, "page", 1, 1000000), queryInt(r, "pageSize", 20, 100)
		start := min(len(ids), (page-1)*size)
		for _, key := range ids[start:min(len(ids), start+size)] {
			who, err := person(ctx, db, key)
			if err != nil {
				return err
			}
			if who != nil {
				data = append(data, who)
			}
		}
		return respondList(w, data, object{"total": len(ids), "page": page, "pageSize": size})
	}
	return respondList(w, data, object{"total": len(data)})
}

func initiatorAudience(ctx context.Context, db migration.Conn, model workflow, def version) (object, error) {
	roles, types := []string{}, []string{}
	users := []object{}
	for _, raw := range asList(model.Start["initiators"]) {
		entry := asObject(raw)
		switch kind := asString(entry["type"]); kind {
		case "role":
			roles = append(roles, stringsOf(asObject(entry["params"])["roles"])...)
		case "env", "users", "user":
			ids, err := resolvePeople(ctx, db, def.Env, "start", entry, "")
			if err != nil {
				return nil, err
			}
			for _, id := range ids {
				who, err := person(ctx, db, id)
				if err != nil {
					return nil, err
				}
				if who != nil && !slices.ContainsFunc(users, func(existing object) bool { return existing["id"] == id }) {
					users = append(users, who)
				}
			}
		default:
			types = append(types, kind)
		}
	}
	slices.Sort(roles)
	slices.Sort(types)
	return object{"allUsers": asBool(model.Start["allUsers"]), "roles": slices.Compact(roles), "users": users, "conditionTypes": slices.Compact(types)}, nil
}

func (d *Directory) Read(ctx context.Context, path, key string, permissions *authorization.Permissions, query url.Values) (map[string]any, error) {
	if d.service == nil {
		return nil, errors.New("approval directory unavailable")
	}
	switch path {
	case "/approvalFlows":
		return d.service.flowCatalog(ctx, permissions, query.Get("startable") == "true")
	case "/approvalFlows/tasks/counts":
		return taskBadgeCounts(ctx, d.service.db(), permissions.Principal().ID)
	case "/approvalFlows/tasks/groups":
		groups, err := taskGroupTotals(ctx, d.service.db(), permissions.Principal().ID)
		if err != nil {
			return nil, err
		}
		return object{"groups": groups}, nil
	}
	if path == "/approvalFlows/people" {
		v := viewer{id: permissions.Principal().ID, permissions: permissions, personal: !permissions.IsCredential()}
		return d.service.peopleSnapshot(ctx, v, query)
	}
	if !permissions.Can(ctx, authorization.ActionAccess(flowsResource, "view")) {
		return nil, errors.New("approval directory permission denied")
	}
	db := d.service.db()
	switch path {
	case "/approvalFlows/:key/overview", "/approvalFlows/:key/settings", "/approvalFlows/:key/versions", "/approvalFlows/:key/deliveries", "/approvalFlows/:key/fields", "/approvalFlows/:key/initiators":
		return d.service.managementSnapshot(ctx, path, key, query, nil)
	case "/approvalFlows/roles":
		roles, err := roleOptions(ctx, db)
		if err != nil {
			return nil, err
		}
		return object{"roles": roles}, nil
	case "/approvalFlows/noticeTemplates":
		rows, err := db.QueryContext(ctx, `SELECT event,channel_type,locale,title,body FROM approval_flow_notice_templates WHERE event IN ('todo','unassigned','cc','approved','rejected','returned','terminated')`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		templates := []object{}
		for rows.Next() {
			var event, channel, locale string
			var title, body *string
			if err := rows.Scan(&event, &channel, &locale, &title, &body); err != nil {
				return nil, err
			}
			templates = append(templates, object{"event": event, "channelType": channel, "locale": locale, "title": title, "body": body})
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return object{"templates": templates}, nil
	default:
		return nil, errors.New("invalid approval directory")
	}
}

func roleOptions(ctx context.Context, db migration.Conn) ([]map[string]any, error) {
	data := []object{}
	rows, err := db.QueryContext(ctx, `SELECT "key",title FROM authorization_permission_sets ORDER BY "key"`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var title sql.NullString
		if err := rows.Scan(&key, &title); err != nil {
			return nil, err
		}
		role := object{"key": key}
		if title.Valid {
			var localized any
			if json.Unmarshal([]byte(title.String), &localized) != nil {
				localized = title.String
			}
			if localized != nil {
				role["title"] = localized
			}
		}
		data = append(data, role)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return data, nil
}

func (s *service) lookup(w http.ResponseWriter, r *http.Request, v viewer, kind string) error {
	ctx, db := r.Context(), s.db()
	if kind == "people" {
		return s.lookupPeople(w, r, v)
	}
	if err := v.flowAccess(ctx, "view"); err != nil {
		return err
	}
	data := []object{}
	switch kind {
	case "functions":
		views := s.functions.List()
		return respondList(w, views, object{"total": len(views)})
	case "roles":
		roles, err := roleOptions(ctx, db)
		if err != nil {
			return err
		}
		data = roles
	case "noticeTemplates":
		templates := map[string]map[string]map[string]object{}
		rows, err := db.QueryContext(ctx, `SELECT event,channel_type,locale,title,body FROM approval_flow_notice_templates ORDER BY event,channel_type,locale`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var event, ch, locale string
			var title, message sql.NullString
			if err := rows.Scan(&event, &ch, &locale, &title, &message); err != nil {
				return err
			}
			if templates[event] == nil {
				templates[event] = map[string]map[string]object{}
			}
			if templates[event][ch] == nil {
				templates[event][ch] = map[string]object{}
			}
			template := object{}
			if title.Valid {
				template["title"] = title.String
			}
			if message.Valid {
				template["body"] = message.String
			}
			templates[event][ch][locale] = template
		}
		if err := rows.Err(); err != nil {
			return err
		}
		return respond(w, 200, templates)
	}
	return respond(w, 200, data)
}

func intParam(raw string) int { n, _ := strconv.Atoi(raw); return n }
