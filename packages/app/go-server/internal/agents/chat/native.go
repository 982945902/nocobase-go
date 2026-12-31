package chat

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"nocobase.local/server/internal/agents/models"
	"nocobase.local/server/internal/agents/runs"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/drive"
)

func nativeRevision(metadata object) int {
	switch revision := metadata["revision"].(type) {
	case int:
		return revision
	case float64:
		return int(revision)
	}
	return 0
}

func nativeNotice(kind, title string) object {
	return object{"type": "data-notice", "id": "execution-status", "data": object{"type": kind, "title": title}}
}

func isNativeNotice(part object) bool {
	return part["type"] == "data-notice" && part["id"] == "execution-status"
}

func withNativeNotice(parts []any, notice object) []any {
	return append(slices.DeleteFunc(parts, func(part any) bool { return isNativeNotice(obj(part)) }), notice)
}

func (s *service) persistNative(ctx context.Context, original conversation, result nativeResult) error {
	_, _, expected := onlineMetadata(original)
	var fields object
	c, err := transact(ctx, s.h.DB, func(tx *sql.Tx) (conversation, error) {
		c, err := lockOwned(ctx, tx, original.id, original.owner)
		if err != nil {
			return c, err
		}
		meta, _, call := onlineMetadata(c)
		if call["executionId"] != expected["executionId"] || call["state"] != expected["state"] || nativeRevision(call) != nativeRevision(expected) || !result.recovery && call["state"] != "running" {
			return c, conflict("This execution no longer owns the conversation.")
		}
		mid, runID := text(call["messageId"]), text(call["runId"])
		revision := nativeRevision(call) + 1
		call["revision"] = revision
		messageMeta := object{"executionId": call["executionId"], "turnId": call["executionId"], "sourceUserMessageId": call["inputMessageId"], "revision": revision, "nativeOutcome": result.status, "toolProjection": "public"}
		if result.failure != nil {
			messageMeta["modelFailureDetails"] = result.failure
		}
		var existing bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM "ag_conversation_messages" WHERE "conversation_id"=? AND "id"=?)`, c.id, mid).Scan(&existing); err != nil {
			return c, err
		}
		var seq int
		if existing {
			row, err := findMessage(ctx, tx, c.id, mid)
			if err != nil {
				return c, err
			}
			seq = row.seq
			saved := jsonObject(row.content)
			parts, _ := obj(saved["original"])["parts"].([]any)
			if jsonObject(row.metadata)["toolProjection"] != "public" {
				parts = s.projectLegacyTools(parts)
			}
			updated := make(map[string]object)
			for _, part := range result.parts {
				if isNativeNotice(part) {
					parts = slices.DeleteFunc(parts, func(part any) bool { return isNativeNotice(obj(part)) })
				}
				if tool := text(part["toolCallId"]); tool != "" {
					updated[tool] = part
				}
			}
			for i, part := range parts {
				if replace := updated[text(obj(part)["toolCallId"])]; replace != nil {
					parts[i] = replace
					delete(updated, text(replace["toolCallId"]))
				}
			}
			for _, part := range result.parts {
				if tool := text(part["toolCallId"]); tool == "" || updated[tool] != nil {
					parts = append(parts, part)
				}
			}
			value := row.search + result.text
			content := messageContent("assistant", value, parts)
			public := obj(content["original"])
			public["id"], public["metadata"] = mid, messageMeta
			if _, err := tx.ExecContext(ctx, `UPDATE "ag_conversation_messages" SET "content"=?,"search_text"=`+textCLOB(s.h.DB)+`,"metadata"=?,"updated_at"=? WHERE "id"=? AND "conversation_id"=?`, encode(content), value, encode(messageMeta), now(), mid, c.id); err != nil {
				return c, err
			}
			fields = object{"kind": "conversation.messageUpdated", "messageId": mid, "revision": revision}
		} else {
			seq, err = appendMessage(ctx, s.h.DB, tx, c, "assistant", mid, messageContent("assistant", result.text, result.parts), messageMeta, nil, nil, runID)
			if err != nil {
				return c, err
			}
			c.lastSeq = seq
			fields = object{"lastSeq": seq}
		}
		notice := any(nil)
		noticeText := any(nil)
		noticeSeq := any(nil)
		delete(call, "pending")
		delete(call, "approvalHistory")
		delete(call, "outcome")
		delete(call, "approvalExpiresAt")
		delete(call, "effects")
		delete(call, "closing")
		delete(call, "requiresEffectReview")
		if len(result.pending) > 0 {
			call["state"], call["pending"], call["approvalHistory"] = "waitingApproval", result.pending, result.history
			call["approvalExpiresAt"] = approvalDeadline()
			notice, noticeText, noticeSeq = "confirm", "Waiting for approval", seq
		} else {
			call["state"], call["outcome"] = "idle", result.status
			if result.status == "failed" {
				notice, noticeText, noticeSeq = "failed", "The model could not complete the response.", seq
			}
			if runID != "" {
				_, err = tx.ExecContext(ctx, `UPDATE "ag_runs" SET "status"=?,"finished_at"=?,"updated_at"=?,"summary"=?,"failure_reason"=? WHERE "id"=?`, result.status, now(), now(), null(result.text), null(map[string]string{"failed": "modelFailed"}[result.status]), runID)
				if err != nil {
					return c, err
				}
			}
		}
		at := now()
		seqType := "integer"
		if database.IsMySQL(s.h.DB) {
			seqType = "SIGNED"
		}
		query := `UPDATE "ag_conversations" SET "metadata"=?,"updated_at"=?,"needs_you"=CASE WHEN "archived_at" IS NULL THEN ? ELSE NULL END,"needs_you_text"=CASE WHEN "archived_at" IS NULL THEN ? ELSE NULL END,"needs_you_seq"=CASE WHEN "archived_at" IS NULL THEN CAST(? AS ` + seqType + `) ELSE NULL END,"noticed_seq"=NULL WHERE "id"=?`
		_, err = tx.ExecContext(ctx, query, encode(meta), at, notice, noticeText, noticeSeq, c.id)
		if err != nil {
			return c, err
		}
		u := result.usage
		if runID != "" && (u.InputTokens > 0 || u.OutputTokens > 0 || u.CacheReadTokens > 0 || u.CacheWriteTokens > 0 || u.ReasoningTokens > 0) {
			usageID, err := nextID(s.h)
			if err != nil {
				return c, err
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO "ag_run_usage" ("id","run_id","tool","model_service","model","input_tokens","output_tokens","cache_read_tokens","cache_write_tokens","reasoning_tokens","created_at","day") VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`, usageID, runID, "online", c.provider.String, c.model.String, u.InputTokens, u.OutputTokens, u.CacheReadTokens, u.CacheWriteTokens, u.ReasoningTokens, at, string(at[:10]))
			if err != nil {
				return c, err
			}
		}
		return c, nil
	})
	if err == nil {
		s.changed(ctx, c.owner, c.id, fields)
	}
	return err
}
func approvalConflict(message string) error {
	return failure(apierror.Aborted, "CONVERSATION_CONFLICT", message)
}

