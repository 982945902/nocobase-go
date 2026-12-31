package demomode

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/google/uuid"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/models"
	"nocobase.local/server/internal/apierror"
)

const demoChatModel = "demo-chat"
const demoModelAdapter = "dataset.model"

// ModelProvisioner manages the loopback model service in the host's Agents catalog.
// Provision must be idempotent for the supplied name and may preserve its own service keys.
type ModelProvisioner func(ctx context.Context, name, baseURL, key string, enabled bool) (service string, err error)

// BindAppModel integrates the built-in simulation with the installed Agents model catalog.
func (s *Service) BindAppModel(ctx context.Context, h *host.Host) error {
	if s == nil || !h.Config.HasPlugin("demo-mode") || !h.Config.HasPlugin("agents") || h.Config.Setting("agents.models.enabled").Value == false {
		return nil
	}
	var baseURL string
	if s.Enabled() {
		var err error
		baseURL, _, err = models.DemoEndpoint(h)
		if err != nil {
			return err
		}
	} else if s.db == nil {
		s.db = h.DB // An installed but off demo can retire its previously provisioned model.
	}
	return s.BindModel(ctx, baseURL, func(ctx context.Context, name, baseURL, key string, enabled bool) (string, error) {
		return models.ProvisionDemoService(ctx, h, name, baseURL, key, enabled)
	})
}

// BindModel provisions the model in the optional Agent model catalog. The stored
// key belongs to the deployment, independent of the dataset and its reset lifecycle.
func (s *Service) BindModel(ctx context.Context, baseURL string, provision ModelProvisioner) error {
	if s == nil || s.db == nil || provision == nil {
		return nil
	}
	if !s.Enabled() {
		_, name, err := s.modelBinding(ctx)
		if err != nil || name == "" {
			return err
		}
		_, err = provision(ctx, name, baseURL, "", false)
		return err
	}
	var key [24]byte
	if _, err := rand.Read(key[:]); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, s.insertIfMissing(`INSERT INTO "demo_mode_model"("id","model_key") VALUES ('default',?)`, "id", "id"), hex.EncodeToString(key[:])); err != nil {
		return err
	}
	secret, name, err := s.modelBinding(ctx)
	if err != nil {
		return err
	}
	if name == "" {
		name = "demo-model"
	}
	name, err = provision(ctx, name, baseURL, secret, true)
	if err != nil {
		return err
	}
	if name == "" {
		return fmt.Errorf("demo model provisioning returned no service name")
	}
	_, err = s.db.ExecContext(ctx, `UPDATE "demo_mode_model" SET "model_service"=? WHERE "id"='default' AND ("model_service" IS NULL OR "model_service"=?)`, name, name)
	return err
}

func (s *Service) modelBinding(ctx context.Context) (key, name string, err error) {
	var service sql.NullString
	err = s.db.QueryRowContext(ctx, `SELECT "model_key","model_service" FROM "demo_mode_model" WHERE "id"='default'`).Scan(&key, &service)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return key, service.String, err
}

type ModelRequest struct {
	Model, System, Prompt, Language string
	Messages                        []ModelMessage
	Tools                           []ModelTool
	ToolResults                     []ModelResult
}

type ModelMessage struct {
	Role, Content, ToolCallID string
	ToolCalls                 []ModelCall
}

type ModelResult struct{ Name, Content string }

type ModelTool struct {
	Name, Description string
	Parameters        json.RawMessage
}

type ModelReply struct {
	Text  string
	Calls []ModelCall
}

type ModelCall struct {
	ID, Name  string
	Arguments map[string]any
}

// ModelAnswer returns a local simulation when its application-specific pattern matches.
type ModelAnswer func(context.Context, ModelRequest) (reply ModelReply, matched bool, err error)

var cjk = regexp.MustCompile(`[\x{3400}-\x{9fff}]`)

func (s *Service) simulate(ctx context.Context, request ModelRequest) (ModelReply, error) {
	if s.dataset != nil {
		for _, answer := range s.dataset.Answers {
			if output, matched, err := answer(ctx, request); err != nil || matched {
				return output, err
			}
		}
	}
	return ModelReply{Text: fallbackModelReply(request)}, nil
}

