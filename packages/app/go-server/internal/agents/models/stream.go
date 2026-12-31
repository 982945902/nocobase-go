package models

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/agents/host"
)

// Message carries the conversation history or a tool's response.
type Message struct {
	Role, Content, ToolCallID string
	ToolCalls                 []ToolCall
	Files                     []FilePart
}

type Tool struct {
	Name, Description string
	Parameters        map[string]any
}

type ToolCall struct{ ID, Name, Arguments string }

type Usage struct{ InputTokens, OutputTokens, CacheReadTokens, CacheWriteTokens, ReasoningTokens int64 }

type StreamRequest struct {
	ConversationID string
	Messages       []Message
	Reasoning      string
	Tools          []Tool
}

type StreamEvent struct {
	Text, Reasoning, FinishReason string
	ToolCall                      *ToolCall
	Usage                         *Usage
}

// Stream opens the selected service, streams generated text and reasoning, then
// emits tool calls in provider order and a terminal usage event.
func Stream(ctx context.Context, h *host.Host, selection Selection, request StreamRequest, emit func(StreamEvent) error) error {
	if simulated, demo, err := demoModelSelection(ctx, h); demo {
		if err != nil {
			return err
		}
		selection = simulated
	}
	s, err := getService(ctx, h.DB, selection.ProviderID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !s.Enabled {
		return modelFailure("config", "unexpected", fmt.Sprintf("The model service %s is not there or is off.", selection.ProviderID))
	}
	if err != nil {
		return err
	}
	if _, ok := offers(s, selection.ModelID, chat); !ok {
		return modelFailure("config", "unexpected", "The service does not offer the selected chat model.")
	}
	keys, err := keyring(h)
	if err != nil {
		return err
	}
	c, err := openHostConnection(ctx, h, s, keys)
	if err != nil {
		return err
	}
	if c.provider.KeyRequired && c.key == "" {
		return modelFailure("auth", "noApiKey", "The service has no API key.")
	}
	path, payload, err := c.chatPayload(selection.ModelID, request, true)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	response, err := c.invoke(ctx, http.MethodPost, path, payload, request.ConversationID)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	state := streamState{emit: emit, key: c.key}
	if err := streamProvider(ctx, response.Body, c.provider.protocol, &state); err != nil {
		return err
	}
	if !state.finished {
		return modelFailure("network", "badResponse", "The provider ended the stream before completing its answer.")
	}
	for _, call := range state.calls {
		if call.Name == "" {
			continue
		}
		if call.Arguments == "" {
			call.Arguments = "{}"
		}
		if call.ID == "" {
			call.ID = uuid.NewString()
		}
		if err := emit(StreamEvent{ToolCall: &call}); err != nil {
			return err
		}
	}
	return emit(StreamEvent{FinishReason: normalizedFinish(state.finish, len(state.calls) != 0), Usage: &state.usage})
}

func normalizedFinish(reason string, tools bool) string {
	switch strings.ToLower(reason) {
	case "max_tokens", "max_output_tokens", "length", "model_length":
		return "length"
	case "content_filter", "safety", "recitation", "prohibited_content", "blocklist", "spi":
		return "filtered"
	}
	if tools {
		return "toolCalls"
	}
	return "stop"
}

func toolSchema(tool Tool) map[string]any {
	if tool.Parameters != nil {
		return tool.Parameters
	}
	return map[string]any{"type": "object", "properties": map[string]any{}}
}

func toolDefinition(tool Tool) map[string]any {
	return map[string]any{"name": tool.Name, "description": tool.Description, "parameters": toolSchema(tool)}
}

func objectArgs(raw string) any {
	var v map[string]any
	if raw != "" && json.Unmarshal([]byte(raw), &v) == nil && v != nil {
		return v
	}
	return map[string]any{}
}

func standardMessages(messages []Message, protocol string, attachments map[int][]fileInput) []map[string]any {
	result := make([]map[string]any, 0, len(messages))
	var names map[string]string
	if protocol == "ollama" {
		names = map[string]string{}
	}
	for i, msg := range messages {
		item := map[string]any{"role": msg.Role, "content": msg.Content}
		if files := attachments[i]; len(files) != 0 {
			if protocol == "ollama" {
				var images [][]byte
				var text []fileInput
				for _, file := range files {
					if len(file.data) != 0 {
						images = append(images, file.data)
					} else {
						text = append(text, file)
					}
				}
				if len(images) != 0 {
					item["images"] = images
				}
				if len(text) != 0 {
					item["content"] = joinedFileText(msg.Content, text)
				}
			} else if slices.ContainsFunc(files, func(file fileInput) bool { return len(file.data) != 0 }) {
				parts := make([]map[string]any, 0, len(files)+1)
				if msg.Content != "" {
					parts = append(parts, map[string]any{"type": "text", "text": msg.Content})
				}
				for _, file := range files {
					switch {
					case file.text != "":
						parts = append(parts, map[string]any{"type": "text", "text": file.text})
					case file.mediaType == pdfMediaType:
						parts = append(parts, map[string]any{"type": "file", "file": map[string]string{"filename": file.name, "file_data": file.dataURL()}})
					default:
						parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]string{"url": file.dataURL()}})
					}
				}
				item["content"] = parts
			} else {
				item["content"] = joinedFileText(msg.Content, files)
			}
		}
		if msg.Role == "tool" {
			switch protocol {
			case "ollama":
				item["tool_name"] = names[msg.ToolCallID]
			case "cohere":
				item["tool_call_id"] = msg.ToolCallID
				item["content"] = []map[string]any{{"type": "document", "document": map[string]string{"data": msg.Content}}}
			default:
				item["tool_call_id"] = msg.ToolCallID
			}
		}
		if len(msg.ToolCalls) != 0 {
			calls := make([]map[string]any, 0, len(msg.ToolCalls))
			for _, call := range msg.ToolCalls {
				args := any(call.Arguments)
				if names != nil {
					names[call.ID] = call.Name
					args = objectArgs(call.Arguments)
				}
				calls = append(calls, map[string]any{"id": call.ID, "type": "function", "function": map[string]any{"name": call.Name, "arguments": args}})
			}
			item["tool_calls"] = calls
		}
		result = append(result, item)
	}
	return result
}

