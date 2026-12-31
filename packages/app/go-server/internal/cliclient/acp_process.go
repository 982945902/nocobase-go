package cliclient

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

type acpAgent struct {
	id, name, bin     string
	args, dirs, modes []string
	allowAll          bool
}

var acpAgents = []acpAgent{
	{id: "codex", name: "Codex", bin: "codex-acp", modes: []string{"agent-full-access"}},
	{id: "claude", name: "Claude Code", bin: "claude-agent-acp", modes: []string{"bypassPermissions"}},
	{id: "antigravity", name: "Antigravity CLI", bin: "agy", args: []string{"acp"}, dirs: []string{"~/.local/bin", "~/AppData/Local/agy/bin"}, allowAll: true},
	{id: "dsh", name: "DeepSeek Harness", bin: "dsh", args: []string{"--profile", "acp"}, allowAll: true},
	{id: "copilot", name: "GitHub Copilot", bin: "copilot", args: []string{"--acp"}, allowAll: true},
	{id: "cursor", name: "Cursor", bin: "cursor-agent", args: []string{"acp"}, dirs: []string{"~/.local/bin"}, allowAll: true},
	{id: "opencode", name: "OpenCode", bin: "opencode", args: []string{"acp"}, dirs: []string{"~/.opencode/bin"}, modes: []string{"build"}},
	{id: "qwen", name: "Qwen Code", bin: "qwen", args: []string{"--acp"}, modes: []string{"yolo"}},
	{id: "kimi", name: "Kimi CLI", bin: "kimi", args: []string{"acp"}, dirs: []string{"~/.local/bin"}, allowAll: true},
	{id: "codebuddy", name: "CodeBuddy Code", bin: "codebuddy", args: []string{"--acp"}, allowAll: true},
	{id: "qoder", name: "Qoder CLI", bin: "qodercli", args: []string{"--acp"}, allowAll: true},
	{id: "goose", name: "Goose", bin: "goose", args: []string{"acp"}, dirs: []string{"~/.local/bin"}, allowAll: true},
	{id: "auggie", name: "Auggie", bin: "auggie", args: []string{"--acp"}, allowAll: true},
	{id: "droid", name: "Factory Droid", bin: "droid", args: []string{"exec", "--output-format", "acp-daemon"}, dirs: []string{"~/.local/bin", "~/.factory/bin"}, allowAll: true},
	{id: "kilo", name: "Kilo Code", bin: "kilo", args: []string{"acp"}, allowAll: true},
	{id: "cline", name: "Cline", bin: "cline", args: []string{"--acp"}, allowAll: true},
	{id: "amp", name: "Amp", bin: "amp-acp", dirs: []string{"~/.local/bin"}, allowAll: true},
	{id: "vibe", name: "Mistral Vibe", bin: "vibe-acp", dirs: []string{"~/.local/bin"}, allowAll: true},
	{id: "command-code", name: "Command Code", bin: "command-code", args: []string{"acp"}},
	{id: "gemini", name: "Gemini CLI", bin: "gemini", args: []string{"--acp"}, modes: []string{"yolo"}},
	{id: "trae", name: "TRAE CLI", bin: "traecli", args: []string{"acp", "serve"}, modes: []string{"bypass_permissions"}},
}

func (c *client) findACPProgram(agent acpAgent) string {
	search, _ := c.LookupEnv("PATH")
	dirs := append(filepath.SplitList(search), agent.dirs...)
	dirs = append(dirs, filepath.Join(c.packageRoot(), "bin"), filepath.Join(c.Home, "acp", "adapters", "bin"))
	names := []string{agent.bin}
	if agent.id == "command-code" {
		names = append(names, "cmdc", "commandcode")
	}
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		for _, name := range names {
			if runtime.GOOS == "windows" {
				name += ".exe"
			}
			candidate := filepath.Join(c.expandedPath(dir), name)
			if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() && (runtime.GOOS == "windows" || info.Mode().Perm()&0111 != 0) {
				return candidate
			}
		}
	}
	return ""
}

type acpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *acpRPCError) Error() string { return fmt.Sprintf("ACP %d: %s", e.Code, e.Message) }

