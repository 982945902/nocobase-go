package runs

import (
	"context"
	"database/sql"
	"time"

	"nocobase.local/server/internal/agentprotocol"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
)

func checkAttempt(body, row object) error {
	if value, provided := body["attempt"]; provided {
		attempt, ok := value.(float64)
		if !ok || attempt < 1 || attempt != float64(int(attempt)) {
			return invalid("Invalid work attempt.")
		}
		if int(attempt) != number(row["attempt"]) {
			return lostGrantLease(row, "This runner no longer holds this attempt.")
		}
	}
	return nil
}

// Validate the entire batch before publishing anything. Preview sequences are
// independent of the durable event sequence, even in a mixed request.
func (k workKind) preview(ctx context.Context, h *host.Host, runnerID, id string, body object) (object, error) {
	events, _ := body["events"].([]any)
	if len(events) > 1000 {
		return nil, invalid("Too many events.")
	}
	var live []agentprotocol.Output
	blocks := false
	for _, v := range events {
		e := obj(v)
		meta := obj(e["meta"])
		raw, present := meta["output"]
		if !present {
			continue
		}
		blocks = true
		out, valid := agentprotocol.ParseOutput(text(e["type"]), raw)
		seq, ok := e["seq"].(float64)
		if !valid || !ok || seq < 1 || seq != float64(int(seq)) || text(e["at"]) == "" {
			return nil, invalid("Invalid output event.")
		}
		out.Seq = int(seq)
		content, hasContent := e["content"]
		if hasContent {
			s, ok := content.(string)
			if !ok {
				return nil, invalid("Invalid output content.")
			}
			out.Content = clean(s)
		}
		out.ID = agentprotocol.MaskOutput(clean(out.ID))
		if out.ID == "" {
			return nil, invalid("Invalid output block ID.")
		}
		obj(raw)["blockId"] = out.ID
		if out.Phase == "delta" || !hasContent {
			live = append(live, out)
			continue
		}
		value, cut := agentprotocol.LimitOutput(agentprotocol.MaskOutput(out.Content))
		e["content"] = value
		if cut {
			e["truncated"] = true
		}
	}
	if !blocks {
		return nil, nil
	}
	for _, v := range events {
		e := obj(v)
		seq, ok := e["seq"].(float64)
		if !ok || seq < 1 || seq != float64(int(seq)) || text(e["at"]) == "" || text(e["type"]) == "" {
			return nil, invalid("Invalid event.")
		}
	}
	row, err := k.held(ctx, h.DB, id, runnerID, false)
	if err != nil {
		return nil, err
	}
	if err = checkAttempt(body, row); err != nil {
		return nil, err
	}
	machine, err := one(ctx, h.DB, `SELECT "features" FROM "ag_runners" WHERE "id"=?`, runnerID)
	if err != nil {
		return nil, err
	}
	if row["subject_kind"] != "conversation" || !covers(machine, []string{"outputBlocks"}) {
		return nil, failure(apierror.PermissionDenied, "RUN_NOT_OWNED", "Output previews require a capable runner holding a conversation.")
	}
	if h.OnRunOutput != nil && len(live) > 0 {
		var secrets reportRedaction
		if k.redactions != nil {
			k.redactions.mu.Lock()
			secrets = k.redactions.work[redactionKey(id, true)]
			k.redactions.mu.Unlock()
		}
		for _, part := range live {
			h.OnRunOutput(text(row["subject_id"]), id, number(row["attempt"]), part, func(f *agentprotocol.OutputFilter) string {
				return f.Write(part.Content, secrets.values, secrets.replace)
			})
		}
	}
	if len(live) != len(events) {
		body["attempt"] = float64(number(row["attempt"]))
		return nil, nil
	}
	result := object{"accepted": 0, "duplicates": 0, "cancelRequested": row["cancel_requested_at"] != nil}
	var pending bool
	err = h.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ag_run_inputs WHERE run_id=? AND delivered_at IS NULL AND handled_at IS NULL)`, id).Scan(&pending)
	if err != nil || !pending {
		return result, err
	}
	err = transact(ctx, h.DB, func(tx *sql.Tx) error {
		if err := lockWork(ctx, tx, k.table, id); err != nil {
			return err
		}
		current, err := k.held(ctx, tx, id, runnerID, false)
		if err != nil {
			return err
		}
		if number(row["attempt"]) != number(current["attempt"]) {
			return lostGrantLease(current, "This runner no longer holds this attempt.")
		}
		inputs, err := deliver(ctx, tx, h, current, timestamp(time.Now().UTC()), true)
		if len(inputs) > 0 {
			result["inputs"] = inputs
		}
		return err
	})
	return result, err
}
