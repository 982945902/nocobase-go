package knowledge

import "strings"

var moveFields = projection("kb_docs", strings.Fields("id spaceId parentId sortOrder kind currentVersion accessMode aclKey archivedAt"))

type moveInput struct {
	ParentID  *string
	SortOrder *int
}

func (v *Invocation) moveAccess() (any, error) {
	w := v.mutation
	if w.move == nil || w.nodes != nil {
		return nil, errReadScope
	}
	ref := refOf(v.state.space)
	if w.action == "create" {
		if w.ref == nil {
			return nil, errReadScope
		}
		ref = *w.ref
	}
	item, err := v.treeSpace(v.r.ctx, ref, true)
	if err != nil {
		return nil, err
	}
	if w.action == "create" {
		v.state.space, _ = item["space"].(record)
		if w.nodes == nil {
			w.nodes = []record{}
		}
	}
	return v.snapshot([]record{item}), nil
}

func (v *Invocation) destination(id string) (record, error) {
	w := v.mutation
	if w == nil || w.move == nil || w.move.ParentID == nil || id != *w.move.ParentID || w.nodes == nil {
		return nil, errReadScope
	}
	for _, node := range w.nodes {
		if node["id"] == id {
			return node, nil
		}
	}
	return nil, nil
}

func (v *Invocation) moveValues() (record, error) {
	r, w, d := v.r, v.mutation, v.state.doc
	if w.nodes == nil || d["archivedAt"] != nil || w.move == nil {
		return nil, errReadScope
	}
	var parent any
	if id := w.move.ParentID; id != nil && *id != "" {
		dest, err := r.permitDoc(*id, Edit)
		if err != nil {
			return nil, err
		}
		if dest.doc["spaceId"] != d["spaceId"] || dest.doc["archivedAt"] != nil || dest.doc["kind"] == "file" {
			return nil, errReadScope
		}
		parent = *id
	} else {
		level, err := r.rootAccess(refOf(v.state.space))
		if err != nil {
			return nil, err
		}
		if level < Edit {
			return nil, errReadScope
		}
	}
	order := 0
	parents := make(map[string]string, len(w.nodes))
	for _, n := range w.nodes {
		parents[str(n["id"])] = str(n["parentId"])
		if n["parentId"] == parent {
			order = max(order, integer(n["sortOrder"])+1)
		}
	}
	parents[str(d["id"])] = str(parent)
	for id := range parents {
		at := id
		for depth := 0; at != ""; depth++ {
			if depth >= maxDepth {
				return nil, errReadScope
			}
			at = parents[at]
		}
	}
	if w.move.SortOrder != nil {
		order = *w.move.SortOrder
	} else if parent == d["parentId"] {
		order = integer(d["sortOrder"])
	}
	return record{"parentId": parent, "sortOrder": float64(order)}, nil
}
