package runners

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"nocobase.local/server/internal/database"
)

const runnerTokenCommand = "agents runner-token"

var defaultRegistrationTools = []string{"claude", "codex"}

type registrationTokenResult struct {
	Token        string   `json:"token"`
	Trust        string   `json:"trust"`
	EnabledTools []string `json:"enabledTools"`
	ExpiresAt    string   `json:"expiresAt"`
}

func createRegistrationToken(ctx context.Context, db *sql.DB, tokenID string, owner sql.NullString, trust string, tools []string, slots, toolSlots any) (registrationTokenResult, error) {
	now := time.Now()
	created := registrationTokenResult{
		Token:        credential("fgreg_"),
		Trust:        trust,
		EnabledTools: tools,
		ExpiresAt:    timestamp(now.Add(10 * time.Minute)),
	}
	_, err := db.ExecContext(ctx, `INSERT INTO "ag_registration_tokens" ("id","token_hash","created_by_id","trust","enabled_tools","slots","tool_slots","expires_at","created_at") VALUES (?,?,?,?,?,?,?,?,?)`, tokenID, hash(created.Token), owner, trust, jsonValue(tools), slots, jsonValue(toolSlots), database.UTCDateTime(created.ExpiresAt), database.UTCDateTime(timestamp(now)))
	if err != nil {
		return registrationTokenResult{}, err
	}
	return created, nil
}

// ErrTokenCommandNeedsDatabase indicates that the command's arguments are valid and it can run with an open database.
var ErrTokenCommandNeedsDatabase = errors.New("creating a runner registration token requires an open database")

// RunTokenCommand runs the deployment-side agents runner-token command.
// A nil database allows callers to render help and validate arguments before opening the deployment database.
func RunTokenCommand(ctx context.Context, db *sql.DB, args []string, stdout, stderr io.Writer) (int, error) {
	jsonOutput := strings.EqualFold(os.Getenv("NOCOBASE_CONTENT_TYPE"), "json")
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if arg == "-h" || arg == "--help" {
			_, err := io.WriteString(stdout, runnerTokenHelp)
			return tokenOutputStatus(0, err)
		}
		jsonOutput = jsonOutput || arg == "--json"
	}
	options, failure := parseTokenOptions(args)
	if failure != nil {
		return writeTokenFailure(stdout, stderr, jsonOutput, 2, *failure)
	}
	if db == nil {
		return 1, ErrTokenCommandNeedsDatabase
	}
	created, err := createRegistrationToken(ctx, db, id(), options.owner, options.trust, options.tools, nil, nil)
	if err != nil {
		return writeTokenFailure(stdout, stderr, jsonOutput, 1, tokenCommandError{Code: "UNEXPECTED", Message: "Could not create a runner registration token."})
	}
	if jsonOutput {
		return tokenOutputStatus(0, writeTokenEnvelope(stdout, "success", &created, nil))
	}
	_, err = fmt.Fprintln(stdout, created.Token)
	return tokenOutputStatus(0, err)
}

type tokenOptions struct {
	owner sql.NullString
	trust string
	tools []string
}

var tokenFlagNames = []string{"json", "owner", "tools", "trust"}
var unknownTokenFlag = regexp.MustCompile(`(?i)^--([a-z][a-z0-9-]{0,39})$`)
var printableToolName = regexp.MustCompile(`(?i)^[a-z0-9-]{1,24}$`)