func (c connection) chatPayload(model string, req StreamRequest, streaming bool) (string, map[string]any, error) {
	attachments, err := c.prepareFiles(model, req.Messages)
	if err != nil {
		return "", nil, err
	}
	var path string
	var native map[string]any
	switch c.provider.protocol {
	case "openai":
		path, native = responsesPayload(model, req, streaming, attachments)
	case "anthropic":
		path, native = anthropicPayload(model, req, streaming, attachments)
	case "google":
		path, native = geminiPayload(model, req, streaming, attachments)
	}
	if native != nil {
		return path, native, nil
	}
	ollama := c.provider.protocol == "ollama"
	path = "/chat/completions"
	if ollama || c.provider.protocol == "cohere" {
		path = "/chat"
	}
	payload := map[string]any{"model": model, "messages": standardMessages(req.Messages, c.provider.protocol, attachments), "stream": streaming}
	if streaming && c.provider.protocol == "openai-compatible" {
		payload["stream_options"] = map[string]bool{"include_usage": true}
	}
	if len(req.Tools) != 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, spec := range req.Tools {
			tools = append(tools, map[string]any{"type": "function", "function": toolDefinition(spec)})
		}
		payload["tools"] = tools
	}
	effort := req.Reasoning
	if effort != "" && effort != "provider-default" {
		enabled := effort != "none"
		switch c.provider.protocol {
		case "ollama":
			if strings.HasPrefix(model, "gpt-oss") && enabled {
				switch effort {
				case "minimal":
					effort = "low"
				case "xhigh":
					effort = "high"
				}
				payload["think"] = effort
			} else {
				payload["think"] = enabled
			}
		case "deepseek", "moonshotai":
			mode := "disabled"
			if enabled {
				mode = "enabled"
			}
			payload["thinking"] = map[string]string{"type": mode}
			if c.provider.protocol == "deepseek" && enabled {
				if effort != "xhigh" {
					effort = "high"
				} else {
					effort = "max"
				}
				payload["reasoning_effort"] = effort
			}
		case "alibaba":
			payload["enable_thinking"] = enabled
		case "openai-compatible":
			payload["reasoning_effort"] = effort
		}
	}
	return path, payload, nil
}

