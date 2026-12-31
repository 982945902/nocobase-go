package knowledge

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
)

type docMutation struct {
	action        string
	stamp         string
	children      bool
	detached      bool
	done          bool
	queued        bool
	announcements int
	nodes, owners []record
	move          *moveInput
	revision      *revisionWrite
	ref           *Space
	parseVersion  int
	parseID       string
}

func (v *Invocation) beginDocMutation() (any, error) {
	w, r, d := v.mutation, v.r, v.state.doc
	if w == nil || w.stamp != "" {
		return nil, errReadScope
	}
	w.stamp = now()
	snapshot := record{"doc": d}
	if v.upload != nil {
		if v.upload.file == nil || !v.upload.file.inserted || w.revision == nil {
			return nil, errReadScope
		}
		file := v.upload.file.row
		w.revision.current = record{"fileId": file["id"], "parseStatus": fileParseStatus(file), "contentHash": file["sha256"]}
	}
	switch w.action {
	case "create":
		if w.ref == nil || w.nodes == nil {
			return nil, errReadScope
		}
		snapshot["revision"], snapshot["ref"] = true, w.ref
		snapshot["space"], snapshot["nodes"] = v.state.space, w.nodes
		snapshot["defaultChunking"] = r.chunkDefaults()
	case "update":
		if v.upload != nil {
			snapshot["revision"], snapshot["defaultChunking"] = true, r.chunkDefaults()
			snapshot["space"] = record{"id": d["spaceId"], "settings": v.state.space["settings"]}
			break
		}
		if d["kind"] != "folder" && d["archivedAt"] == nil {
			current, err := r.findVersion(d["id"], integer(d["currentVersion"]))
			if err != nil {
				return nil, err
			}
			w.revision.current = current
			snapshot["current"] = current
			snapshot["defaultChunking"] = r.chunkDefaults()
			snapshot["space"] = record{"id": d["spaceId"], "settings": v.state.space["settings"]}
		}
		snapshot["revision"] = true
	case "move":
		if w.nodes == nil {
			return nil, errReadScope
		}
		snapshot["nodes"] = w.nodes
		snapshot["owners"] = w.owners
	case "archive":
		if d["archivedAt"] == nil {
			err := r.db.QueryRowContext(r.ctx, "SELECT EXISTS(SELECT 1 FROM kb_docs WHERE parent_id=? AND archived_at IS NULL)", d["id"]).Scan(&w.children)
			if err != nil {
				return nil, err
			}
			snapshot["children"] = w.children
		}
	case "restore":
		if d["archivedAt"] != nil && d["parentId"] != nil {
			parent, err := r.findDoc(str(d["parentId"]))
			if err != nil {
				return nil, err
			}
			if parent != nil {
				snapshot["parent"] = record{"id": parent["id"], "archivedAt": parent["archivedAt"]}
			}
			if parent == nil || parent["archivedAt"] != nil {
				w.detached = true
				w.nodes, err = readColumns(r.ctx, r.db, "kb_docs", grantNodes, "WHERE space_id=?", d["spaceId"])
				if err != nil {
					return nil, err
				}
				w.owners, err = readColumns(r.ctx, r.db, "kb_doc_access", grantOwners, "WHERE space_id=?", d["spaceId"])
				if err != nil {
					return nil, err
				}
				snapshot["nodes"] = w.nodes
				snapshot["owners"] = w.owners
			}
		}
	case "reparse":
		return v.reparseSnapshot()
	case "verify":
	default:
		return nil, errReadScope
	}
	return snapshot, nil
}

