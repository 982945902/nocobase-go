package online

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/interp"
	"mvdan.cc/sh/v3/syntax"
)

const (
	shellDeadline    = 10 * time.Second
	shellOutputLimit = 1 << 20
	maxShellInput    = 32 << 10
	modelOutputLimit = 24000
)

func (e *Execution) BashTool() Tool {
	return Tool{Name: "bash", Validate: singleString("command"), Execute: func(ctx context.Context, args map[string]any) (any, error) {
		command := args["command"].(string)
		if len(command) > maxShellInput {
			return nil, fs.ErrInvalid
		}
		deadline, cancel := context.WithTimeout(ctx, shellDeadline)
		defer cancel()
		resources, err := e.prepare()
		if err != nil {
			return nil, err
		}
		select {
		case resources.queue <- struct{}{}:
			defer func() { <-resources.queue }()
		case <-deadline.Done():
			return nil, deadline.Err()
		}
		return e.runShell(deadline, resources, command)
	}}
}

func (e *Execution) runShell(ctx context.Context, sandbox *sandbox, command string) (ToolResult, error) {
	file, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil {
		return shellFailure("Invalid shell syntax."), nil
	}
	nodes := 0
	valid := true
	syntax.Walk(file, func(node syntax.Node) bool {
		if node == nil {
			return true
		}
		nodes++
		switch n := node.(type) {
		case *syntax.Stmt:
			valid = valid && !n.Background && !n.Coprocess
		case *syntax.ProcSubst, *syntax.FuncDecl:
			valid = false
		}
		return valid && nodes < 4096
	})
	if !valid || nodes >= 4096 {
		return shellFailure("This shell operation is unavailable in the sandbox."), nil
	}
	work, cancel := context.WithCancel(ctx)
	defer cancel()
	var stdout, stderr shellBuffer
	var calls atomic.Int32
	var output atomic.Int64
	stdout.cancel, stderr.cancel = cancel, cancel
	stdout.total, stderr.total = &output, &output
	v := sandbox.files
	runner, err := interp.New(
		func(r *interp.Runner) error { r.Dir = "/tmp"; return nil },
		interp.Env(expand.ListEnviron("HOME=/tmp", "TMPDIR=/tmp", "PATH=", "UID=1000", "EUID=1000", "GID=1000")),
		interp.StdIO(nil, &stdout, &stderr),
		interp.StatHandler(v.stat), interp.OpenHandler(v.open), interp.ReadDirHandler2(v.dir), interp.AccessHandler(v.access),
		interp.ProcSubstHandler(func(context.Context, syntax.ProcOperator) (*interp.ProcSubstFile, error) {
			return nil, fs.ErrPermission
		}),
		interp.CallHandler(func(ctx context.Context, args []string) ([]string, error) {
			if calls.Add(1) > 4096 {
				cancel()
				return nil, errors.New("sandbox command limit reached")
			}
			if len(args) == 0 {
				return args, nil
			}
			switch args[0] {
			case "eval", "source", ".", "exec", "builtin", "hash", "trap", "alias", "kill", "enable", "ulimit":
				return nil, errors.New("this shell builtin is unavailable in the sandbox")
			case "pwd":
				return []string{"pwd"}, nil
			case "command", "type":
				return append([]string{"__virtual_lookup"}, args...), nil
			}
			return args, nil
		}),
		interp.ExecHandler(func(ctx context.Context, argv []string) error { return e.shellCommand(ctx, v, argv) }),
	)
	if err != nil {
		return ToolResult{}, err
	}
	err = runner.Run(work, file)
	runner.WaitBackground()
	if ctx.Err() != nil {
		return ToolResult{}, ctx.Err()
	}
	if work.Err() != nil {
		return shellFailure("Sandbox command or output limit reached."), nil
	}
	code := 0
	if status, ok := interp.IsExitStatus(err); ok {
		code = int(status)
	} else if err != nil {
		return shellFailure("The shell command stopped at a refused operation."), nil
	}
	result := fmt.Sprintf("exit code %d", code)
	if value := strings.TrimSuffix(stdout.String(), "\n"); value != "" {
		result += "\n" + value
	}
	if value := strings.TrimSuffix(stderr.String(), "\n"); value != "" {
		result += "\n[stderr]\n" + value
	}
	return ToolResult{OK: code == 0, Output: clipOutput(result), ExitCode: code}, nil
}

func shellFailure(message string) ToolResult {
	return ToolResult{Output: "exit code 1\n[stderr]\n" + message, ExitCode: 1}
}

func clipOutput(s string) string {
	if len(s) <= modelOutputLimit {
		return s
	}
	limit := modelOutputLimit
	for !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit] + "\n[Output truncated]"
}

type shellBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
	total  *atomic.Int64
	cancel context.CancelFunc
}

func (b *shellBuffer) Write(data []byte) (int, error) {
	if b.total.Add(int64(len(data))) > shellOutputLimit {
		b.cancel()
		return 0, io.ErrShortWrite
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(data)
}

func (b *shellBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}
