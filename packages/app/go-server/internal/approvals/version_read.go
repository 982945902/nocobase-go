package approvals

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"nocobase.local/server/internal/authorization"
)

type VersionFiles struct {
	number   int
	id, hash string
	revision int
	files    map[string]string
}

func (v *VersionFiles) Complete(body *string) error {
	if body == nil || v.files == nil {
		return errors.New("missing approval version result")
	}
	var result struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(*body), &result); err != nil {
		return err
	}
	data := result.Data
	if data["files"] != nil || string(data["id"]) != jsonText(v.id) || string(data["no"]) != jsonText(v.number) || string(data["revision"]) != jsonText(v.revision) || string(data["hash"]) != jsonText(v.hash) {
		return errors.New("approval version mismatch")
	}
	raw, err := json.Marshal(v.files)
	if err != nil {
		return err
	}
	v.files = nil
	data["files"] = raw
	*body = jsonText(result)
	return nil
}

func (d *Directory) Version(ctx context.Context, key, raw string, permissions *authorization.Permissions, source *VersionFiles) (object, error) {
	if d.service == nil || !permissions.Can(ctx, authorization.ActionAccess(flowsResource, "view")) {
		return nil, errors.New("approval version unavailable")
	}
	no, err := approvalInteger(raw)
	if err != nil {
		return nil, err
	}
	source.number = no
	return d.service.managementSnapshot(ctx, "/approvalFlows/:key/versions/:versionNo", key, nil, source)
}

func (v *VersionFiles) project(ctx context.Context, tx *sql.Tx, key string, out object, people map[string]string) error {
	rows := out["versions"].([]object)
	if len(rows) == 0 {
		return nil
	}
	row := rows[0]
	v.id = asString(row["id"])
	v.hash = asString(row["hash"])
	v.revision = row["revision"].(int)
	var files, env string
	if err := tx.QueryRowContext(ctx, "SELECT files,CAST(env AS text) FROM approval_flow_versions WHERE key=? AND id=? AND no=?", key, v.id, v.number).Scan(&files, &env); err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(files), &v.files); err != nil {
		return err
	}
	for name := range v.files {
		if name == "env.json" || strings.HasPrefix(name, "env.") && strings.HasSuffix(name, ".json") && !strings.Contains(name, "/") {
			delete(v.files, name)
		}
	}
	var stored object
	if err := decodeStoredJSON(env, &stored); err != nil {
		return err
	}
	var flow struct {
		Start object
		Nodes []*node
	}
	var selected object
	if json.Unmarshal([]byte(v.files["flow.json"]), &flow) == nil {
		model := workflow{Start: flow.Start, Places: map[string]*node{}}
		nodes := []object{}
		var collect func([]*node)
		collect = func(list []*node) {
			for _, step := range list {
				if step == nil {
					continue
				}
				model.Places[step.Key] = step
				item := object{"key": step.Key, "type": step.Type}
				if step.Type == "approve" || step.Type == "handle" {
					item["assignee"] = approvalSlot(step.Assignee)
				} else if step.Type == "cc" {
					item["to"] = []object{approvalSlot(step.To)}
				}
				nodes = append(nodes, item)
				for _, b := range step.Branches {
					collect(b.Nodes)
				}
			}
		}
		collect(flow.Nodes)
		out["definition"] = object{"start": object{"allUsers": asBool(flow.Start["allUsers"]), "initiators": []object{approvalSlot(flow.Start["initiators"])}}, "nodes": nodes}
		selected = importAssignments(model, stored, nil)
	} else {
		selected = object{}
	}
	out["env"] = selected
	ids := stringsOf(asObject(selected["start"])["users"])
	for _, n := range asObject(selected["nodes"]) {
		ids = append(ids, stringsOf(asObject(n)["users"])...)
	}
	if err := approvalPeople(ctx, tx, ids, people); err != nil {
		return err
	}
	access, err := versionAccess(ctx, v.files)
	if err != nil {
		return err
	}
	out["access"] = access
	return nil
}

func approvalPeople(ctx context.Context, tx *sql.Tx, ids []string, people map[string]string) error {
	slices.Sort(ids)
	ids = slices.Compact(ids)
	for batch := range slices.Chunk(ids, 500) {
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		refs, err := tx.QueryContext(ctx, `SELECT id,COALESCE(NULLIF(name,''),NULLIF(username,''),id) FROM "user" WHERE id IN (`+strings.Repeat("?,", len(batch)-1)+"?)", args...)
		if err != nil {
			return err
		}
		for refs.Next() {
			var id, name string
			if err := refs.Scan(&id, &name); err != nil {
				refs.Close()
				return err
			}
			people[id] = name
		}
		if err := refs.Close(); err != nil {
			return err
		}
		if err := refs.Err(); err != nil {
			return err
		}
	}
	return nil
}

func approvalSlot(value any) object {
	if usesEnv(value) {
		return object{"type": "env"}
	}
	return object{}
}
