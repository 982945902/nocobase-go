// Package collectioncli runs the deployed Collection metadata commands.
package collectioncli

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

	"nocobase.local/server/internal/config"
)

const topicHelp = `Generate and check Collection metadata.

USAGE
  $ nocobase collections COMMAND

COMMANDS
  collections doctor    Compare stored Collection metadata with the schema
                        behind it.
  collections generate  Write Collection artifacts from the database.

`

const doctorHelp = `Compare stored Collection metadata with the schema behind it.

USAGE
  $ nocobase collections doctor [--json] [--all | --connection <value>] [--fix]

FLAGS
  --all                 Run every configured connection, external ones included.
  --connection=<value>  Target a named connection.
  --fix                 Delete the metadata records whose physical table is
                        missing.

GLOBAL FLAGS
  --json  Format output as json.

DESCRIPTION
  Compare stored Collection metadata with the schema behind it.

  The physical schema and the Collection metadata are two records of what
  exists. A table dropped outside a migration leaves its metadata record behind,
  and from then on resolving that Collection fails — including inside the
  migration that would recreate it. This reports every record that disagrees
  with its table, and --fix deletes the ones whose table is gone. Anything else
  is reported only: the table is there and something in it no longer matches,
  which a migration has to reconcile. Exits non-zero while any issue remains.
  Runs the default connection unless --connection or --all is specified.

EXAMPLES
  $ nocobase collections doctor

  $ nocobase collections doctor --fix

  $ nocobase collections doctor --all --json

`

const generateHelp = `Write Collection artifacts from the database.

USAGE
  $ nocobase collections generate [--json] [--all | --connection <value>]
  [--check]

FLAGS
  --all                 Run every configured connection, external ones included.
  --connection=<value>  Target a named connection.
  --check               Compare the generated result with the files on disk and
                        exit non-zero on any difference; writes nothing.

GLOBAL FLAGS
  --json  Format output as json.

DESCRIPTION
  Write Collection artifacts from the database.

  Reads every Collection of the selected connections and writes collection.json,
  metadata.json and schema.json under database/<connection>/collections/<name>/,
  plus one _manifest.json per connection. The directory is a cache of what the
  database resolves to, for external connections too: it is gitignored, safe to
  delete, and nothing reads it back. Migrations stay the authority on schema; an
  external connection's hand-written metadata lives in
  database/<connection>/metadata/<name>.json, which this command reads and never
  writes. Runs the default connection unless --connection or --all is specified.

EXAMPLES
  $ nocobase collections generate

  $ nocobase collections generate --connection analytics

  $ nocobase collections generate --all --check

`

var errConnectionValue = errors.New("Flag --connection expects a value")
var errPositionalArguments = errors.New("This command takes no positional arguments.")

type options struct {
	command, connection          string
	named, all, json, help, mode bool
}

// Run accepts arguments beginning with the collections topic. JSON command
// failures have already been printed when Run returns a nonzero exit and nil error.
func Run(ctx context.Context, root string, args []string, stdout, stderr io.Writer) (int, error) {
	if len(args) == 0 || args[0] != "collections" {
		return 2, errors.New("expected the collections topic")
	}
	args = args[1:]
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" || args[0] == "help" && len(args) == 1 {
		return writeHelp(stdout, topicHelp)
	}
	if args[0] == "help" && len(args) == 2 {
		args = []string{args[1], "--help"}
	}
	o, err := parse(args)
	if o.help && err == nil {
		return writeHelp(stdout, o.helpText())
	}
	if err != nil {
		failure := &commandError{Code: "INVALID_USAGE", Message: err.Error()}
		if errors.Is(err, errConnectionValue) {
			failure.Code = "COMMAND_FAILED"
			return o.report(stdout, stderr, nil, nil, failure, 1)
		}
		if o.command == "doctor" || o.command == "generate" {
			message := "See the command's flags:"
			if errors.Is(err, errPositionalArguments) {
				message = "See the command's arguments:"
			}
			failure.Suggestions = []any{commandSuggestion(message, "collections", o.command, "--help")}
		}
		return o.report(stdout, stderr, nil, nil, failure, 2)
	}
	cfg, err := loadConfig(root)
	if err != nil {
		return o.report(stdout, stderr, nil, nil, o.databaseError(err.Error()), 1)
	}
	names, err := o.selectConnections(cfg)
	if err != nil {
		return o.report(stdout, stderr, nil, nil, o.databaseError(err.Error()), 1)
	}
	entries := make([]entry, 0, len(names))
	for _, name := range names {
		item := entry{Connection: name, Status: "completed"}
		if o.command == "generate" {
			item.Directory = filepath.Join(cfg.Paths.Database, name, "collections")
		}
		if err := o.runConnection(ctx, cfg, &item); err != nil {
			item = entry{Connection: name, Directory: item.Directory, Status: "failed", Error: err.Error()}
		}
		entries = append(entries, item)
	}
	result := object{o.modeName(): o.mode, "results": entries}
	if len(names) == 0 {
		result["state"] = "not-configured"
	}
	if failure := o.operationError(entries, result); failure != nil {
		return o.report(stdout, stderr, nil, entries, failure, 1)
	}
	return o.report(stdout, stderr, result, entries, nil, 0)
}