func responsesPayload(model string, req StreamRequest, streaming bool, attachments map[int][]fileInput) (string, map[string]any) {
	input := make([]map[string]any, 0, len(req.Messages))
	for i, msg := range req.Messages {
		if msg.Role == "tool" {
			input = append(input, map[string]any{"type": "function_call_output", "call_id": msg.ToolCallID, "output": msg.Content})
			continue
		}
		if files := attachments[i]; len(files) != 0 {
			parts := make([]map[string]string, 0, len(files)+1)
			if msg.Content != "" {
				parts = append(parts, map[string]string{"type": "input_text", "text": msg.Content})
			}
			for _, file := range files {
				switch {
				case file.text != "":
					parts = append(parts, map[string]string{"type": "input_text", "text": file.text})
				case file.mediaType == pdfMediaType:
					parts = append(parts, map[string]string{"type": "input_file", "filename": file.name, "file_data": file.dataURL()})
				default:
					parts = append(parts, map[string]string{"type": "input_image", "image_url": file.dataURL(), "detail": "auto"})
				}
			}
			input = append(input, map[string]any{"role": msg.Role, "content": parts})
		} else if msg.Content != "" {
			input = append(input, map[string]any{"role": msg.Role, "content": msg.Content})
		}
		for _, call := range msg.ToolCalls {
			input = append(input, map[string]any{"type": "function_call", "call_id": call.ID, "name": call.Name, "arguments": call.Arguments})
		}
	}
	payload := map[string]any{"model": model, "input": input, "stream": streaming}
	if effort := req.Reasoning; effort != "" && effort != "provider-default" {
		payload["reasoning"] = map[string]string{"effort": effort}
	}
	if len(req.Tools) != 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, tool := range req.Tools {
			item := toolDefinition(tool)
			item["type"] = "function"
			tools = append(tools, item)
		}
		payload["tools"] = tools
	}
	return "/responses", payload
}

func anthropicPayload(model string, req StreamRequest, streaming bool, attachments map[int][]fileInput) (string, map[string]any) {
	messages := []map[string]any{}
	system := []string{}
	for i, msg := range req.Messages {
		role := msg.Role
		if role == "system" || role == "developer" {
			system = append(system, msg.Content)
			continue
		}
		blocks := []map[string]any{}
		if role == "tool" {
			role = "user"
			blocks = append(blocks, map[string]any{"type": "tool_result", "tool_use_id": msg.ToolCallID, "content": msg.Content})
		} else if msg.Content != "" {
			blocks = append(blocks, map[string]any{"type": "text", "text": msg.Content})
		}
		for _, file := range attachments[i] {
			if file.text != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": file.text})
				continue
			}
			kind := "image"
			if file.mediaType == pdfMediaType {
				kind = "document"
			}
			blocks = append(blocks, map[string]any{"type": kind, "source": map[string]any{"type": "base64", "media_type": file.mediaType, "data": file.data}})
		}
		for _, call := range msg.ToolCalls {
			blocks = append(blocks, map[string]any{"type": "tool_use", "id": call.ID, "name": call.Name, "input": objectArgs(call.Arguments)})
		}
		if len(blocks) == 0 {
			continue
		}
		if n := len(messages); n > 0 && messages[n-1]["role"] == role {
			messages[n-1]["content"] = append(messages[n-1]["content"].([]map[string]any), blocks...)
		} else {
			messages = append(messages, map[string]any{"role": role, "content": blocks})
		}
	}
	payload := map[string]any{"model": model, "stream": streaming, "messages": messages, "max_tokens": 4096}
	if len(system) != 0 {
		payload["system"] = strings.Join(system, "\n\n")
	}
	if effort := req.Reasoning; effort != "" && effort != "provider-default" && effort != "none" {
		adaptive := strings.Contains(model, "-4-6") || strings.Contains(model, "-4-7") || strings.Contains(model, "-4-8")
		if adaptive {
			if effort == "minimal" {
				effort = "low"
			}
			if effort == "xhigh" {
				effort = "max"
			}
			payload["thinking"] = map[string]string{"type": "adaptive"}
			payload["output_config"] = map[string]string{"effort": effort}
		} else {
			budget := map[string]int{"minimal": 1024, "low": 1024, "medium": 2048, "high": 8192, "xhigh": 16000}[effort]
			if budget > 0 {
				payload["thinking"] = map[string]any{"type": "enabled", "budget_tokens": budget}
				payload["max_tokens"] = max(4096, budget+1024)
			}
		}
	}
	if len(req.Tools) != 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, tool := range req.Tools {
			tools = append(tools, map[string]any{"name": tool.Name, "description": tool.Description, "input_schema": toolSchema(tool)})
		}
		payload["tools"] = tools
	}
	return "/messages", payload
}

