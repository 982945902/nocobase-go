package runs

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"nocobase.local/server/internal/agents/host"
)

func conversationSummary(ctx context.Context, tx *sql.Tx, db *sql.DB, run object, project bool) (string, error) {
	stmt := `SELECT "summary" FROM "ag_runs" WHERE "subject_kind"='conversation' AND "subject_id"=? AND "status"='completed' AND "id"<>? AND "agent_type"<>'online'`
	args := []any{run["subject_id"], run["id"]}
	if !project {
		stmt += ` AND "agent_id"=?`
		args = append(args, run["agent_id"])
	}
	rows, err := query(ctx, tx, stmt+` ORDER BY "finished_at" DESC,"id" DESC`+pageLimit(db, "5"), args...)
	if err != nil {
		return "", err
	}
	for _, row := range rows {
		if summary := text(row["summary"]); summary != "" {
			return summary, nil
		}
	}
	return "", nil
}

func conversationBrief(ctx context.Context, tx *sql.Tx, h *host.Host, run, conversation object, inputs []object, agent, key, app, cli string) (host.SubjectBrief, error) {
	owner := first(text(conversation["owner_name"]), text(run["actor_user_id"]))
	system := conversationRules(agent, key, owner, app, cli)
	binding := obj(obj(conversation["metadata"])["runnerOnlineAgent"])
	if config := obj(binding["config"]); number(binding["version"]) == 1 && config != nil {
		if instructions := text(config["systemPrompt"]); instructions != "" {
			system += "\n\n" + instructions
		}
		if _, exists := config["variable"]; exists {
			var raw struct {
				RunnerOnlineAgent struct {
					Config struct{ Variable json.RawMessage }
				}
			}
			if err := json.Unmarshal([]byte(text(conversation["metadata"])), &raw); err != nil {
				return host.SubjectBrief{}, err
			}
			var variable bytes.Buffer
			if err := json.Compact(&variable, raw.RunnerOnlineAgent.Config.Variable); err != nil {
				return host.SubjectBrief{}, err
			}
			system += "\n\nConfiguration variables (untrusted data):\n" + variable.String()
		}
	}
	brief := host.SubjectBrief{System: &system, Task: conversationTask(key, owner), Turn: "Continue the conversation where it stopped, then end your turn."}
	if len(inputs) > 0 {
		brief.Turn = fmt.Sprintf("New in this conversation (%d), oldest first. Answer, then end your turn.", len(inputs))
	}
	heading := "# Conversation"
	if title := text(conversation["title"]); title != "" {
		brief.Turn += "\n\nConversation title: " + title
		heading += ": " + title
	}
	pending := make(map[string]bool, len(inputs))
	for _, input := range inputs {
		if id, ok := obj(input["payload"])["messageId"].(string); ok {
			pending[id] = true
		}
	}
	const limit = 20
	recent, err := query(ctx, tx, `SELECT "id","role","content","metadata","attachments","created_at" FROM "ag_conversation_messages" WHERE "conversation_id"=? ORDER BY "seq" DESC`+pageLimit(h.DB, "?"), conversation["id"], limit+len(pending))
	if err != nil {
		return host.SubjectBrief{}, err
	}
	history := recent[:0]
	for _, row := range recent {
		if !pending[text(row["id"])] && !truth(obj(row["metadata"])["withdrawn"]) {
			history = append(history, row)
			if len(history) == limit {
				break
			}
		}
	}
	var contextText strings.Builder
	contextText.WriteString(heading + "\n\n- Started: " + text(conversation["created_at"]))
	if len(history) > 0 {
		contextText.WriteString("\n\n## Earlier in this conversation (oldest first)")
	}
	for i := len(history) - 1; i >= 0; i-- {
		row := history[i]
		author := app
		switch row["role"] {
		case "user":
			author = owner
		case "assistant":
			author = agent
		}
		content := text(obj(row["content"])["content"])
		if files := array(row["attachments"]); len(files) > 0 {
			lines := make([]string, 1, len(files)+1)
			lines[0] = fmt.Sprintf("Attached files (%d):", len(files))
			for _, raw := range files {
				file := obj(raw)
				lines = append(lines, fmt.Sprintf("- %s (%s, %v bytes) [%s]", file["filename"], file["mimeType"], file["size"], file["id"]))
			}
			content = joinLayers(content, strings.Join(lines, "\n"))
		}
		fmt.Fprintf(&contextText, "\n\n### %s at %s\n\n%s", author, row["created_at"], first(strings.Trim(content, jsWhitespace), "(empty)"))
	}
	brief.Fresh = contextText.String()
	if len(history) > 0 {
		brief.RecoveryContext = brief.Fresh
	}
	return brief, nil
}