func parse(args []string) (options, error) {
	o := options{command: args[0], json: os.Getenv("NOCOBASE_CONTENT_TYPE") == "json"}
	for _, arg := range args[1:] {
		if arg == "--json" {
			o.json = true
		}
	}
	if o.command != "doctor" && o.command != "generate" {
		return o, errors.New("unknown collections command")
	}
	for i := 1; i < len(args); i++ {
		flag, value, assigned := strings.Cut(args[i], "=")
		switch flag {
		case "--help", "-h":
			o.help = true
		case "--json":
		case "--all":
			o.all = true
		case "--" + o.modeName():
			o.mode = true
		case "--connection":
			if !assigned && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
				value = args[i]
				assigned = true
			}
			if !assigned {
				return o, errConnectionValue
			}
			o.named, o.connection = true, value
			continue
		default:
			if strings.HasPrefix(flag, "-") {
				return o, fmt.Errorf("Unknown flag %s.", flag)
			}
			return o, errPositionalArguments
		}
		if assigned {
			return o, errPositionalArguments
		}
	}
	if o.all && o.named {
		return o, errors.New("--all cannot be combined with --connection.")
	}
	return o, nil
}

func (o options) modeName() string {
	if o.command == "doctor" {
		return "fix"
	}
	return "check"
}

func loadConfig(root string) (config.Config, error) {
	var inspection config.Inspection
	cfg, err := config.Load(config.Options{Root: root, Inspection: &inspection})
	if err == nil {
		return cfg, nil
	}
	if record(inspection.Effective["database"])["default"] == "none" {
		return config.Config{Database: config.Database{Name: "none"}}, nil
	}
	return config.Config{}, errors.New("Could not load application configuration.")
}

func (o options) selectConnections(cfg config.Config) ([]string, error) {
	primary := cfg.Database.Name
	if primary == "none" || primary == "" {
		if o.named {
			return nil, errors.New("Database is not configured.")
		}
		return nil, nil
	}
	if o.named {
		if _, ok := cfg.Database.Connections[o.connection]; !ok {
			return nil, fmt.Errorf("Unknown database connection %q.", o.connection)
		}
		return []string{o.connection}, nil
	}
	names := []string{primary}
	if o.all {
		for name := range cfg.Database.Connections {
			if name != primary {
				names = append(names, name)
			}
		}
		slices.Sort(names[1:])
	}
	return names, nil
}

func writeHelp(w io.Writer, text string) (int, error) {
	if _, err := io.WriteString(w, text); err != nil {
		return 1, err
	}
	return 0, nil
}

func (o options) helpText() string {
	if o.command == "generate" {
		return generateHelp
	}
	return doctorHelp
}

type object = map[string]any

type commandError struct {
	Code        string `json:"code"`
	Message     string `json:"message"`
	Suggestions []any  `json:"suggestions"`
	Details     object `json:"details,omitempty"`
}

