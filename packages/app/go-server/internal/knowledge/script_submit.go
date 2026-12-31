package knowledge

import (
	"encoding/json"
	"maps"
	"strings"
)

type proposedChange struct {
	input                                                    record
	ref                                                      Space
	space, doc                                               record
	id, stamp, spaceID                                       string
	inserted, announced, pending, rejected, checked, blocked bool
	slug, docID, hash                                        string
}

func (v *Invocation) proposalTarget() (any, error) {
	r, w := v.r, v.proposal.write
	if w.stamp != "" {
		return nil, errReadScope
	}
	w.stamp = now()
	target := str(w.input["docId"])
	creating := w.input["kind"] == "create"
	if creating {
		target = str(w.input["parentId"])
	}
	var err error
	if target != "" {
		w.doc, err = r.findDoc(target)
		if err != nil {
			return nil, err
		}
	}
	var requested Space
	if creating && str(w.input["scope"]) != "" {
		requested = Space{str(w.input["scope"]), trimInput(str(w.input["scopeId"]))}
	} else if w.doc != nil {
		row, err := r.spaceByID(w.doc["spaceId"])
		if err != nil {
			return nil, err
		}
		if row != nil {
			requested = refOf(row)
		}
	}
	chain := []record{}
	if requested.Scope != "" {
		ref, known, err := r.s.options.Access.ResolveSpace(r.ctx, requested)
		if err != nil {
			return nil, err
		}
		if known {
			w.ref = ref
			item, err := v.treeSpace(r.ctx, ref, false)
			if err != nil {
				return nil, err
			}
			chain = append(chain, item)
			for _, space := range v.proposal.spaces {
				w.space = space
			}
		}
	}
	result := v.snapshot(chain)
	result["stamp"] = w.stamp
	if w.doc != nil && w.doc["spaceId"] == w.space["id"] {
		result["target"] = record{"id": target, "kind": w.doc["kind"], "archivedAt": w.doc["archivedAt"], "currentVersion": w.doc["currentVersion"]}
	}
	return result, nil
}

func (v *Invocation) proposalWrite(method string, raw json.RawMessage) (any, error) {
	p, r := v.proposal, v.r
	w := p.write
	if method == "proposalScope" {
		return v.proposalTarget()
	}
	if w.stamp == "" || w.announced && method != "proposalRecords" {
		return nil, errReadScope
	}
	switch method {
	case "proposalID":
		if w.id != "" {
			return nil, errReadScope
		}
		id, err := r.persistentID()
		if err != nil {
			return nil, err
		}
		if w.space == nil {
			if w.spaceID != "" {
				return nil, errReadScope
			}
			w.spaceID = id
		} else {
			w.id = id
		}
		return id, nil
	case "proposalSpace":
		var space record
		if w.space != nil || w.spaceID == "" || w.ref.Scope == "" || json.Unmarshal(raw, &space) != nil || space["id"] != w.spaceID || space["scope"] != w.ref.Scope || space["scopeId"] != w.ref.ScopeID {
			return nil, errReadScope
		}
		w.space = record{"id": w.spaceID, "scope": w.ref.Scope, "scopeId": w.ref.ScopeID, "settings": record{}, "createdAt": w.stamp, "updatedAt": w.stamp}
		if _, err := set(r.ctx, r.db, "kb_spaces", "", w.space); err != nil {
			return nil, err
		}
		p.spaces[w.spaceID] = w.space
		return w.space, nil

	case "proposalSlug":
		var f struct{ Slug, SpaceID string }
		if json.Unmarshal(raw, &f) != nil || f.SpaceID != w.space["id"] || w.input["kind"] != "create" || !slugPattern.MatchString(f.Slug) {
			return nil, errReadScope
		}
		var taken bool
		err := r.db.QueryRowContext(r.ctx, "SELECT EXISTS(SELECT 1 FROM kb_docs WHERE space_id=? AND slug=?)", f.SpaceID, f.Slug).Scan(&taken)
		return taken, err
	case "proposalConflicts":
		return v.proposalConflicts(raw)
	case "submitProposal":
		var row record
		if json.Unmarshal(raw, &row) != nil || w.inserted || w.id == "" || !w.checked {
			return nil, errReadScope
		}
		if err := v.saveProposal(row); err != nil {
			return nil, err
		}
		w.inserted = true
		p.batch = map[string]bool{w.id: true}
		return true, nil
	case "proposalRecords":
		var in struct{ IDs []string }
		if !w.inserted || json.Unmarshal(raw, &in) != nil {
			return nil, errReadScope
		}
		return v.proposalRecords(in.IDs)
	case "proposalEvent":
		var event struct{ ID string }
		if !w.inserted || json.Unmarshal(raw, &event) != nil || event.ID != w.id {
			return nil, errReadScope
		}
		w.announced = true
		r.changed(str(w.space["id"]), w.docID, w.id)
		return true, nil
	}
	return nil, errReadScope
}

