package knowledge

import (
	"encoding/json"
	"maps"
	"reflect"
)

type chunkRequest struct {
	input                   map[string]any
	ref                     Space
	stamp, id               string
	manage, done, scheduled bool
}

func (v *Invocation) tuningCall(method string, raw json.RawMessage) (any, error) {
	q, r := v.tuning, v.r
	if method == "tree" && q.stamp == "" {
		var ref Space
		if json.Unmarshal(raw, &ref) != nil {
			return nil, errReadScope
		}
		scope, owner := r.URL.Query().Get("scope"), r.URL.Query().Get("scopeId")
		if r.Method == "PUT" {
			scope, owner = str(q.input["scope"]), str(q.input["scopeId"])
		}
		if ref.Scope != scope || ref.ScopeID != trimInput(owner) {
			return nil, errReadScope
		}
		resolved, known, err := r.s.options.Access.ResolveSpace(r.ctx, ref)
		if err != nil || !known {
			return nil, err
		}
		q.ref = resolved
		q.stamp = now()
		item, err := v.treeSpace(r.ctx, resolved, false)
		if err != nil {
			return nil, err
		}
		snapshot := v.snapshot([]record{item})
		snapshot["defaults"] = r.chunkDefaults()
		snapshot["stamp"] = q.stamp
		return snapshot, nil
	}
	if q.stamp == "" || !q.manage || r.Method != "PUT" || q.done {
		return nil, errReadScope
	}
	switch method {
	case "spaceID":
		if q.id != "" || v.state.space != nil {
			return nil, errReadScope
		}
		id, err := r.persistentID()
		q.id = id
		return id, err
	case "saveChunking":
		var plan struct {
			ID, Scope, ScopeID, UpdatedAt string
			Settings                      map[string]any
			Marked                        bool
		}
		if json.Unmarshal(raw, &plan) != nil || plan.ID == "" || plan.Scope != q.ref.Scope || plan.ScopeID != q.ref.ScopeID || plan.UpdatedAt != q.stamp {
			return nil, errReadScope
		}
		space := v.state.space
		if space == nil && plan.ID != q.id || space != nil && plan.ID != space["id"] {
			return nil, errReadScope
		}
		original, _ := space["settings"].(map[string]any)
		settings := maps.Clone(original)
		if settings == nil {
			settings = map[string]any{}
		}
		previous, had := chunkingOf(settings["chunking"])
		next, has := chunkingOf(q.input["override"])
		if !has && q.input["override"] != nil {
			return nil, errReadScope
		}
		if has {
			settings["chunking"] = q.input["override"]
		} else {
			delete(settings, "chunking")
		}
		q.scheduled = had != has || previous != next
		if q.scheduled {
			settings["rechunk"] = true
		}
		if plan.Marked != q.scheduled || !reflect.DeepEqual(settings, plan.Settings) {
			return nil, errReadScope
		}
		values := record{"settings": settings, "updatedAt": q.stamp}
		var err error
		if space == nil {
			values["id"] = q.id
			values["scope"] = q.ref.Scope
			values["scopeId"] = q.ref.ScopeID
			values["createdAt"] = q.stamp
			_, err = set(r.ctx, r.db, "kb_spaces", "", values)
		} else {
			_, err = set(r.ctx, r.db, "kb_spaces", "WHERE id=?", values, plan.ID)
		}
		if err != nil {
			return nil, err
		}
		if q.scheduled {
			r.changed(plan.ID, "", "")
		}
		q.scheduled = settings["rechunk"] == true
		q.done = true
		return true, nil
	}
	return nil, errReadScope
}
