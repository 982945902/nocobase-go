package knowledge

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
)

type proposalRequest struct {
	decision *proposalDecision
	write    *proposedChange
	spaces   map[string]record
	batch    map[string]bool
	cursor   string
	versions map[int]bool
	docID    string
}

var proposalHeader = projection("kb_proposals", strings.Fields("id createdAt spaceId docId parentId authorizedById proposerId proposerKind"))

func (v *Invocation) ReadProposals(ctx context.Context, run func() (json.RawMessage, error)) (json.RawMessage, error) {
	r := v.r
	tx, err := r.s.h.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	old, db := r.ctx, r.db
	r.ctx = context.WithValue(ctx, queryContextKey{}, tx)
	r.db = tx
	defer func() { r.ctx = old; r.db = db }()
	v.proposal = &proposalRequest{spaces: map[string]record{}}
	v.people = map[string]any{}
	return run()
}

func (v *Invocation) proposalSnapshot(ctx context.Context, raw json.RawMessage) (any, error) {
	r := v.r
	if r.PathValue("proposalId") == "" && r.URL.Query().Has("scope") {
		return v.treeSnapshot(ctx, raw)
	}
	clause := "WHERE EXISTS (SELECT 1 FROM kb_proposals p WHERE p.space_id=kb_spaces.id"
	var args []any
	if id := r.PathValue("proposalId"); id != "" {
		clause += " AND p.id=?"
		args = append(args, id)
	}
	rows, err := readColumns(ctx, r.db, "kb_spaces", projection("kb_spaces", []string{"scope", "scopeId"}), clause+")", args...)
	if err != nil {
		return nil, err
	}
	items := make([]record, 0, len(rows))
	for _, row := range rows {
		ref, known, err := r.s.options.Access.ResolveSpace(ctx, refOf(row))
		if err != nil {
			return nil, err
		}
		if !known {
			continue
		}
		item, err := v.treeSpace(ctx, ref, false)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return v.snapshot(items), nil
}

func (v *Invocation) proposalHeaders(raw json.RawMessage) (any, error) {
	p, r := v.proposal, v.r
	var f struct {
		Status, DocID, SpaceID, Cursor string
		Limit                          int
	}
	if json.Unmarshal(raw, &f) != nil || r.PathValue("proposalId") != "" || f.Limit != 100 || p.cursor != f.Cursor {
		return nil, errReadScope
	}
	query := r.URL.Query()
	status := query.Get("status")
	if status == "" {
		status = "pending"
	}
	if f.Status != status || f.DocID != query.Get("docId") || query.Has("scope") != (f.SpaceID != "") {
		return nil, errReadScope
	}
	if len(p.spaces) == 0 {
		return []record{}, nil
	}
	args := []any{status}
	clause := "WHERE status=?"
	if f.SpaceID != "" {
		if p.spaces[f.SpaceID] == nil {
			return nil, errReadScope
		}
		clause += " AND space_id=?"
		args = append(args, f.SpaceID)
	} else {
		clause += " AND space_id IN (" + placeholders(len(p.spaces)) + ")"
		for id := range p.spaces {
			args = append(args, id)
		}
	}
	if f.DocID != "" {
		clause += " AND doc_id=?"
		args = append(args, f.DocID)
	}
	if f.Cursor != "" {
		clause += " AND (created_at,id)<(SELECT created_at,id FROM kb_proposals WHERE id=?)"
		args = append(args, f.Cursor)
	}
	rows, err := readColumns(r.ctx, r.db, "kb_proposals", proposalHeader, clause+" ORDER BY created_at DESC,id DESC"+limitRows(r.db, "100"), args...)
	if err != nil {
		return nil, err
	}
	p.batch = make(map[string]bool, len(rows))
	for _, row := range rows {
		p.cursor = str(row["id"])
		p.batch[p.cursor] = true
		if row["authorizedById"] != r.id {
			row["authorizedById"] = nil
		}
		if row["proposerId"] != r.actor.ID || row["proposerKind"] != r.actor.Type {
			row["proposerId"] = nil
		}
	}
	return rows, nil
}

func (v *Invocation) proposalRecords(ids []string) (any, error) {
	p, r := v.proposal, v.r
	detail := r.PathValue("proposalId")
	if len(ids) == 0 || len(ids) > 100 || detail != "" && (len(ids) != 1 || ids[0] != detail) {
		return nil, errReadScope
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		if detail == "" && !p.batch[id] {
			return nil, errReadScope
		}
		args[i] = id
	}
	rows, err := read(r.ctx, r.db, "kb_proposals", "WHERE id IN ("+placeholders(len(args))+") ORDER BY created_at DESC,id DESC", args...)
	if err != nil {
		return nil, err
	}
	docs := map[string]record{}
	allowed := rows[:0]
	for _, row := range rows {
		space := p.spaces[str(row["spaceId"])]
		if space == nil {
			continue
		}
		target := str(row["docId"])
		if target == "" {
			target = str(row["parentId"])
		}
		doc, ok := docs[target]
		if target != "" && !ok {
			doc, err = r.findDoc(target)
			if err != nil {
				return nil, err
			}
		}
		if doc != nil && doc["spaceId"] != row["spaceId"] {
			continue
		}
		var level Level
		if doc != nil {
			level, _, err = r.docAccess(doc, space)
		} else {
			level, err = r.rootAccess(refOf(space))
		}
		if err != nil {
			return nil, err
		}
		if d := p.decision; d != nil && d.row == nil {
			if d.status == "withdrawn" && !r.ownsProposal(row) {
				allowed = append(allowed, record{"id": detail})
				continue
			}
			d.row, d.space, d.level = row, space, level
		}
		if level < Read && row["authorizedById"] != r.id && !r.ownsProposal(row) {
			continue
		}
		if doc != nil && row["docId"] != nil {
			docs[target] = doc
			if detail != "" {
				p.docID = target
				p.versions = map[int]bool{integer(doc["currentVersion"]): true}
				if n := integer(row["baseVersion"]); n > 0 {
					p.versions[n] = true
				}
			}
		}

		v.allowPerson(str(row["proposerKind"]), str(row["proposerId"]))
		v.allowPerson("user", str(row["authorizedById"]))
		v.allowPerson("user", str(row["decidedById"]))
		if key := str(row["fileId"]); key != "" {
			if v.files == nil {
				v.files = map[string]bool{}
			}
			v.files[key] = true
		}
		allowed = append(allowed, row)
	}
	for id, d := range docs {
		docs[id] = record{"title": d["title"], "slug": d["slug"], "currentVersion": d["currentVersion"]}
	}
	return record{"rows": allowed, "docs": docs, "names": v.people}, nil
}

func (v *Invocation) proposalCall(method string, raw json.RawMessage) (any, error) {
	if v.proposal.decision != nil {
		switch method {
		case "proposalScope", "decisionUpdate", "decisionEvent", "approvalInput", "approvalSlug", "revisionID", "revisionParse":
			return v.decisionCall(method, raw)
		}
	}
	if v.proposal.write != nil {
		return v.proposalWrite(method, raw)
	}
	p, r := v.proposal, v.r
	switch method {
	case "tree", "proposalScope":
		return v.proposalSnapshot(r.ctx, raw)
	case "proposalHeaders":
		return v.proposalHeaders(raw)
	}
	var in struct {
		IDs     []string
		DocID   string
		Version int
	}
	if json.Unmarshal(raw, &in) != nil {
		return nil, errReadScope
	}
	switch method {
	case "proposalRecords":
		return v.proposalRecords(in.IDs)
	case "files":
		return v.fileRows(r.ctx, in.IDs)
	case "proposalVersion":
		if in.DocID != p.docID || !p.versions[in.Version] {
			return nil, errReadScope
		}
		row, err := r.findVersion(in.DocID, in.Version)
		if err != nil || row == nil {
			return nil, err
		}
		return record{"content": row["content"]}, nil
	}
	return nil, errReadScope
}
