package backupcli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"nocobase.local/server/internal/backup"
	"nocobase.local/server/internal/config"
)

type envelope struct {
	SchemaVersion int           `json:"schemaVersion"`
	OK            bool          `json:"ok"`
	Command       string        `json:"command"`
	Status        string        `json:"status"`
	Result        any           `json:"result,omitempty"`
	Error         *commandError `json:"error,omitempty"`
	Warnings      []string      `json:"warnings"`
}

type commandError struct {
	Code        string         `json:"code"`
	Message     string         `json:"message"`
	Suggestions []suggestion   `json:"suggestions"`
	Details     map[string]any `json:"details,omitempty"`
}

type suggestion struct {
	Message string     `json:"message"`
	Run     invocation `json:"run"`
}

type invocation struct {
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

func advise(message string, args ...string) suggestion {
	return suggestion{Message: message, Run: invocation{Command: os.Args[0], Args: args}}
}

// Run accepts the backup topic followed by an application backup command.
func Run(ctx context.Context, root string, args []string, stdout, stderr io.Writer) (int, error) {
	jsonMode := os.Getenv("NOCOBASE_CONTENT_TYPE") == "json"
	if len(args) > 0 && args[0] == "backup" {
		args = args[1:]
	}
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" || args[0] == "--json" {
		_, err := io.WriteString(stdout, topicHelp+"\n")
		return writeResult(0, err)
	}
	if args[0] == "help" {
		if len(args) > 1 {
			args = []string{args[1], "--help"}
		} else {
			_, err := io.WriteString(stdout, topicHelp+"\n")
			return writeResult(0, err)
		}
	}

	command, args := args[0], args[1:]
	help := false
	for _, arg := range args {
		if arg == "--" {
			break
		}
		jsonMode = jsonMode || arg == "--json"
		help = help || arg == "--help" || arg == "-h"
	}
	response := envelope{SchemaVersion: 1, Command: "backup", Status: "failure", Warnings: []string{}}
	if safeName(command) {
		response.Command += " " + command
	}
	spec, ok := commands[command]
	if !ok {
		response.Error = &commandError{
			Code: "INVALID_USAGE", Message: fmt.Sprintf("Command %q not found.", response.Command),
			Suggestions: []suggestion{
				advise("See the backup commands:", "backup", "--help"),
				advise("List every command:", "commands", "--json"),
			},
		}
		return reportApplication(stdout, stderr, jsonMode, response, "", 2)
	}
	if help {
		_, err := io.WriteString(stdout, spec.help+globalHelp+"\n")
		return writeResult(0, err)
	}

	op, problem := parseApplication(root, command, spec, args)
	if problem != nil {
		response.Error = problem
		return reportApplication(stdout, stderr, jsonMode, response, "", 2)
	}

	result, err := op.run(ctx, nil)
	if verified, ok := result.(backup.VerifyResult); ok && err == nil && !verified.OK && len(verified.Problems) > 0 {
		first := verified.Problems[0]
		err = &backup.Error{Code: first.Code, Message: first.Message, Details: map[string]any{"problems": verified.Problems}}
	}
	if err != nil {
		issue := backupError(err)
		response.Error = &commandError{Code: issue.Code, Message: issue.Message, Details: issue.Details, Suggestions: []suggestion{}}
		exit := 1
		if issue.Code == "BACKUP_ABORTED" {
			exit = 130
		}
		return reportApplication(stdout, stderr, jsonMode, response, op.file, exit)
	}
	response.OK, response.Status, response.Result = true, "success", result
	if restored, ok := result.(backup.RestoreResult); ok && len(restored.MissingFiles) > 0 {
		response.Status = "partial-success"
		for _, file := range restored.MissingFiles {
			response.Warnings = append(response.Warnings, fmt.Sprintf("Referenced file is missing: %s/%s", file.Disk, file.Key))
		}
	}
	return reportApplication(stdout, stderr, jsonMode, response, op.file, 0)
}

func safeName(value string) bool {
	return value != "" && len(value) <= 64 && strings.IndexFunc(value, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-')
	}) < 0
}

