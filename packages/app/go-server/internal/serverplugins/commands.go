package serverplugins

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"nocobase.local/server/internal/tscli"
)

const (
	ApplicationCLI = "application"
	AgentsCLI      = "@nocobase/app-plugin-agents"
	ApprovalsCLI   = "@nocobase/app-plugin-approvals"
	DemoModeCLI    = "@nocobase/app-plugin-demo-mode"
)

type Command struct {
	Owner, Bundle string
}

// PackageApplicationCommands stages the app topic from an application source or build directory.
func PackageApplicationCommands(ctx context.Context, appDir, dir, extension string) error {
	return tscli.PackageApplication(ctx, appDir, extension, applicationCommandBundle(dir))
}

func applicationCommandBundle(dir string) string {
	return filepath.Join(dir, "runtime", "app-cli.js")
}

func packageCommands(ctx context.Context, workspace, dir string) error {
	_, err := commands(ctx, workspace, dir)
	return err
}

func commands(ctx context.Context, workspace, dir string) (map[string]Command, error) {
	plugins, err := registrations(dir)
	if err != nil {
		return nil, err
	}
	commands := make(map[string]Command)
	app := Command{Owner: ApplicationCLI, Bundle: applicationCommandBundle(dir)}
	topic, keys, err := tscli.Commands(ctx, app.Bundle)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	hasApp := err == nil
	if hasApp {
		if topic != "app" || len(keys) == 0 || slices.Contains(keys, "") {
			return nil, fmt.Errorf("invalid application CLI command bundle %s", app.Bundle)
		}
		for _, key := range keys {
			commands["app:"+key] = app
		}
	}
	for _, plugin := range plugins {
		if !plugin.CLI {
			continue
		}
		name := plugin.PackageName
		command := Command{Owner: name}
		var topic string
		var keys []string
		switch name {
		case AgentsCLI:
			topic, keys = "agents", []string{"runner-token", "build-cli"}
		case ApprovalsCLI:
			topic, keys = "approvals", []string{"check"}
		case DemoModeCLI:
			topic, keys = "demo-mode", []string{"data"}
		default:
			command.Bundle = filepath.Join(dir, "runtime", "plugins", name, "cli.js")
			if workspace != "" {
				_, entry, err := source(workspace, name, "cli")
				if err != nil {
					return nil, err
				}
				if err := os.MkdirAll(filepath.Dir(command.Bundle), 0755); err != nil {
					return nil, err
				}
				if err := tscli.Package(ctx, entry, name, command.Bundle); err != nil {
					return nil, err
				}
			}
			topic, keys, err = tscli.Commands(ctx, command.Bundle)
			if err != nil {
				return nil, err
			}
		}
		if hasApp && topic == "app" {
			return nil, fmt.Errorf("CLI topic %q is owned by the application and %s", topic, name)
		}
		for _, key := range keys {
			id := topic
			if key != "" {
				id += ":" + key
			}
			if other, ok := commands[id]; ok {
				return nil, fmt.Errorf("duplicate CLI command %q from %s and %s", id, other.Owner, name)
			}
			commands[id] = command
		}
	}
	return commands, nil
}

func RegisteredCommands(ctx context.Context, dir string) (map[string]Command, error) {
	return commands(ctx, "", dir)
}

// ResolveCommand selects the longest registered path before positional arguments.
func ResolveCommand(ctx context.Context, dir string, args []string) (Command, error) {
	index, err := RegisteredCommands(ctx, dir)
	if err != nil {
		return Command{}, err
	}
	var selected Command
	var id string
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") || strings.Contains(arg, ":") {
			break
		}
		if id != "" {
			id += ":"
		}
		id += arg
		if cmd, ok := index[id]; ok {
			selected = cmd
		}
	}
	if selected.Owner != "" || len(args) == 0 {
		return selected, nil
	}
	var matches []string
	for key, command := range index {
		if strings.HasPrefix(key, args[0]+":") && !slices.Contains(matches, command.Owner) {
			matches = append(matches, command.Owner)
			selected = command
		}
	}
	if len(matches) == 1 && selected.Bundle != "" {
		return selected, nil
	}
	return Command{}, nil
}