func parseTokenOptions(args []string) (tokenOptions, *tokenCommandError) {
	var opts tokenOptions
	values := make(map[string]string, 3)
	var unknown []string
	var hasUnknown, hasPositional bool
	for i := 0; i < len(args); i++ {
		arg := args[i]
		name, value, inline := strings.Cut(arg, "=")
		switch name {
		case "--":
			if !inline {
				hasPositional = hasPositional || i+1 < len(args)
				i = len(args)
				continue
			}
		case "--json":
			hasPositional = hasPositional || inline
			continue
		case "--owner", "--tools", "--trust":
			if _, seen := values[name]; seen {
				return opts, tokenFailure("Flag " + name + " can only be specified once")
			}
			if !inline && i+1 < len(args) {
				i++
				value = args[i]
				inline = true
			}
			if !inline || slices.Contains(tokenFlagNames, strings.TrimPrefix(value, "--")) && strings.HasPrefix(value, "--") {
				if name == "--trust" {
					return opts, tokenFailure("Flag --trust expects one of these values: team, ownerOnly")
				}
				return opts, tokenFailure("Flag " + name + " expects a value")
			}
			values[name] = value
			continue
		}
		if number, _ := strconv.ParseFloat(arg, 64); strings.HasPrefix(arg, "-") && arg != "-" && number >= 0 {
			hasUnknown = true
			if match := unknownTokenFlag.FindStringSubmatch(name); match != nil && !slices.Contains(unknown, match[1]) {
				unknown = append(unknown, match[1])
			}
		} else {
			hasPositional = true
		}
	}
	var set bool
	opts.trust, set = values["--trust"]
	if !set {
		opts.trust = "ownerOnly"
	}
	if opts.trust != "ownerOnly" && opts.trust != "team" {
		return opts, tokenUsage("Invalid value for --trust; expected one of: team, ownerOnly.", false, nil)
	}
	if hasUnknown {
		message := "Unknown flag."
		if len(unknown) == 1 {
			message = "Unknown flag --" + unknown[0] + "."
		} else if len(unknown) > 1 {
			message = "Unknown flags --" + strings.Join(unknown, ", --") + "."
		}
		return opts, tokenUsage(message, false, unknown)
	}
	if hasPositional {
		return opts, tokenUsage("This command takes no positional arguments.", true, nil)
	}
	opts.owner.String, opts.owner.Valid = values["--owner"]
	if opts.trust == "ownerOnly" && opts.owner.String == "" {
		return opts, tokenFailure("An ownerOnly runner needs --owner <user id>.")
	}
	opts.tools = defaultRegistrationTools
	if raw, present := values["--tools"]; present {
		var known []any
		var unknownTools []string
		for _, tool := range strings.Split(raw, ",") {
			tool = strings.TrimSpace(tool)
			if tool == "" {
				continue
			}
			if slices.Contains(catalogTools, tool) {
				known = append(known, tool)
			} else {
				if !printableToolName.MatchString(tool) {
					tool = "[redacted]"
				}
				unknownTools = append(unknownTools, tool)
			}
		}
		if len(unknownTools) > 0 {
			return opts, tokenFailure("Unknown coding tool: " + strings.Join(unknownTools, ", ") + ". Choose from " + strings.Join(catalogTools, ", ") + ".")
		}
		if len(known) == 0 {
			return opts, tokenFailure("--tools needs at least one coding tool.")
		}
		opts.tools = selected(known)
	}
	return opts, nil
}

type tokenSuggestion struct {
	Message string            `json:"message"`
	Run     *tokenHelpCommand `json:"run,omitempty"`
}