func parseApplication(root, command string, spec commandSpec, args []string) (operation, *commandError) {
	usageError := func(topic, message string) (operation, *commandError) {
		return operation{}, &commandError{
			Code: "INVALID_USAGE", Message: message,
			Suggestions: []suggestion{advise("See the command's "+topic+":", "backup", command, "--help")},
		}
	}
	flagError := func(message string) (operation, *commandError) {
		return operation{}, &commandError{Code: "COMMAND_FAILED", Message: message, Suggestions: []suggestion{}}
	}
	var positionals []string
	values := make(map[string][]string)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positionals = append(positionals, args[i+1:]...)
			break
		}
		if !isFlag(arg) {
			positionals = append(positionals, arg)
			continue
		}
		name, value, assigned := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
		kind := spec.flags[name]
		if name == "json" {
			kind = booleanFlag
		}
		if kind == 0 {
			if name == "" || !safeName(strings.TrimPrefix(name, "-")) {
				return usageError("flags", "Unknown flag.")
			}
			return usageError("flags", fmt.Sprintf("Unknown flag %s.", strings.SplitN(arg, "=", 2)[0]))
		}
		if kind == valueFlag && len(values[name]) > 0 {
			return flagError(fmt.Sprintf("Flag --%s can only be specified once", name))
		}
		if kind == booleanFlag {
			values[name] = []string{"true"}
			if assigned {
				positionals = append(positionals, value)
			}
			continue
		}
		if !assigned {
			if i+1 == len(args) || isFlag(args[i+1]) {
				return flagError(fmt.Sprintf("Flag --%s expects a value", name))
			}
			i++
			value = args[i]
		}
		values[name] = append(values[name], value)
		if kind == multipleFlag {
			for i+1 < len(args) && !isFlag(args[i+1]) {
				i++
				values[name] = append(values[name], args[i])
			}
		}
	}

	if spec.file {
		if len(positionals) == 0 {
			return usageError("arguments", "Missing required argument <file>.")
		}
		if len(positionals) > 1 {
			return usageError("arguments", "Too many arguments; this command takes <file>.")
		}
	} else if len(positionals) > 0 {
		return usageError("arguments", "This command takes no positional arguments.")
	}
	has := func(name string) bool { return len(values[name]) > 0 }
	first := func(name string) string {
		if has(name) {
			return values[name][0]
		}
		return ""
	}
	filesOnly := has("files-only")
	if command == "create" {
		var problems []string
		if filesOnly && has("include-connection") {
			problems = append(problems, "--files-only cannot be combined with --include-connection.")
		} else if filesOnly && has("exclude-connection") {
			problems = append(problems, "--files-only cannot be combined with --exclude-connection.")
		}
		if !has("output") {
			problems = append(problems, "Missing required flag --output.")
		}
		if len(problems) > 0 {
			return usageError("flags", strings.Join(problems, " "))
		}
	}
	if has("archive-only") && filesOnly {
		return usageError("flags", "--archive-only cannot be combined with --files-only.")
	}
	op := operation{
		command: command, config: config.Options{Root: root}, archiveOnly: has("archive-only"), filesOnly: filesOnly,
		create: backup.CreateOptions{
			Output: first("output"), Offline: has("offline"), FilesOnly: filesOnly,
			IncludeConnections: values["include-connection"], ExcludeConnections: values["exclude-connection"],
			IncludeDisks: values["include-disk"], ExcludeDisks: values["exclude-disk"],
		},
		verify: backup.VerifyOptions{SHA256: first("sha256")},
		restore: backup.RestoreOptions{
			Connections: values["connection"], AllowPartial: has("allow-partial"), FilesOnly: filesOnly, SHA256: first("sha256"),
		},
	}
	if spec.file {
		op.file = positionals[0]
	}
	return op, nil
}

func isFlag(arg string) bool { return arg != "-" && strings.HasPrefix(arg, "-") }

func reportApplication(stdout, stderr io.Writer, jsonMode bool, response envelope, file string, exit int) (int, error) {
	if jsonMode {
		encoder := json.NewEncoder(stdout)
		encoder.SetEscapeHTML(false)
		encoder.SetIndent("", "  ")
		return writeResult(exit, encoder.Encode(response))
	}
	if issue := response.Error; issue != nil {
		if _, err := fmt.Fprintf(stderr, " ›   Error: %s\n ›   Code: %s\n", issue.Message, issue.Code); err != nil {
			return writeResult(exit, err)
		}
		for _, s := range issue.Suggestions {
			if _, err := fmt.Fprintf(stderr, " ›   Try this: %s %s %s\n", s.Message, s.Run.Command, strings.Join(s.Run.Args, " ")); err != nil {
				return writeResult(exit, err)
			}
		}
		return exit, nil
	}
	var text strings.Builder
	switch value := response.Result.(type) {
	case backup.CreateResult:
		fmt.Fprintf(&text, "Created %s (%d bytes, SHA-256 %s).\n", value.File, value.Size, value.SHA256)
	case backup.Manifest:
		printManifest(&text, value)
	case backup.VerifyResult:
		fmt.Fprintf(&text, "Verified %s (SHA-256 %s).\n", file, value.SHA256)
	case backup.RestoreResult:
		for _, item := range value.Connections {
			fmt.Fprintf(&text, "Database %s: %s.\n", item.Name, item.Status)
		}
		for _, item := range value.Disks {
			fmt.Fprintf(&text, "Disk %s: %s.\n", item.Name, item.Status)
		}
	case capabilities:
		fmt.Fprintf(&text, "PostgreSQL schema backup: %t, schema restore: %t\n", value.Postgres.SchemaBackup, value.Postgres.SchemaRestore)
		fmt.Fprintf(&text, "KingbaseES schema backup: %t, schema restore: %t\n", value.Kingbase.SchemaBackup, value.Kingbase.SchemaRestore)
	}
	if _, err := io.WriteString(stdout, text.String()); err != nil {
		return writeResult(exit, err)
	}
	for _, warning := range response.Warnings {
		if _, err := fmt.Fprintf(stderr, " ›   Warning: %s\n", warning); err != nil {
			return writeResult(exit, err)
		}
	}
	return exit, nil
}

func printManifest(text *strings.Builder, manifest backup.Manifest) {
	formatTime := func(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }
	fmt.Fprintf(text, "%s %s (%s)\n", manifest.App.Name, manifest.App.Version, formatTime(manifest.CreatedAt))
	for _, c := range manifest.Connections {
		fmt.Fprintf(text, "Database %s: %s", c.Name, c.Mode)
		if c.Mode == "excluded" {
			fmt.Fprintf(text, " (%s)", c.Reason)
		} else if c.Snapshot != nil {
			fmt.Fprintf(text, " at %s", formatTime(c.Snapshot.Time))
		}
		text.WriteByte('\n')
	}
	for _, d := range manifest.Disks {
		fmt.Fprintf(text, "Disk %s: %s", d.Name, d.Mode)
		if d.Mode == "files" && d.FileInventory != nil {
			fmt.Fprintf(text, " (%d files, %d bytes)", d.Count, d.Size)
		}
		text.WriteByte('\n')
	}
}

func writeResult(exit int, err error) (int, error) {
	if err != nil && exit == 0 {
		exit = 1
	}
	return exit, err
}