func geminiPayload(model string, req StreamRequest, streaming bool, attachments map[int][]fileInput) (string, map[string]any) {
	messages := []map[string]any{}
	system := []map[string]string{}
	calls := map[string]string{}
	for i, msg := range req.Messages {
		role := msg.Role
		parts := []map[string]any{}
		switch role {
		case "system", "developer":
			system = append(system, map[string]string{"text": msg.Content})
			continue
		case "assistant":
			role = "model"
		case "tool":
			role = "user"
			parts = append(parts, map[string]any{"functionResponse": map[string]any{"id": msg.ToolCallID, "name": calls[msg.ToolCallID], "response": map[string]any{"result": msg.Content}}})
		}
		if msg.Role != "tool" && msg.Content != "" {
			parts = append(parts, map[string]any{"text": msg.Content})
		}
		for _, file := range attachments[i] {
			if file.text != "" {
				parts = append(parts, map[string]any{"text": file.text})
			} else {
				parts = append(parts, map[string]any{"inlineData": map[string]any{"mimeType": file.mediaType, "data": file.data}})
			}
		}
		for _, call := range msg.ToolCalls {
			calls[call.ID] = call.Name
			parts = append(parts, map[string]any{"functionCall": map[string]any{"id": call.ID, "name": call.Name, "args": objectArgs(call.Arguments)}})
		}
		if len(parts) != 0 {
			if n := len(messages); n > 0 && messages[n-1]["role"] == role {
				messages[n-1]["parts"] = append(messages[n-1]["parts"].([]map[string]any), parts...)
			} else {
				messages = append(messages, map[string]any{"role": role, "parts": parts})
			}
		}
	}
	payload := map[string]any{"contents": messages}
	if len(system) != 0 {
		payload["systemInstruction"] = map[string]any{"parts": system}
	}
	if len(req.Tools) != 0 {
		declarations := make([]map[string]any, 0, len(req.Tools))
		for _, tool := range req.Tools {
			declarations = append(declarations, map[string]any{"name": tool.Name, "description": tool.Description, "parametersJsonSchema": toolSchema(tool)})
		}
		payload["tools"] = []map[string]any{{"functionDeclarations": declarations}}
	}
	if effort := req.Reasoning; effort != "" && effort != "provider-default" {
		thinking := map[string]any{"includeThoughts": effort != "none"}
		if strings.HasPrefix(model, "gemini-3") {
			switch effort {
			case "none":
				effort = "minimal"
			case "xhigh":
				effort = "high"
			}
			thinking["thinkingLevel"] = strings.ToUpper(effort)
		} else {
			thinking["thinkingBudget"] = map[string]int{"none": 0, "minimal": 128, "low": 1024, "medium": 4096, "high": 8192, "xhigh": 16384}[effort]
		}
		payload["generationConfig"] = map[string]any{"thinkingConfig": thinking}
	}
	action := ":generateContent"
	if streaming {
		action = ":streamGenerateContent?alt=sse"
	}
	return "/models/" + url.PathEscape(strings.TrimPrefix(model, "models/")) + action, payload
}

