package knowledge

import (
	"encoding/json"
	"maps"
)

func (v *Invocation) reparseSnapshot() (any, error) {
	r, w, d := v.r, v.mutation, v.state.doc
	rows, err := readColumns(r.ctx, r.db, "kb_doc_versions", projection("kb_doc_versions", []string{"id", "fileId", "parseStatus"}), "WHERE doc_id=? AND version=?", d["id"], w.parseVersion)
	if err != nil {
		return nil, err
	}
	var version record
	if len(rows) == 1 {
		version = rows[0]
		w.parseID = str(version["id"])
	}
	return record{"reparse": true, "docId": d["id"], "number": w.parseVersion, "version": version}, nil
}

func (v *Invocation) retryParse(raw json.RawMessage) (any, error) {
	r, w, d := v.r, v.mutation, v.state.doc
	var op struct {
		ID, DocID, Deferred string
		Values              record
	}
	if w.action != "reparse" || w.done || w.parseID == "" || json.Unmarshal(raw, &op) != nil || op.ID != w.parseID || op.DocID != d["id"] || op.Deferred != op.ID || !maps.Equal(op.Values, record{"parseStatus": "parsing", "parseError": nil}) {
		return nil, errReadScope
	}

	res, err := set(r.ctx, r.db, "kb_doc_versions", "WHERE id=? AND doc_id=? AND version=? AND file_id IS NOT NULL AND parse_status='failed'", op.Values, op.ID, op.DocID, w.parseVersion)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n != 1 {
		return nil, errReadScope
	}
	v.parsePending, w.done = true, true
	r.changed(str(d["spaceId"]), op.DocID, "")
	return true, nil
}

func (r *request) finishExtraction(row record, parsed *upload, doc, space record, invoke chunkRunner) error {
	id, n := doc["id"], integer(doc["currentVersion"])
	w := &docMutation{action: "extraction", revision: &revisionWrite{}, stamp: now()}
	v := &Invocation{r: r, mutation: w, state: docState{doc: doc, space: space}}
	result := record{"status": parsed.status}
	if parsed.status == "ready" {
		result["markdown"] = parsed.content
	} else if parsed.status == "failed" {
		result["error"] = "Extraction failed"
	}
	input := record{"extraction": result, "current": record{"id": row["id"], "docId": id, "version": row["version"], "parseStatus": "parsing"}, "doc": record{"id": id, "currentVersion": n, "spaceId": space["id"], "aclKey": doc["aclKey"]}, "space": space, "defaultChunking": r.chunkDefaults()}

	var p revisionPlan
	if err := invoke(r.ctx, v, input, &p); err != nil {
		return err
	}
	publish := integer(row["version"]) == n && parsed.status == "ready"
	if p.ID != id || p.Versioned || !p.Changed || p.Version != nil || p.Replaced != publish || p.Indexed != publish || len(w.revision.ids) != len(p.Chunks) || !publish && len(p.Chunks) != 0 {
		return errReadScope
	}
	if !maps.Equal(p.Values, record{"content": parsed.content, "parseStatus": parsed.status, "parseError": result["error"]}) {
		return errReadScope
	}
	p.Values["parseError"] = parsed.parseError
	res, err := set(r.ctx, r.db, "kb_doc_versions", "WHERE id=? AND doc_id=? AND version=? AND parse_status='parsing'", p.Values, row["id"], id, row["version"])
	if err != nil {
		return err
	}
	count, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return errReadScope
	}
	r.changed(str(space["id"]), str(id), "")
	if publish {
		return v.storeChunks(&p, doc, parsed.content, w.revision.ids, float64(n))
	}
	return nil
}
