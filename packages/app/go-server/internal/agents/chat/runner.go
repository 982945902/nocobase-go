package chat

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"nocobase.local/server/internal/agentprotocol"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/runs"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/realtime"
)

// SyncRun persists conversation output from the Runner's saved events.
func SyncRun(ctx context.Context, h *host.Host, runID string) error {
	changed, messageChanged := false, false
	c, err := transact(ctx, h.DB, func(tx *sql.Tx) (conversation, error) {
		var id, owner, agent, status string
		var reason sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT "subject_id","actor_user_id","agent_id","status","failure_reason" FROM "ag_runs" WHERE "id"=? AND "subject_kind"='conversation' AND "agent_type"='runner'`, runID).Scan(&id, &owner, &agent, &status, &reason)
		if errors.Is(err, sql.ErrNoRows) {
			return conversation{}, nil
		}
		if err != nil {
			return conversation{}, err
		}
		c, err := lockOwned(ctx, tx, id, owner)
		if err != nil {
			if isMissing(err) {
				return conversation{}, nil
			}
			return c, err
		}
		if c.mode != "runner" {
			return conversation{}, nil
		}
		persistent := jsonObject(c.metadata)
		binding := obj(persistent["runnerOnlineAgent"])
		var after int
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX("run_event_seq"),0) FROM "ag_conversation_messages" WHERE "conversation_id"=? AND "run_id"=?`, id, runID).Scan(&after); err != nil {
			return c, err
		}
		var lastRun sql.NullString
		var cursor int
		if err := tx.QueryRowContext(ctx, `SELECT "sync_run_id","sync_seq" FROM "ag_conversations" WHERE "id"=?`, id).Scan(&lastRun, &cursor); err != nil {
			return c, err
		}
		if lastRun.String == runID {
			after = max(after, cursor)
		}
		var prior sql.NullString
		if after > 0 {
			err := tx.QueryRowContext(ctx, `SELECT "metadata" FROM "ag_conversation_messages" WHERE "conversation_id"=? AND "run_id"=? AND "run_event_seq" IS NOT NULL ORDER BY "run_event_seq" DESC`, id, runID).Scan(&prior)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return c, err
			}
		}
		turnInput := text(jsonObject(prior)["turnInput"])
		if binding["projectionRunId"] == runID {
			turnInput = text(binding["projectionTurnInput"])
		}
		previousTurn := turnInput
		for {
			type event struct {
				seq                                int
				kind                               string
				content, tool, input, output, meta sql.NullString
			}
			rows, err := tx.QueryContext(ctx, `SELECT "seq","type","content","tool","input","output","meta" FROM "ag_run_events" WHERE "run_id"=? AND "seq">? ORDER BY "seq"`+pageLimit(h.DB, "200"), runID, after)
			if err != nil {
				return c, err
			}
			var events []event
			for rows.Next() {
				var e event
				if err := rows.Scan(&e.seq, &e.kind, &e.content, &e.tool, &e.input, &e.output, &e.meta); err != nil {
					rows.Close()
					return c, err
				}
				events = append(events, e)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return c, err
			}
			for _, e := range events {
				after = e.seq
				meta := jsonObject(e.meta)
				if e.kind == "input" {
					inputID := text(meta["inputId"])
					if inputID == "" {
						continue
					}
					var payload sql.NullString
					err := tx.QueryRowContext(ctx, `SELECT "payload" FROM "ag_run_inputs" WHERE "run_id"=? AND "id"=?`, runID, inputID).Scan(&payload)
					if errors.Is(err, sql.ErrNoRows) {
						continue
					}
					if err != nil {
						return c, err
					}
					messageID := text(jsonObject(payload)["messageId"])
					if messageID == "" {
						continue
					}
					m, err := findMessage(ctx, tx, id, messageID)
					if err != nil {
						continue
					}
					saved := jsonObject(m.metadata)
					if meta["mode"] == "turn" && saved["queued"] == true && saved["withdrawn"] != true {
						turnInput = m.id
					}
					if saved["queued"] == true && saved["withdrawn"] != true && saved["pickedUp"] != true {
						changed = true
						saved["pickedUp"] = true
						saved["revision"] = m.seq + 1
						if _, err := tx.ExecContext(ctx, `UPDATE "ag_conversation_messages" SET "metadata"=?,"updated_at"=? WHERE "id"=? AND "conversation_id"=?`, encode(saved), now(), m.id, id); err != nil {
							return c, err
						}
					}
					continue
				}
				part := object{}
				value := e.content.String
				switch e.kind {
				case "text":
					if strings.TrimSpace(value) == "" {
						continue
					}
					part = object{"type": "text", "text": value}
				case "thinking":
					if strings.TrimSpace(value) == "" {
						continue
					}
					part = object{"type": "reasoning", "text": value}
					value = ""
				case "status":
					if value != "plan" {
						continue
					}
					plan := runnerPlan(meta["plan"])
					if len(plan) == 0 {
						continue
					}
					part = object{"type": "data-plan", "id": "plan:" + runID, "data": object{"entries": plan}}
					value = ""
				case "toolUse", "toolResult":
					toolID := text(meta["toolUseId"])
					if toolID == "" {
						toolID = runID + ":" + strconv.Itoa(e.seq)
					}
					part = object{"type": "dynamic-tool", "toolName": e.tool.String, "toolCallId": toolID, "state": "input-available", "input": jsonObject(e.input)}
					if e.kind == "toolResult" {
						part["state"], part["output"] = "output-available", e.output.String
					}
					value = ""
				default:
					continue
				}
				var mid string
				if e.kind == "text" {
					mid, err = nextID(h)
					if err != nil {
						return c, err
					}
				} else {
					mid = "runner:" + runID + ":" + strconv.Itoa(e.seq)
				}
				metadata := object{"agentId": agent, "runEventSeq": e.seq}
				if block, ok := agentprotocol.ParseOutput(e.kind, meta["output"]); ok && block.Phase == "end" {
					metadata["output"] = meta["output"]
				}
				if turnInput != "" {
					metadata["turnInput"], metadata["sourceUserMessageId"] = turnInput, turnInput
				}
				seq, err := appendMessage(ctx, h.DB, tx, c, "assistant", mid, messageContent("assistant", value, []object{part}), metadata, nil, nil, runID)
				if err != nil {
					return c, err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE "ag_conversation_messages" SET "run_event_seq"=? WHERE "id"=?`, e.seq, mid); err != nil {
					return c, err
				}
				c.lastSeq = seq
				changed, messageChanged = true, true
			}
			if len(events) < 200 {
				break
			}
		}
		if turnInput != previousTurn {
			if binding == nil {
				binding = object{"version": 1, "config": object{}}
				persistent["runnerOnlineAgent"] = binding
			}
			binding["projectionTurnInput"], binding["projectionRunId"] = turnInput, runID
			if _, err := tx.ExecContext(ctx, `UPDATE "ag_conversations" SET "metadata"=? WHERE "id"=?`, encode(persistent), id); err != nil {
				return c, err
			}
		}
		if lastRun.String != runID || after != cursor {
			if _, err := tx.ExecContext(ctx, `UPDATE "ag_conversations" SET "sync_run_id"=?,"sync_seq"=? WHERE "id"=?`, runID, after, id); err != nil {
				return c, err
			}
		}
		if status == "completed" || status == "failed" || status == "cancelled" {
			mid := "runner:" + runID + ":finish"
			var included bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM "ag_conversation_messages" WHERE "conversation_id"=? AND "id"=?)`, id, mid).Scan(&included); err != nil {
				return c, err
			}
			if !included {
				changed, messageChanged = true, true
				outcome := object{"type": "data-turn", "data": object{"outcome": status}}
				value := ""
				if status == "failed" {
					value = "The agent stopped before answering."
				}
				if status == "cancelled" {
					value = "Cancellation requested."
				}
				metadata := object{"agentId": agent}
				if turnInput != "" {
					metadata["turnInput"], metadata["sourceUserMessageId"] = turnInput, turnInput
				}
				seq, err := appendMessage(ctx, h.DB, tx, c, "assistant", mid, messageContent("assistant", value, []object{outcome}), metadata, nil, nil, runID)
				if err != nil {
					return c, err
				}
				c.lastSeq = seq
				if status != "cancelled" && seq > c.seen && c.archived == "" {
					need, notice := "reply", any(nil)
					if status == "failed" {
						need, notice = "failed", null(reason.String)
					} else if c.needs.String == "confirm" {
						need, notice = "confirm", nullable(c.needsText)
					}
					if _, err := tx.ExecContext(ctx, `UPDATE "ag_conversations" SET "needs_you"=?,"needs_you_seq"=?,"needs_you_text"=?,"noticed_seq"=NULL WHERE "id"=?`, need, seq, notice, id); err != nil {
						return c, err
					}
				}
			}
		}
		return c, nil
	})
	if err == nil && changed && h.Sockets != nil {
		event := object{"kind": "conversation.changed", "conversationId": c.id}
		if messageChanged {
			event["kind"], event["lastSeq"] = "conversation.messages", c.lastSeq
		}
		_, _ = h.Sockets.Publish(ctx, "agents:conversations", event, realtime.PublishOptions{UserID: c.owner})
	}
	return err
}

