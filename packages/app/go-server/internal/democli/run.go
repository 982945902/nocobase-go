package democli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/application"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/demomode"
)

const command = "demo-mode data"

const help = `Inspect, import, clear or reset the application’s demo dataset.

USAGE
  $ nocobase demo-mode data [OPERATION] [--json] [--actor <value>]
    [--language <value>] [--force] [--dry-run]

ARGUMENTS
  [OPERATION]  (status|import|clear|reset) [default: status] The operation to
               perform.

FLAGS
  --actor=<value>     The importing administrator’s user ID (required for import
                      and clear).
  --language=<value>  Dataset language. Reset keeps the current language when
                      omitted.
  --force             Confirm that the demo dataset may be changed.
  --dry-run           Describe the operation without starting the application or
                      changing data.

GLOBAL FLAGS
  --json  Format output as json.
`

type plan struct {
	Operation string  `json:"operation"`
	Actor     *string `json:"actor,omitempty"`
	Language  *string `json:"language,omitempty"`
	DryRun    bool    `json:"dryRun"`
}

type flags struct {
	plan
	json, force, help, dryRun bool
}

type invocation struct {
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

type suggestion struct {
	Message string      `json:"message"`
	Run     *invocation `json:"run,omitempty"`
}

type failure struct {
	Code        string       `json:"code"`
	Message     string       `json:"message"`
	Suggestions []suggestion `json:"suggestions"`
	Details     *plan        `json:"details,omitempty"`
}

type envelope struct {
	SchemaVersion int       `json:"schemaVersion"`
	OK            bool      `json:"ok"`
	Command       string    `json:"command"`
	Status        string    `json:"status"`
	Result        any       `json:"result,omitempty"`
	Error         *failure  `json:"error,omitempty"`
	Warnings      []string  `json:"warnings"`
}

func usageFailure(message, subject string) *failure {
	return &failure{Code: "INVALID_USAGE", Message: message, Suggestions: []suggestion{{
		Message: "See the command's " + subject + ":",
		Run:     &invocation{Command: "nocobase", Args: []string{"demo-mode", "data", "--help"}},
	}}}
}

func parse(args []string) (flags, *failure) {
	options := flags{plan: plan{Operation: "status", DryRun: true}}
	beforeDash := args
	if i := slices.Index(args, "--"); i >= 0 {
		beforeDash = args[:i]
	}
	options.json = slices.Contains(beforeDash, "--json")
	if slices.Contains(beforeDash, "--help") || slices.Contains(beforeDash, "-h") {
		options.help = true
		return options, nil
	}
	var positionals []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positionals = append(positionals, args[i+1:]...)
			break
		}
		name, value, inline := strings.Cut(arg, "=")
		switch name {
		case "--actor", "--language":
			if !inline {
				if i+1 == len(args) || strings.HasPrefix(args[i+1], "--") {
					return options, &failure{Code: "COMMAND_FAILED", Message: "Flag " + name + " expects a value"}
				}
				i++
				value = args[i]
			}
			if name == "--actor" {
				options.Actor = &value
			} else {
				options.Language = &value
			}
		case "--json", "--force", "--dry-run":
			if inline {
				positionals = append(positionals, value)
			}
			switch name {
			case "--json":
				options.json = true
			case "--force":
				options.force = true
			case "--dry-run":
				options.dryRun = true
			}
		default:
			if strings.HasPrefix(arg, "-") {
				return options, usageFailure("Unknown flag "+name+".", "flags")
			}
			positionals = append(positionals, arg)
		}
	}
	if len(positionals) > 1 {
		return options, usageFailure("Too many arguments; this command takes <operation>.", "arguments")
	}
	if len(positionals) == 1 {
		options.Operation = positionals[0]
		switch options.Operation {
		case "status", "import", "clear", "reset":
		default:
			return options, usageFailure("Invalid value for an argument; expected one of: status, import, clear, reset.", "flags")
		}
	}
	return options, nil
}

// Run executes the demo-mode data command. args starts after the command name.
func Run(ctx context.Context, root string, args []string, stdout, stderr io.Writer) (int, error) {
	options, invalid := parse(args)
	if options.help {
		_, err := io.WriteString(stdout, help)
		return 0, err
	}
	finish := func(exit int, status string, result any, failed *failure) (int, error) {
		if options.json {
			if failed != nil && failed.Suggestions == nil {
				failed.Suggestions = []suggestion{}
			}
			enc := json.NewEncoder(stdout)
			enc.SetEscapeHTML(false)
			enc.SetIndent("", "  ")
			return exit, enc.Encode(envelope{1, failed == nil, command, status, result, failed, []string{}})
		}
		if failed == nil {
			enc := json.NewEncoder(stdout)
			enc.SetEscapeHTML(false)
			return exit, enc.Encode(result)
		}
		if _, err := fmt.Fprintf(stderr, " ›   Error: %s\n ›   Code: %s\n", failed.Message, failed.Code); err != nil {
			return exit, err
		}
		for _, suggestion := range failed.Suggestions {
			text := suggestion.Message
			if suggestion.Run != nil {
				text += " " + suggestion.Run.Command + " " + strings.Join(suggestion.Run.Args, " ")
			}
			if _, err := fmt.Fprintf(stderr, " ›   Try this: %s\n", text); err != nil {
				return exit, err
			}
		}
		return exit, nil
	}
	if invalid != nil {
		return finish(2, "failure", nil, invalid)
	}
	if options.dryRun {
		return finish(0, "success-noop", options.plan, nil)
	}
	if options.Operation != "status" && !options.force {
		return finish(2, "failure", nil, &failure{
			Code: "FORCE_REQUIRED", Message: "Confirm the demo data change with --force after reviewing --dry-run.",
			Details: &options.plan, Suggestions: []suggestion{{Message: "Review this operation with --dry-run, then repeat it with --force."}},
		})
	}
	if (options.Operation == "import" || options.Operation == "clear") && valueOf(options.Actor) == "" {
		return finish(2, "failure", nil, &failure{Code: "INVALID_USAGE", Message: "--actor is required for import and clear."})
	}

	cfg, err := config.Load(config.Options{Root: root})
	if err != nil {
		return finish(1, "failure", nil, &failure{Code: "UNEXPECTED", Message: err.Error()})
	}
	app, err := application.Start(ctx, cfg)
	if err != nil {
		return finish(1, "failure", nil, &failure{Code: "UNEXPECTED", Message: "The application could not start."})
	}
	result, failed := operate(ctx, app.DemoData(), options.plan)
	closeErr := app.Close()
	if failed != nil {
		return finish(1, "failure", nil, failed)
	}
	if closeErr != nil {
		return finish(1, "failure", nil, &failure{Code: "UNEXPECTED", Message: "The application could not shut down."})
	}
	return finish(0, "success", result, nil)
}

func operate(ctx context.Context, service *demomode.Service, request plan) (map[string]any, *failure) {
	if request.Operation != "status" {
		language := valueOf(request.Language)
		if request.Operation == "clear" {
			language = ""
		}
		if err := service.RunDataset(ctx, request.Operation, valueOf(request.Actor), language); err != nil {
			return nil, operationFailure(err)
		}
	}
	result, err := service.DatasetStatus(ctx)
	if err != nil {
		return nil, operationFailure(err)
	}
	return result, nil
}

func operationFailure(err error) *failure {
	code := "DEMO_DATA_FAILED"
	var public *apierror.Error
	if errors.As(err, &public) {
		code = public.Payload("").Reason
	}
	return &failure{Code: code, Message: "The demo data operation did not complete."}
}

func valueOf(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
