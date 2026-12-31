package chat

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"time"

	"nocobase.local/server/internal/agents/models"
	"nocobase.local/server/internal/agents/online"
	"nocobase.local/server/internal/database"
)

const approvalLifetime = 24 * time.Hour

func approvalDeadline() string {
	return time.Now().UTC().Add(approvalLifetime).Format(time.RFC3339Nano)
}

func approvalExpired(c conversation, call object) bool {
	if call["state"] != "waitingApproval" {
		return false
	}
	if raw := text(call["approvalExpiresAt"]); raw != "" {
		deadline, err := time.Parse(time.RFC3339Nano, raw)
		return err != nil || !time.Now().Before(deadline)
	}
	// Conversations saved by earlier Go builds did not store an approval deadline.
	updated, err := time.Parse(time.RFC3339Nano, string(c.updatedAt))
	return err != nil || !time.Now().Before(updated.Add(approvalLifetime))
}

func (s *service) expireApproval(ctx context.Context, previous conversation) (bool, error) {
	_, _, before := onlineMetadata(previous)
	if !approvalExpired(previous, before) {
		return false, nil
	}
	var event object
	expired, err := transact(ctx, s.h.DB, func(tx *sql.Tx) (bool, error) {
		c, err := lockOwned(ctx, tx, previous.id, previous.owner)
		if err != nil {
			return false, err
		}
		meta, _, call := onlineMetadata(c)
		if call["executionId"] != before["executionId"] || call["messageId"] != before["messageId"] || !approvalExpired(c, call) {
			return false, nil
		}
		at := now()
		id := text(call["messageId"])
		message, err := findMessage(ctx, tx, c.id, id)
		if err != nil {
			return false, err
		}
		content := jsonObject(message.content)
		original := obj(content["original"])
		parts, _ := original["parts"].([]any)
		for _, raw := range parts {
			part := obj(raw)
			if part["state"] != "approval-requested" && part["state"] != "approval-responded" {
				continue
			}
			part["state"] = "output-denied"
			if approval := obj(part["approval"]); approval != nil {
				approval["approved"], approval["reason"] = false, "Approval expired."
			}
		}
		revision := nativeRevision(obj(original["metadata"])) + 1
		messageMeta := jsonObject(message.metadata)
		messageMeta["revision"], messageMeta["nativeOutcome"] = revision, "cancelled"
		if original != nil {
			original["metadata"] = messageMeta
			original["parts"] = withNativeNotice(parts, nativeNotice("cancelled", "Approval expired."))
		}
		if _, err := tx.ExecContext(ctx, `UPDATE "ag_conversation_messages" SET "metadata"=?,"content"=?,"updated_at"=? WHERE "id"=? AND "conversation_id"=?`, encode(messageMeta), encode(content), at, id, c.id); err != nil {
			return false, err
		}
		call["state"], call["outcome"], call["revision"] = "idle", "cancelled", revision
		delete(call, "pending")
		delete(call, "approvalHistory")
		delete(call, "approvalExpiresAt")
		if runID := text(call["runId"]); runID != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE "ag_runs" SET "status"='cancelled',"finished_at"=?,"updated_at"=? WHERE "id"=? AND "status"='running'`, at, at, runID); err != nil {
				return false, err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE "ag_conversations" SET "metadata"=?,"needs_you"=NULL,"needs_you_seq"=NULL,"needs_you_text"=NULL,"noticed_seq"=NULL,"updated_at"=? WHERE "id"=?`, encode(meta), at, c.id)
		event = object{"kind": "conversation.messageUpdated", "messageId": id, "revision": revision}
		return err == nil, err
	})
	if err == nil && expired {
		s.changed(ctx, previous.owner, previous.id, event)
	}
	return expired, err
}

func (s *service) callOnlineTool(ctx context.Context, c conversation, exec *online.Execution, tool boundTool, call models.ToolCall) (any, error) {
	_, _, expected := onlineMetadata(c)
	_, err := transact(ctx, s.h.DB, func(tx *sql.Tx) (bool, error) {
		current, err := lockOwned(ctx, tx, c.id, c.owner)
		if err != nil {
			return false, err
		}
		meta, _, state := onlineMetadata(current)
		if state["state"] != "running" || state["executionId"] != expected["executionId"] {
			return false, conflict("This execution no longer owns the conversation.")
		}
		effects := obj(state["effects"])
		if effects == nil {
			effects = object{}
			state["effects"] = effects
		}
		if _, exists := effects[call.ID]; exists {
			return false, conflict("This tool call was already admitted.")
		}
		// The journal keeps effect evidence without recording input or credentials.
		effects[call.ID] = tool.tool.Name
		_, err = tx.ExecContext(ctx, `UPDATE "ag_conversations" SET "metadata"=?,"updated_at"=? WHERE "id"=?`, encode(meta), now(), c.id)
		return err == nil, err
	})
	if err != nil {
		return nil, err
	}
	return exec.Call(ctx, tool.tool, call.Arguments)
}

func (s *service) recoverOnline(ctx context.Context) error {
	cutoff := now()
	metadata := `CAST("metadata" AS text)`
	cursorValue := `?`
	switch {
	case database.IsMySQL(s.h.DB):
		metadata = `CAST("metadata" AS CHAR)`
	case database.IsOracle(s.h.DB):
		metadata = `"metadata"`
		cursorValue = `COALESCE(?, CHR(0))`
	}
	query := `SELECT "id" FROM "ag_conversations" WHERE "mode"='online' AND "id">` + cursorValue + ` AND "updated_at"<? AND (` +
		metadata + " LIKE '%running%' OR " + metadata + " LIKE '%waitingApproval%' OR " +
		metadata + " LIKE '%requiresEffectReview%' OR " + metadata + ` LIKE '%closing%') ORDER BY "id"`+pageLimit(s.h.DB, "200")
	cursor := ""
	for {
		rows, err := s.h.DB.QueryContext(ctx, query, cursor, cutoff)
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
		for _, id := range ids {
			c, err := readConversation(s.h.DB.QueryRowContext(ctx, "SELECT "+conversationColumns+` FROM "ag_conversations" WHERE "id"=?`, id))
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return err
			}
			if c.updatedAt >= cutoff {
				continue
			}
			meta, _, call := onlineMetadata(c)
			if meta["runnerOnlineAgent"] != nil {
				continue
			}
			if call["state"] == "waitingApproval" {
				if _, err := s.expireApproval(ctx, c); err != nil {
					return err
				}
				continue
			}
			if text(call["messageId"]) == "" || call["state"] != "running" && call["closing"] != true && call["requiresEffectReview"] != true {
				continue
			}
			result := nativeResult{status: text(call["outcome"]), recovery: true}
			effects := obj(call["effects"])
			for _, id := range slices.Sorted(maps.Keys(effects)) {
				name := text(effects[id])
				if online.ValidToolIdentity(name, id) {
					result.parts = append(result.parts, object{"type": "dynamic-tool", "toolName": name, "toolCallId": id, "state": "output-error", "errorText": "Tool result unknown. The action may have completed. Check its result before repeating it."})
				}
			}
			if result.status == "" {
				result.status = "failed"
				result.parts = append(result.parts, object{"type": "data-notice", "id": "execution-status", "data": object{"type": "failed", "title": "Interrupted"}})
			}
			if err := s.persistNative(ctx, c, result); err != nil {
				return err
			}
		}
		if len(ids) < 200 {
			return nil
		}
		cursor = ids[len(ids)-1]
	}
}