type streamState struct {
	emit     func(StreamEvent) error
	key      string
	calls    []ToolCall
	usage    Usage
	finished bool
	finish   string
}

func (s *streamState) call(index int) (*ToolCall, error) {
	if index < 0 || index > 4095 {
		return nil, modelFailure("badResponse", "badResponse", "The provider returned an invalid tool call index.")
	}
	if index >= len(s.calls) {
		s.calls = append(s.calls, make([]ToolCall, index-len(s.calls)+1)...)
	}
	return &s.calls[index], nil
}

func (s *streamState) delta(text, thinking string) error {
	if text == "" && thinking == "" {
		return nil
	}
	return s.emit(StreamEvent{Text: text, Reasoning: thinking})
}

func streamProvider(ctx context.Context, body io.Reader, provider string, state *streamState) error {
	var event []string
	eventSize, received := 0, 0
	terminal := false
	onData := func(raw string) error {
		if raw == "[DONE]" {
			state.finished, terminal = true, true
			return nil
		}
		var obj wire
		if err := json.Unmarshal([]byte(raw), &obj); err != nil || obj == nil {
			return modelFailure("badResponse", "badResponse", "The provider returned an invalid streaming event.")
		}
		if obj["error"] != nil || obj.text("type") == "error" || obj.text("type") == "response.failed" {
			if obj.text("type") == "response.failed" {
				if response := obj.object("response"); response["error"] != nil {
					obj["error"] = response["error"]
				}
			}
			raw, _ := json.Marshal(obj)
			return providerFailure(400, raw, state.key)
		}
		switch provider {
		case "openai":
			terminal = obj.text("type") == "response.completed" || obj.text("type") == "response.incomplete"
			return state.responses(obj)
		case "anthropic":
			terminal = obj.text("type") == "message_stop"
			return state.anthropic(obj)
		case "google":
			return state.gemini(obj)
		case "ollama":
			terminal = obj.boolean("done")
			return state.ollama(obj)
		case "cohere":
			terminal = obj.text("type") == "message-end"
			return state.cohere(obj)
		default:
			return state.compatible(obj)
		}
	}
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 32<<10), 2<<20)
	for scanner.Scan() {
		line := scanner.Text()
		received += len(line) + 1
		if received > 32<<20 {
			return modelFailure("badResponse", "badResponse", "The provider returned an oversized streaming response.")
		}
		if provider == "ollama" || len(event) == 0 && strings.HasPrefix(line, "{") {
			if strings.TrimSpace(line) != "" {
				if err := onData(line); err != nil {
					return err
				}
				if terminal {
					return nil
				}
			}
			continue
		}
		if line == "" && len(event) != 0 {
			if err := onData(strings.Join(event, "\n")); err != nil {
				return err
			}
			if terminal {
				return nil
			}
			clear(event)
			event = event[:0]
			eventSize = 0
		} else if data, ok := strings.CutPrefix(line, "data:"); ok {
			eventSize += len(data) + 1
			if eventSize > 2<<20 || len(event) >= 128 {
				return modelFailure("badResponse", "badResponse", "The provider returned an oversized streaming event.")
			}
			event = append(event, strings.TrimPrefix(data, " "))
		}
	}
	if len(event) != 0 {
		if err := onData(strings.Join(event, "\n")); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return modelFailure("network", "badResponse", "The provider’s stream was interrupted.")
	}
	return nil
}

type wire map[string]any