func runnerPlan(raw any) []object {
	entries, _ := raw.([]any)
	result := make([]object, 0, len(entries))
	for _, entry := range entries {
		value := obj(entry)
		content := strings.TrimSpace(text(value["content"]))
		if content == "" {
			continue
		}
		chars := []rune(content)
		content = string(chars[:min(len(chars), 500)])
		status := text(value["status"])
		if status != "in_progress" && status != "completed" {
			status = "pending"
		}
		result = append(result, object{"content": content, "status": status})
	}
	return result
}

func (s *service) syncConversation(ctx context.Context, id string) error {
	finishID := `'runner:' || r."id" || ':finish'`
	if database.IsMySQL(s.h.DB) {
		finishID = `CONCAT('runner:', r."id", ':finish')`
	}
	query := `SELECT r."id" FROM "ag_runs" r WHERE r."subject_kind"='conversation' AND r."subject_id"=? AND r."agent_type"='runner' AND (r."status" IN ('queued','dispatched','running') OR NOT EXISTS (SELECT 1 FROM "ag_conversation_messages" m WHERE m."conversation_id"=r."subject_id" AND m."id"=` + finishID + `)) ORDER BY r."created_at",r."id"`
	rows, err := s.h.DB.QueryContext(ctx, query, id)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, rid := range ids {
		if err := SyncRun(ctx, s.h, rid); err != nil {
			return err
		}
	}
	return nil
}
func (s *service) ensureIdle(ctx context.Context, q databaseQuery, c conversation) error {
	call := obj(obj(jsonObject(c.metadata)["onlineAgent"])["call"])
	if s.current(c.id) != nil || call["state"] == "waitingApproval" {
		return conflict("This conversation is busy.")
	}
	run, _, _, err := openRun(ctx, q, c.id)
	if err != nil {
		return err
	}
	if run != "" {
		return conflict("This conversation is busy.")
	}
	return nil
}
func (s *service) admitRunner(ctx context.Context, tx *sql.Tx, c conversation, in sendInput, a actor, agent object, messageText string, queued bool) (conversation, message, error) {
	if in.Model != nil {
		return c, message{}, invalid("Only Chat Agents can select a model.")
	}
	runID, status, _, err := openRun(ctx, tx, c.id)
	if err != nil {
		return c, message{}, err
	}
	if runID != "" && !queued {
		return c, message{}, conflict("This conversation is busy.")
	}
	if queued && (runID == "" || status == "queued") {
		return c, message{}, conflict("The agent is not working on this conversation.")
	}
	if in.Runner != "" && in.Agent != "" && in.Agent != c.agent {
		return c, message{}, invalid("Select a runtime without changing agents.")
	}
	if in.Agent != "" && in.Agent != c.agent {
		if queued || runID != "" || agent["source"] == "service" {
			return c, message{}, invalid("Only idle Runner conversations can change agents.")
		}
		c.agent = in.Agent
		c.thread++
		c.runner = sql.NullString{}
	}
	if in.Runner != "" && in.Runner != c.runner.String {
		if queued || runID != "" {
			return c, message{}, invalid("Only idle Runner conversations can choose a runner.")
		}
		c.runner = sql.NullString{String: in.Runner, Valid: true}
		c.thread++
	}
	metadata := jsonObject(c.metadata)
	if in.Effort != nil {
		if !supportsEffort(agent, *in.Effort) {
			return c, message{}, invalid("Invalid effort.")
		}
		metadata["effort"] = *in.Effort
	}
	mid, err := nextID(s.h)
	if err != nil {
		return c, message{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE "ag_conversations" SET "agent_id"=?,"runner_id"=?,"thread"=?,"metadata"=? WHERE "id"=?`, c.agent, nullable(c.runner), c.thread, encode(metadata), c.id); err != nil {
		return c, message{}, err
	}
	files, err := attachFiles(ctx, tx, c, mid, in.Attachments)
	if err != nil {
		return c, message{}, err
	}
	var actorName string
	err = tx.QueryRowContext(ctx, `SELECT "name" FROM "user" WHERE "id"=?`, a.id).Scan(&actorName)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return c, message{}, err
	}
	payload := object{"trigger": "message", "conversationId": c.id, "messageId": mid, "seq": c.lastSeq + 1}
	parts := make([]string, 0, 3)
	if value := strings.TrimSpace(messageText); value != "" {
		parts = append(parts, value)
	}
	if len(files) > 0 {
		ids := make([]string, 0, len(files))
		lines := make([]string, 1, len(files)+1)
		lines[0] = fmt.Sprintf("Attached files (%d):", len(files))
		for _, file := range files {
			id := text(file["id"])
			ids = append(ids, id)
			lines = append(lines, fmt.Sprintf("- %s (%s, %v bytes) [%s]", file["filename"], file["mimeType"], file["size"], id))
		}
		payload["attachmentIds"] = ids
		parts = append(parts, strings.Join(lines, "\n"))
	}
	if page := runnerPageContext(in.Context); page != "" {
		parts = append(parts, page)
	}
	rid, err := runs.EnqueueTxForHost(ctx, tx, s.h, runs.EnqueueInput{
		AgentID: c.agent, ConversationID: c.id, ActorUserID: c.owner, OwnerUserID: c.owner,
		ThreadScope: "t" + strconv.Itoa(c.thread), Effort: text(metadata["effort"]),
		Text: strings.Join(parts, "\n\n"), InputType: "comment", InputActorName: actorName, Payload: payload,
	})
	if err != nil {
		return c, message{}, err
	}
	messageMeta := object{"clientId": in.Message.ID, "agentId": c.agent}
	if effort := text(metadata["effort"]); effort != "" {
		messageMeta["effort"] = effort
	}
	if queued {
		if rid != runID {
			return c, message{}, conflict("The agent is no longer working on this conversation.")
		}
		rows, err := tx.QueryContext(ctx, `SELECT "id","payload" FROM "ag_run_inputs" WHERE "run_id"=? AND "handled_at" IS NULL AND "delivered_at" IS NULL ORDER BY "created_at" DESC,"id" DESC`, rid)
		if err != nil {
			return c, message{}, err
		}
		var inputID string
		for rows.Next() {
			var key string
			var payload sql.NullString
			if err := rows.Scan(&key, &payload); err != nil {
				rows.Close()
				return c, message{}, err
			}
			if jsonObject(payload)["messageId"] == mid {
				inputID = key
				break
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return c, message{}, err
		}
		if inputID == "" {
			return c, message{}, conflict("The message was not accepted by this run.")
		}
		messageMeta["queued"], messageMeta["inputId"], messageMeta["revision"] = true, inputID, c.lastSeq+1
	}
	seq, err := appendMessage(ctx, s.h.DB, tx, c, "user", mid, messageContent("user", messageText, in.Message.Parts), messageMeta, files, in.Context, rid)
	if err != nil {
		return c, message{}, err
	}
	c.lastSeq = seq
	if _, err := tx.ExecContext(ctx, `UPDATE "ag_conversations" SET "archived_at"=NULL,"read"=TRUE,"seen_seq"=?,"needs_you"=NULL,"needs_you_seq"=NULL,"needs_you_text"=NULL,"noticed_seq"=NULL WHERE "id"=?`, seq, c.id); err != nil {
		return c, message{}, err
	}
	m, err := findMessage(ctx, tx, c.id, mid)
	return c, m, err
}
func (s *service) followRunner(ctx context.Context, c conversation, runID string, t *turn) {
	defer s.finishTurn(c.id, t)
	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()
	timeout := time.NewTimer(10 * time.Minute)
	defer timeout.Stop()
	cursor := 0
	fileCursor := c.lastSeq
	mid := "runner:" + runID
	knownTools := map[string]bool{}
	defer t.output.finish(t)
	terminalSeen := false
	for {
		if err := SyncRun(ctx, s.h, runID); err != nil {
			if ctx.Err() == nil {
				t.emit(object{"type": "error", "errorText": "The runner response could not be read."})
			}
			return
		}
		rows, err := s.h.DB.QueryContext(ctx, `SELECT "seq","type","content","tool","input","output","meta" FROM "ag_run_events" WHERE "run_id"=? AND "seq">? ORDER BY "seq"`+pageLimit(s.h.DB, "200"), runID, cursor)
		if err != nil {
			return
		}
		count := 0
		for rows.Next() {
			var seq int
			var kind string
			var content, tool, input, output, metadata sql.NullString
			if err := rows.Scan(&seq, &kind, &content, &tool, &input, &output, &metadata); err != nil {
				rows.Close()
				return
			}
			cursor = seq
			count++
			meta := jsonObject(metadata)
			if output, ok := agentprotocol.ParseOutput(kind, meta["output"]); ok && output.Phase == "end" {
				output.Content = content.String
				t.output.snapshot(t, output)
				continue
			}
			if (kind == "text" || kind == "thinking") && content.String != "" {
				typ := "text"
				if kind == "thinking" {
					typ = "reasoning"
				}
				part := mid + ":" + strconv.Itoa(seq)
				t.emit(object{"type": typ + "-start", "id": part})
				t.emit(object{"type": typ + "-delta", "id": part, "delta": content.String})
				t.emit(object{"type": typ + "-end", "id": part})
			}
			toolID := text(meta["toolUseId"])
			if kind == "toolUse" && toolID != "" && tool.String != "" {
				knownTools[toolID] = true
				t.emit(object{"type": "tool-input-available", "toolCallId": toolID, "toolName": tool.String, "input": jsonObject(input), "dynamic": true})
			}
			if kind == "toolResult" && knownTools[toolID] {
				t.emit(object{"type": "tool-output-available", "toolCallId": toolID, "output": output.String})
			}
			if kind == "status" && content.String == "plan" {
				if plan := runnerPlan(meta["plan"]); len(plan) > 0 {
					t.emit(object{"type": "data-plan", "id": "plan:" + runID, "data": object{"entries": plan}})
				}
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return
		}
		if count == 200 {
			continue
		}
		attachments, err := s.h.DB.QueryContext(ctx, `SELECT "seq","attachments" FROM "ag_conversation_messages" WHERE "conversation_id"=? AND "run_id"=? AND "role"='assistant' AND "seq">? AND "attachments" IS NOT NULL ORDER BY "seq"`, c.id, runID, fileCursor)
		if err != nil {
			return
		}
		for attachments.Next() {
			var saved string
			if err := attachments.Scan(&fileCursor, &saved); err != nil {
				attachments.Close()
				return
			}
			var files []object
			if json.Unmarshal([]byte(saved), &files) != nil {
				continue
			}
			for _, file := range files {
				if attachmentID.MatchString(text(file["id"])) {
					view := s.attachmentView(file)
					t.emit(object{"type": "file", "url": view["contentUrl"], "mediaType": view["mimeType"]})
				}
			}
		}
		err = attachments.Err()
		attachments.Close()
		if err != nil {
			return
		}
		var status string
		var attempt int
		if err := s.h.DB.QueryRowContext(ctx, `SELECT "status","attempt" FROM "ag_runs" WHERE "id"=?`, runID).Scan(&status, &attempt); err != nil {
			return
		}
		t.output.mu.Lock()
		t.output.advance(t, attempt)
		t.output.mu.Unlock()
		if status == "completed" || status == "failed" || status == "cancelled" {
			if !terminalSeen {
				terminalSeen = true
				continue
			}
			t.output.finish(t)
			if status == "failed" {
				t.emit(object{"type": "error", "errorText": "The agent stopped before answering."})
			}
			t.emit(object{"type": "data-turn", "id": "turn:" + runID, "data": object{"outcome": status}})
			t.emit(object{"type": "finish"})
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-timeout.C:
			return
		case <-ticker.C:
		}
	}
}
func (s *service) stop(w http.ResponseWriter, r *http.Request, a actor) error {
	ctx := r.Context()
	id := queryID(r)
	c, err := owned(ctx, s.h.DB, id, a.id)
	if err != nil {
		return err
	}
	if t := s.current(id); t != nil {
		t.cancel()
	}
	if c.mode == "runner" {
		rid, _, _, err := openRun(ctx, s.h.DB, id)
		if err != nil {
			return err
		}
		if rid != "" {
			if _, err := transact(ctx, s.h.DB, func(tx *sql.Tx) (object, error) { return runs.CancelTx(ctx, tx, rid, a.id) }); err != nil {
				return err
			}
		}
	} else if err := s.stopNative(ctx, c); err != nil {
		return err
	}
	s.changed(ctx, a.id, id, nil)
	return s.get(w, r, a)
}
func (s *service) validateRunner(ctx context.Context, c conversation, in sendInput, a actor) (object, error) {
	agentID := c.agent
	if in.Agent != "" {
		agentID = in.Agent
	}
	agent, err := s.checkedAgent(ctx, a, agentID)
	if err != nil {
		return nil, err
	}
	if agent == nil {
		return nil, invalid("Select a Runner agent.")
	}
	if in.Runner != "" || !c.runner.Valid || agentID != c.agent {
		options, err := s.runnerChoices(ctx, c, agent)
		if err != nil {
			return nil, err
		}
		if len(options) == 0 {
			return nil, conflict("This agent has no available execution environment.")
		}
		found := in.Runner == ""
		for _, v := range options {
			if v["id"] == in.Runner {
				found = true
				break
			}
		}
		if !found {
			return nil, invalid("Select an eligible Runner.")
		}
	}
	return agent, nil
}
