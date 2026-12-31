package knowledge

import (
	"context"
	"encoding/json"
)

func (r *request) scriptGeneration() (any, error) {
	row, err := r.indexRow()
	if err != nil || row["config"] == nil {
		return nil, err
	}
	if next := row["buildingGenerationId"]; next != nil {
		return next, nil
	}
	return row["activeGenerationId"], nil
}

const sectionStatus = `CASE WHEN w.wanted_revision=s.revision THEN CASE WHEN w.state='done' AND w.applied_revision=s.revision THEN 'done' WHEN w.state='failed' THEN 'failed' ELSE 'pending' END ELSE 'pending' END`

func (v *Invocation) scriptWork(ctx context.Context, id string) (any, error) {
	r := v.r
	generation, err := r.scriptGeneration()
	if err != nil || generation == nil {
		return nil, err
	}
	state := "pending"
	if id != "" {
		err = r.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT `+sectionStatus+` FROM kb_index_sources s LEFT JOIN kb_index_work w ON w.doc_id=s.doc_id AND w.generation_id=? WHERE s.doc_id=? AND s.deleted=?),'pending')`, generation, id, sqlBool(r.db, false)).Scan(&state)
	}
	return record{"state": state}, err
}

func (v *Invocation) queueReindex(id string) (any, error) {
	w, r, d := v.mutation, v.r, v.state.doc
	if w == nil || w.action != "reindex" || w.done || w.queued || d["id"] != id || v.state.level < Edit || r.s.options.Index == nil {
		return nil, errReadScope
	}
	row, err := r.indexRow()
	if err != nil {
		return nil, err
	}
	if row["config"] != nil && d["kind"] != "folder" && d["archivedAt"] == nil {
		if err := r.indexChange(id, str(d["spaceId"]), false, true); err != nil {
			return nil, err
		}
	}
	w.queued = true
	return true, nil
}

func (v *Invocation) unfinished(ctx context.Context, raw json.RawMessage) (any, error) {
	var in struct {
		SpaceID string
		Limit   int
	}
	if !v.indexList || json.Unmarshal(raw, &in) != nil || in.Limit != 2000 || len(v.search.scopes) != 1 || in.SpaceID != v.search.scopes[0].ID {
		return nil, errReadScope
	}
	r := v.r
	generation, err := r.scriptGeneration()
	if err != nil || generation == nil {
		return nil, err
	}
	scope := v.search.scopes[0]
	gate, args := scope.gate([]any{generation})

	query := `SELECT c.doc_id, c.ordinal, ` + sectionStatus + ` AS status FROM kb_chunks c
 JOIN kb_index_sources s ON s.doc_id=c.doc_id AND s.space_id=c.space_id
 LEFT JOIN kb_index_work w ON w.doc_id=s.doc_id AND w.generation_id=?
 JOIN (SELECT id,current_version FROM kb_docs WHERE archived_at IS NULL AND ` + gate + `) d ON d.id=c.doc_id AND d.current_version=c.version
 WHERE s.deleted=? AND s.space_id=? AND (w.id IS NULL OR w.state<>'done' OR w.applied_revision<>s.revision)
 ORDER BY CASE WHEN w.state='failed' THEN 0 ELSE 1 END,c.doc_id,c.ordinal` + limitRows(r.db, "2000")
	args = append(args, sqlBool(r.db, false), in.SpaceID)
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []record{}
	for rows.Next() {
		var docID, state string
		var ordinal int
		if err := rows.Scan(&docID, &ordinal, &state); err != nil {
			return nil, err
		}
		var reason any
		if state == "failed" {
			reason = "Knowledge indexing failed."
		}
		result = append(result, record{"docId": docID, "ordinal": ordinal, "state": state, "error": reason})
	}
	return result, rows.Err()
}
