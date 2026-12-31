package knowledge

import (
	"context"
	"encoding/json"

	"strings"

	"nocobase.local/server/internal/authorization"
)

type grantWrite struct {
	input struct {
		Mode    string
		Entries []struct {
			Subject struct{ Type, ID string }
			Level   string
		}
	}
	requested, known, kept map[authorization.Subject]bool
	ids                    []string
	docs, entries          []record
	plan                   *grantPlan
}

type grantPlan struct {
	DocID, SpaceID, Mode string
	Entries              []struct{ ID, DocID, SpaceID, SubjectType, SubjectID, Level, CreatedByID string }
	Keys                 map[string]*string
}

func newGrantWrite(body []byte) *grantWrite {
	w := &grantWrite{requested: map[authorization.Subject]bool{}, known: map[authorization.Subject]bool{}, kept: map[authorization.Subject]bool{}}
	if json.Unmarshal(body, &w.input) == nil && len(w.input.Entries) <= 200 {
		for _, item := range w.input.Entries {
			w.requested[subjectKey(item.Subject.Type, item.Subject.ID)] = true
		}
	}
	return w
}

var grantNodes = projection("kb_docs", strings.Fields("id parentId kind currentVersion accessMode aclKey archivedAt"))
var grantOwners = projection("kb_doc_access", []string{"docId"})

func (v *Invocation) grantSnapshot(ctx context.Context) (any, error) {
	w, r := v.grants, v.r
	if w == nil || w.ids != nil || len(w.input.Entries) > 200 || len(w.input.Entries) != len(w.requested) {
		return nil, errReadScope
	}
	space := v.state.space["id"]
	var err error
	w.docs, err = readColumns(ctx, r.db, "kb_docs", grantNodes, "WHERE space_id=?", space)
	if err != nil {
		return nil, err
	}
	w.entries, err = readColumns(ctx, r.db, "kb_doc_access", grantOwners, "WHERE space_id=? AND doc_id<>?", space, v.state.doc["id"])
	if err != nil {
		return nil, err
	}
	w.ids = make([]string, len(w.input.Entries))
	for i := range w.ids {
		w.ids[i], err = r.persistentID()
		if err != nil {
			return nil, err
		}
	}
	return record{"nodes": w.docs, "entries": w.entries, "ids": w.ids}, nil
}

func (v *Invocation) stageGrants(raw json.RawMessage) (any, error) {
	w := v.grants
	var p grantPlan
	if w == nil || w.ids == nil || w.plan != nil || json.Unmarshal(raw, &p) != nil || p.DocID != v.state.doc["id"] || p.SpaceID != v.state.space["id"] || p.Mode != w.input.Mode || p.Mode != "inherit" && p.Mode != "custom" || len(p.Entries) != len(w.ids) || p.Keys == nil {
		return nil, errReadScope
	}
	for i, row := range p.Entries {
		expected := w.input.Entries[i]
		subject := subjectKey(row.SubjectType, row.SubjectID)
		if row.ID != w.ids[i] || row.DocID != p.DocID || row.SpaceID != p.SpaceID || row.CreatedByID != v.r.id || row.SubjectType != expected.Subject.Type || row.SubjectID != expected.Subject.ID || row.Level != expected.Level || parseLevel(row.Level) == NoAccess || !w.known[subject] && !w.kept[subject] {
			return nil, errReadScope
		}
	}
	for _, node := range w.docs {
		if node["id"] == p.DocID {
			node["accessMode"] = p.Mode
			break
		}
	}
	if len(p.Entries) > 0 {
		w.entries = append(w.entries, record{"docId": p.DocID})
	}
	w.plan = &p
	return true, nil
}

func (w *grantWrite) persist(r *request) error {
	p := w.plan
	if _, err := r.db.ExecContext(r.ctx, "DELETE FROM kb_doc_access WHERE doc_id=? AND space_id=?", p.DocID, p.SpaceID); err != nil {
		return err
	}
	stamp := now()
	for _, row := range p.Entries {
		_, err := set(r.ctx, r.db, "kb_doc_access", "", record{"id": row.ID, "spaceId": row.SpaceID, "docId": row.DocID, "subjectType": row.SubjectType, "subjectId": row.SubjectID, "level": row.Level, "createdById": r.id, "createdAt": stamp})
		if err != nil {
			return err
		}
	}
	if _, err := set(r.ctx, r.db, "kb_docs", "WHERE id=? AND space_id=?", record{"accessMode": p.Mode}, p.DocID, p.SpaceID); err != nil {
		return err
	}
	if err := r.applyACL(p.SpaceID, w.docs, w.entries, p.Keys); err != nil {
		return err
	}
	r.changed(p.SpaceID, p.DocID, "")
	return nil
}
