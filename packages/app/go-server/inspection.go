package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"nocobase.local/server/internal/agents/distribution"
	"nocobase.local/server/internal/apidocs"
	"nocobase.local/server/internal/authentication"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/serverplugins"
)

type commandCatalog struct {
	Commands []json.RawMessage `json:"commands"`
	Topics   []json.RawMessage `json:"topics"`
}

type managementMetadata struct {
	Catalog        commandCatalog
	Owned          map[string]bool
	RouteInventory *apidocs.RouteInventory `json:"routeInventory"`
	ServerLocales  []string
}

func deploymentMetadata(dir string) (managementMetadata, error) {
	var metadata managementMetadata
	data, err := os.ReadFile(filepath.Join(dir, "runtime", "management.json"))
	if err != nil {
		return metadata, err
	}
	err = json.Unmarshal(data, &metadata)
	return metadata, err
}

func inspectDeployment(ctx context.Context, root string, args []string, stdout, stderr io.Writer) (int, error) {
	name, args := args[0], args[1:]
	if name == "agents" && len(args) > 0 && args[0] == "build-cli" {
		name, args = "agents build-cli", args[1:]
	}
	if name == "openapi" || name == "locales" {
		if len(args) == 0 || args[0] != "check" && !(name == "openapi" && args[0] == "export") {
			usage := "check"
			if name == "openapi" {
				usage += "|export"
			}
			if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
				_, err := fmt.Fprintf(stdout, "Usage: nocobase %s <%s> [flags]\n", name, usage)
				return 0, err
			}
			_, err := fmt.Fprintf(stderr, "Usage: nocobase %s <%s> [flags]\n", name, usage)
			return 2, err
		}
		name, args = name+" "+args[0], args[1:]
	}
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Usage = func() {
		if !slices.Contains(args, "--help") && !slices.Contains(args, "-h") {
			return
		}
		fmt.Fprintf(stdout, "Usage: nocobase %s [flags]\n", name)
		flags.SetOutput(stdout)
		flags.PrintDefaults()
	}
	jsonMode := flags.Bool("json", false, "Print the command result as JSON.")
	var all, verbose bool
	var output string
	if name == "agents build-cli" {
		flags.StringVar(&output, "out", "dist/runners", "Directory to write the built CLI channel into.")
	}
	if strings.HasPrefix(name, "openapi ") {
		flags.BoolVar(&verbose, "verbose", false, "Show document loading details.")
		if name == "openapi check" {
			flags.BoolVar(&all, "all", false, "Also check plugin and framework routes.")
		} else {
			flags.StringVar(&output, "output", "", "Write the document to a file.")
		}
	}
	finish := func(result any, text, code string, err error) (int, error) {
		exit, status := 0, "success"
		if err != nil {
			exit, status = 1, "failure"
			if code == "INVALID_USAGE" {
				exit = 2
			}
		}
		if !*jsonMode {
			if text != "" {
				if _, writeErr := fmt.Fprintln(stdout, text); writeErr != nil {
					return 1, writeErr
				}
			}
			if err != nil {
				_, err = fmt.Fprintln(stderr, err)
			}
			return exit, err
		}
		doc := map[string]any{"schemaVersion": 1, "ok": err == nil, "command": name, "status": status, "warnings": []string{}}
		if err == nil {
			doc["result"] = result
		} else {
			failure := map[string]any{"code": code, "message": err.Error(), "suggestions": []string{}}
			if result != nil {
				failure["details"] = result
			}
			doc["error"] = failure
		}
		return exit, json.NewEncoder(stdout).Encode(doc)
	}
	err := flags.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		return 0, nil
	}
	if err != nil || flags.NArg() != 0 {
		if end := slices.Index(args, "--"); end >= 0 {
			args = args[:end]
		}
		*jsonMode = slices.Contains(args, "--json")
		if err == nil {
			err = errors.New("unexpected positional arguments")
		}
		return finish(nil, "", "INVALID_USAGE", err)
	}
	dir := filepath.Join(root, "dist")
	switch name {
	case "agents build-cli":
		result, err := distribution.BuildCLI(root, output)
		if err != nil {
			return finish(nil, "", "UNEXPECTED", err)
		}
		var message string
		switch result.SkippedReason {
		case "env":
			message = "Skipped application CLI build because NOCOBASE_SKIP_CLI_BUILD=1."
		case "no-cli-client":
			message = "Skipped application CLI build because @nocobase/app-cli-client is not installed."
		}
		return finish(result, message, "", nil)
	case "info":
		var info struct {
			Name    *string `json:"name"`
			Version *string `json:"version"`
		}
		data, err := os.ReadFile(filepath.Join(dir, "package.json"))
		if err == nil {
			err = json.Unmarshal(data, &info)
		}
		if err != nil {
			return finish(nil, "", "COMMAND_FAILED", err)
		}
		text := "(unnamed)"
		if info.Name != nil {
			text = *info.Name
		}
		if info.Version != nil {
			text += " " + *info.Version
		}
		return finish(info, strings.TrimSpace(text), "", nil)
	case "commands":
		catalog, text, err := deploymentCommands(ctx, dir, !*jsonMode)
		if err != nil {
			return finish(nil, "", "COMMAND_FAILED", err)
		}
		return finish(catalog, text, "", nil)
	case "locales check":
		report, text, err := checkLocales(dir)
		if err != nil {
			return finish(nil, "", "COMMAND_FAILED", err)
		}
		if len(report.ClientOnly)+len(report.ServerOnly) > 0 {
			return finish(report, text, "LOCALES_MISMATCH", errors.New("Client and server declare different languages."))
		}
		return finish(report, text, "", nil)
	}
	cfg, err := config.Load(config.Options{Root: root})
	if err != nil {
		return finish(nil, "", "COMMAND_FAILED", err)
	}
	cookie, err := authentication.ConfiguredSessionCookie(cfg)
	if err != nil {
		return finish(nil, "", "COMMAND_FAILED", err)
	}
	document := filepath.Join(cfg.Paths.Code, "openapi.json")
	if verbose {
		fmt.Fprintln(stderr, "Loading", document)
	}
	body, err := apidocs.Export(apidocs.Options{DocumentPath: document, PublicBasePath: cfg.App.PublicBasePath, SessionCookieName: cookie})
	if err != nil {
		return finish(nil, "", "COMMAND_FAILED", err)
	}
	if name == "openapi export" {
		if output == "" && *jsonMode {
			return finish(json.RawMessage(body), "", "", nil)
		}
		var formatted bytes.Buffer
		if err := json.Indent(&formatted, body, "", "  "); err != nil {
			return finish(nil, "", "COMMAND_FAILED", err)
		}
		if output == "" {
			return finish(nil, formatted.String(), "", nil)
		}
		output, err = filepath.Abs(output)
		if err == nil {
			formatted.WriteByte('\n')
			err = os.WriteFile(output, formatted.Bytes(), 0644)
		}
		if err != nil {
			return finish(nil, "", "COMMAND_FAILED", err)
		}
		return finish(map[string]string{"output": output}, "OpenAPI document written to "+output, "", nil)
	}
	metadata, err := deploymentMetadata(dir)
	if err != nil {
		return finish(nil, "", "COMMAND_FAILED", err)
	}
	cli, err := os.ReadFile(filepath.Join(dir, "agents-cli.json"))
	if err != nil {
		return finish(nil, "", "COMMAND_FAILED", err)
	}
	problems, err := apidocs.CheckWithInventory(body, cli, all, metadata.Owned, metadata.RouteInventory)
	if err != nil {
		return finish(nil, "", "COMMAND_FAILED", err)
	}
	if problems == nil {
		problems = []apidocs.Problem{}
	}
	result := map[string]any{"problems": problems}
	if len(problems) > 0 {
		if !*jsonMode {
			for _, problem := range problems {
				fmt.Fprintf(stderr, "%s\n  Fix: %s\n", problem.Message, problem.Fix)
			}
		}
		word := "problem"
		if len(problems) != 1 {
			word += "s"
		}
		return finish(result, "", "OPENAPI_CHECK_FAILED", fmt.Errorf("Found %d OpenAPI documentation %s.", len(problems), word))
	}
	return finish(result, "OpenAPI documentation check passed.", "", nil)
}