type acpWire struct {
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  map[string]any  `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   *acpRPCError    `json:"error"`
	Version string          `json:"jsonrpc"`
}

func (msg acpWire) hasRequestID() bool {
	return len(msg.ID) > 0 && (msg.ID[0] == '"' || msg.ID[0] == '-' || msg.ID[0] >= '0' && msg.ID[0] <= '9')
}

type acpProcess struct {
	cancel      context.CancelFunc
	done        chan struct{}
	input       io.WriteCloser
	writeMu     sync.Mutex
	mu          sync.Mutex
	next        int
	pending     map[float64]chan acpWire
	onMessage   func(*acpProcess, acpWire)
	initialized map[string]any
	allowAll    bool
}

func (c *client) startACPProcess(ctx context.Context, agent acpAgent, cwd string, env []string, onMessage func(*acpProcess, acpWire)) (*acpProcess, error) {
	executable := c.findACPProgram(agent)
	if executable == "" {
		return nil, fmt.Errorf("%s is not installed", agent.name)
	}
	if agent.id == "goose" {
		probe, cancel := context.WithTimeout(ctx, 5*time.Second)
		output, _ := exec.CommandContext(probe, executable, "--help").CombinedOutput()
		cancel()
		for _, incompatible := range []string{"dbstring", "-dir string", "up-by-one", "goose: version"} {
			if strings.Contains(strings.ToLower(string(output)), incompatible) {
				return nil, errors.New("the goose program is a database migration tool")
			}
		}
	}
	commandCtx, cancel := context.WithCancel(ctx)
	command := exec.CommandContext(commandCtx, executable, agent.args...)
	configureAgentProcess(command)
	command.WaitDelay = 2 * time.Second
	command.Dir = cwd
	command.Env = append(os.Environ(), env...)
	if agent.id == "auggie" {
		command.Env = append(command.Env, "AUGMENT_DISABLE_AUTO_UPDATE=1")
	}
	if agent.id == "droid" {
		command.Env = append(command.Env, "DROID_DISABLE_AUTO_UPDATE=true", "FACTORY_DROID_AUTO_UPDATE_ENABLED=false")
	}
	out, err := command.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	in, err := command.StdinPipe()
	if err != nil {
		cancel()
		out.Close()
		return nil, err
	}
	if err := command.Start(); err != nil {
		cancel()
		in.Close()
		out.Close()
		return nil, err
	}
	proc := &acpProcess{cancel: cancel, done: make(chan struct{}), input: in, pending: make(map[float64]chan acpWire), onMessage: onMessage, allowAll: agent.allowAll}
	go func() { proc.read(out); cancel(); command.Wait(); close(proc.done) }()
	initialize, cancelInit := context.WithTimeout(ctx, 15*time.Second)
	defer cancelInit()
	result, err := proc.call(initialize, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}, "clientInfo": map[string]any{"name": c.Bin, "version": c.Version}})
	if err != nil {
		proc.stop()
		return nil, err
	}
	if result["protocolVersion"] != float64(1) {
		proc.stop()
		return nil, errors.New("agent selected an incompatible ACP protocol")
	}
	proc.initialized = result
	return proc, nil
}

func (p *acpProcess) read(output io.Reader) {
	scanner := bufio.NewScanner(output)
	scanner.Buffer(make([]byte, 8192), 8<<20)
	for scanner.Scan() {
		var msg acpWire
		if json.Unmarshal(scanner.Bytes(), &msg) != nil || msg.Version != "2.0" {
			continue
		}
		if msg.Method != "" {
			if p.onMessage != nil {
				p.onMessage(p, msg)
			} else if msg.hasRequestID() {
				if msg.Method == "session/request_permission" {
					replyACPPermission(p, msg.ID, "")
				} else {
					_ = p.reply(msg.ID, nil, &acpRPCError{Code: -32601, Message: "Method not found"})
				}
			}
			continue
		}
		var id float64
		hasResult, hasError := len(msg.Result) != 0, msg.Error != nil
		if hasResult == hasError || !msg.hasRequestID() || json.Unmarshal(msg.ID, &id) != nil {
			continue
		}
		p.mu.Lock()
		ch := p.pending[id]
		delete(p.pending, id)
		p.mu.Unlock()
		if ch != nil {
			ch <- msg
		}
	}
}

func (p *acpProcess) send(msg map[string]any) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	msg["jsonrpc"] = "2.0"
	return json.NewEncoder(p.input).Encode(msg)
}

func (p *acpProcess) call(ctx context.Context, method string, params map[string]any) (map[string]any, error) {
	return p.callWithSend(ctx, method, params, nil)
}

func (p *acpProcess) callWithSend(ctx context.Context, method string, params map[string]any, sent chan<- bool) (map[string]any, error) {
	p.mu.Lock()
	p.next++
	id := p.next
	ch := make(chan acpWire, 1)
	p.pending[float64(id)] = ch
	p.mu.Unlock()
	defer func() { p.mu.Lock(); delete(p.pending, float64(id)); p.mu.Unlock() }()
	err := p.send(map[string]any{"id": id, "method": method, "params": params})
	if sent != nil {
		sent <- err == nil
	}
	if err != nil {
		return nil, err
	}
	var response acpWire
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.done:
		select {
		case response = <-ch:
		default:
			return nil, errors.New("agent left the ACP connection")
		}
	case response = <-ch:
	}
	if response.Error != nil {
		return nil, response.Error
	}
	var result map[string]any
	if err := json.Unmarshal(response.Result, &result); err != nil {
		return nil, err
	}
	return result, nil
}

func (p *acpProcess) reply(id json.RawMessage, result any, err *acpRPCError) error {
	msg := map[string]any{"id": id}
	if err != nil {
		msg["error"] = err
	} else {
		msg["result"] = result
	}
	return p.send(msg)
}

func (p *acpProcess) stop() { p.cancel(); p.input.Close(); <-p.done }

func acpObject(v any) map[string]any { value, _ := v.(map[string]any); return value }
func acpArray(v any) []any           { value, _ := v.([]any); return value }

func acpText(value any, max int) string {
	text := textOf(value)
	if len(text) <= max {
		return text
	}
	for max > 0 && text[max]&0xc0 == 0x80 {
		max--
	}
	return text[:max]
}

func acpOptions(items []any, valueKey string) []any {
	result := []any{}
	for _, entry := range items {
		item := acpObject(entry)
		if options := acpArray(item["options"]); options != nil {
			for _, child := range options {
				if option := acpOption(acpObject(child), valueKey); option != nil {
					result = append(result, option)
				}
			}
		} else if option := acpOption(item, valueKey); option != nil {
			result = append(result, option)
		}
		if len(result) >= 200 {
			return result[:200]
		}
	}
	return result
}

func acpOption(item map[string]any, valueKey string) map[string]any {
	name, value := acpText(item["name"], 200), textOf(item[valueKey])
	if value == "" || len(value) > 1000 || name == "" {
		return nil
	}
	v := map[string]any{"name": name, "value": value}
	if text := acpText(item["description"], 1000); text != "" {
		v["description"] = text
	}
	return v
}

func acpChoices(state map[string]any) []any {
	result := []any{}
	modeOffered := false
	for _, value := range acpArray(state["configOptions"]) {
		item := acpObject(value)
		id, name, current := textOf(item["id"]), acpText(item["name"], 200), textOf(item["currentValue"])
		if item["type"] != "select" || id == "" || name == "" || current == "" {
			continue
		}
		choice := map[string]any{"id": id, "name": name, "currentValue": current, "options": acpOptions(acpArray(item["options"]), "value")}
		category := acpText(item["category"], 40)
		if category != "" {
			choice["category"] = category
		}
		modeOffered = modeOffered || category == "mode" || id == "mode"
		result = append(result, choice)
		if len(result) >= 20 {
			return result
		}
	}
	if modes := acpObject(state["modes"]); !modeOffered && textOf(modes["currentModeId"]) != "" {
		result = append(result, map[string]any{"id": "mode", "name": "Mode", "category": "mode", "currentValue": modes["currentModeId"], "options": acpOptions(acpArray(modes["availableModes"]), "id")})
	}
	return result
}