func fallbackModelReply(request ModelRequest) string {
	asked := []rune(strings.Join(strings.Fields(request.Prompt), " "))
	if len(asked) > 120 {
		asked = asked[:120]
	}
	names := []string{}
	seen := map[string]bool{}
	count := 0
	for _, result := range request.ToolResults {
		if result.Name != "" {
			count++
			if !seen[result.Name] {
				seen[result.Name] = true
				names = append(names, result.Name)
			}
		}
	}
	if request.Language == "zh" {
		parts := []string{"（演示模型）这是演示环境里的模拟回答，没有调用真实的大模型。"}
		if len(asked) > 0 {
			parts = append(parts, "你的问题是：「"+string(asked)+"」。")
		}
		if count > 0 {
			parts = append(parts, fmt.Sprintf("我读取了 %d 项数据（%s），可以在页面上查看完整内容。", count, strings.Join(names, "、")))
		} else {
			parts = append(parts, "在正式环境里，这里会是模型结合你的数据给出的分析和建议。")
		}
		return strings.Join(parts, "\n\n")
	}
	parts := []string{"(Demo model) This is a simulated answer from the demo environment; no real model was called."}
	if len(asked) > 0 {
		parts = append(parts, `You asked: "`+string(asked)+`".`)
	}
	if count > 0 {
		parts = append(parts, fmt.Sprintf("I read %d result(s) (%s); the pages show them in full.", count, strings.Join(names, ", ")))
	} else {
		parts = append(parts, "In a real deployment, a model would answer here from your own data.")
	}
	return strings.Join(parts, "\n\n")
}

type chatInput struct {
	Model    string `json:"model"`
	Stream   bool   `json:"stream"`
	Messages []struct {
		Role       string          `json:"role"`
		Content    json.RawMessage `json:"content"`
		ToolCallID string          `json:"tool_call_id"`
		ToolCalls  []struct {
			ID       string `json:"id"`
			Function struct {
				Name      string
				Arguments json.RawMessage
			} `json:"function"`
		} `json:"tool_calls"`
	} `json:"messages"`
	Tools []struct {
		Function struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
		} `json:"function"`
	} `json:"tools"`
}

func modelText(raw json.RawMessage) string {
	var content string
	if json.Unmarshal(raw, &content) == nil {
		return content
	}
	var parts []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return ""
	}
	var out strings.Builder
	for _, part := range parts {
		out.WriteString(part.Text)
	}
	return out.String()
}

func (input chatInput) request() ModelRequest {
	req := ModelRequest{Model: input.Model, Language: "en"}
	if req.Model == "" {
		req.Model = demoChatModel
	}
	lastUser := -1
	var system []string
	names := map[string]string{}
	for index, item := range input.Messages {
		message := ModelMessage{Role: item.Role, Content: modelText(item.Content), ToolCallID: item.ToolCallID}
		switch item.Role {
		case "system", "developer":
			message.Role = "system"
			system = append(system, message.Content)
		case "user":
			lastUser, req.Prompt = index, message.Content
		case "assistant":
			for _, item := range item.ToolCalls {
				names[item.ID] = item.Function.Name
				var args map[string]any
				raw := item.Function.Arguments
				var encoded string
				if json.Unmarshal(raw, &encoded) == nil {
					raw = json.RawMessage(encoded)
				}
				if json.Unmarshal(raw, &args) != nil || args == nil {
					args = map[string]any{}
				}
				message.ToolCalls = append(message.ToolCalls, ModelCall{item.ID, item.Function.Name, args})
			}
		case "tool":
		default:
			continue
		}
		req.Messages = append(req.Messages, message)
	}
	for _, item := range input.Messages[lastUser+1:] {
		if item.Role == "tool" {
			req.ToolResults = append(req.ToolResults, ModelResult{names[item.ToolCallID], modelText(item.Content)})
		}
	}
	for _, entry := range input.Tools {
		if f := entry.Function; f.Name != "" {
			req.Tools = append(req.Tools, ModelTool{f.Name, f.Description, f.Parameters})
		}
	}
	req.System = strings.Join(system, "\n\n")
	localeText := req.Prompt
	if localeText == "" {
		localeText = req.System
	}
	if cjk.MatchString(localeText) {
		req.Language = "zh"
	}
	return req
}

func (s *Service) authorizeModel(r *http.Request) error {
	var key, service string
	if s.Enabled() && s.db != nil {
		var err error
		key, service, err = s.modelBinding(r.Context())
		if err != nil {
			return err
		}
	}
	prefix, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	want, got := sha256.Sum256([]byte(key)), sha256.Sum256([]byte(strings.TrimSpace(token)))
	if service == "" || key == "" || !ok || !strings.EqualFold(prefix, "bearer") || subtle.ConstantTimeCompare(want[:], got[:]) != 1 {
		return demoError(apierror.Unauthenticated, "DEMO_MODEL_KEY_REQUIRED", "The demo model key is missing or wrong.")
	}
	return nil
}

