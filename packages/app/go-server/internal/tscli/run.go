package tscli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/script"
)

type result struct {
	Code     int      `json:"code"`
	Stdout   string   `json:"stdout"`
	Stderr   string   `json:"stderr"`
	Topic    string   `json:"topic"`
	Commands []string `json:"commands"`
	Error    string   `json:"error"`
	Ready    bool     `json:"ready"`
}

// Run executes a packaged CLI, receiving the topic as the first argument.
// Command failures return an exit code. Loading and runtime failures return an error.
func Run(ctx context.Context, filename string, args []string, stdout, stderr io.Writer) (int, error) {
	return run(ctx, filename, args, stdout, stderr, nil)
}

// RunWithRoot supplies the command with the readonly application context for root.
func RunWithRoot(ctx context.Context, root, filename string, args []string, stdout, stderr io.Writer) (int, error) {
	return RunWithHost(ctx, root, filename, args, stdout, stderr, nil)
}

// RunWithHost grants the given service factories to this command invocation.
func RunWithHost(ctx context.Context, root, filename string, args []string, stdout, stderr io.Writer, services map[string]ServiceFactory) (int, error) {
	return runWithHost(ctx, root, filename, args, stdout, stderr, services, nil)
}

// RunWithLifecycle grants an explicitly selected deployment command permission to start the application.
func RunWithLifecycle(ctx context.Context, root, filename string, args []string, stdout, stderr io.Writer, start ApplicationStarter) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return runWithHost(ctx, root, filename, args, stdout, stderr, nil, start)
}

func runWithHost(ctx context.Context, root, filename string, args []string, stdout, stderr io.Writer, services map[string]ServiceFactory, start ApplicationStarter) (code int, err error) {
	host, err := newCommandHost(root, services)
	if err != nil {
		return 1, err
	}
	host.startApp = start
	defer func() { err = errors.Join(err, host.close(ctx)) }()
	return run(ctx, filename, args, stdout, stderr, host)
}

func run(ctx context.Context, filename string, args []string, stdout, stderr io.Writer, host *commandHost) (int, error) {
	if err := ctx.Err(); err != nil {
		return 1, err
	}
	source, err := os.ReadFile(filename)
	if err != nil {
		return 1, err
	}
	out, err := invoke(ctx, filename, source, args, false, host)
	if err != nil {
		return 1, err
	}
	if _, err := io.WriteString(stdout, out.Stdout); err != nil {
		return 1, err
	}
	if _, err := io.WriteString(stderr, out.Stderr); err != nil {
		return 1, err
	}
	return out.Code, nil
}

// Commands returns the deployed topic and command keys. An empty key denotes a root command.
func Commands(ctx context.Context, filename string) (string, []string, error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	source, err := os.ReadFile(filename)
	if err != nil {
		return "", nil, err
	}
	out, err := invoke(ctx, filename, source, nil, true, nil)
	return out.Topic, out.Commands, err
}

func invoke(ctx context.Context, name string, source []byte, args []string, metadata bool, host *commandHost) (result, error) {
	var out result
	program, err := (moe.Compiler{}).Compile(name, string(source), "dispatch")
	if err != nil {
		return out, fmt.Errorf("compile CLI bundle %s: %w", name, err)
	}
	input, err := json.Marshal(struct {
		Args     []string `json:"args"`
		Metadata bool     `json:"metadata"`
		Root     string   `json:"root,omitempty"`
	}{args, metadata, host.rootDir()})
	if err != nil {
		return out, err
	}
	var data json.RawMessage
	if host == nil {
		data, err = program.Call(ctx, input)
	} else {
		instantiator, ok := program.(script.HostInstantiator)
		if !ok {
			return out, fmt.Errorf("CLI runtime does not support application capabilities")
		}
		instance, instantiateErr := instantiator.InstantiateWithHost(ctx, host.call)
		if instantiateErr != nil {
			return out, fmt.Errorf("load CLI bundle %s: %w", name, instantiateErr)
		}
		defer instance.Close()
		host.active = true
		return invokeHosted(ctx, name, instance, input, host)
	}
	out, err = decodeResult(name, data, err)
	return finishResult(name, out, err)
}

func invokeHosted(ctx context.Context, name string, instance script.Instance, input json.RawMessage, host *commandHost) (result, error) {
	for {
		data, err := instance.Invoke(ctx, input)
		out, err := decodeResult(name, data, err)
		if err != nil || out.Ready || len(host.operations) == 0 {
			return finishResult(name, out, err)
		}
		// Native lifecycle work runs between VM calls so application startup and
		// shutdown do not consume the script execution budget.
		operations := host.operations
		host.operations = nil
		messages := make([]string, len(operations))
		for i, operation := range operations {
			if err := ctx.Err(); err != nil {
				return out, fmt.Errorf("execute CLI bundle %s: %w", name, err)
			}
			if err := operation(ctx); err != nil {
				messages[i] = err.Error()
			}
		}
		input, err = json.Marshal(struct {
			LifecycleErrors []string `json:"lifecycleErrors"`
		}{messages})
		if err != nil {
			return out, err
		}
	}
}

func decodeResult(name string, data json.RawMessage, err error) (result, error) {
	var out result
	if err != nil {
		return out, fmt.Errorf("execute CLI bundle %s: %w", name, err)
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return out, fmt.Errorf("decode CLI result: %w", err)
	}
	return out, nil
}

func finishResult(name string, out result, err error) (result, error) {
	if err != nil {
		return out, err
	}
	if !out.Ready {
		return out, fmt.Errorf("CLI command did not settle")
	}
	if out.Error != "" {
		return out, fmt.Errorf("execute CLI bundle %s: %s", name, out.Error)
	}
	return out, nil
}