func (v *Invocation) finishDocMutation(raw json.RawMessage) (any, error) {
	w, r, d := v.mutation, v.r, v.state.doc
	var p struct {
		ID              string
		Values          record
		Keys            map[string]*string
		Changed, Chunks bool
	}
	if w == nil || w.done || w.stamp == "" || json.Unmarshal(raw, &p) != nil || p.ID != d["id"] || p.Keys == nil {
		return nil, errReadScope
	}
	expected := record{}
	switch w.action {
	case "move":
		var err error
		expected, err = v.moveValues()
		if err != nil {
			return nil, err
		}
	case "verify":
		if d["archivedAt"] != nil || d["kind"] == "folder" {
			return nil, errReadScope
		}
		expected["verifiedAt"], expected["verifiedById"] = w.stamp, r.id
	case "archive":
		if w.children {
			return nil, errReadScope
		}
		if d["archivedAt"] == nil {
			expected["archivedAt"] = w.stamp
		}
	case "restore":
		if d["archivedAt"] != nil {
			expected["archivedAt"] = nil
		}
		if w.detached {
			expected["parentId"] = nil
		}
	default:
		return nil, errReadScope
	}
	changed := len(expected) != 0
	refresh := w.detached || w.action == "move"
	_, rekeyed := p.Keys[p.ID]
	chunks := changed && d["kind"] != "folder" && w.action != "verify" && (w.action != "move" || rekeyed)
	if p.Changed != changed || p.Chunks != chunks || !maps.Equal(p.Values, expected) || !refresh && len(p.Keys) > 0 {
		return nil, errReadScope
	}
	if changed {
		if _, err := set(r.ctx, r.db, "kb_docs", "WHERE id=? AND space_id=?", expected, d["id"], d["spaceId"]); err != nil {
			return nil, err
		}
		if refresh {
			for _, node := range w.nodes {
				if node["id"] == p.ID {
					maps.Copy(node, expected)
					break
				}
			}
			if err := r.applyACL(d["spaceId"], w.nodes, w.owners, p.Keys); err != nil {
				return nil, err
			}
		}

		if chunks && !rekeyed {
			if err := r.indexChange(p.ID, str(d["spaceId"]), w.action == "archive", false); err != nil {
				return nil, err
			}
		} else {
			r.changed(str(d["spaceId"]), p.ID, "")
		}
		updated, err := r.permitDoc(p.ID, Read)
		if err != nil {
			return nil, err
		}
		if r.actor.ID == "" && r.grants.allowsRoute(v.need) {
			updated.level = min(v.need, updated.level)
		}
		v.state = updated
	}
	w.done = true
	return true, nil
}

var cancelWrite = errors.New("knowledge mutation did not return success")