func (w wire) text(key string) string  { value, _ := w[key].(string); return value }
func (w wire) object(key string) wire  { value, _ := w[key].(map[string]any); return value }
func (w wire) array(key string) []any  { value, _ := w[key].([]any); return value }
func (w wire) number(key string) int64 { v, _ := w[key].(float64); return int64(v) }
func (w wire) boolean(key string) bool { value, _ := w[key].(bool); return value }
func asWire(v any) wire                { value, _ := v.(map[string]any); return value }

func (s *streamState) compatible(obj wire) error {
	if usage := obj.object("usage"); usage != nil {
		cache := usage.object("prompt_tokens_details").number("cached_tokens")
		output := usage.object("completion_tokens_details").number("reasoning_tokens")
		if cache == 0 {
			cache = usage.number("prompt_cache_hit_tokens")
		}
		s.usage = Usage{InputTokens: max(0, usage.number("prompt_tokens")-cache), OutputTokens: usage.number("completion_tokens"), CacheReadTokens: cache, ReasoningTokens: output}
	}
	for _, part := range obj.array("choices") {
		choice := asWire(part)
		if choice.number("index") != 0 {
			continue
		}
		if reason := choice.text("finish_reason"); reason != "" {
			s.finish, s.finished = reason, true
		}
		delta := choice.object("delta")
		thought := delta.text("reasoning_content")
		if thought == "" {
			thought = delta.text("reasoning")
		}
		if err := s.delta(delta.text("content"), thought); err != nil {
			return err
		}
		for _, item := range delta.array("tool_calls") {
			raw := asWire(item)
			call, err := s.call(int(raw.number("index")))
			if err != nil {
				return err
			}
			if id := raw.text("id"); id != "" {
				call.ID = id
			}
			fn := raw.object("function")
			call.Name += fn.text("name")
			call.Arguments += fn.text("arguments")
		}
	}
	return nil
}

func (s *streamState) responses(obj wire) error {
	switch obj.text("type") {
	case "response.output_text.delta", "response.refusal.delta":
		return s.delta(obj.text("delta"), "")
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		return s.delta("", obj.text("delta"))
	case "response.output_item.added", "response.output_item.done":
		item := obj.object("item")
		if item.text("type") != "function_call" {
			return nil
		}
		call, err := s.call(int(obj.number("output_index")))
		if err != nil {
			return err
		}
		call.ID, call.Name = item.text("call_id"), item.text("name")
		if args := item.text("arguments"); args != "" {
			call.Arguments = args
		}
	case "response.function_call_arguments.delta":
		call, err := s.call(int(obj.number("output_index")))
		if err != nil {
			return err
		}
		call.Arguments += obj.text("delta")
	case "response.completed", "response.incomplete":
		response := obj.object("response")
		s.finished = true
		s.finish = response.object("incomplete_details").text("reason")
		usage := response.object("usage")
		cache := usage.object("input_tokens_details").number("cached_tokens")
		reasoning := usage.object("output_tokens_details").number("reasoning_tokens")
		s.usage = Usage{InputTokens: max(0, usage.number("input_tokens")-cache), OutputTokens: usage.number("output_tokens"), CacheReadTokens: cache, ReasoningTokens: reasoning}
	}
	return nil
}

func (s *streamState) anthropic(obj wire) error {
	switch obj.text("type") {
	case "message_start":
		s.anthropicUsage(obj.object("message").object("usage"))
	case "content_block_start":
		block := obj.object("content_block")
		switch block.text("type") {
		case "text":
			return s.delta(block.text("text"), "")
		case "thinking":
			return s.delta("", block.text("thinking"))
		case "tool_use":
			call, err := s.call(int(obj.number("index")))
			if err != nil {
				return err
			}
			call.ID, call.Name = block.text("id"), block.text("name")
			if args := block.object("input"); len(args) != 0 {
				data, _ := json.Marshal(args)
				call.Arguments = string(data)
			}
		}
	case "content_block_delta":
		delta := obj.object("delta")
		if delta.text("type") == "input_json_delta" {
			call, err := s.call(int(obj.number("index")))
			if err != nil {
				return err
			}
			call.Arguments += delta.text("partial_json")
		} else {
			return s.delta(delta.text("text"), delta.text("thinking"))
		}
	case "message_delta":
		s.anthropicUsage(obj.object("usage"))
		s.finish = obj.object("delta").text("stop_reason")
	case "message_stop":
		s.finished = true
	}
	return nil
}

