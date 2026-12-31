package knowledge

import (
	"encoding/json"
	"maps"
	"strings"
	"unicode"
)

type revisionWrite struct {
	input   record
	current record
	ids     []string
	parse   string
	slug    string
}

type revisionPlan struct {
	ID                                    string
	Values, Version                       record
	Chunks                                []record
	Changed, Versioned, Replaced, Indexed bool
}

func (v *Invocation) revisionCall(method string, raw json.RawMessage) (any, error) {
	w := v.mutation
	if w == nil || w.revision == nil || w.done {
		return nil, errReadScope
	}
	u, r := w.revision, v.r
	if method == "revisionActor" {
		if r.actor.ID == "" {
			return nil, nil
		}
		return record{"id": r.actor.ID, "kind": r.actor.Type, "runId": nilIfEmpty(r.runID)}, nil
	}
	if w.stamp == "" {
		return nil, errReadScope
	}
	switch method {
	case "revisionID":
		id, err := r.persistentID()
		if err != nil {
			return nil, err
		}
		u.ids = append(u.ids, id)
		return id, nil
	case "revisionParse":
		var in struct{ ID string }
		if json.Unmarshal(raw, &in) != nil || len(u.ids) == 0 || in.ID != u.ids[len(u.ids)-1] || u.parse != "" || u.current["parseStatus"] != "parsing" {
			return nil, errReadScope
		}
		u.parse = in.ID
		return true, nil
	case "finishRevision":
		var p revisionPlan
		if json.Unmarshal(raw, &p) != nil || p.ID != v.state.doc["id"] || v.state.doc["archivedAt"] != nil || u.input == nil {
			return nil, errReadScope
		}
		if err := v.saveRevision(&p); err != nil {
			return nil, err
		}
		w.done = true
		return true, nil
	}
	return nil, errReadScope
}

func (v *Invocation) saveRevision(p *revisionPlan) error {
	w, r, d := v.mutation, v.r, v.state.doc
	u := w.revision
	if v.upload != nil && d["kind"] != "file" {
		return errReadScope
	}
	title := str(d["title"])
	if raw, ok := u.input["title"]; ok {
		title = trimInput(str(raw))
	}
	if d["kind"] == "folder" {
		if p.Versioned || p.Replaced || p.Indexed || p.Version != nil || len(p.Chunks) != 0 || len(u.ids) != 0 {
			return errReadScope
		}
		if !p.Changed {
			if title != d["title"] || len(p.Values) != 0 {
				return errReadScope
			}
			return nil
		}
		if title == "" || !maps.Equal(p.Values, record{"title": title, "updatedAt": w.stamp}) {
			return errReadScope
		}
		if _, err := set(r.ctx, r.db, "kb_docs", "WHERE id=? AND space_id=?", p.Values, p.ID, d["spaceId"]); err != nil {
			return err
		}
		r.changed(str(d["spaceId"]), p.ID, "")
		maps.Copy(d, p.Values)
		return nil
	}
	current := integer(d["currentVersion"])
	if u.current == nil || u.input["expectedVersion"] != float64(current) || p.Changed {
		return errReadScope
	}
	summary, content := str(d["summary"]), str(u.current["content"])
	if value, ok := u.input["summary"]; ok {
		summary = trimInput(str(value))
	}
	if value, ok := u.input["content"]; ok {
		if d["kind"] == "file" {
			return errReadScope
		}
		content = strings.ReplaceAll(str(value), "\r\n", "\n")
	}
	hash := str(u.current["contentHash"])
	if d["kind"] != "file" {
		hash = checksum(content)
	}

	if v.upload == nil && title == d["title"] && summary == d["summary"] && hash == d["contentHash"] {
		if p.Versioned || p.Replaced || p.Indexed || p.Version != nil || len(p.Values) != 0 || len(p.Chunks) != 0 || len(u.ids) != 0 {
			return errReadScope
		}
		return nil
	}
	n := float64(current + 1)
	author := r.authorIdentity()
	if !maps.Equal(p.Values, record{"currentVersion": n, "title": title, "summary": summary, "contentHash": hash, "updatedByKind": author.Type, "updatedById": author.ID, "updatedAt": w.stamp}) {
		return errReadScope
	}
	result, err := set(r.ctx, r.db, "kb_docs", "WHERE id=? AND space_id=? AND current_version=?", p.Values, p.ID, d["spaceId"], current)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return versionConflict(current, integer(u.input["expectedVersion"]))
	}
	maps.Copy(d, p.Values)
	return v.storeVersion(p, d, content)
}