func (v *Invocation) proposalConflicts(raw json.RawMessage) (any, error) {
	w, r := v.proposal.write, v.r
	author := r.authorIdentity()
	var f struct{ Status, DocID, SpaceID, Slug, ContentHash, ProposerKind, ProposerID, SourceKind, SourceID, RunID string }
	if json.Unmarshal(raw, &f) != nil || w.checked {
		return nil, errReadScope
	}
	if f.RunID != "" {
		if f.RunID != r.runID || !w.rejected {
			return nil, errReadScope
		}
		rows, err := readColumns(r.ctx, r.db, "kb_proposals", proposalIDFields, "WHERE run_id=?"+limitRows(r.db, "3"), f.RunID)
		w.checked = err == nil && len(rows) < 3
		return rows, err
	}
	if w.rejected {
		return nil, errReadScope
	}
	source, _ := w.input["source"].(map[string]any)
	clause := "WHERE proposer_kind=? AND proposer_id=? AND status=?"
	args := []any{author.Type, author.ID, f.Status}
	if str(source["kind"]) != "" && str(source["id"]) != "" {
		if f.SourceKind != source["kind"] || f.SourceID != source["id"] {
			return nil, errReadScope
		}
		clause = "WHERE source_kind=? AND source_id=? AND status=?"
		args = []any{f.SourceKind, f.SourceID, f.Status}
	} else if f.ProposerKind != author.Type || f.ProposerID != author.ID {
		return nil, errReadScope
	}
	if w.input["kind"] == "create" {
		if f.DocID != "" || f.Slug == "" || f.SpaceID != str(w.space["id"]) {
			return nil, errReadScope
		}
		if w.slug != "" && w.slug != f.Slug {
			return nil, errReadScope
		}
		w.slug = f.Slug
		clause += " AND doc_id IS NULL AND slug=?"
		args = append(args, f.Slug)
		if f.SpaceID != "" {
			clause += " AND space_id=?"
			args = append(args, f.SpaceID)
		}
	} else {
		if f.DocID == "" || f.DocID != w.input["docId"] {
			return nil, errReadScope
		}
		clause += " AND doc_id=?"
		args = append(args, f.DocID)
		w.docID = f.DocID
	}

	if !w.pending && f.Status == "pending" {
		w.pending = true
	} else if w.pending && f.Status == "rejected" && f.ContentHash != "" {
		w.hash = f.ContentHash
		w.rejected = true
		clause += " AND content_hash=?"
		args = append(args, w.hash)
	} else {
		return nil, errReadScope
	}
	rows, err := readColumns(r.ctx, r.db, "kb_proposals", proposalIDFields, clause+limitRows(r.db, "1"), args...)
	if err != nil || len(rows) > 0 {
		w.blocked = true
	} else if w.rejected && r.runID == "" {
		w.checked = true
	}
	return rows, err
}