type tokenHelpCommand struct {
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

type tokenCommandError struct {
	Code        string            `json:"code"`
	Message     string            `json:"message"`
	Suggestions []tokenSuggestion `json:"suggestions"`
}

func tokenFailure(message string) *tokenCommandError {
	return &tokenCommandError{Code: "COMMAND_FAILED", Message: message}
}

func tokenUsage(message string, positional bool, unknown []string) *tokenCommandError {
	failure := &tokenCommandError{Code: "INVALID_USAGE", Message: message}
	var suggested []string
	for _, name := range unknown {
		matches := closestTokenFlags(strings.ToLower(name))
		for _, flag := range matches {
			if !slices.Contains(suggested, flag) {
				suggested = append(suggested, flag)
				failure.Suggestions = append(failure.Suggestions, tokenSuggestion{Message: "Did you mean --" + flag + "?"})
			}
		}
	}
	hint := "See the command's flags:"
	if positional {
		hint = "See the command's arguments:"
	}
	failure.Suggestions = append(failure.Suggestions, tokenSuggestion{
		Message: hint,
		Run:     &tokenHelpCommand{Command: "pnpm", Args: []string{"nocobase", "agents", "runner-token", "--help"}},
	})
	return failure
}

func closestTokenFlags(input string) []string {
	allowance := 1
	if len(input) > 5 {
		allowance = 2
	}
	type match struct {
		name     string
		distance int
	}
	var found []match
	for _, flag := range tokenFlagNames {
		distance := tokenFlagDistance(input, flag)
		if distance <= allowance || len(input) >= 3 && strings.HasPrefix(flag, input) {
			found = append(found, match{flag, distance})
		}
	}
	slices.SortStableFunc(found, func(a, b match) int { return a.distance - b.distance })
	var names []string
	for _, m := range found[:min(3, len(found))] {
		names = append(names, m.name)
	}
	return names
}

// Adjacent transpositions count as one edit, matching the app CLI's suggestions.
func tokenFlagDistance(input, flag string) int {
	var rows [3][6]int // All runner token flag names have at most five letters.
	for j := range len(flag) + 1 {
		rows[0][j] = j
	}
	for i := 1; i <= len(input); i++ {
		current, previous := &rows[i%3], &rows[(i-1)%3]
		current[0] = i
		for j := 1; j <= len(flag); j++ {
			cost := 0
			if input[i-1] != flag[j-1] {
				cost = 1
			}
			current[j] = min(previous[j]+1, current[j-1]+1, previous[j-1]+cost)
			if i > 1 && j > 1 && input[i-1] == flag[j-2] && input[i-2] == flag[j-1] {
				current[j] = min(current[j], rows[(i-2)%3][j-2]+1)
			}
		}
	}
	return rows[len(input)%3][len(flag)]
}

func writeTokenEnvelope(w io.Writer, status string, result *registrationTokenResult, failure *tokenCommandError) error {
	envelope := struct {
		SchemaVersion int                      `json:"schemaVersion"`
		OK            bool                     `json:"ok"`
		Command       string                   `json:"command"`
		Status        string                   `json:"status"`
		Result        *registrationTokenResult `json:"result,omitempty"`
		Error         *tokenCommandError       `json:"error,omitempty"`
		Warnings      []string                 `json:"warnings"`
	}{SchemaVersion: 1, OK: failure == nil, Command: runnerTokenCommand, Status: status, Result: result, Error: failure, Warnings: []string{}}
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	return encoder.Encode(envelope)
}

func writeTokenFailure(stdout, stderr io.Writer, jsonOutput bool, exit int, failure tokenCommandError) (int, error) {
	if jsonOutput {
		if failure.Suggestions == nil {
			failure.Suggestions = []tokenSuggestion{}
		}
		return tokenOutputStatus(exit, writeTokenEnvelope(stdout, "failure", nil, &failure))
	}
	lines := []string{"Error: " + failure.Message}
	if failure.Code == "INVALID_USAGE" {
		lines = append(lines, "Code: "+failure.Code)
	}
	if len(failure.Suggestions) > 1 {
		lines = append(lines, "Try this:")
	}
	for _, suggestion := range failure.Suggestions {
		prefix := "Try this: "
		if len(failure.Suggestions) > 1 {
			prefix = "  * "
		}
		line := prefix + suggestion.Message
		if suggestion.Run != nil {
			line += " " + suggestion.Run.Command + " " + strings.Join(suggestion.Run.Args, " ")
		}
		lines = append(lines, line)
	}
	var formatted strings.Builder
	for _, line := range lines {
		const width = 74 // The app CLI's 80-column default leaves six columns for the error marker.
		for len(line) > width {
			end := strings.LastIndexByte(line[:width+1], ' ') + 1
			if end <= 4 || end > width {
				end = width
			}
			fmt.Fprintln(&formatted, " ›   "+line[:end])
			line = line[end:]
		}
		fmt.Fprintln(&formatted, " ›   "+line)
	}
	_, err := io.WriteString(stderr, formatted.String())
	return tokenOutputStatus(exit, err)
}

func tokenOutputStatus(code int, err error) (int, error) {
	if err != nil {
		return 1, errors.New("could not write runner token command output")
	}
	return code, nil
}

const runnerTokenHelp = `Create a one-time token a runner registers with (valid for 10 minutes).

USAGE
  $ nocobase agents runner-token [--json] [--trust team|ownerOnly] [--owner
    <value>] [--tools <value>]

FLAGS
  --trust=<option>
      [default: ownerOnly] Usage scope: team is shared (runs any user’s tasks with
      their variables and secrets); ownerOnly is personal (only its owner’s
      tasks).
      <options: team|ownerOnly>

  --owner=<value>
      The user id that owns the runner (required for ownerOnly).

  --tools=<value>
      The coding tools the runner may run, comma-separated (claude, codex,
      opencode, pi, antigravity, dsh, copilot, cursor, qwen, kimi, codebuddy,
      qoder, goose, auggie, droid, kilo, cline, amp, vibe, command-code, gemini,
      trae); every tool when omitted. They can be changed on the Runtimes page
      later.

GLOBAL FLAGS
  --json  Format output as json.

`