func (s *service) approve(w http.ResponseWriter, r *http.Request, a actor) error {
	var in struct {
		Message   string `json:"messageId"`
		Execution string `json:"executionId"`
		Revision  *int   `json:"revision"`
		Approval  struct {
			ID       string `json:"id"`
			Approved *bool  `json:"approved"`
			Reason   string `json:"reason"`
		} `json:"approval"`
	}
	if err := body(w, r, &in); err != nil {
		return err
	}
	if in.Message == "" || !length(in.Message, 64) || in.Execution == "" || !length(in.Execution, 64) || in.Approval.ID == "" || !length(in.Approval.ID, 200) || in.Approval.Approved == nil || !length(in.Approval.Reason, 1000) {
		return invalid("Invalid approval response.")
	}
	ctx := r.Context()
	id := queryID(r)
	c, err := owned(ctx, s.h.DB, id, a.id)
	if err != nil {
		return err
	}
	if c.mode != "online" {
		return invalid("Only Chat Agents support tool approval.")
	}
	_, _, prior := onlineMetadata(c)
	if author := text(prior["actorId"]); author != "" && author != a.id {
		return approvalConflict("The requested tool approval is not pending.")
	}
	if _, err := s.nativeSelection(ctx, c, a, nil); err != nil {
		return err
	}
	if expired, err := s.expireApproval(ctx, c); err != nil {
		return err
	} else if expired {
		return approvalConflict("The requested tool approval has expired.")
	}
	execution, t := s.beginTurn(ctx, id)
	if t == nil {
		return approvalConflict("This conversation is busy.")
	}
	var input message
	var continuation approvalContinuation
	var waiting bool
	c, err = transact(ctx, s.h.DB, func(tx *sql.Tx) (conversation, error) {
		c, err := lockOwned(ctx, tx, id, a.id)
		if err != nil {
			return c, err
		}
		meta, binding, call := onlineMetadata(c)
		author := text(call["actorId"])
		if c.archived != "" || c.locked != "" || call["state"] != "waitingApproval" || call["closing"] == true || author != "" && author != a.id || call["executionId"] != in.Execution || call["messageId"] != in.Message {
			return c, approvalConflict("The requested tool approval is not pending.")
		}
		if approvalExpired(c, call) {
			return c, approvalConflict("The requested tool approval has expired.")
		}
		previous, err := findMessage(ctx, tx, id, in.Message)
		if isMissing(err) {
			return c, approvalConflict("The approval message is unavailable.")
		}
		if err != nil {
			return c, err
		}
		content := jsonObject(previous.content)
		original := obj(content["original"])
		messageMeta := jsonObject(previous.metadata)
		publicMeta := obj(original["metadata"])
		revision := nativeRevision(publicMeta)
		if publicMeta["executionId"] != in.Execution || previous.role != "assistant" || call["revision"] != nil && revision != nativeRevision(call) || in.Revision != nil && revision != *in.Revision {
			return c, approvalConflict("The approval message has changed.")
		}
		parts, _ := original["parts"].([]any)
		var requested object
		for _, raw := range parts {
			part := obj(raw)
			if legacyToolName(part) == "" || part["state"] != "approval-requested" || obj(part["approval"])["id"] != in.Approval.ID {
				continue
			}
			if requested != nil {
				return c, approvalConflict("The requested tool approval is not pending.")
			}
			requested = part
		}
		if requested == nil {
			return c, approvalConflict("The requested tool approval is not pending.")
		}
		decision := obj(requested["approval"])
		decision["approved"], decision["reason"], requested["state"] = *in.Approval.Approved, in.Approval.Reason, "approval-responded"
		for _, raw := range parts {
			part := obj(raw)
			if legacyToolName(part) != "" && part["state"] == "approval-requested" {
				waiting = true
				break
			}
		}
		continuation.notice = nativeNotice("approval", "Waiting for approval")
		if !waiting {
			inputID := text(call["inputMessageId"])
			if inputID == "" {
				inputID = text(publicMeta["sourceUserMessageId"])
			}
			if inputID == "" {
				inputID = text(messageMeta["sourceUserMessageId"])
			}
			input, err = findMessage(ctx, tx, id, inputID)
			if err != nil || input.role != "user" {
				if err != nil && !isMissing(err) {
					return c, err
				}
				return c, approvalConflict("The requested tool approval has no user message.")
			}
			continuation.answers, continuation.history, err = approvalBatch(call, binding, previous, parts)
			if err != nil {
				return c, err
			}
			call["state"], call["inputMessageId"] = "running", inputID
			delete(call, "approvalExpiresAt")
			continuation.notice = nativeNotice("running", "Continuing")
		}
		revision++
		call["revision"], publicMeta["revision"], messageMeta["revision"] = revision, revision, revision
		original["parts"] = withNativeNotice(parts, continuation.notice)
		continuation.metadata = object{"conversationId": id, "createdAt": previous.created, "seq": previous.seq, "executionId": in.Execution, "turnId": publicMeta["turnId"], "revision": revision, "sourceUserMessageId": publicMeta["sourceUserMessageId"]}
		continuation.response = object{"type": "tool-approval-response", "approvalId": in.Approval.ID, "approved": *in.Approval.Approved}
		if in.Approval.Reason != "" {
			continuation.response["reason"] = in.Approval.Reason
		}
		at := now()
		if _, err := tx.ExecContext(ctx, `UPDATE "ag_conversation_messages" SET "content"=?,"metadata"=?,"updated_at"=? WHERE "conversation_id"=? AND "id"=?`, encode(content), encode(messageMeta), at, id, in.Message); err != nil {
			return c, err
		}
		serialized := encode(meta)
		query := `UPDATE "ag_conversations" SET "metadata"=?,"updated_at"=?`
		if !waiting {
			query += `,"needs_you"=NULL,"needs_you_seq"=NULL,"needs_you_text"=NULL,"noticed_seq"=NULL`
		}
		_, err = tx.ExecContext(ctx, query+` WHERE "id"=?`, serialized, at, id)
		c.metadata = sql.NullString{String: serialized, Valid: true}
		return c, err
	})
	if err != nil {
		s.finishTurn(id, t)
		return err
	}
	s.changed(ctx, a.id, id, object{"kind": "conversation.messageUpdated", "messageId": in.Message, "revision": continuation.metadata["revision"]})
	if waiting {
		t.emit(object{"type": "start", "messageId": in.Message, "messageMetadata": continuation.metadata})
		t.emit(continuation.response)
		t.emit(continuation.notice)
		t.emit(object{"type": "finish", "messageMetadata": continuation.metadata})
		s.finishTurn(id, t)
	} else {
		go s.runNative(execution, c, input, t, &continuation)
	}
	return t.stream(w, r)
}