func (o options) databaseError(message string) *commandError {
	e := &commandError{Code: "DATABASE_COMMAND_FAILED", Message: message}
	if o.named {
		e.Details = object{"connection": o.connection}
	}
	return e
}

func (o options) suggestion(message string, flags ...string) object {
	args := append([]string{"collections", o.command}, flags...)
	if o.all {
		args = append(args, "--all")
	} else if o.named {
		args = append(args, "--connection", o.connection)
	}
	return commandSuggestion(message, args...)
}

func commandSuggestion(message string, args ...string) object {
	executable, err := os.Executable()
	if err != nil {
		executable = "nocobase"
	}
	return object{"message": message, "run": object{"command": executable, "args": args}}
}

func (o options) operationError(entries []entry, result object) *commandError {
	var failed, stale []string
	var lastError string
	var orphaned, drift int
	for _, item := range entries {
		switch item.Status {
		case "failed":
			failed = append(failed, item.Connection)
			lastError = item.Error
		case "stale":
			stale = append(stale, item.Connection)
		}
		for _, issue := range outstanding(item) {
			if issue.Orphaned {
				orphaned++
			} else {
				drift++
			}
		}
	}
	if len(failed) != 0 {
		prefix := "Could not check the Collection metadata of"
		if o.command == "generate" {
			prefix = "Could not generate the Collection artifacts of"
		}
		message := prefix + " " + quoteNames(failed) + "."
		if len(failed) == 1 && lastError != "" {
			message = prefix + " " + quoteNames(failed) + ": " + lastError
		}
		result["connections"] = failed
		return &commandError{Code: "COLLECTIONS_CONNECTION_FAILED", Message: message, Details: result}
	}
	if len(stale) != 0 {
		result["connections"] = stale
		return &commandError{Code: "COLLECTIONS_STALE", Message: "The Collection artifacts of " + quoteNames(stale) + " differ from the database.", Details: result,
			Suggestions: []any{o.suggestion("Run without --check to write them:")}}
	}
	if count := orphaned + drift; count > 0 {
		plural := "records disagree"
		if count == 1 {
			plural = "record disagrees"
		}
		e := &commandError{Code: "COLLECTION_ISSUES_REMAIN", Message: fmt.Sprintf("%d Collection metadata %s with the schema.", count, plural), Details: result}
		if orphaned > 0 {
			e.Suggestions = append(e.Suggestions, o.suggestion("Delete the records whose table is gone:", "--fix"))
		}
		if drift > 0 {
			e.Suggestions = append(e.Suggestions, "Write a migration that reconciles the records whose table exists but no longer matches.")
		}
		return e
	}
	return nil
}

func quoteNames(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = fmt.Sprintf("%q", name)
	}
	return strings.Join(quoted, ", ")
}

func (o options) report(stdout, stderr io.Writer, result object, entries []entry, failure *commandError, exit int) (int, error) {
	if o.json {
		doc := object{"schemaVersion": 1, "ok": failure == nil, "command": "collections " + o.command, "status": "success", "warnings": []string{}}
		if failure != nil {
			if failure.Suggestions == nil {
				failure.Suggestions = []any{}
			}
			doc["status"], doc["error"] = "failure", failure
		} else {
			doc["result"] = result
			if result["state"] == "not-configured" {
				doc["status"] = "success-noop"
			}
		}
		if err := json.NewEncoder(stdout).Encode(doc); err != nil {
			return 1, err
		}
		return exit, nil
	}
	if result != nil || entries != nil {
		var text strings.Builder
		o.reportEntries(&text, entries)
		if _, err := io.WriteString(stdout, text.String()); err != nil {
			return 1, err
		}
	}
	if failure != nil {
		for _, suggestion := range failure.Suggestions {
			switch item := suggestion.(type) {
			case string:
				if _, err := fmt.Fprintln(stderr, item); err != nil {
					return 1, err
				}
			case object:
				run := item["run"].(object)
				if _, err := fmt.Fprintf(stderr, "%s\n  %s %s\n", item["message"], run["command"], strings.Join(run["args"].([]string), " ")); err != nil {
					return 1, err
				}
			}
		}
		return exit, errors.New(failure.Message)
	}
	return exit, nil
}