func deploymentCommands(ctx context.Context, dir string, human bool) (commandCatalog, string, error) {
	metadata, err := deploymentMetadata(dir)
	if err != nil {
		return commandCatalog{}, "", err
	}
	registered, err := serverplugins.RegisteredCommands(ctx, dir)
	if err != nil {
		return commandCatalog{}, "", err
	}
	catalog := commandCatalog{Commands: []json.RawMessage{}, Topics: []json.RawMessage{}}
	topics := make(map[string]string)
	for _, raw := range metadata.Catalog.Topics {
		var topic struct{ Name, Description, Source, Package string }
		if err := json.Unmarshal(raw, &topic); err != nil {
			return commandCatalog{}, "", err
		}
		if topic.Source == "plugin" || topic.Source == "app" {
			owner := topic.Package
			if topic.Source == "app" {
				owner = serverplugins.ApplicationCLI
			}
			found := false
			for id, command := range registered {
				if command.Owner == owner && (id == topic.Name || strings.HasPrefix(id, topic.Name+":")) {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		topics[topic.Name] = topic.Description
		catalog.Topics = append(catalog.Topics, raw)
	}
	type line struct{ ID, Summary string }
	groups := make(map[string][]line)
	var order []string
	width := 0
	for _, raw := range metadata.Catalog.Commands {
		var cmd struct {
			ID, Summary, Source, Package string
			DevelopmentOnly              bool
		}
		if err := json.Unmarshal(raw, &cmd); err != nil {
			return commandCatalog{}, "", err
		}
		if cmd.DevelopmentOnly {
			continue
		}
		if cmd.Source == "plugin" || cmd.Source == "app" {
			owner := cmd.Package
			if cmd.Source == "app" {
				owner = serverplugins.ApplicationCLI
			}
			command, ok := registered[strings.ReplaceAll(cmd.ID, " ", ":")]
			if !ok || command.Owner != owner {
				continue
			}
		}
		catalog.Commands = append(catalog.Commands, raw)
		if human {
			head, _, _ := strings.Cut(cmd.ID, " ")
			if _, ok := topics[head]; !ok {
				head = ""
			} else if len(groups[head]) == 0 {
				order = append(order, head)
			}
			width = max(width, len(cmd.ID)+2)
			groups[head] = append(groups[head], line{cmd.ID, cmd.Summary})
		}
	}
	var blocks []string
	for _, topic := range append([]string{""}, order...) {
		if len(groups[topic]) == 0 {
			continue
		}
		heading := "Commands"
		if topic != "" {
			heading = topic + ": " + topics[topic]
		}
		lines := []string{heading}
		for _, item := range groups[topic] {
			lines = append(lines, strings.TrimRight(fmt.Sprintf("  %-*s%s", width, item.ID, item.Summary), " "))
		}
		blocks = append(blocks, strings.Join(lines, "\n"))
	}
	return catalog, strings.Join(blocks, "\n\n"), nil
}

type localeSide struct {
	Side    string   `json:"side"`
	Locales []string `json:"locales"`
}

type localeReport struct {
	Sides      []localeSide `json:"sides"`
	ClientOnly []string     `json:"clientOnly"`
	ServerOnly []string     `json:"serverOnly"`
}

func checkLocales(dir string) (localeReport, string, error) {
	report := localeReport{Sides: []localeSide{}, ClientOnly: []string{}, ServerOnly: []string{}}
	metadata, err := deploymentMetadata(dir)
	if err != nil {
		return report, "", err
	}
	files, err := os.ReadDir(filepath.Join(dir, "client", "locales"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return report, "", err
	}
	var client []string
	for _, file := range files {
		if name, ok := strings.CutSuffix(file.Name(), ".ts"); ok && name != "index" {
			client = append(client, name)
		}
	}
	var lines []string
	for _, side := range []localeSide{{"client", client}, {"server", metadata.ServerLocales}} {
		if len(side.Locales) > 0 {
			report.Sides = append(report.Sides, side)
			lines = append(lines, side.Side+": "+strings.Join(side.Locales, ", "))
		}
	}
	if len(report.Sides) < 2 {
		lines = append(lines, "Only one side declares locales; nothing to compare. Add the other when both halves need translated text.")
	} else {
		lines = append(lines, "")
		for _, locale := range client {
			if !slices.Contains(metadata.ServerLocales, locale) {
				report.ClientOnly = append(report.ClientOnly, locale)
				lines = append(lines, "  "+locale+": declared in client/locales only — the picker offers it, and server messages fall back to en-US.")
			}
		}
		for _, locale := range metadata.ServerLocales {
			if !slices.Contains(client, locale) {
				report.ServerOnly = append(report.ServerOnly, locale)
				lines = append(lines, "  "+locale+": declared in server/locales only — nothing can select it.")
			}
		}
		if len(report.ClientOnly)+len(report.ServerOnly) == 0 {
			lines = append(lines, "Client and server declare the same languages.")
		}
	}
	return report, strings.Join(lines, "\n"), nil
}
