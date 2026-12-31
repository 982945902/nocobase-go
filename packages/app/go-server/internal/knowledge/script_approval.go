package knowledge

import (
	"encoding/json"
	"maps"
	"strings"
)

func (v *Invocation) approvalInput() (any, error) {
	d, r := v.proposal.decision, v.r
	if d.row != nil && d.row["status"] != "pending" {
		return nil, nil
	}
	if d.status != "accepted" || d.row == nil || d.level < Edit || r.actor.ID != "" || v.mutation != nil {
		return nil, errReadScope
	}
	w := &docMutation{action: "approve", stamp: d.stamp, revision: &revisionWrite{}}
	v.mutation = w
	result := record{"approval": true, "space": d.space, "defaultChunking": r.chunkDefaults()}
	var err error
	if d.row["kind"] == "create" {
		w.action = "create"
		result["ref"] = refOf(d.space)
		result["nodes"], err = readColumns(r.ctx, r.db, "kb_docs", moveFields, "WHERE space_id=?", d.space["id"])
	} else {
		d.doc, err = r.findDoc(str(d.row["docId"]))
		if d.doc != nil && d.doc["spaceId"] != d.space["id"] {
			return nil, errReadScope
		}
		result["doc"] = d.doc
	}
	if err != nil {
		return nil, err
	}
	if file := d.row["fileId"]; file != nil {
		row, err := one(r.ctx, r.db, "kb_files", "WHERE id=?", file)
		if err != nil {
			return nil, err
		}
		if row != nil {
			d.file = record{"id": file, "sha256": row["sha256"], "ext": row["ext"]}
			result["file"] = d.file
		}
	}
	return result, nil
}

func (v *Invocation) approvalSlug(raw json.RawMessage) (any, error) {
	d, w, r := v.proposal.decision, v.mutation, v.r
	var f struct{ SpaceID, Slug string }
	if w == nil || w.action != "create" || w.revision.slug != "" || json.Unmarshal(raw, &f) != nil || f.SpaceID != d.row["spaceId"] {
		return nil, errReadScope
	}
	base := str(d.row["slug"])
	if base == "" {
		base = slugify(str(d.row["title"]))
	}
	d.attempt++
	if d.attempt > 200 || f.Slug != slugCandidate(base, d.attempt) {
		return nil, errReadScope
	}
	var taken bool
	err := r.db.QueryRowContext(r.ctx, "SELECT EXISTS(SELECT 1 FROM kb_docs WHERE space_id=? AND slug=?)", f.SpaceID, f.Slug).Scan(&taken)
	if err == nil && !taken {
		w.revision.slug = f.Slug
	}
	return taken, err
}

func (v *Invocation) applyDecision(p *revisionPlan, expected record) error {
	w, d, r := v.mutation, v.proposal.decision, v.r
	if w == nil || p == nil || d.applied != "" {
		return errReadScope
	}
	row, doc := d.row, d.doc
	creating := row["kind"] == "create"
	if !creating && (doc == nil || doc["id"] != p.ID || doc["archivedAt"] != nil) {
		return errReadScope
	}
	n := integer(doc["currentVersion"])
	d.applied = p.ID
	expected["docId"], expected["appliedVersion"] = p.ID, float64(n)
	if row["kind"] == "verify" {
		if !p.Changed || p.Versioned || p.Replaced || p.Indexed || len(p.Chunks) != 0 || p.Version != nil || !maps.Equal(p.Values, record{"verifiedAt": d.stamp, "verifiedById": r.id}) {
			return errReadScope
		}
		_, err := set(r.ctx, r.db, "kb_docs", "WHERE id=? AND space_id=?", p.Values, p.ID, row["spaceId"])
		return err
	}
	if !creating && (row["kind"] != "update" || row["baseVersion"] != nil && integer(row["baseVersion"]) < n && !d.confirm) {
		return errReadScope
	}
	title, summary, content := str(row["title"]), str(row["summary"]), str(row["content"])
	if row["title"] == nil {
		title = str(doc["title"])
	}
	if row["summary"] == nil {
		summary = str(doc["summary"])
	}
	u := w.revision
	hash := checksum(content)

	kind := "article"
	if row["fileId"] != nil {
		if d.file == nil {
			return errReadScope
		}
		kind = "file"
		content = ""
		hash = str(d.file["sha256"])
		u.current = record{"parseStatus": fileParseStatus(d.file), "fileId": row["fileId"]}
	}
	if !creating && kind == "article" && title == doc["title"] && summary == doc["summary"] && hash == doc["contentHash"] {
		if p.Changed || p.Versioned || p.Replaced || p.Indexed || p.Version != nil || len(p.Values) > 0 || len(p.Chunks) > 0 || len(u.ids) > 0 {
			return errReadScope
		}
		return nil
	}
	next := float64(n + 1)
	expected["appliedVersion"] = next
	values := record{"currentVersion": next, "title": title, "summary": summary, "contentHash": hash, "updatedByKind": row["proposerKind"], "updatedById": row["proposerId"], "updatedAt": d.stamp}
	if creating {
		if len(u.ids) == 0 || p.ID != u.ids[0] || u.slug == "" {
			return errReadScope
		}
		u.ids = u.ids[1:]
		var parent record
		if row["parentId"] != nil {
			var err error
			parent, err = r.findDoc(str(row["parentId"]))
			if err != nil {
				return err
			}
			if parent == nil || parent["archivedAt"] != nil || parent["spaceId"] != row["spaceId"] {
				parent = nil
				expected["comment"] = strings.TrimSpace(str(expected["comment"]) + " The proposed parent document is no longer available; the document was filed at the root.")
			}
		}
		order, err := r.nextSort(row["spaceId"], parent["id"])
		if err != nil {
			return err
		}
		maps.Copy(values, record{"id": p.ID, "kind": kind, "spaceId": row["spaceId"], "parentId": parent["id"], "sortOrder": float64(order), "slug": u.slug, "verifiedAt": nil, "verifiedById": nil, "archivedAt": nil, "createdById": r.id, "createdAt": w.stamp, "accessMode": "inherit", "aclKey": parent["aclKey"]})
		doc = values
	}
	if !maps.Equal(p.Values, values) {
		return errReadScope
	}
	if creating {
		if _, err := set(r.ctx, r.db, "kb_docs", "", values); err != nil {
			return err
		}
	} else {
		res, err := set(r.ctx, r.db, "kb_docs", "WHERE id=? AND space_id=? AND current_version=?", values, p.ID, row["spaceId"], n)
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
		maps.Copy(doc, values)
	}
	return v.storeVersion(p, doc, content)
}
