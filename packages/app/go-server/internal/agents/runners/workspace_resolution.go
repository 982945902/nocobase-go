package runners

import (
	"context"
	"slices"
	"strings"

	"nocobase.local/server/internal/agents/host"
)

type workspaceSubject struct{ kind, id string }
type workspaceResolution struct {
	subject workspaceSubject
	reason  string
	settled any
}

// Reports can name the same subject through several runs or old directory keys.
func resolveWorkspaces(ctx context.Context, c host.SubjectConnection, bindings map[string]host.SubjectBinding, reports []any) ([]workspaceResolution, error) {
	runs := make(map[string]workspaceSubject)
	var ids []string
	for _, raw := range reports {
		id := text(mapping(raw)["runId"])
		if id != "" {
			if _, ok := runs[id]; !ok {
				ids = append(ids, id)
				runs[id] = workspaceSubject{}
			}
		}
	}
	for batch := range slices.Chunk(ids, 200) {
		q, args := workspaceParams(batch)
		rows, err := c.QueryContext(ctx, `SELECT id, subject_kind, subject_id FROM ag_runs WHERE id IN (`+q+")", args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			var v workspaceSubject
			if err = rows.Scan(&id, &v.kind, &v.id); err != nil {
				rows.Close()
				return nil, err
			}
			runs[id] = v
		}
		if err = rows.Err(); err != nil {
			return nil, err
		}
	}
	result := make([]workspaceResolution, len(reports))
	var keys []string
	candidates := map[string][]workspaceSubject{}
	for i, raw := range reports {
		d := mapping(raw)
		id := text(d["runId"])
		key := text(d["subjectKey"])
		if run := runs[id]; run.kind != "" {
			result[i].subject = run
			continue
		}
		result[i].reason = "runNotFound"
		if id == "" {
			result[i].reason = "bindingUnavailable"
		}
		if _, seen := candidates[key]; !seen && key != "" {
			keys = append(keys, key)
			candidates[key] = nil
		}
	}
	resolving := false
	if len(keys) > 0 {
		for kind, binding := range bindings {
			if binding.Workspaces == nil || binding.Workspaces.ResolveKeys == nil {
				continue
			}
			resolving = true
			matches, err := binding.Workspaces.ResolveKeys(ctx, c, keys)
			if err != nil {
				return nil, err
			}
			for _, key := range keys {
				for _, id := range matches[key] {
					if id != "" {
						candidates[key] = append(candidates[key], workspaceSubject{kind, id})
					}
				}
			}
		}
	}
	byKind := map[string][]string{}
	seen := map[workspaceSubject]bool{}
	for i := range result {
		item := &result[i]
		if item.subject.kind == "" && resolving {
			if key := text(mapping(reports[i])["subjectKey"]); key != "" {
				choices := candidates[key]
				switch len(choices) {
				case 0:
					item.reason = "subjectUnknown"
				case 1:
					item.subject = choices[0]
				default:
					item.reason = "ambiguousSubject"
				}
			}
		}
		v := item.subject
		if v.kind != "" && !seen[v] {
			seen[v] = true
			byKind[v.kind] = append(byKind[v.kind], v.id)
		}
	}
	ended := map[string]map[string]bool{}
	for kind, subjects := range byKind {
		var settled map[string]bool
		if kind == "conversation" {
			settled = make(map[string]bool, len(subjects))
			for _, id := range subjects {
				settled[id] = true
			}
		} else {
			b := bindings[kind].Workspaces
			if b == nil || b.Settled == nil {
				continue
			}
			known, err := b.Settled(ctx, c, subjects)
			if err != nil {
				return nil, err
			}
			settled = map[string]bool{}
			for _, id := range subjects {
				if known[id] {
					settled[id] = true
				}
			}
		}
		ended[kind] = settled
		if len(settled) == 0 {
			continue
		}
		over := subjects[:0]
		for _, id := range subjects {
			if settled[id] {
				over = append(over, id)
			}
		}
		for batch := range slices.Chunk(over, 200) {
			q, args := workspaceParams(batch)
			stmt := `SELECT DISTINCT subject_id FROM ag_runs WHERE subject_id IN (` + q + `) AND subject_kind=? AND status NOT IN ('completed','cancelled','failed')`
			args = append(args, kind)
			if kind == "conversation" {
				stmt += ` UNION SELECT id FROM ag_conversations WHERE id IN (` + q + ")"
				args = append(args, args[:len(batch)]...)
			}
			rows, err := c.QueryContext(ctx, stmt, args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var id string
				if err = rows.Scan(&id); err != nil {
					rows.Close()
					return nil, err
				}
				delete(settled, id)
			}
			if err = rows.Err(); err != nil {
				return nil, err
			}
		}
	}
	for i := range result {
		r := &result[i]
		if r.subject.kind == "" {
			continue
		}
		r.reason = "bindingUnavailable"
		if subjects, ok := ended[r.subject.kind]; ok {
			r.settled = subjects[r.subject.id]
			r.reason = "active"
			if r.settled == true {
				r.reason = "settled"
			}
		}
	}
	return result, nil
}
func workspaceParams(ids []string) (string, []any) {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return strings.Repeat("?,", len(ids)-1) + "?", args
}