func (v *Invocation) Mutate(ctx context.Context, body []byte, run func() (json.RawMessage, error)) (json.RawMessage, error) {
	r := v.r
	if v.adminWrite == nil && !((v.action == "propose" || v.action == "withdrawn") && v.need == Propose && r.Method == "POST" || (v.permissions || v.tuning != nil) && v.need == Manage && r.Method == "PUT" || v.need == Edit && (v.action == "update" && r.Method == "PATCH" || v.action != "" && r.Method == "POST")) {
		return nil, errReadScope
	}
	if r.PathValue("ticketId") != "" && v.upload.ticket == nil {
		return run()
	}
	old := r.ctx
	r.ctx = ctx
	defer func() { r.ctx = old }()
	var output json.RawMessage
	var decision *proposalDecision
	if id := r.PathValue("proposalId"); id != "" {
		decision = &proposalDecision{id: id, status: v.action}
		if v.action == "rejected" || v.action == "accepted" {
			var input struct {
				Comment      string
				ConfirmStale bool
			}
			if json.Unmarshal(body, &input) == nil {
				decision.comment, decision.confirm = input.Comment, input.ConfirmStale
			}
		}
	}
	err := r.transact(func() error {
		wantStatus := 200
		if v.adminWrite != nil {
			if v.adminWrite.operation != "save" {
				wantStatus = 202
			}
		} else if v.action == "create" || v.action == "propose" {
			if v.upload == nil {
				wantStatus = 201
			}
		} else if v.tuning == nil && decision == nil {
			state, err := r.permitDoc(r.PathValue("docId"), v.need)
			if err != nil {
				return err
			}
			if state.space["id"] != v.state.space["id"] {
				return docMissing()
			}
			if r.actor.ID == "" && r.grants.allowsRoute(v.need) {
				allowed, err := r.spaceGrant(refOf(state.space), v.need)
				if err != nil {
					return err
				}
				if !allowed {
					return docMissing()
				}
				state.level = min(v.need, state.level)
			}
			v.state = state
		}
		var err error
		if v.adminWrite != nil {
			v.adminData, err = v.adminWrite.begin(r, body)
			if err != nil {
				return err
			}
		} else if decision != nil {
			v.proposal = &proposalRequest{spaces: map[string]record{}, decision: decision}
			v.people = map[string]any{}
		} else if v.action == "propose" {
			w := &proposedChange{}
			if v.upload != nil {
				w.input = v.uploadInput()
			} else if json.Unmarshal(body, &w.input) != nil {
				w.input = nil
			}
			v.proposal = &proposalRequest{spaces: map[string]record{}, write: w}
			v.people = map[string]any{}
		} else if v.tuning != nil {
			if json.Unmarshal(body, &v.tuning.input) != nil {
				v.tuning.input = nil
			}
		} else if v.permissions {
			v.grants = newGrantWrite(body)
		} else {
			v.mutation = &docMutation{action: v.action}
			if v.action == "reparse" {
				var input struct{ Version *int }
				if json.Unmarshal(body, &input) == nil && input.Version != nil {
					v.mutation.parseVersion = *input.Version
				} else {
					v.mutation.parseVersion = integer(v.state.doc["currentVersion"])
				}
			}
			if v.action == "update" || v.action == "create" {
				v.mutation.revision = &revisionWrite{}
				if v.upload != nil {
					v.mutation.revision.input = v.uploadInput()
				} else if json.Unmarshal(body, &v.mutation.revision.input) != nil {
					v.mutation.revision.input = nil
				}
			}
			if v.action == "move" || v.action == "create" {
				var input moveInput
				if v.upload != nil {
					parent := v.upload.fields["parentId"]
					v.mutation.move = &moveInput{ParentID: &parent}
				} else if json.Unmarshal(body, &input) == nil {
					v.mutation.move = &input
				}
			}
		}
		defer func() { v.proposal = nil; v.grants = nil; v.mutation = nil }()
		output, err = run()
		if err != nil {
			return err
		}
		var result struct {
			Response struct {
				Status int
				Body   string
			}
			Problem, Invalid json.RawMessage
			Malformed        bool
			Error            string
		}
		if err := json.Unmarshal(output, &result); err != nil {
			return err
		}
		if result.Response.Status != wantStatus || result.Problem != nil || result.Invalid != nil || result.Malformed || result.Error != "" {
			return cancelWrite
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if v.upload != nil && (v.upload.invalid || v.upload.file == nil || !v.upload.file.inserted) {
			return errReadScope
		}
		if v.adminWrite != nil {
			return v.adminWrite.finish(r, result.Response.Body)
		}
		if decision != nil {
			return decision.finish(result.Response.Body)
		}
		if v.proposal != nil {
			var reply struct{ Data struct{ ID string } }
			w := v.proposal.write
			if !w.announced || json.Unmarshal([]byte(result.Response.Body), &reply) != nil || reply.Data.ID != w.id {
				return errReadScope
			}
			return nil
		}
		if v.tuning != nil {
			if !v.tuning.done {
				return errReadScope
			}
			return nil
		}
		if v.mutation != nil {
			var reply struct{ Data struct{ ID, DocID string } }
			if !v.mutation.done || json.Unmarshal([]byte(result.Response.Body), &reply) != nil {
				return errReadScope
			}
			id := reply.Data.ID
			if v.action == "reindex" {
				id = reply.Data.DocID
			}
			if id != v.state.doc["id"] {
				return errReadScope
			}
			return nil
		}
		w := v.grants
		var reply struct {
			Data struct {
				DocID, Mode string
				Entries     []json.RawMessage
			}
		}
		if w.plan == nil || json.Unmarshal([]byte(result.Response.Body), &reply) != nil || reply.Data.DocID != w.plan.DocID || reply.Data.Mode != w.plan.Mode || len(reply.Data.Entries) != len(w.plan.Entries) {
			return errReadScope
		}

		return w.persist(r)
	})
	if err == cancelWrite {
		return output, nil
	}
	if err == nil && v.upload != nil {
		v.upload.committed = true
	}
	if err == nil && v.parsePending {
		select {
		case r.s.ingest <- struct{}{}:
		default:
		}
	}
	if err == nil && decision != nil && decision.discard != "" {
		r.s.discardProposalFile(ctx, decision.discard)
	}
	if err == nil && v.tuning != nil && v.tuning.scheduled {
		select {
		case r.s.rechunk <- struct{}{}:
		default:
		}
	}
	return output, err
}
