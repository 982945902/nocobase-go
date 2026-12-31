package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"nocobase.local/server/internal/agents/runners"
	"nocobase.local/server/internal/appcli"
	"nocobase.local/server/internal/application"
	"nocobase.local/server/internal/approvals"
	"nocobase.local/server/internal/backupcli"
	"nocobase.local/server/internal/collectioncli"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/configcli"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/democli"
	"nocobase.local/server/internal/secretscli"
	"nocobase.local/server/internal/serverplugins"
	"nocobase.local/server/internal/tscli"
)

func applicationCommand(ctx context.Context, root string, args []string, stdout, stderr io.Writer) (int, error) {
	if len(args) > 0 && strings.HasPrefix(args[0], "app:") {
		args = append(strings.Split(args[0], ":"), args[1:]...)
	}
	if strings.EqualFold(os.Getenv("NOCOBASE_CONTENT_TYPE"), "json") {
		end := slices.Index(args, "--")
		if end < 0 {
			end = len(args)
		}
		if !slices.Contains(args[:end], "--json") {
			args = slices.Insert(args, end, "--json")
		}
	}
	switch args[0] {
	case "db":
		return appcli.Run(ctx, root, args, stdout, stderr)
	case "backup":
		return backupcli.Run(ctx, root, args, stdout, stderr)
	case "collections":
		return collectioncli.Run(ctx, root, args, stdout, stderr)
	case "config":
		return configcli.Run(ctx, root, args, stdout, stderr)
	case "secrets":
		return secretscli.Run(ctx, root, args, stdout, stderr)
	case "info", "commands", "locales", "openapi":
		return inspectDeployment(ctx, root, args, stdout, stderr)
	default:
		return pluginCommand(ctx, root, args, stdout, stderr)
	}
}

func pluginCommand(ctx context.Context, root string, args []string, stdout, stderr io.Writer) (int, error) {
	command, err := serverplugins.ResolveCommand(ctx, filepath.Join(root, "dist"), args)
	if err != nil {
		return 1, err
	}
	switch command.Owner {
	case "":
		if len(args) > 0 && args[0] == "app" {
			return unknownApplicationCommand(args, stdout, stderr)
		}
		_, err := fmt.Fprintln(stderr, "Unknown plugin command")
		return 2, err
	case serverplugins.ApprovalsCLI:
		return approvals.RunCheckCommand(ctx, root, args[2:], stdout, stderr)
	case serverplugins.DemoModeCLI:
		return democli.Run(ctx, root, args[2:], stdout, stderr)
	case serverplugins.AgentsCLI:
		if args[1] == "build-cli" {
			return inspectDeployment(ctx, root, args, stdout, stderr)
		}
		code, err := runners.RunTokenCommand(ctx, nil, args[2:], stdout, stderr)
		if !errors.Is(err, runners.ErrTokenCommandNeedsDatabase) {
			return code, err
		}
		cfg, err := config.Load(config.Options{Root: root})
		if err != nil {
			return 1, err
		}
		pools, err := database.NewManager(cfg.Database, cfg.Paths.Storage)
		if err != nil {
			return 1, err
		}
		defer pools.Close()
		db, err := pools.Open(ctx, cfg.Database.Name)
		if err != nil {
			return 1, err
		}
		return runners.RunTokenCommand(ctx, db, args[2:], stdout, stderr)
	default:
		return tscli.RunWithLifecycle(ctx, root, command.Bundle, args, stdout, stderr, startPluginApplication)
	}
}

func unknownApplicationCommand(args []string, stdout, stderr io.Writer) (int, error) {
	end := slices.IndexFunc(args, func(arg string) bool { return strings.HasPrefix(arg, "-") })
	if end < 0 {
		end = len(args)
	}
	name := strings.Join(args[:end], " ")
	message := fmt.Sprintf("Command %q not found.", name)
	flags := args[end:]
	if delimiter := slices.Index(flags, "--"); delimiter >= 0 {
		flags = flags[:delimiter]
	}
	if slices.Contains(flags, "--json") {
		return 2, json.NewEncoder(stdout).Encode(map[string]any{
			"schemaVersion": 1, "ok": false, "command": name, "status": "failure", "warnings": []string{},
			"error": map[string]any{"code": "INVALID_USAGE", "message": message, "suggestions": []string{}},
		})
	}
	_, err := fmt.Fprintln(stderr, message)
	return 2, err
}

func startPluginApplication(ctx context.Context, cfg config.Config) (func() error, error) {
	app, err := application.Start(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return app.Close, nil
}
