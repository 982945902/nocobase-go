package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const maxPluginLine = 256 << 10
const maxEventText = 16 << 10

type pluginCommand struct {
	OutputBlocks   bool            `json:"outputBlocks,omitempty"`
	Type           string          `json:"type"`
	Version        int             `json:"version,omitempty"`
	RunID          string          `json:"runId,omitempty"`
	Tool           string          `json:"tool,omitempty"`
	Model          string          `json:"model,omitempty"`
	Effort         string          `json:"effort,omitempty"`
	SessionScope   string          `json:"sessionScope,omitempty"`
	StrictSession  bool            `json:"strictSession,omitempty"`
	ReadOnly       bool            `json:"readOnly,omitempty"`
	WorkDir        string          `json:"workDir,omitempty"`
	Prompt         *Prompt         `json:"prompt,omitempty"`
	Policy         json.RawMessage `json:"policy,omitempty"`
	SkillsDir      string          `json:"skillsDir,omitempty"`
	CredentialFile string          `json:"credentialFile,omitempty"`
	Inputs         []Input         `json:"inputs,omitempty"`
}

type pluginMessage struct {
	Type      string   `json:"type"`
	Event     *event   `json:"event,omitempty"`
	InputIDs  []string `json:"inputIds,omitempty"`
	Summary   string   `json:"summary,omitempty"`
	SessionID string   `json:"sessionId,omitempty"`
	Reason    string   `json:"reason,omitempty"`
	Usage     []any    `json:"usage,omitempty"`
}

type event struct {
	hasContent bool
	Seq        int    `json:"seq"`
	At         string `json:"at"`
	Type       string `json:"type"`
	Tool       string `json:"tool,omitempty"`
	Content    string `json:"content,omitempty"`
	Output     string `json:"output,omitempty"`
	Truncated  bool   `json:"truncated,omitempty"`
	Meta       fields `json:"meta,omitempty"`
}

type pluginProcess struct {
	send      chan<- pluginCommand
	messages  <-chan pluginMessage
	sendError <-chan error
	done      <-chan error
	stop      func()
}

func startPlugin(ctx context.Context, p Plugin, w *workspace, guard *os.File) (_ *pluginProcess, retErr error) {
	if err := w.checkDirectories(); err != nil {
		return nil, err
	}
	input, writeInput, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer input.Close()
	defer func() {
		if retErr != nil {
			writeInput.Close()
		}
	}()
	readOutput, output, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer output.Close()
	defer func() {
		if retErr != nil {
			readOutput.Close()
		}
	}()
	ctx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(ctx, p.Path, p.Args...)
	cmd.Dir = w.cwd()
	if os.PathSeparator == '/' {
		cmd.ExtraFiles = []*os.File{guard, w.lock}
	}
	cmd.Env = w.env
	cmd.Stdin = input
	cmd.Stdout = output
	// Output is accepted only via the structured stdout channel; stderr may contain secrets.
	kill := configureProcess(cmd)
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	send := make(chan pluginCommand)
	messages := make(chan pluginMessage, 8)
	sendError := make(chan error, 1)
	done := make(chan error, 1)
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	stop := func() { cancel(); writeInput.Close(); readOutput.Close() }
	go func() {
		defer writeInput.Close()
		enc := json.NewEncoder(writeInput)
		for {
			select {
			case <-ctx.Done():
				return
			case message := <-send:
				if err := enc.Encode(message); err != nil {
					if ctx.Err() == nil {
						sendError <- err
					}
					return
				}
			}
		}
	}()
	go func() {
		defer close(messages)
		defer readOutput.Close()
		scanner := bufio.NewScanner(readOutput)
		scanner.Buffer(make([]byte, 4096), maxPluginLine)
		var protocolErr error
		for scanner.Scan() {
			var message pluginMessage
			if json.Unmarshal(scanner.Bytes(), &message) != nil {
				protocolErr = errors.New("plugin returned invalid JSON")
				break
			}
			select {
			case messages <- message:
			case <-ctx.Done():
				protocolErr = ctx.Err()
			}
			if protocolErr != nil {
				break
			}
		}
		if protocolErr == nil {
			protocolErr = scanner.Err()
		}
		if protocolErr != nil {
			_ = kill()
		}
		// Let the worker consume the final result even when stdout reaches EOF first.
		closeWait := time.NewTimer(2 * time.Second)
		defer closeWait.Stop()
		var waitErr error
		select {
		case waitErr = <-waited:
		case <-closeWait.C:
			_ = kill()
			waitErr = <-waited
		}
		_ = kill() // Terminate any children left in the plugin's process group.
		if protocolErr != nil {
			waitErr = protocolErr
		}
		done <- waitErr
	}()
	return &pluginProcess{send: send, messages: messages, sendError: sendError, done: done, stop: stop}, nil
}

func redactor(secrets []string) *strings.Replacer {
	// Prefer the longest match and do not redact replacement text again.
	slices.SortFunc(secrets, func(a, b string) int { return len(b) - len(a) })
	pairs := make([]string, 0, 2*len(secrets)+2)
	for _, secret := range secrets {
		if secret != "" {
			pairs = append(pairs, secret, "[redacted]")
		}
	}
	pairs = append(pairs, "\x00", "")
	return strings.NewReplacer(pairs...)
}

func truncate(text string, n int) (string, bool) {
	if len(text) <= n {
		return text, false
	}
	for !utf8.RuneStart(text[n]) {
		n--
	}
	return text[:n], true
}

func sanitizeEvent(e event, seq int, redact *strings.Replacer) (event, bool) {
	switch e.Type {
	case "text", "thinking", "toolUse", "toolResult", "permission", "status", "error", "usage":
	default:
		return event{}, false
	}
	e.Seq = seq
	e.At = stamp()
	var contentCut, outputCut bool
	e.Tool, _ = truncate(redact.Replace(e.Tool), 200)
	e.Content, contentCut = truncate(redact.Replace(e.Content), maxEventText)
	e.Output, outputCut = truncate(redact.Replace(e.Output), maxEventText)
	e.Truncated = e.Truncated || contentCut || outputCut
	// Only the runner creates event metadata that changes server-side state.
	switch e.Type {
	case "usage":
		usage, ok := pluginUsage(e.Meta["usage"], redact)
		if !ok {
			return event{}, false
		}
		e.Meta = fields{"usage": usage}
	case "status":
		e.Meta = pluginEffort(e.Meta, redact)
	default:
		e.Meta = nil
	}
	return e, true
}
