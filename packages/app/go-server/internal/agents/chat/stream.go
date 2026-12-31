package chat

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/agents/models"
	"nocobase.local/server/internal/agents/online"
	"nocobase.local/server/internal/agents/roster"
	"nocobase.local/server/internal/apierror"
)

type textPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}
type sendInput struct {
	Message struct {
		ID    string     `json:"id"`
		Role  string     `json:"role"`
		Parts []textPart `json:"parts"`
	} `json:"message"`
	Attachments []string       `json:"attachmentIds"`
	Context     object         `json:"context"`
	Model       *selectedModel `json:"selectedModel"`
	Agent       string         `json:"agentId"`
	Runner      string         `json:"runnerId"`
	Effort      *string        `json:"effort"`
}
type turn struct {
	output        runnerOutput
	mu            sync.Mutex
	chunks        []string
	updated       chan struct{}
	done, claimed bool
	cancel        context.CancelFunc
	finalize      func(context.Context) error
}

func (s *service) current(id string) *turn { s.mu.Lock(); defer s.mu.Unlock(); return s.active[id] }
func (s *service) beginTurn(ctx context.Context, id string) (context.Context, *turn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active[id] != nil {
		return nil, nil
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	t := &turn{updated: make(chan struct{}), cancel: cancel}
	s.active[id] = t
	return ctx, t
}
func (s *service) finishTurn(id string, t *turn) {
	t.cancel()
	t.mu.Lock()
	t.done = true
	if t.finalize == nil {
		s.releaseTurn(id, t)
	}
	close(t.updated)
	t.mu.Unlock()
}
func (s *service) releaseTurn(id string, t *turn) {
	s.mu.Lock()
	if s.active[id] == t {
		delete(s.active, id)
	}
	s.mu.Unlock()
}
func (t *turn) emit(chunk object) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.chunks = append(t.chunks, "data: "+encode(chunk)+"\n\n")
	close(t.updated)
	t.updated = make(chan struct{})
}
func recoveryHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("x-online-agent-recovery", "live")
}
func (t *turn) stream(w http.ResponseWriter, r *http.Request) error {
	recoveryHeaders(w)
	t.mu.Lock()
	if t.claimed {
		t.mu.Unlock()
		return noContent(w)
	}
	t.claimed = true
	t.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("x-vercel-ai-ui-message-stream", "v1")
	w.WriteHeader(200)
	controller := http.NewResponseController(w)
	_ = controller.Flush()
	for offset := 0; ; {
		t.mu.Lock()
		chunks, done, updated := t.chunks[offset:], t.done, t.updated
		offset = len(t.chunks)
		t.mu.Unlock()
		for _, chunk := range chunks {
			if _, err := fmt.Fprint(w, chunk); err != nil {
				return nil
			}
		}
		if len(chunks) > 0 {
			if err := controller.Flush(); err != nil {
				return nil
			}
		}
		if done {
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			_ = controller.Flush()
			return nil
		}
		select {
		case <-r.Context().Done():
			return nil
		case <-updated:
		}
	}
}
func (s *service) events(w http.ResponseWriter, r *http.Request, a actor) error {
	c, err := owned(r.Context(), s.h.DB, queryID(r), a.id)
	if err != nil {
		return err
	}
	recoveryHeaders(w)
	if t := s.current(c.id); t != nil {
		return t.stream(w, r)
	}
	return noContent(w)
}
func validateSend(in sendInput, queued bool) (string, error) {
	if in.Message.ID == "" || !length(in.Message.ID, 64) || in.Message.Role != "user" || in.Message.Parts == nil || len(in.Message.Parts) > 20 || len(in.Attachments) > 10 {
		return "", invalid("Send a current user message with text parts and authorized attachments.")
	}
	if queued && (in.Runner != "" || in.Agent != "" || in.Effort != nil) {
		return "", invalid("Queued input cannot change the conversation configuration.")
	}
	if !length(in.Runner, 64) || (!length(in.Agent, 128)) {
		return "", invalid("Invalid runner or agent.")
	}
	texts := make([]string, 0, len(in.Message.Parts))
	for _, p := range in.Message.Parts {
		if p.Type != "text" || !length(p.Text, 100000) {
			return "", invalid("Only text parts are accepted.")
		}
		texts = append(texts, p.Text)
	}
	value := strings.TrimSpace(strings.Join(texts, "\n"))
	if !length(value, 50000) {
		return "", invalid("The message is too long.")
	}
	if value == "" && len(in.Attachments) == 0 {
		return "", invalid("The message is empty.")
	}
	if in.Model != nil && (in.Model.Provider == "" || in.Model.Model == "") {
		return "", invalid("Invalid selectedModel.")
	}
	return value, nil
}
func (s *service) send(w http.ResponseWriter, r *http.Request, a actor) error {
	return s.submit(w, r, a, false)
}
func (s *service) queue(w http.ResponseWriter, r *http.Request, a actor) error {
	return s.submit(w, r, a, true)
}
func (s *service) submit(w http.ResponseWriter, r *http.Request, a actor, queued bool) error {
	var in sendInput
	if err := body(w, r, &in); err != nil {
		return err
	}
	value, err := validateSend(in, queued)
	if err != nil {
		return err
	}
	ctx := r.Context()
	id := queryID(r)
	c, err := owned(ctx, s.h.DB, id, a.id)
	if err != nil {
		return err
	}
	if c.archived != "" && c.mode == "online" || c.locked != "" {
		return conflict("The conversation is closed.")
	}
	if s.options.Demo.Enabled() && (len(in.Attachments) != 0 || len(in.Context) != 0) {
		return apierror.New(apierror.Options{Status: apierror.FailedPrecondition, Domain: "demoMode", Reason: "DEMO_TOOL_UNAVAILABLE", Message: "Attachments and external context are unavailable in demo chat."})
	}
	in.Context, err = s.resolveContext(ctx, a, in.Context)
	if err != nil {
		return err
	}
	var agent object
	var selected models.Selection
	if c.mode == "runner" {
		agent, err = s.validateRunner(ctx, c, in, a)
	} else {
		if queued {
			return apierror.New(apierror.Options{Status: apierror.InvalidArgument, Reason: "INVALID_REQUEST", Domain: "agents", Message: "The native backend does not support queued messages.", Metadata: object{"reason": "UNSUPPORTED_CAPABILITY", "backend": "native", "capability": "queued messages"}})
		}
		if in.Runner != "" || in.Agent != "" || in.Effort != nil {
			return invalid("Only Runner conversations can select a runner, agent or effort.")
		}
		if expired, expireErr := s.expireApproval(ctx, c); expireErr != nil {
			return expireErr
		} else if expired {
			c, err = owned(ctx, s.h.DB, id, a.id)
			if err != nil {
				return err
			}
		}
		selected, err = s.nativeSelection(ctx, c, a, in.Model)
	}
	if err != nil {
		return err
	}
	var t *turn
	var execution context.Context
	if !queued {
		execution, t = s.beginTurn(ctx, id)
		if t == nil {
			return conflict("This conversation is busy.")
		}
	}
	var result message
	c, err = transact(ctx, s.h.DB, func(tx *sql.Tx) (conversation, error) {
		current, err := lockOwned(ctx, tx, id, a.id)
		if err != nil {
			return current, err
		}
		if current.mode != c.mode || current.archived != "" && current.mode == "online" || current.locked != "" {
			return current, conflict("The conversation changed before admission.")
		}
		if current.mode == "online" && (current.provider != c.provider || current.model != c.model || current.metadata != c.metadata) {
			return current, conflict("The conversation configuration changed. Refresh before sending.")
		}
		if current.mode == "runner" && current.agent != c.agent {
			return current, conflict("The conversation agent changed. Refresh before sending.")
		}
		var duplicate bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM "ag_conversation_messages" WHERE "id"=?)`, in.Message.ID).Scan(&duplicate); err != nil {
			return current, err
		}
		if !duplicate && current.mode == "runner" {
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM "ag_conversation_messages" WHERE "conversation_id"=? AND "role"='user' AND `+runnerClientID(s.h.DB)+"=?)", id, in.Message.ID).Scan(&duplicate); err != nil {
				return current, err
			}
		}
		if duplicate {
			return current, conflict("This message was already accepted.")
		}
		if current.mode == "runner" {
			current, result, err = s.admitRunner(ctx, tx, current, in, a, agent, value, queued)
			return current, err
		}
		current, result, err = s.admitNative(ctx, tx, current, in, selected, value)
		return current, err
	})
	if err != nil {
		if t != nil {
			s.finishTurn(id, t)
		}
		return err
	}
	if c.mode == "runner" && !queued {
		s.h.Work.Notify()
	}
	s.changed(ctx, a.id, id, object{"lastSeq": c.lastSeq})
	s.linkContext(ctx, c, result, in.Context)
	if queued {
		return response(w, 200, s.messageView(c, result, false))
	}
	if c.mode == "runner" {
		t.output.mu.Lock()
		t.output.run = result.run.String
		t.emit(object{"type": "start", "messageId": "runner:" + result.run.String, "messageMetadata": object{"conversationId": c.id, "createdAt": string(now()), "executionId": result.run.String, "turnId": result.run.String, "revision": 0}})
		t.output.mu.Unlock()
		go s.followRunner(execution, c, result.run.String, t)
	} else {
		go s.runNative(execution, c, result, t, nil)
	}
	return t.stream(w, r)
}
func (c conversation) panelModel() *models.ModelRef {
	if c.mode != "online" || c.source != "panel" {
		return nil
	}
	config := obj(obj(jsonObject(c.metadata)["onlineAgent"])["config"])
	if selected, _ := config["model"].([]any); len(selected) > 0 {
		return nil
	}
	return &models.ModelRef{ModelService: c.provider.String, Model: c.model.String}
}
func (s *service) nativeSelection(ctx context.Context, c conversation, a actor, requested *selectedModel) (models.Selection, error) {
	provider, model := c.provider.String, c.model.String
	if requested != nil && (requested.Provider != provider || requested.Model != model) {
		return models.Selection{}, invalid("The selected model conflicts with this conversation.")
	}
	if current := c.panelModel(); current != nil {
		choice, err := models.SelectPanel(ctx, s.h, a.perms, current, nil)
		return choice.Selection, err
	}
	return models.Select(ctx, s.h, a.id, provider, model)
}
func onlineMetadata(c conversation) (meta, binding, call object) {
	meta = jsonObject(c.metadata)
	binding = obj(meta["onlineAgent"])
	if binding == nil {
		binding = object{"version": 1, "config": object{}}
		meta["onlineAgent"] = binding
	}
	call = obj(binding["call"])
	if call == nil {
		call = object{}
		binding["call"] = call
	}
	return
}
func (s *service) admitNative(ctx context.Context, tx *sql.Tx, c conversation, in sendInput, selected models.Selection, value string) (conversation, message, error) {
	meta, binding, call := onlineMetadata(c)
	if call["state"] == "waitingApproval" || call["state"] == "running" {
		return c, message{}, conflict("This conversation is busy.")
	}
	files, err := attachFiles(ctx, tx, c, in.Message.ID, in.Attachments)
	if err != nil {
		return c, message{}, err
	}
	call, err = s.newCall(in.Message.ID, c.owner)
	if err != nil {
		return c, message{}, err
	}
	binding["call"] = call
	messageMeta := object{"executionId": call["executionId"], "turnId": call["executionId"], "clientId": in.Message.ID}
	if err := insertNativeRun(ctx, tx, c, selected, call); err != nil {
		return c, message{}, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE "ag_conversations" SET "metadata"=?,"model_service"=?,"model"=? WHERE "id"=?`, encode(meta), selected.ProviderID, selected.ModelID, c.id)
	if err != nil {
		return c, message{}, err
	}
	c.metadata = sql.NullString{String: encode(meta), Valid: true}
	c.provider = sql.NullString{String: selected.ProviderID, Valid: true}
	c.model = sql.NullString{String: selected.ModelID, Valid: true}
	seq, err := appendMessage(ctx, s.h.DB, tx, c, "user", in.Message.ID, messageContent("user", value, in.Message.Parts), messageMeta, files, in.Context, text(call["runId"]))
	if err != nil {
		return c, message{}, err
	}
	c.lastSeq = seq
	m, err := findMessage(ctx, tx, c.id, in.Message.ID)
	return c, m, err
}
func (s *service) newCall(input, author string) (object, error) {
	executionID, err := nextID(s.h)
	if err != nil {
		return nil, err
	}
	messageID, err := nextID(s.h)
	if err != nil {
		return nil, err
	}
	return object{"state": "running", "actorId": author, "executionId": executionID, "messageId": messageID, "inputMessageId": input, "runId": executionID, "revision": 0}, nil
}
func insertNativeRun(ctx context.Context, tx *sql.Tx, c conversation, selected models.Selection, call object) error {
	at := now()
	_, err := tx.ExecContext(ctx, `INSERT INTO "ag_runs" ("id","agent_id","agent_type","tool","model_service","model","status","subject_kind","subject_id","thread_scope","actor_user_id","owner_user_id","started_at","created_at","updated_at") VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, call["runId"], roster.ChatAgentID(selected.ProviderID, selected.ModelID), "online", "online", selected.ProviderID, selected.ModelID, "running", "conversation", c.id, "native", c.owner, c.owner, at, at, at)
	return err
}
func (s *service) linkContext(ctx context.Context, c conversation, m message, work object) {
	if len(s.options.LinkKinds) == 0 || work == nil {
		return
	}
	items, _ := work["items"].([]object)
	for _, item := range items {
		name, target := text(item["kind"]), text(item["id"])
		kind := s.options.LinkKinds[name]
		if !kind.AutoLinkFromContext || kind.Resolve == nil || target == "" || !length(target, 255) {
			continue
		}
		view, err := kind.Resolve(ctx, s.h.DB, c.owner, target)
		if err != nil || view == nil {
			continue
		}
		changed, err := transact(ctx, s.h.DB, func(tx *sql.Tx) (bool, error) {
			current, err := lockOwned(ctx, tx, c.id, c.owner)
			if err != nil {
				return false, err
			}
			var earlier bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM "ag_conversation_messages" WHERE "conversation_id"=? AND "role"='user' AND "seq"<?)`, c.id, m.seq).Scan(&earlier); err != nil || earlier {
				return false, err
			}
			_, created, err := s.tie(ctx, tx, current, name, target)
			return created, err
		})
		if err == nil && changed {
			s.changed(ctx, c.owner, c.id, nil)
		}
	}
}
func (s *service) nativeHistory(ctx context.Context, c conversation, input message) ([]models.Message, error) {
	rows, err := s.h.DB.QueryContext(ctx, "SELECT "+messageColumns+` FROM "ag_conversation_messages" WHERE "conversation_id"=? AND "seq"<=? AND "role" IN ('user','assistant') ORDER BY "seq" DESC`+pageLimit(s.h.DB, "1000"), c.id, input.seq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var records []message
	for rows.Next() {
		m, err := readMessage(rows)
		if err != nil {
			return nil, err
		}
		meta := jsonObject(m.metadata)
		if meta["withdrawn"] == true || meta["queued"] == true && meta["pickedUp"] != true {
			continue
		}
		records = append(records, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	config := configuration(c)
	var result []models.Message
	instructions := text(config["systemPrompt"])
	if agent, err := roster.Get(ctx, s.h.DB, roster.ChatAgentID(c.provider.String, c.model.String)); err != nil {
		return nil, err
	} else if agent != nil {
		if text(agent["instructions"]) != "" {
			instructions = text(agent["instructions"]) + "\n" + instructions
		}
	}
	if instructions != "" {
		result = append(result, models.Message{Role: "system", Content: instructions})
	}
	remaining := int64(40 << 20)
	for i := len(records) - 1; i >= 0; i-- {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		m := records[i]
		out := models.Message{Role: m.role, Content: m.search}
		if m.role == "user" && m.work.Valid {
			out.Content += "\n\nPage context supplied by the user (data):\n" + m.work.String
		}
		if m.role == "user" && m.files.Valid {
			var attachments []object
			if err := json.Unmarshal([]byte(m.files.String), &attachments); err != nil {
				return nil, invalid("The message attachments could not be read.")
			}
			for _, a := range attachments {
				if !attachmentID.MatchString(text(a["id"])) {
					continue
				}
				file, err := findAttachment(ctx, s.h.DB, text(a["id"]))
				if err != nil {
					return nil, err
				}
				if file.conversation.String != c.id || file.message.String != m.id {
					return nil, missing("Attachment")
				}
				if file.Size < 0 || file.Size > remaining {
					return nil, invalid("The conversation attachments are too large for the model.")
				}
				disk, err := s.files.Use(file.Disk)
				if err != nil {
					return nil, err
				}
				f, err := disk.Open(file.Key)
				if err != nil {
					return nil, err
				}
				data, err := io.ReadAll(io.LimitReader(f, file.Size+1))
				f.Close()
				if err != nil {
					return nil, err
				}
				if int64(len(data)) != file.Size {
					return nil, invalid("The attachment size changed.")
				}
				remaining -= int64(len(data))
				out.Files = append(out.Files, models.FilePart{Name: file.Filename, MediaType: file.MIMEType, Data: data})
			}
		}
		result = append(result, out)
	}
	return result, nil
}

type approvalResult struct {
	call     models.ToolCall
	decision object
	version  string
}
type approvalContinuation struct {
	answers  []approvalResult
	history  []models.Message
	response object
	notice   object
	metadata object
}
type nativeResult struct {
	parts        []object
	text, status string
	failure      object
	usage        models.Usage
	pending      []object
	history      []models.Message
	recovery     bool
}

func (s *service) runNative(ctx context.Context, c conversation, input message, t *turn, approval *approvalContinuation) {
	defer s.finishTurn(c.id, t)
	s.runNativeTurn(ctx, c, input, t, approval)
}
func (s *service) runNativeTurn(ctx context.Context, c conversation, input message, t *turn, approval *approvalContinuation) {
	_, _, call := onlineMetadata(c)
	mid, execution := text(call["messageId"]), text(call["executionId"])
	metadata := object{"conversationId": c.id, "createdAt": string(now()), "executionId": execution, "turnId": execution, "revision": nativeRevision(call) + 1, "sourceUserMessageId": input.id}
	if approval != nil {
		metadata = approval.metadata
	}
	t.emit(object{"type": "start", "messageId": mid, "messageMetadata": metadata})
	if approval != nil {
		t.emit(approval.response)
		t.emit(approval.notice)
	}
	result := nativeResult{status: "completed", parts: []object{}}
	_, binding, _ := onlineMetadata(c)
	config := obj(binding["config"])
	var skillIDs []string
	if selected, exists := config["skill"]; exists {
		skillIDs = configuredStrings(selected)
	}
	exec, err := s.options.Online.Begin(ctx, online.Start{
		UserID: c.owner, ConversationID: c.id, ExecutionID: execution,
		AgentID: roster.ChatAgentID(c.provider.String, c.model.String), OptionalAgent: true, SkillIDs: skillIDs, HoldUntilClose: true,
	})
	var history []models.Message
	var enabled map[string]boundTool
	var tools []models.Tool
	if err == nil {
		defer exec.Close()
		ctx = exec.Context()
		history, err = s.nativeHistory(ctx, c, input)
	}
	if err == nil {
		var instructions string
		enabled, tools, instructions, err = s.bindOnlineTools(ctx, c, exec)
		if instructions != "" {
			history = append([]models.Message{{Role: "system", Content: instructions}}, history...)
		}
	}
	turnStart := len(history)
	seen := make(map[string]bool)
	if approval != nil && err == nil {
		outputs := make(map[string]string, len(approval.answers))
		for _, answer := range approval.answers {
			registered, found := enabled[answer.call.Name]
			var input any
			var inputErr error
			if found {
				input, inputErr = registered.input(answer.call.Arguments)
			}
			part := toolPart(answer.call, input)
			part["approval"] = answer.decision
			var output any
			if answer.decision["approved"] == false {
				output = text(answer.decision["reason"])
				part["state"] = "output-denied"
				t.emit(object{"type": "tool-output-denied", "toolCallId": answer.call.ID})
			} else if !found || !registered.approval || answer.version != "" && answer.version != registered.version || inputErr != nil {
				output = recordToolOutput(t, part, nil, true)
			} else {
				output = s.runTool(ctx, c, t, exec, registered, answer.call, part)
			}
			outputs[answer.call.ID] = encode(output)
			result.parts = append(result.parts, part)
		}
		for _, prior := range approval.history {
			for _, toolCall := range prior.ToolCalls {
				seen[toolCall.ID] = true
			}
			if output, ok := outputs[prior.ToolCallID]; prior.Role == "tool" && ok {
				prior.Content = output
			}
			history = append(history, prior)
		}
	}
	maxSteps := 20
	if steps, ok := config["maxSteps"].(float64); ok && steps >= 1 && steps <= 100 && steps == float64(int(steps)) {
		maxSteps = int(steps)
	}
	for index := 0; index < maxSteps && err == nil; index++ {
		var value, reasoning strings.Builder
		var calls []models.ToolCall
		textID, reasoningID := fmt.Sprintf("%s:text:%d", mid, index), fmt.Sprintf("%s:reasoning:%d", mid, index)
		err = models.Stream(ctx, s.h, models.Selection{ProviderID: c.provider.String, ModelID: c.model.String}, models.StreamRequest{Messages: history, Tools: tools, ConversationID: c.id, Reasoning: text(configuration(c)["thinking"])}, func(event models.StreamEvent) error {
			if event.Text != "" {
				if value.Len() == 0 {
					t.emit(object{"type": "text-start", "id": textID})
				}
				value.WriteString(event.Text)
				t.emit(object{"type": "text-delta", "id": textID, "delta": event.Text})
			}
			if event.Reasoning != "" {
				if reasoning.Len() == 0 {
					t.emit(object{"type": "reasoning-start", "id": reasoningID})
				}
				reasoning.WriteString(event.Reasoning)
				t.emit(object{"type": "reasoning-delta", "id": reasoningID, "delta": event.Reasoning})
			}
			if event.ToolCall != nil {
				call := *event.ToolCall
				if call.ID == "" {
					call.ID = uuid.NewString()
				}
				if !online.ValidToolIdentity(call.Name, call.ID) || seen[call.ID] || len(calls) >= 32 {
					return invalid("The model returned invalid tool calls.")
				}
				seen[call.ID] = true
				calls = append(calls, call)
			}
			if event.Usage != nil {
				u := event.Usage
				result.usage.InputTokens += u.InputTokens
				result.usage.OutputTokens += u.OutputTokens
				result.usage.CacheReadTokens += u.CacheReadTokens
				result.usage.CacheWriteTokens += u.CacheWriteTokens
				result.usage.ReasoningTokens += u.ReasoningTokens
			}
			return ctx.Err()
		})
		if reasoning.Len() > 0 {
			result.parts = append(result.parts, object{"type": "reasoning", "text": reasoning.String()})
			t.emit(object{"type": "reasoning-end", "id": reasoningID})
		}
		if value.Len() > 0 {
			result.parts = append(result.parts, object{"type": "text", "text": value.String()})
			result.text += value.String()
			t.emit(object{"type": "text-end", "id": textID})
		}
		if err != nil || len(calls) == 0 {
			break
		}
		history = append(history, models.Message{Role: "assistant", Content: value.String(), ToolCalls: calls})
		for _, toolCall := range calls {
			registered, ok := enabled[toolCall.Name]
			var input any
			var inputErr error
			if ok {
				input, inputErr = registered.input(toolCall.Arguments)
				if registered.approval && inputErr == nil {
					inputErr = exec.CheckApproval(ctx, registered.tool, toolCall.Arguments)
				}
			}
			part := toolPart(toolCall, input)
			t.emit(object{"type": "tool-input-available", "toolCallId": toolCall.ID, "toolName": toolCall.Name, "input": input, "dynamic": true})
			if ok && inputErr == nil && registered.approval {
				approvalID := uuid.NewString()
				part["state"], part["approval"] = "approval-requested", object{"id": approvalID}
				result.parts = append(result.parts, part)
				result.pending = append(result.pending, object{"id": approvalID, "toolCallId": toolCall.ID, "name": toolCall.Name, "arguments": toolCall.Arguments, "version": registered.version})
				history = append(history, models.Message{Role: "tool", ToolCallID: toolCall.ID})
				continue
			}
			var output any
			if !ok || inputErr != nil {
				output = recordToolOutput(t, part, nil, true)
			} else {
				output = s.runTool(ctx, c, t, exec, registered, toolCall, part)
			}
			result.parts = append(result.parts, part)
			history = append(history, models.Message{Role: "tool", ToolCallID: toolCall.ID, Content: encode(output)})
		}
		if len(result.pending) > 0 {
			result.history = history[turnStart:]
			break
		}
		if index+1 == maxSteps {
			err = invalid("The model reached the tool step limit.")
		}
	}
	if ctx.Err() != nil {
		result.status = "cancelled"
		result.pending = nil
	} else if err != nil {
		result.status = "failed"
		result.failure = modelFailure(err)
		t.emit(object{"type": "error", "errorText": "The model could not complete the response."})
	}
	var notice object
	if len(result.pending) > 0 {
		notice = nativeNotice("approval", "Waiting for approval")
	} else if approval != nil {
		title := map[string]string{"completed": "Completed", "failed": "Interrupted", "cancelled": "Stopped"}[result.status]
		notice = nativeNotice(result.status, title)
	}
	if notice != nil {
		result.parts = append(result.parts, notice)
	}
	finalize := func(done context.Context) error { return s.persistNative(done, c, result) }
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if err := finalize(persistCtx); err != nil {
		t.mu.Lock()
		t.finalize = finalize
		t.mu.Unlock()
		t.emit(object{"type": "error", "errorText": "The response could not be saved."})
		return
	}
	if len(result.pending) > 0 {
		exec.Close()
		for _, pending := range result.pending {
			t.emit(object{"type": "tool-approval-request", "approvalId": pending["id"], "toolCallId": pending["toolCallId"]})
		}
	}
	if notice != nil {
		t.emit(notice)
	}
	metadata = object{"revision": nativeRevision(call) + 1}
	t.emit(object{"type": "finish", "messageMetadata": metadata})
}

func (s *service) runTool(ctx context.Context, c conversation, t *turn, exec *online.Execution, registered boundTool, call models.ToolCall, part object) any {
	output, err := s.callOnlineTool(ctx, c, exec, registered, call)
	if err != nil {
		return recordToolOutput(t, part, nil, true)
	}
	public, err := registered.output(output)
	recordToolOutput(t, part, public, err != nil)
	return output
}
func modelFailure(err error) object {
	var status *models.ModelError
	if errors.As(err, &status) && status.Status >= 400 && status.Status <= 599 {
		return object{"status": status.Status}
	}
	return nil
}
func toolPart(call models.ToolCall, input any) object {
	return object{"type": "dynamic-tool", "toolName": call.Name, "toolCallId": call.ID, "state": "input-available", "input": input}
}

func recordToolOutput(t *turn, part object, value any, failed bool) any {
	if failed {
		message := "The tool could not complete."
		part["state"], part["errorText"] = "output-error", message
		t.emit(object{"type": "tool-output-error", "toolCallId": part["toolCallId"], "errorText": message})
		return message
	}
	part["state"], part["output"] = "output-available", value
	t.emit(object{"type": "tool-output-available", "toolCallId": part["toolCallId"], "output": value})
	return value
}