func approvalBatch(call, binding object, previous message, parts []any) ([]approvalResult, []models.Message, error) {
	var pending []any
	switch saved := call["pending"].(type) {
	case []any:
		pending = saved
	case object:
		pending = []any{saved}
	}
	requests := make(map[string]object, len(pending))
	for _, raw := range pending {
		item := obj(raw)
		requests[text(item["id"])] = item
	}
	var answers []approvalResult
	for _, raw := range parts {
		part := obj(raw)
		if legacyToolName(part) == "" || part["state"] != "approval-responded" {
			continue
		}
		decision := obj(part["approval"])
		approvalID := text(decision["id"])
		request := requests[approvalID]
		if len(pending) == 0 {
			request, _ = legacyApproval(previous, approvalID, obj(obj(binding["config"])["toolVersions"]))
		}
		_, answered := decision["approved"].(bool)
		if request == nil || !answered || request["toolCallId"] != part["toolCallId"] || request["name"] != legacyToolName(part) {
			return nil, nil, approvalConflict("The requested tool approval is no longer available.")
		}
		answers = append(answers, approvalResult{call: models.ToolCall{ID: text(request["toolCallId"]), Name: text(request["name"]), Arguments: text(request["arguments"])}, decision: decision, version: text(request["version"])})
		delete(requests, approvalID)
	}
	if len(answers) == 0 || len(requests) != 0 {
		return nil, nil, approvalConflict("The requested tool approval is no longer available.")
	}
	var history []models.Message
	if saved := call["approvalHistory"]; saved != nil {
		if err := json.Unmarshal([]byte(encode(saved)), &history); err != nil {
			return nil, nil, approvalConflict("The approved tool history is unavailable.")
		}
	} else {
		calls := make([]models.ToolCall, 0, len(answers))
		history = append(history, models.Message{Role: "assistant", Content: previous.search})
		for _, answer := range answers {
			calls = append(calls, answer.call)
			history = append(history, models.Message{Role: "tool", ToolCallID: answer.call.ID})
		}
		history[0].ToolCalls = calls
	}
	return answers, history, nil
}
func (s *service) resend(w http.ResponseWriter, r *http.Request, a actor) error {
	var in struct {
		Message string `json:"messageId"`
		Input   *struct {
			Text string `json:"text"`
		} `json:"input"`
	}
	if err := body(w, r, &in); err != nil {
		return err
	}
	if !length(in.Message, 64) {
		return invalid("Invalid messageId.")
	}
	if in.Input != nil && !length(in.Input.Text, 50000) {
		return invalid("The message is too long.")
	}
	ctx := r.Context()
	id := queryID(r)
	c, err := owned(ctx, s.h.DB, id, a.id)
	if err != nil {
		return err
	}
	if c.mode != "online" {
		return invalid("Only Chat Agents can resend history.")
	}
	selected, err := s.nativeSelection(ctx, c, a, nil)
	if err != nil {
		return err
	}
	execution, t := s.beginTurn(ctx, id)
	if t == nil {
		return conflict("This conversation is busy.")
	}
	var input message
	var files []drive.FileRecord
	c, err = transact(ctx, s.h.DB, func(tx *sql.Tx) (conversation, error) {
		c, err := lockOwned(ctx, tx, id, a.id)
		if err != nil {
			return c, err
		}
		meta, binding, call := onlineMetadata(c)
		if c.archived != "" || c.locked != "" || call["state"] == "running" || call["state"] == "waitingApproval" {
			return c, conflict("This conversation is busy or closed.")
		}
		var shared bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM "ag_conversation_shares" WHERE "conversation_id"=?)`, id).Scan(&shared); err != nil {
			return c, err
		}
		if shared {
			return c, conflict("Revoke conversation snapshots before editing saved history.")
		}
		if in.Message == "" {
			input, err = readMessage(tx.QueryRowContext(ctx, "SELECT "+messageColumns+` FROM "ag_conversation_messages" WHERE "conversation_id"=? AND "role"='user' ORDER BY "seq" DESC`, id))
		} else {
			input, err = findMessage(ctx, tx, id, in.Message)
		}
		if err != nil || input.role != "user" {
			return c, invalid("An existing user message in this conversation is required.")
		}
		value := input.search
		if in.Input != nil {
			value = strings.TrimSpace(in.Input.Text)
		}
		if value == "" && (!input.files.Valid || input.files.String == "[]") {
			return c, invalid("The message is empty.")
		}
		call, err = s.newCall(input.id, c.owner)
		if err != nil {
			return c, err
		}
		binding["call"] = call
		if err := insertNativeRun(ctx, tx, c, selected, call); err != nil {
			return c, err
		}
		stored := messageContent("user", value, nil)
		messageMeta := jsonObject(input.metadata)
		revision, _ := messageMeta["revision"].(float64)
		messageMeta = object{"executionId": call["executionId"], "revision": int(revision) + 1}
		original := obj(stored["original"])
		original["id"], original["metadata"] = input.id, messageMeta
		at := now()
		_, err = tx.ExecContext(ctx, `UPDATE "ag_conversation_messages" SET "content"=?,"search_text"=`+textCLOB(s.h.DB)+`,"metadata"=?,"run_id"=?,"updated_at"=? WHERE "id"=?`, encode(stored), value, encode(messageMeta), call["runId"], at, input.id)
		if err != nil {
			return c, err
		}
		files, err = s.deleteFiles(ctx, tx, `"conversation_id"=? AND "message_id" IN (SELECT "id" FROM "ag_conversation_messages" WHERE "conversation_id"=? AND "seq">?)`, "", id, id, input.seq)
		if err != nil {
			return c, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM "ag_conversation_messages" WHERE "conversation_id"=? AND "seq">?`, id, input.seq); err != nil {
			return c, err
		}
		_, err = tx.ExecContext(ctx, `UPDATE "ag_conversations" SET "metadata"=?,"last_seq"=?,"last_message_at"=?,"updated_at"=?,"seen_seq"=CASE WHEN "seen_seq">? THEN ? ELSE "seen_seq" END,"needs_you"=NULL,"needs_you_seq"=NULL,"needs_you_text"=NULL,"noticed_seq"=NULL WHERE "id"=?`, encode(meta), input.seq, input.created, at, input.seq, input.seq, id)
		c.lastSeq, c.metadata = input.seq, sql.NullString{String: encode(meta), Valid: true}
		return c, err
	})
	if err != nil {
		s.finishTurn(id, t)
		return err
	}
	s.discard(files)
	_, _, call := onlineMetadata(c)
	s.changed(ctx, a.id, id, object{"kind": "conversation.historyReplaced", "messageId": input.id, "seq": input.seq, "lastSeq": input.seq, "executionId": call["executionId"]})
	go s.runNative(execution, c, input, t, nil)
	return t.stream(w, r)
}
func (s *service) withdraw(w http.ResponseWriter, r *http.Request, a actor) error {
	ctx := r.Context()
	id, mid := queryID(r), r.PathValue("messageId")
	var revision int
	_, err := transact(ctx, s.h.DB, func(tx *sql.Tx) (bool, error) {
		c, err := lockOwned(ctx, tx, id, a.id)
		if err != nil {
			return false, err
		}
		m, err := findMessage(ctx, tx, id, mid)
		if isMissing(err) && c.mode == "runner" {
			m, err = readMessage(tx.QueryRowContext(ctx, "SELECT "+messageColumns+` FROM "ag_conversation_messages" WHERE "conversation_id"=? AND "role"='user' AND `+runnerClientID(s.h.DB)+`=? ORDER BY "seq"`, id, mid))
			if errors.Is(err, sql.ErrNoRows) {
				err = missing("Message")
			}
		}
		if err != nil {
			return false, err
		}
		if m.role != "user" {
			return false, missing("Message")
		}
		meta := jsonObject(m.metadata)
		if meta["withdrawn"] == true {
			return false, nil
		}
		if meta["queued"] == true && meta["pickedUp"] != true {
			if c.mode == "runner" {
				res, err := tx.ExecContext(ctx, `UPDATE "ag_run_inputs" SET "handled_at"=? WHERE "id"=? AND "run_id"=? AND "delivered_at" IS NULL AND "handled_at" IS NULL`, now(), text(meta["inputId"]), m.run.String)
				if err != nil {
					return false, err
				}
				n, err := res.RowsAffected()
				if err != nil {
					return false, err
				}
				if n != 1 {
					return false, conflict("The agent already has this message.")
				}
			}
		} else if c.mode == "runner" && m.run.Valid && meta["queued"] != true {
			const pending = `"id"=? AND "status"='queued' AND "runner_id" IS NULL`
			if _, err := tx.ExecContext(ctx, `UPDATE "ag_runs" SET "updated_at"="updated_at" WHERE `+pending, m.run.String); err != nil {
				return false, err
			}
			var queued bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM "ag_runs" WHERE `+pending+")", m.run.String).Scan(&queued); err != nil {
				return false, err
			}
			if !queued {
				return false, conflict("The agent already has this message.")
			}
			if _, err := runs.CancelTx(ctx, tx, m.run.String, a.id); err != nil {
				return false, err
			}
		} else {
			return false, conflict("The agent already has this message.")
		}
		mid = m.id
		revision = m.seq + 2
		meta["queued"], meta["withdrawn"], meta["revision"] = true, true, revision
		_, err = tx.ExecContext(ctx, `UPDATE "ag_conversation_messages" SET "metadata"=?,"updated_at"=? WHERE "id"=? AND "conversation_id"=?`, encode(meta), now(), mid, id)
		return true, err
	})
	if err != nil {
		return err
	}
	if revision > 0 {
		s.changed(ctx, a.id, id, object{"kind": "conversation.messageUpdated", "messageId": mid, "revision": revision})
	}
	return noContent(w)
}
func (s *service) stopNative(ctx context.Context, original conversation) error {
	var event object
	_, err := transact(ctx, s.h.DB, func(tx *sql.Tx) (bool, error) {
		c, err := lockOwned(ctx, tx, original.id, original.owner)
		if err != nil {
			return false, err
		}
		meta, _, call := onlineMetadata(c)
		state := text(call["state"])
		if state != "waitingApproval" && !(state == "running" && s.current(c.id) == nil) {
			return false, nil
		}
		call["state"], call["outcome"] = "idle", "cancelled"
		delete(call, "pending")
		delete(call, "approvalHistory")
		delete(call, "approvalExpiresAt")
		at := now()
		if state == "waitingApproval" {
			mid := text(call["messageId"])
			m, err := findMessage(ctx, tx, c.id, mid)
			if err != nil {
				return false, err
			}
			content := jsonObject(m.content)
			messageMeta := jsonObject(m.metadata)
			original := obj(content["original"])
			parts, _ := original["parts"].([]any)
			for _, raw := range parts {
				part := obj(raw)
				if part["state"] != "approval-requested" && part["state"] != "approval-responded" {
					continue
				}
				part["state"] = "output-denied"
				if approval := obj(part["approval"]); approval != nil {
					approval["approved"], approval["reason"] = false, "Stopped by the conversation owner."
				}
			}
			revision := nativeRevision(obj(original["metadata"])) + 1
			messageMeta["revision"], messageMeta["nativeOutcome"], call["revision"] = revision, "cancelled", revision
			original["metadata"] = messageMeta
			original["parts"] = withNativeNotice(parts, nativeNotice("cancelled", "Stopped"))
			if _, err := tx.ExecContext(ctx, `UPDATE "ag_conversation_messages" SET "metadata"=?,"content"=?,"updated_at"=? WHERE "id"=? AND "conversation_id"=?`, encode(messageMeta), encode(content), at, mid, c.id); err != nil {
				return false, err
			}
			event = object{"kind": "conversation.messageUpdated", "messageId": mid, "revision": revision}
		}
		if rid := text(call["runId"]); rid != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE "ag_runs" SET "status"='cancelled',"finished_at"=?,"updated_at"=?,"cancelled_by_id"=? WHERE "id"=? AND "status"='running'`, at, at, c.owner, rid); err != nil {
				return false, err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE "ag_conversations" SET "metadata"=?,"needs_you"=NULL,"needs_you_seq"=NULL,"needs_you_text"=NULL,"noticed_seq"=NULL,"updated_at"=? WHERE "id"=?`, encode(meta), at, c.id)
		return err == nil, err
	})
	if err == nil && event != nil {
		s.changed(ctx, original.owner, original.id, event)
	}
	return err
}

func (s *service) finalize(w http.ResponseWriter, r *http.Request, a actor) error {
	var in struct{}
	if err := body(w, r, &in); err != nil {
		return err
	}
	ctx := r.Context()
	id := queryID(r)
	if _, err := owned(ctx, s.h.DB, id, a.id); err != nil {
		return err
	}
	if t := s.current(id); t != nil {
		t.mu.Lock()
		retry := t.finalize
		t.finalize = nil
		done := t.done
		t.mu.Unlock()
		if retry != nil {
			if err := retry(ctx); err != nil {
				t.mu.Lock()
				t.finalize = retry
				t.mu.Unlock()
				return err
			}
			if done {
				s.releaseTurn(id, t)
			}
		}
	}
	return s.get(w, r, a)
}