func (v *Invocation) storeVersion(p *revisionPlan, d record, content string) error {
	r, w := v.r, v.mutation
	u := w.revision
	if p.Changed || !p.Versioned || !p.Replaced || !p.Indexed || len(u.ids) != 1+len(p.Chunks) {
		return errReadScope
	}
	n := p.Values["currentVersion"]
	title, summary, hash := d["title"], d["summary"], d["contentHash"]
	author := r.authorIdentity()
	want := record{"id": u.ids[0], "docId": p.ID, "version": n, "title": title, "summary": summary, "content": content, "contentHash": hash, "fileId": u.current["fileId"], "parseStatus": u.current["parseStatus"], "parseError": u.current["parseError"], "authorKind": author.Type, "authorId": author.ID, "sourceKind": nil, "sourceId": nil, "sourceTitle": nil, "runId": nilIfEmpty(r.runID), "proposalId": nil, "approvedById": nil, "note": nilIfEmpty(trimInput(str(u.input["note"]))), "createdAt": w.stamp}
	if v.proposal != nil && v.proposal.decision != nil {
		d := v.proposal.decision
		want["authorKind"], want["authorId"] = d.row["proposerKind"], d.row["proposerId"]
		want["runId"], want["proposalId"], want["approvedById"] = d.row["runId"], d.id, r.id
		want["note"] = nilIfEmpty(truncate(trimInput(d.comment), 500))
		if str(d.row["sourceKind"]) != "" && str(d.row["sourceId"]) != "" {
			want["sourceKind"], want["sourceId"], want["sourceTitle"] = d.row["sourceKind"], d.row["sourceId"], d.row["sourceTitle"]
			if title, ok := want["sourceTitle"].(string); ok {
				want["sourceTitle"] = truncate(title, 255)
			}
		}
	}
	if !maps.Equal(p.Version, want) || (u.parse != "") != (want["parseStatus"] == "parsing") || u.parse != "" && u.parse != u.ids[0] {
		return errReadScope
	}
	if want["fileId"] != nil && want["parseStatus"] != "ready" {
		content = ""
	}

	if _, err := set(r.ctx, r.db, "kb_doc_versions", "", p.Version); err != nil {
		return err
	}
	v.parsePending = u.parse != ""
	return v.storeChunks(p, d, content, u.ids[1:], n)
}

func (v *Invocation) storeChunks(p *revisionPlan, d record, content string, ids []string, n any) error {
	r, w := v.r, v.mutation
	if (trimInput(content) != "") != (len(p.Chunks) != 0) {
		return errReadScope
	}
	lineCount := strings.Count(content, "\n") + 1
	for i, row := range p.Chunks {
		text := str(row["text"])
		start, end := integer(row["lineStart"]), integer(row["lineEnd"])
		if row["id"] != ids[i] || row["docId"] != p.ID || row["spaceId"] != d["spaceId"] || row["version"] != n || row["ordinal"] != float64(i) || row["aclKey"] != d["aclKey"] || text == "" || row["hash"] != checksum(text) || row["charCount"] != float64(chars(text)) || start < 1 || end < start || end > lineCount {
			return errReadScope
		}
	}
	if w.action != "create" {
		if _, err := r.db.ExecContext(r.ctx, "DELETE FROM kb_chunks WHERE doc_id=? AND space_id=?", p.ID, d["spaceId"]); err != nil {
			return err
		}
	}
	for _, row := range p.Chunks {
		if _, err := set(r.ctx, r.db, "kb_chunks", "", row); err != nil {
			return err
		}
	}
	return r.indexChange(p.ID, str(d["spaceId"]), d["archivedAt"] != nil, false)
}

func trimInput(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return r == '\ufeff' || r != '\u0085' && unicode.IsSpace(r) })
}
