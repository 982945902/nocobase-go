package knowledge

import (
	"encoding/json"
	"maps"
)

type proposalDecision struct {
	id, status, stamp  string
	comment, applied   string
	doc, file          record
	confirm            bool
	attempt            int
	row, space         record
	level              Level
	updated, announced bool
	discard            string
}

func (v *Invocation) decisionCall(method string, raw json.RawMessage) (any, error) {
	p, r := v.proposal, v.r
	d := p.decision
	switch method {
	case "proposalScope":
		if d.stamp != "" {
			return nil, errReadScope
		}
		d.stamp = now()
		value, err := v.proposalSnapshot(r.ctx, raw)
		if err != nil {
			return nil, err
		}
		s := value.(record)
		s["decision"] = d.status
		s["stamp"] = d.stamp
		return s, nil
	case "approvalInput":
		return v.approvalInput()
	case "approvalSlug":
		return v.approvalSlug(raw)
	case "revisionID":
		return v.revisionCall(method, raw)
	case "revisionParse":
		var parse struct{ ID string }
		if d.file == nil || v.mutation == nil || json.Unmarshal(raw, &parse) != nil {
			return nil, errReadScope
		}
		u := v.mutation.revision
		if u.parse != "" || len(u.ids) == 0 || parse.ID != u.ids[len(u.ids)-1] {
			return nil, errReadScope
		}
		u.parse = parse.ID
		return true, nil
	case "decisionUpdate":
		var in struct {
			ID, Status string
			Values     record
			Plan       *revisionPlan
		}
		if json.Unmarshal(raw, &in) != nil || in.ID != d.id || in.Status != "pending" || d.updated || d.row == nil {
			return nil, errReadScope
		}
		if d.row["status"] != "pending" {
			return 0, nil
		}
		expected := record{"status": d.status, "updatedAt": d.stamp}
		if d.status == "withdrawn" {
			if !r.ownsProposal(d.row) {
				return nil, errReadScope
			}
		} else {
			if d.level < Edit || r.actor.ID != "" {
				return nil, errReadScope
			}
			expected["decidedById"] = r.id
			expected["decidedAt"] = d.stamp
			expected["comment"] = nilIfEmpty(trimInput(d.comment))
		}
		if d.status == "accepted" {
			if err := v.applyDecision(in.Plan, expected); err != nil {
				return nil, err
			}
		}
		if !maps.Equal(in.Values, expected) {
			return nil, errReadScope
		}
		res, err := set(r.ctx, r.db, "kb_proposals", "WHERE id=? AND space_id=? AND status='pending'", expected, d.id, d.space["id"])
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		d.updated = err == nil && n == 1
		return n, err

	case "decisionEvent":
		var event struct {
			ID, Status, SpaceID, FileID string
			ByUserID                    any
		}
		var by any = r.id
		if d.status == "withdrawn" && r.actor.ID != "" {
			by = nil
		}
		if json.Unmarshal(raw, &event) != nil || !d.updated || d.announced || event.ID != d.id || event.Status != d.status || event.SpaceID != d.space["id"] || event.ByUserID != by || event.FileID != str(d.row["fileId"]) {
			return nil, errReadScope
		}
		if d.status != "accepted" && event.FileID != "" {
			if _, err := set(r.ctx, r.db, "kb_proposals", "WHERE id=? AND space_id=? AND status=? AND file_id=?", record{"fileId": nil}, d.id, event.SpaceID, d.status, event.FileID); err != nil {
				return nil, err
			}
			d.discard = event.FileID
		}
		d.announced = true
		docID := str(d.row["docId"])
		if d.status == "accepted" {
			docID = d.applied
		}
		r.changed(event.SpaceID, docID, d.id)
		return true, nil
	}
	return nil, errReadScope
}

func (d *proposalDecision) finish(body string) error {
	var reply struct{ Data struct{ ID, Status string } }
	if !d.announced || json.Unmarshal([]byte(body), &reply) != nil || reply.Data.ID != d.id || reply.Data.Status != d.status {
		return errReadScope
	}
	return nil
}