func (s *Service) registerModel(mux *http.ServeMux) {
	const base = "/api/demoMode/models/v1"
	handler := func(fn func(http.ResponseWriter, *http.Request) error) http.HandlerFunc {
		return apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
			if err := s.authorizeModel(r); err != nil {
				return err
			}
			return fn(w, r)
		})
	}
	mux.HandleFunc("GET "+base+"/models", handler(func(w http.ResponseWriter, _ *http.Request) error {
		w.Header().Set("Content-Type", "application/json")
		return json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": []any{map[string]any{"id": demoChatModel, "object": "model", "created": 0, "owned_by": "nocobase-demo"}}})
	}))
	mux.HandleFunc("POST "+base+"/chat/completions", handler(s.modelCompletion))
}

func (s *Service) modelCompletion(w http.ResponseWriter, r *http.Request) error {
	var input chatInput
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&input)
	request := input.request()
	value, err := s.InvokeMock(r.Context(), demoModelAdapter, request)
	if err != nil {
		return err
	}
	reply, ok := value.(ModelReply)
	if !ok {
		return fmt.Errorf("demo model adapter did not return a model reply")
	}
	calls := []map[string]any{}
	offered := map[string]bool{}
	for _, tool := range request.Tools {
		offered[tool.Name] = true
	}
	var arguments []map[string]any
	for _, call := range reply.Calls {
		if !offered[call.Name] {
			continue
		}
		if call.Arguments == nil {
			call.Arguments = map[string]any{}
		}
		argument, err := json.Marshal(call.Arguments)
		if err != nil {
			return err
		}
		arguments = append(arguments, call.Arguments)
		calls = append(calls, map[string]any{"index": len(calls), "type": "function", "id": "call_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:24],
			"function": map[string]string{"name": call.Name, "arguments": string(argument)}})
	}
	if reply.Text == "" && len(calls) == 0 {
		reply.Text = fallbackModelReply(request)
	}
	id, created := "chatcmpl-"+uuid.NewString(), time.Now().Unix()
	answer, finish := reply.Text, "stop"
	message := map[string]any{"role": "assistant", "content": reply.Text}
	if len(calls) != 0 {
		coded, _ := json.Marshal(arguments)
		answer, finish = string(coded), "tool_calls"
		message["content"], message["tool_calls"] = nil, calls
	}
	inputText := make([]string, 0, len(request.Messages))
	for _, item := range request.Messages {
		inputText = append(inputText, item.Content)
	}
	prompt, completion := modelTokens(strings.Join(inputText, "\n")), modelTokens(answer)
	usage := map[string]int{"prompt_tokens": prompt, "completion_tokens": completion, "total_tokens": prompt + completion}
	if !input.Stream {
		w.Header().Set("Content-Type", "application/json")
		return json.NewEncoder(w).Encode(map[string]any{"id": id, "object": "chat.completion", "created": created, "model": request.Model,
			"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finish}}, "usage": usage})
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	event := func(choices []any, tokens map[string]int) error {
		value := map[string]any{"id": id, "object": "chat.completion.chunk", "created": created, "model": request.Model, "choices": choices}
		if tokens != nil {
			value["usage"] = tokens
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "data: %s\n\n", encoded)
		return err
	}
	chunk := func(delta any, reason any) error {
		return event([]any{map[string]any{"index": 0, "delta": delta, "finish_reason": reason}}, nil)
	}
	if err := chunk(map[string]string{"role": "assistant", "content": ""}, nil); err != nil {
		return err
	}
	if len(calls) != 0 {
		if err := chunk(map[string]any{"tool_calls": calls}, nil); err != nil {
			return err
		}
	} else {
		chars := []rune(reply.Text)
		for len(chars) > 0 {
			n := min(24, len(chars))
			if err := chunk(map[string]string{"content": string(chars[:n])}, nil); err != nil {
				return err
			}
			chars = chars[n:]
		}
	}
	if err := chunk(map[string]any{}, finish); err != nil {
		return err
	}
	if err := event([]any{}, usage); err != nil {
		return err
	}
	_, err = fmt.Fprint(w, "data: [DONE]\n\n")
	return err
}

func modelTokens(text string) int { return max(1, (len(utf16.Encode([]rune(text)))+3)/4) }