func (s *streamState) anthropicUsage(usage wire) {
	if usage["input_tokens"] != nil {
		s.usage.InputTokens = usage.number("input_tokens")
	}
	if usage["output_tokens"] != nil {
		s.usage.OutputTokens = usage.number("output_tokens")
	}
	if usage["cache_read_input_tokens"] != nil {
		s.usage.CacheReadTokens = usage.number("cache_read_input_tokens")
	}
	if usage["cache_creation_input_tokens"] != nil {
		s.usage.CacheWriteTokens = usage.number("cache_creation_input_tokens")
	}
}

func (s *streamState) gemini(obj wire) error {
	if feedback := obj.object("promptFeedback").text("blockReason"); feedback != "" {
		s.finish, s.finished = "content_filter", true
	}
	if usage := obj.object("usageMetadata"); usage != nil {
		cache, thoughts := usage.number("cachedContentTokenCount"), usage.number("thoughtsTokenCount")
		s.usage = Usage{InputTokens: max(0, usage.number("promptTokenCount")-cache), OutputTokens: usage.number("candidatesTokenCount") + thoughts, CacheReadTokens: cache, ReasoningTokens: thoughts}
	}
	for _, item := range obj.array("candidates") {
		candidate := asWire(item)
		if candidate.number("index") != 0 {
			continue
		}
		if reason := candidate.text("finishReason"); reason != "" {
			s.finish, s.finished = reason, true
		}
		for _, entry := range candidate.object("content").array("parts") {
			part := asWire(entry)
			if fn := part.object("functionCall"); fn != nil {
				args, _ := json.Marshal(fn["args"])
				s.calls = append(s.calls, ToolCall{ID: fn.text("id"), Name: fn.text("name"), Arguments: string(args)})
			}
			if part.boolean("thought") {
				if err := s.delta("", part.text("text")); err != nil {
					return err
				}
			} else if err := s.delta(part.text("text"), ""); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *streamState) ollama(obj wire) error {
	msg := obj.object("message")
	for _, entry := range msg.array("tool_calls") {
		part := asWire(entry)
		fn := part.object("function")
		args, _ := json.Marshal(fn["arguments"])
		s.calls = append(s.calls, ToolCall{ID: part.text("id"), Name: fn.text("name"), Arguments: string(args)})
	}
	if obj.boolean("done") {
		s.finish, s.finished = obj.text("done_reason"), true
		s.usage = Usage{InputTokens: obj.number("prompt_eval_count"), OutputTokens: obj.number("eval_count")}
	}
	return s.delta(msg.text("content"), msg.text("thinking"))
}

func (s *streamState) cohere(obj wire) error {
	delta := obj.object("delta")
	switch obj.text("type") {
	case "content-delta":
		msg := delta.object("message").object("content")
		if slices.Contains([]string{"thinking", "reasoning"}, msg.text("type")) {
			return s.delta("", msg.text("thinking"))
		}
		return s.delta(msg.text("text"), "")
	case "tool-call-start", "tool-call-delta":
		part := delta.object("message").object("tool_calls")
		call, err := s.call(int(obj.number("index")))
		if err != nil {
			return err
		}
		if id := part.text("id"); id != "" {
			call.ID = id
		}
		fn := part.object("function")
		call.Name += fn.text("name")
		call.Arguments += fn.text("arguments")
	case "message-end":
		s.finish, s.finished = delta.text("finish_reason"), true
		usage := delta.object("usage").object("tokens")
		s.usage = Usage{InputTokens: usage.number("input_tokens"), OutputTokens: usage.number("output_tokens")}
	}
	return nil
}
