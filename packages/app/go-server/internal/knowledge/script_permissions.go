package knowledge

import (
	"context"
	"encoding/json"
	"strings"
)

func (v *Invocation) permissionCall(ctx context.Context, method string, payload json.RawMessage) (any, error) {
	r := v.r
	switch method {
	case "tree":
		if v.subjects {
			return v.treeSnapshot(ctx, payload)
		}
	case "grantSnapshot":
		return v.grantSnapshot(ctx)
	case "stageGrants":
		return v.stageGrants(payload)
	case "permissionContext":
		if v.state.doc == nil {
			return nil, errReadScope
		}
		item, err := v.treeSpace(ctx, refOf(v.state.space), true)
		if err != nil {
			return nil, err
		}
		return v.snapshot([]record{item}), nil
	case "subjectTypes":
		return r.types(), nil
	case "describeSubjects":
		var in struct {
			Type string
			IDs  []string
		}
		if json.Unmarshal(payload, &in) != nil || v.state.space == nil {
			return nil, errReadScope
		}
		result := []Subject{}
		for _, id := range in.IDs {
			if !v.referenced[in.Type+":"+id] && (v.grants == nil || !v.grants.requested[subjectKey(in.Type, id)]) {
				return nil, errReadScope
			}
			s, err := r.describeSubject(in.Type, id, refOf(v.state.space))
			if err != nil {
				return nil, err
			}
			if s.Known {
				if v.grants != nil {
					v.grants.known[subjectKey(in.Type, id)] = true
				}
				result = append(result, s)
			}
		}
		return result, nil
	case "searchSubjects":
		var in struct {
			Type, Query string
			Limit       int
			Space       Space
		}
		q := r.URL.Query()
		if v.searchSpace == nil || json.Unmarshal(payload, &in) != nil || in.Space != *v.searchSpace || in.Query != strings.TrimSpace(q.Get("q")) || in.Limit < 1 || in.Limit > 50 || q.Get("type") != "" && q.Get("type") != in.Type {
			return nil, errReadScope
		}
		for _, p := range r.s.options.Subjects {
			if p.Type().Type == in.Type {
				return p.Search(ctx, in.Space, in.Query, in.Limit)
			}
		}
	}
	return nil, errReadScope
}
func (v *Invocation) snapshot(spaces []record) record {
	r := v.r
	item := record{"chain": spaces, "names": v.people}
	if r.actor.ID != "" {
		item["actor"] = record{"id": r.actor.ID, "kind": r.actor.Type, "runId": r.runID}
	} else if r.grants.allowsRoute(v.need) {
		item["key"] = levelNames[v.need]
	}
	return item
}
func (v *Invocation) permissionRows(ctx context.Context) ([]record, []record, error) {
	r := v.r
	parents, err := r.ancestors(v.state.doc)
	if err != nil {
		return nil, nil, err
	}
	docs := append(parents, v.state.doc)
	args := []any{v.state.space["id"]}
	for i, d := range docs {
		args = append(args, d["id"])
		docs[i] = record{"id": d["id"], "parentId": d["parentId"], "title": d["title"], "spaceId": d["spaceId"], "accessMode": d["accessMode"], "archivedAt": d["archivedAt"]}
	}
	ids := strings.TrimSuffix(strings.Repeat("?,", len(docs)), ",")
	entries, err := readColumns(ctx, r.db, "kb_doc_access", treeGrantFields, "WHERE space_id=? AND doc_id IN ("+ids+") ORDER BY created_at,id", args...)
	v.referenced = make(map[string]bool, len(entries))
	for _, row := range entries {
		v.referenced[str(row["subjectType"])+":"+str(row["subjectId"])] = true
		if v.grants != nil && row["docId"] == v.state.doc["id"] {
			v.grants.kept[subjectKey(str(row["subjectType"]), str(row["subjectId"]))] = true
		}
	}
	return docs, entries, err
}
