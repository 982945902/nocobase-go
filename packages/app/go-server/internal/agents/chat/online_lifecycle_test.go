package chat

import (
	"database/sql"
	"net/http"
	"strings"
	"testing"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/database"
)

func TestOnlineStartupRecoversPersistedEffects(t *testing.T) {
	ctx := t.Context()
	db := chatDatabase(t)
	at := database.UTCDateTime("2025-01-01T00:00:00.000Z")
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"interrupted", "expired"} {
		call := object{"executionId": id, "messageId": id + "-response", "revision": 1, "state": "running", "effects": object{"tool1": "bash"}}
		if id == "expired" {
			call["state"], call["approvalExpiresAt"] = "waitingApproval", string(at)
			call["pending"] = object{"id": "pending1", "name": "custom", "arguments": "{\"private\":true}"}
		}
		metadata := object{"onlineAgent": object{"version": 1, "kind": "realtime", "config": object{}, "call": call}}
		exec(`INSERT INTO ag_conversations (id,user_id,mode,category,source,title_source,last_seq,last_message_at,created_at,updated_at,metadata) VALUES (?,?,?,?,?,?,?,?,?,?,?)`, id, "online-owner", "online", "chat", "panel", "auto", 0, at, at, at, encode(metadata))
		if id == "expired" {
			content := messageContent("assistant", "", []object{{"type": "dynamic-tool", "toolName": "custom", "toolCallId": "tool1", "state": "approval-requested", "approval": object{"id": "pending1"}}})
			exec(`INSERT INTO ag_conversation_messages (id,conversation_id,seq,role,content,search_text,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?)`, id+"-response", id, 1, "assistant", encode(content), "", at, at)
			exec(`UPDATE ag_conversations SET last_seq=1 WHERE id=?`, id)
		}
	}
	if err := Register(http.NewServeMux(), &host.Host{DB: db}); err != nil {
		t.Fatal(err)
	}
	for id, outcome := range map[string]string{"interrupted": "failed", "expired": "cancelled"} {
		c, err := findConversation(ctx, db, id)
		if err != nil {
			t.Fatal(err)
		}
		_, _, call := onlineMetadata(c)
		if call["state"] != "idle" || call["outcome"] != outcome || call["pending"] != nil {
			t.Fatalf("unexpected recovered execution %s: %v", id, call)
		}
		m, err := findMessage(ctx, db, id, id+"-response")
		if err != nil {
			t.Fatal(err)
		}
		marker := "Tool result unknown"
		if id == "expired" {
			marker = "Approval expired."
		}
		if !strings.Contains(m.content.String, marker) || strings.Contains(m.content.String, "private") {
			t.Fatalf("missing or unsafe recovered message: %s", m.content.String)
		}
	}
}

func TestOnlineLegacyApprovalKeepsPrivateInputOutOfViews(t *testing.T) {
	parts := []any{object{"type": "tool-review", "state": "approval-requested", "toolCallId": "tool-call", "input": object{"title": "public", "secret": "private"}, "approval": object{"id": "request"}}}
	original := object{"role": "assistant", "parts": parts, "metadata": object{"sourceUserMessageId": "input"}}
	stored := message{content: sql.NullString{String: encode(object{"original": original}), Valid: true}}
	s := service{options: Options{Tools: map[string]ChatTool{"review": {PublicInput: func(v object) (any, error) { return object{"title": v["title"]}, nil }}}}}
	got := encode(s.projectLegacyTools(parts))
	if !strings.Contains(got, "public") || strings.Contains(got, "private") {
		t.Fatalf("wrong tool projection: %s", got)
	}
	pending, input := legacyApproval(stored, "request", object{"review": "2"})
	if input != "input" || pending["version"] != "2" || !strings.Contains(text(pending["arguments"]), "private") {
		t.Fatalf("invalid recovered approval: %v, %s", pending, input)
	}
}
