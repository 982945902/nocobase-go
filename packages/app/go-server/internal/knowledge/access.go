package knowledge

import (
	"context"
	"database/sql"
	"net/url"

	"nocobase.local/server/internal/authorization"
)

type Subject struct {
	Type  string `json:"type"`
	ID    string `json:"id"`
	Label any    `json:"label"`
	Hint  any    `json:"hint,omitempty"`
	Known bool   `json:"known"`
}
type SubjectType struct {
	Type  string `json:"type"`
	Title any    `json:"title"`
	Icon  string `json:"icon"`
}
type SubjectProvider interface {
	Type() SubjectType
	Search(context.Context, Space, string, int) ([]Subject, error)
	Describe(context.Context, Space, string) (Subject, error)
	Membership(context.Context, Space, authorization.Principal) ([]string, error)
}

func subjectKey(typ, id string) authorization.Subject {
	return authorization.Subject{Type: typ, ID: id}
}

type users struct{ db conn }

func (users) Type() SubjectType { return SubjectType{"user", "Users", "user"} }
func (p users) Search(ctx context.Context, _ Space, q string, limit int) ([]Subject, error) {
	rows, err := p.db.QueryContext(ctx, `SELECT "id","name","email" FROM "user" WHERE "kind"='person' AND "deleted_at" IS NULL AND (lower("name") LIKE lower(?) ESCAPE '!' OR lower("email") LIKE lower(?) ESCAPE '!') ORDER BY "name","id"`+limitRows(p.db, "?"), like(q), like(q), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Subject{}
	for rows.Next() {
		var id, name string
		var email sql.NullString
		if err := rows.Scan(&id, &name, &email); err != nil {
			return nil, err
		}
		out = append(out, Subject{"user", id, name, nilIfEmpty(email.String), true})
	}
	return out, rows.Err()
}
func (p users) Describe(ctx context.Context, _ Space, id string) (Subject, error) {
	var name string
	var email sql.NullString
	err := p.db.QueryRowContext(ctx, `SELECT "name","email" FROM "user" WHERE "id"=? AND "kind"='person' AND "deleted_at" IS NULL`, id).Scan(&name, &email)
	if err == sql.ErrNoRows {
		return Subject{Type: "user", ID: id, Label: id}, nil
	}
	return Subject{"user", id, name, nilIfEmpty(email.String), err == nil}, err
}
func (users) Membership(_ context.Context, _ Space, p authorization.Principal) ([]string, error) {
	if p.Type == authorization.UserPrincipal {
		return []string{p.ID}, nil
	}
	return nil, nil
}
func (r *request) describeSubject(typ, id string, space Space) (Subject, error) {
	for _, p := range r.s.options.Subjects {
		if p.Type().Type != typ {
			continue
		}
		if _, builtin := p.(users); builtin {
			return users{r.db}.Describe(r.ctx, space, id)
		}
		return p.Describe(r.ctx, space, id)
	}
	return Subject{Type: typ, ID: id, Label: id}, nil
}
func (r *request) matchesSubject(principal authorization.Principal, typ, id string, space Space) (bool, error) {
	if principal.Type == typ && principal.ID == id || principal == r.permissions.Principal() && r.subjects[subjectKey(typ, id)] {
		return true, nil
	}
	for _, p := range r.s.options.Subjects {
		if p.Type().Type != typ {
			continue
		}
		values, err := p.Membership(r.ctx, space, principal)
		if err != nil {
			return false, err
		}
		for _, value := range values {
			if id == value {
				return true, nil
			}
		}
	}
	return false, nil
}
func (r *request) types() []SubjectType {
	types := make([]SubjectType, 0, len(r.s.options.Subjects))
	for _, p := range r.s.options.Subjects {
		types = append(types, p.Type())
	}
	return types
}
func (r *request) listSubjects() error {
	q := r.URL.Query()
	ref, err := r.queryScope()
	if err != nil {
		return err
	}
	level, err := r.rootAccess(ref)
	if err != nil {
		return err
	}
	if level < Manage {
		space, err := r.findSpace(ref)
		if err != nil {
			return err
		}
		allowed := false
		if space != nil {
			docs, err := read(r.ctx, r.db, "kb_docs", `WHERE "space_id"=?`, space["id"])
			if err != nil {
				return err
			}
			for _, doc := range docs {
				l, _, err := r.docAccess(doc, space)
				if err != nil {
					return err
				}
				if l >= Manage {
					allowed = true
					break
				}
			}
		}
		if !allowed {
			return forbidden()
		}
	}
	limit, err := parameter(q.Get("pageSize"), 20, 1, 100)
	if err != nil {
		return err
	}
	results := []Subject{}
	for _, provider := range r.s.options.Subjects {
		if q.Get("type") != "" && q.Get("type") != provider.Type().Type {
			continue
		}
		if found, err := provider.Search(r.ctx, ref, q.Get("q"), min(limit, 50)); err == nil {
			results = append(results, found...)
		}
	}
	return r.json(200, results, record{"types": r.types()})
}

func (r *request) permissionEntries(doc, space record) ([]record, error) {
	rows, err := read(r.ctx, r.db, "kb_doc_access", `WHERE "doc_id"=? ORDER BY CASE "level" WHEN 'manage' THEN 0 WHEN 'edit' THEN 1 WHEN 'propose' THEN 2 ELSE 3 END,"subject_type","subject_id"`, doc["id"])
	if err != nil {
		return nil, err
	}
	entries := make([]record, 0, len(rows))
	for _, row := range rows {
		subject, err := r.describeSubject(str(row["subjectType"]), str(row["subjectId"]), refOf(space))
		if err != nil {
			return nil, err
		}
		entries = append(entries, record{"subject": subject, "level": row["level"]})
	}
	return entries, nil
}
func (r *request) permissionView(doc, space record) (record, error) {
	entries, err := r.permissionEntries(doc, space)
	if err != nil {
		return nil, err
	}
	inherited := []record{}
	if doc["accessMode"] != "custom" {
		chain, err := r.ancestors(doc)
		if err != nil {
			return nil, err
		}
		stopped := false
		for _, parent := range chain {
			entries, err := r.permissionEntries(parent, space)
			if err != nil {
				return nil, err
			}
			if len(entries) > 0 || parent["accessMode"] == "custom" {
				inherited = append(inherited, record{"from": record{"kind": "doc", "id": parent["id"], "title": parent["title"], "mode": parent["accessMode"]}, "entries": entries})
			}
			if parent["accessMode"] == "custom" {
				stopped = true
				break
			}
		}
		if !stopped {
			inherited = append(inherited, record{"from": record{"kind": "space"}, "entries": []record{}})
		}
	}
	return record{"docId": doc["id"], "mode": doc["accessMode"], "entries": entries, "inherited": inherited, "types": r.types()}, nil
}
func (r *request) getPermissions() error {
	state, err := r.permitDoc(r.PathValue("id"), Manage)
	if err != nil {
		return err
	}
	data, err := r.permissionView(state.doc, state.space)
	if err != nil {
		return err
	}
	return r.json(200, data, nil)
}
func (r *request) effectiveAccess() error {
	state, err := r.permitDoc(r.PathValue("id"), Read)
	if err != nil {
		return err
	}
	doc := state.doc
	chain, err := r.ancestors(doc)
	if err != nil {
		return err
	}
	var restricted any
	for _, node := range append([]record{doc}, chain...) {
		if node["accessMode"] == "custom" {
			restricted = record{"id": node["id"], "title": node["title"]}
			break
		}
	}
	var entries int
	if err := r.db.QueryRowContext(r.ctx, `SELECT count(*) FROM "kb_doc_access" WHERE "doc_id"=?`, doc["id"]).Scan(&entries); err != nil {
		return err
	}
	return r.json(200, record{"docId": doc["id"], "mode": doc["accessMode"], "level": levelNames[state.level], "source": state.source, "access": access(state.level), "entryCount": entries, "restrictedBy": restricted}, nil)
}
func (r *request) replacePermissions() error {
	body, err := r.body()
	if err != nil {
		return err
	}
	if err := checked(body, "mode entries", ""); err != nil {
		return err
	}
	mode := str(body["mode"])
	if mode != "inherit" && mode != "custom" {
		return invalid("INVALID_MODE", "mode must be inherit or custom.")
	}
	entries, ok := body["entries"].([]any)
	if !ok || len(entries) > 100 {
		return invalid("INVALID_ENTRIES", "Expected up to 100 grants.")
	}
	var state docState
	id := r.PathValue("id")
	err = r.transact(func() error {
		var err error
		state, err = r.permitDoc(id, Manage)
		if err != nil {
			return err
		}
		old, err := read(r.ctx, r.db, "kb_doc_access", `WHERE "doc_id"=?`, id)
		if err != nil {
			return err
		}
		kept := map[authorization.Subject]bool{}
		for _, row := range old {
			kept[subjectKey(str(row["subjectType"]), str(row["subjectId"]))] = true
		}
		if _, err := r.db.ExecContext(r.ctx, `DELETE FROM "kb_doc_access" WHERE "doc_id"=?`, id); err != nil {
			return err
		}
		seen := map[authorization.Subject]bool{}
		for _, raw := range entries {
			item, _ := raw.(map[string]any)
			subject, _ := item["subject"].(map[string]any)
			typ, idValue, level := str(subject["type"]), str(subject["id"]), str(item["level"])
			key := subjectKey(typ, idValue)
			if seen[key] {
				return invalid("DUPLICATE_SUBJECT", "The same subject occurs twice.")
			}
			seen[key] = true
			if idValue == "" || len(idValue) > 128 {
				return invalid("INVALID_SUBJECT", "Invalid subject identifier.")
			}
			if parseLevel(level) == NoAccess {
				return invalid("INVALID_LEVEL", "Invalid grant level.")
			}
			known, err := r.describeSubject(typ, idValue, refOf(state.space))
			if err != nil {
				return err
			}
			if !known.Known && !kept[key] {
				return invalid("INVALID_SUBJECT", "The subject does not exist.")
			}
			grantID, err := r.persistentID()
			if err != nil {
				return err
			}
			if _, err := set(r.ctx, r.db, "kb_doc_access", "", record{"id": grantID, "docId": id, "spaceId": state.space["id"], "subjectType": typ, "subjectId": idValue, "level": level, "createdById": r.id, "createdAt": now()}); err != nil {
				return err
			}
		}
		if _, err := set(r.ctx, r.db, "kb_docs", `WHERE "id"=?`, record{"accessMode": mode}, id); err != nil {
			return err
		}
		r.changed(str(state.space["id"]), id, "")
		return r.refreshACL(state.space["id"])
	})
	if err != nil {
		return err
	}
	doc, err := r.findDoc(id)
	if err != nil {
		return err
	}
	data, err := r.permissionView(doc, state.space)
	if err != nil {
		return err
	}
	return r.json(200, data, nil)
}

func (r *request) refreshACL(spaceID any) error {
	docs, err := read(r.ctx, r.db, "kb_docs", `WHERE "space_id"=?`, spaceID)
	if err != nil {
		return err
	}
	entries, err := read(r.ctx, r.db, "kb_doc_access", `WHERE "space_id"=?`, spaceID)
	if err != nil {
		return err
	}
	return r.applyACL(spaceID, docs, entries, nil)
}

func (r *request) applyACL(spaceID any, docs, entries []record, planned map[string]*string) error {
	byID := map[string]record{}
	own := map[string]bool{}
	for _, doc := range docs {
		id := str(doc["id"])
		byID[id] = doc
		own[id] = doc["accessMode"] == "custom"
	}
	for _, entry := range entries {
		own[str(entry["docId"])] = true
	}
	for _, doc := range docs {
		id := str(doc["id"])
		at := id
		for depth := 0; at != "" && !own[at]; depth++ {
			if depth >= maxDepth {
				at = ""
				break
			}
			at = str(byID[at]["parentId"])
		}
		key := nilIfEmpty(at)
		if doc["aclKey"] == key {
			continue
		}
		if planned != nil {
			value, ok := planned[id]
			if !ok || value == nil && key != nil || value != nil && *value != key {
				return errReadScope
			}
			delete(planned, id)
		}
		if _, err := set(r.ctx, r.db, "kb_docs", `WHERE "id"=?`, record{"aclKey": key}, id); err != nil {
			return err
		}
		if _, err := set(r.ctx, r.db, "kb_chunks", `WHERE "doc_id"=?`, record{"aclKey": key}, id); err != nil {
			return err
		}
		if doc["kind"] != "folder" {
			if err := r.indexChange(id, str(spaceID), doc["archivedAt"] != nil, false); err != nil {
				return err
			}
		}
	}
	if len(planned) != 0 {
		return errReadScope
	}
	return nil
}

func (r *request) scopeTree(ref Space) ([]Space, error) {
	inherited, err := r.s.options.Access.InheritedSpaces(r.ctx, ref)
	if err != nil {
		return nil, err
	}
	seen := map[Space]bool{ref: true}
	refs := []Space{ref}
	for _, space := range inherited {
		if !seen[space] {
			refs = append(refs, space)
			seen[space] = true
		}
	}
	return refs, nil
}
func (r *request) spaces() error {
	ref, err := r.queryScope()
	if err != nil {
		return err
	}
	refs, err := r.scopeTree(ref)
	if err != nil {
		return err
	}
	showArchived := r.URL.Query().Get("archived") == "true"
	data := []record{}
	for i, current := range refs {
		root, err := r.rootAccess(current)
		if err != nil {
			return err
		}
		space, err := r.findSpace(current)
		if err != nil {
			return err
		}
		docs := []record{}
		if space != nil {
			found, err := read(r.ctx, r.db, "kb_docs", `WHERE "space_id"=? ORDER BY "sort_order","title","id"`, space["id"])
			if err != nil {
				return err
			}
			for _, doc := range found {
				l, source, err := r.docAccess(doc, space)
				if err != nil {
					return err
				}
				if l < Read || doc["archivedAt"] != nil && (!showArchived || l < Edit) {
					continue
				}
				row, err := r.docView(docState{doc, space, l, source}, false)
				if err != nil {
					return err
				}
				docs = append(docs, row)
			}
		}
		if root < Read && len(docs) == 0 {
			if i == 0 {
				return failure(404, "SPACE_NOT_FOUND", "Knowledge space not found.")
			}
			continue
		}
		counts := make(map[string]int)
		for _, doc := range docs {
			if doc["archivedAt"] == nil && doc["parentId"] != nil {
				counts[str(doc["parentId"])]++
			}
		}
		for _, doc := range docs {
			doc["childCount"] = counts[str(doc["id"])]
		}
		title, err := r.s.options.Access.SpaceTitle(r.ctx, current)
		if err != nil {
			return err
		}
		data = append(data, record{"space": record{"id": space["id"], "scope": current.Scope, "scopeId": current.ScopeID, "title": title, "inherited": i > 0, "access": access(root)}, "docs": docs})
	}
	return r.json(200, data, record{"total": len(data)})
}

func versionQuery(query url.Values) (int, error) {
	return parameter(query.Get("version"), 0, 1, 1<<31-1)
}