var proposalIDFields = projection("kb_proposals", []string{"id"})

func (v *Invocation) saveProposal(row record) error {
	w, r := v.proposal.write, v.r
	in := w.input
	author := r.authorIdentity()
	kind := str(in["kind"])
	creating := kind == "create"
	if !creating && kind != "update" && kind != "verify" {
		return errReadScope
	}
	if w.ref.Scope == "" || w.space == nil || w.blocked {
		return errReadScope
	}
	if r.actor.ID == "" && r.grants.allowsRoute(Propose) {
		allowed, err := r.spaceGrant(w.ref, Propose)
		if err != nil {
			return err
		}
		if !allowed {
			return errReadScope
		}
	}

	var base, parent, title, summary, content any
	if t := str(in["title"]); t != "" {
		title = trimInput(t)
	}
	if _, ok := in["summary"]; ok {
		summary = trimInput(str(in["summary"]))
	}
	var fileID any
	if v.upload != nil {
		if v.upload.file == nil || !v.upload.file.inserted || kind == "verify" {
			return errReadScope
		}
		fileID = v.upload.file.row["id"]
	} else if kind != "verify" {
		content = strings.ReplaceAll(str(in["content"]), "\r\n", "\n")
		if trimInput(str(content)) == "" {
			return errReadScope
		}
	}
	fingerprint := str(content)
	if v.upload != nil {
		fingerprint = "file:" + str(v.upload.file.row["sha256"])
	}
	if w.hash != checksum(kind+"\n"+fingerprint) {
		return errReadScope
	}
	if creating {
		parent = nilIfEmpty(str(in["parentId"]))
		if _, err := r.verifyParent(w.space, w.ref, str(parent), Propose, 1); err != nil {
			return err
		}
		slug := str(in["slug"])
		if slug == "" {
			slug = slugify(str(title))
		}
		if title == nil || w.slug != slug || !slugPattern.MatchString(slug) {
			return errReadScope
		}
	} else {
		state, err := r.permitDoc(w.docID, Propose)
		if err != nil {
			return err
		}
		d := state.doc
		if d["spaceId"] != w.space["id"] || d["archivedAt"] != nil || d["kind"] == "folder" || kind == "update" && (d["kind"] == "file") != (v.upload != nil) {
			return errReadScope
		}
		n := integer(d["currentVersion"])
		base = float64(n)
		if value, ok := in["baseVersion"]; ok {
			if integer(value) < 1 || integer(value) > n {
				return errReadScope
			}
			base = value
		}
	}

	want := record{"id": w.id, "spaceId": w.space["id"], "docId": nilIfEmpty(w.docID), "kind": kind, "parentId": parent, "slug": nilIfEmpty(w.slug), "title": title, "summary": summary, "content": content, "contentHash": w.hash, "fileId": fileID, "baseVersion": base, "reason": trimInput(str(in["reason"])), "proposerKind": author.Type, "proposerId": author.ID, "authorizedById": r.id, "sourceKind": nil, "sourceId": nil, "sourceTitle": nil, "sourceUrl": nil, "runId": nilIfEmpty(r.runID), "status": "pending", "decidedById": nil, "decidedAt": nil, "comment": nil, "appliedVersion": nil, "createdAt": w.stamp, "updatedAt": w.stamp}
	if source, ok := in["source"].(map[string]any); ok && v.upload != nil && v.upload.ticket != nil {
		want["sourceKind"], want["sourceId"] = source["kind"], source["id"]
		if title, ok := source["title"].(string); ok {
			want["sourceTitle"] = truncate(title, 255)
		}
		if link, ok := source["url"].(string); ok {
			want["sourceUrl"] = truncate(link, 500)
		}
	}
	if !maps.Equal(row, want) {
		return errReadScope
	}
	_, err := set(r.ctx, r.db, "kb_proposals", "", row)
	return err
}
