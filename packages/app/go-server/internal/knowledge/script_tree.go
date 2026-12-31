package knowledge

import (
	"context"
	"encoding/json"
	"strings"

	"nocobase.local/server/internal/authorization"
)

func (v *Invocation) treeSnapshot(ctx context.Context, raw json.RawMessage) (any, error) {
	r := v.r
	query := r.URL.Query()
	var ref Space
	if json.Unmarshal(raw, &ref) != nil || ref.Scope != query.Get("scope") || ref.ScopeID != strings.TrimSpace(query.Get("scopeId")) {
		return nil, errReadScope
	}
	ref, known, e := r.s.options.Access.ResolveSpace(ctx, ref)
	if e != nil || !known {
		return nil, e
	}
	chain := []Space{ref}
	if !v.subjects && !v.indexList && v.proposal == nil {
		chain, e = r.scopeTree(ref)
	}
	if e != nil {
		return nil, e
	}
	spaces := make([]record, 0, len(chain))
	v.people = map[string]any{}
	for _, space := range chain {
		item, e := v.treeSpace(ctx, space, query.Get("archived") == "true")
		if e != nil {
			return nil, e
		}
		spaces = append(spaces, item)
	}
	return v.snapshot(spaces), nil
}

func (v *Invocation) treeSpace(ctx context.Context, ref Space, archived bool) (record, error) {
	r := v.r
	root, e := r.rootAccess(ref)
	if e != nil {
		return nil, e
	}
	ceiling, e := r.accessCeiling(ref)
	if e != nil {
		return nil, e
	}
	if r.actor.ID == "" && r.grants.allowsRoute(v.need) {
		allowed, err := r.spaceGrant(ref, v.need)
		if err != nil {
			return nil, err
		}
		if !allowed {
			ceiling = NoAccess
		} else {
			ceiling = v.need
		}
	}
	item := record{"ref": ref, "access": access(min(root, ceiling)), "ceiling": levelNames[ceiling]}
	if v.tuning != nil {
		v.tuning.manage = min(root, ceiling) >= Manage
	}
	if ceiling == NoAccess {
		return item, nil
	}
	if v.subjects && min(root, ceiling) >= Manage {
		v.searchSpace = &ref
	}
	title, e := r.s.options.Access.SpaceTitle(ctx, ref)
	if e != nil {
		return nil, e
	}
	item["title"] = title
	space, e := r.findSpace(ref)
	if e != nil || space == nil {
		return item, e
	}
	item["space"] = space
	if v.tuning != nil {
		v.state.space = space
	}
	var docs, entries []record
	if v.permissions {
		docs, entries, e = v.permissionRows(ctx)
	} else {
		if v.proposal != nil || v.tuning != nil || v.search != nil {
			docs, e = readColumns(ctx, r.db, "kb_docs", searchNodes, "WHERE space_id=?", space["id"])
		} else if v.action == "move" || v.action == "create" {
			docs, e = readColumns(ctx, r.db, "kb_docs", moveFields, "WHERE space_id=?", space["id"])
		} else {
			docs, e = read(ctx, r.db, "kb_docs", `WHERE space_id=? ORDER BY sort_order,title,id`, space["id"])
		}
		if e == nil {
			entries, e = readColumns(ctx, r.db, "kb_doc_access", treeGrantFields, `WHERE space_id=?`, space["id"])
		}
	}
	if e != nil {
		return nil, e
	}
	principals := []authorization.Principal{r.permissions.Principal()}
	if r.actor.ID != "" {
		principals = append(principals, r.actor)
	}
	parties := make([][]string, len(principals))
	for i, p := range principals {
		seen := map[string]bool{}
		for _, grant := range entries {
			typ, key := str(grant["subjectType"]), str(grant["subjectId"])
			name := typ + ":" + key
			if seen[name] {
				continue
			}
			seen[name] = true
			ok, e := r.matchesSubject(p, typ, key, ref)
			if e != nil {
				return nil, e
			}
			if ok {
				parties[i] = append(parties[i], name)
			}
		}
	}
	if v.search != nil {
		if err := v.searchGates(space, ref, docs, min(root, ceiling)); err != nil {
			return nil, err
		}
		item["space"] = record{"id": space["id"], "scope": ref.Scope, "scopeId": ref.ScopeID}
	}
	if v.proposal != nil {
		v.proposal.spaces[str(space["id"])] = space
		item["space"] = record{"id": space["id"], "scope": ref.Scope, "scopeId": ref.ScopeID}
	}
	item["entries"], item["parties"] = entries, parties
	if v.action == "move" || v.action == "create" {
		v.mutation.nodes = docs
		v.mutation.owners = entries
	}
	if v.proposal != nil || v.tuning != nil || v.search != nil || v.permissions || v.action == "move" || v.action == "create" {
		item["docs"] = docs
		return item, nil
	}
	levels := map[string]Level{"": min(root, ceiling)}
	for i, d := range docs {
		k := str(d["aclKey"])
		level, ok := levels[k]
		if !ok {
			found, _, err := r.docAccess(d, space)
			if err != nil {
				return nil, err
			}
			level = min(found, ceiling)
			levels[k] = level
		}
		if v.subjects && level >= Manage {
			v.searchSpace = &ref
		}
		if v.subjects || level < Read || d["archivedAt"] != nil && (!archived || level < Edit) {
			docs[i] = record{"id": d["id"], "parentId": d["parentId"], "accessMode": d["accessMode"], "aclKey": d["aclKey"], "hidden": true}
			continue
		}

		v.allowPerson(str(d["updatedByKind"]), str(d["updatedById"]))
		if d["kind"] == "file" {
			version, err := r.findVersion(d["id"], integer(d["currentVersion"]))
			if err != nil {
				return nil, err
			}
			if version["fileId"] != nil {
				info, err := r.fileInfo(version["fileId"], version, r.docFileURL(str(d["id"]), 0))
				if err != nil {
					return nil, err
				}
				d["file"] = info
			}
		}
	}
	item["docs"] = docs
	if v.subjects {
		return item, nil
	}
	rows, e := r.db.QueryContext(ctx, `SELECT p.doc_id, count(*) FROM kb_proposals p JOIN kb_docs d ON d.id=p.doc_id WHERE d.space_id=? AND p.status='pending' GROUP BY p.doc_id`, space["id"])
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	pending := map[string]int{}
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		pending[id] = n
	}
	for _, doc := range docs {
		if doc["hidden"] != true {
			doc["pending"] = pending[str(doc["id"])]
		}
	}
	return item, rows.Err()
}

var treeGrantFields = projection("kb_doc_access", strings.Fields("docId subjectType subjectId level"))
