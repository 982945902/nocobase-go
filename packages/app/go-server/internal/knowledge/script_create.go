package knowledge

import (
	"encoding/json"
	"maps"
	"strings"
)

func (v *Invocation) createCall(method string, raw json.RawMessage) (any, error) {
	w, r := v.mutation, v.r
	if w.action != "create" || w.done || w.revision == nil || w.revision.input == nil {
		return nil, errReadScope
	}
	u := w.revision
	if method == "createRef" {
		var req Space
		if w.ref != nil || json.Unmarshal(raw, &req) != nil || req.Scope != u.input["scope"] || req.ScopeID != trimInput(str(u.input["scopeId"])) {
			return nil, errReadScope
		}
		ref, ok, err := r.s.options.Access.ResolveSpace(r.ctx, req)
		if err != nil || !ok {
			return nil, err
		}
		w.ref = &ref
		return ref, nil
	}
	if w.ref == nil {
		return nil, errReadScope
	}
	if w.stamp == "" {
		return nil, errReadScope
	}
	switch method {
	case "createSpace":
		var in struct {
			ID, Scope, ScopeID, CreatedAt, UpdatedAt string
			Settings                                 record
		}
		if v.state.space != nil || len(u.ids) != 1 || json.Unmarshal(raw, &in) != nil || in.ID != u.ids[0] || in.Scope != w.ref.Scope || in.ScopeID != w.ref.ScopeID || len(in.Settings) != 0 || in.CreatedAt != w.stamp || in.UpdatedAt != w.stamp {
			return nil, errReadScope
		}
		space := record{"id": in.ID, "scope": in.Scope, "scopeId": in.ScopeID, "settings": record{}, "createdAt": w.stamp, "updatedAt": w.stamp}
		if _, err := set(r.ctx, r.db, "kb_spaces", "", space); err != nil {
			return nil, err
		}
		v.state.space = space
		u.ids = u.ids[1:]
		return space, nil

	case "slugTaken":
		var in struct{ SpaceID, Slug string }
		if json.Unmarshal(raw, &in) != nil || in.SpaceID != v.state.space["id"] || !slugPattern.MatchString(in.Slug) {
			return nil, errReadScope
		}
		var taken bool
		err := r.db.QueryRowContext(r.ctx, "SELECT EXISTS(SELECT 1 FROM kb_docs WHERE space_id=? AND slug=?)", in.SpaceID, in.Slug).Scan(&taken)
		if err == nil && !taken {
			u.slug = in.Slug
		}
		return taken, err
	case "finishCreate":
		var p revisionPlan
		if json.Unmarshal(raw, &p) != nil || len(u.ids) == 0 || p.ID != u.ids[0] || v.state.space == nil || u.slug == "" {
			return nil, errReadScope
		}
		u.ids = u.ids[1:]
		if err := v.insertRevision(&p); err != nil {
			return nil, err
		}
		w.done = true
		return true, nil
	}
	return nil, errReadScope
}

func (v *Invocation) insertRevision(p *revisionPlan) error {
	r, w, space := v.r, v.mutation, v.state.space
	u := w.revision
	kind := str(u.input["kind"])
	if v.upload != nil {
		kind = "file"
	} else if kind == "" {
		kind = "article"
	}
	title := trimInput(str(u.input["title"]))
	if title == "" || kind != "folder" && kind != "article" && v.upload == nil {
		return errReadScope
	}
	if explicit := str(u.input["slug"]); explicit != "" && u.slug != explicit {
		return errReadScope
	}
	if r.actor.ID == "" && r.grants.allowsRoute(Edit) {
		allowed, err := r.spaceGrant(*w.ref, Edit)
		if err != nil {
			return err
		}
		if !allowed {
			return errReadScope
		}
	}
	parentID := str(u.input["parentId"])
	parent, err := r.verifyParent(space, *w.ref, parentID, Edit, 1)
	if err != nil {
		return err
	}
	order, err := r.nextSort(space["id"], nilIfEmpty(parentID))
	if err != nil {
		return err
	}
	author := r.authorIdentity()
	summary, content, hash := "", "", ""
	version := float64(0)
	if v.upload != nil {
		summary = trimInput(str(u.input["summary"]))
		hash = str(u.current["contentHash"])
		version = 1
	} else if kind == "article" {
		summary = trimInput(str(u.input["summary"]))
		content = strings.ReplaceAll(str(u.input["content"]), "\r\n", "\n")
		hash = checksum(content)
		version = 1
	} else if !p.Changed || p.Replaced || p.Versioned || p.Indexed || p.Version != nil || len(p.Chunks) != 0 || len(u.ids) != 0 {
		return errReadScope
	}

	doc := record{"id": p.ID, "spaceId": space["id"], "kind": kind, "parentId": nilIfEmpty(parentID), "sortOrder": float64(order), "slug": u.slug, "title": title, "summary": summary, "contentHash": hash, "currentVersion": version,
		"verifiedAt": nil, "verifiedById": nil, "archivedAt": nil, "createdById": r.id, "createdAt": w.stamp, "updatedById": author.ID, "updatedByKind": author.Type, "updatedAt": w.stamp, "accessMode": "inherit", "aclKey": parent["aclKey"]}
	if !maps.Equal(p.Values, doc) {
		return errReadScope
	}
	if _, err := set(r.ctx, r.db, "kb_docs", "", doc); err != nil {
		return err
	}
	if kind == "folder" {
		r.changed(str(space["id"]), p.ID, "")
	} else if err := v.storeVersion(p, doc, content); err != nil {
		return err
	}
	state, err := r.permitDoc(p.ID, Read)
	if err != nil {
		return err
	}
	if r.actor.ID == "" && r.grants.allowsRoute(Edit) {
		state.level = min(Edit, state.level)
	}
	v.state = state
	return nil
}
