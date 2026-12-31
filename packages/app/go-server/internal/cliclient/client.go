// Package cliclient implements the application CLI over the server's identity-filtered command manifest.
package cliclient

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// Options configures the CLI brand, process environment, and I/O. Zero values use the stock application's defaults.
type Options struct {
	Bin, DisplayName, EnvPrefix, HomeEnv, StateDir, RunCredentialsFile string
	ManifestPath, AuthBasePath, ClientID, KeychainService, KeychainEnv string
	Version, Home, Cwd                                                 string
	Executable, PackageRoot, UserHome, Product, SourceBin              string
	In                                                                 io.Reader
	Out, Err                                                           io.Writer
	LookupEnv                                                          func(string) (string, bool)
	HTTPClient                                                         *http.Client
}

type client struct {
	Options
	ctx      context.Context
	flags    globalFlags
	warnings []string
	input    *bufio.Reader
}

type globalFlags struct {
	profile                     string
	json, quiet, dry, yes, help bool
}

const (
	exitGeneral    = 1
	exitNetwork    = 2
	exitAuth       = 3
	exitNotFound   = 4
	exitValidation = 5
	exitConflict   = 6
)

type suggestion struct {
	Message string        `json:"message"`
	Run     *suggestedRun `json:"run,omitempty"`
}

type suggestedRun struct {
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

type failure struct {
	Code        string         `json:"code"`
	Message     string         `json:"message"`
	Suggestions []suggestion   `json:"suggestions"`
	Details     map[string]any `json:"details,omitempty"`
	exit        int
	httpStatus  int
}

func fail(code, message string, exit int) *failure {
	return &failure{Code: code, Message: message, Suggestions: []suggestion{}, exit: exit}
}

func usage(format string, args ...any) *failure {
	return fail("INVALID_USAGE", fmt.Sprintf(format, args...), exitValidation)
}

func (c *client) hint(message string, args ...string) suggestion {
	return suggestion{Message: message, Run: &suggestedRun{Command: c.Bin, Args: args}}
}

func (c *client) printJSON(value any) error {
	encoder := json.NewEncoder(c.Out)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

func (c *client) showError(command string, err *failure) int {
	if c.flags.json {
		if writeErr := c.printJSON(map[string]any{"schemaVersion": 1, "ok": false, "command": command, "status": "failure", "error": err, "warnings": c.warnings}); writeErr != nil {
			fmt.Fprintln(c.Err, writeErr)
			return exitGeneral
		}
	} else {
		fmt.Fprintln(c.Err, err.Message)
		if fields, ok := err.Details["fieldViolations"].([]any); ok {
			for _, field := range fields {
				name, detail := textOf(valueAt(field, "field")), textOf(valueAt(field, "description"))
				if name != "" && detail != "" {
					fmt.Fprintf(c.Err, "  %s: %s\n", name, detail)
				}
			}
		}
		for _, hint := range err.Suggestions {
			if command := formatSuggestedRun(hint.Run); command != "" {
				fmt.Fprintln(c.Err, hint.Message, command)
			} else {
				fmt.Fprintln(c.Err, hint.Message)
			}
		}
	}
	return err.exit
}

func formatSuggestedRun(run *suggestedRun) string {
	if run == nil {
		return ""
	}
	args := append([]string{run.Command}, run.Args...)
	for i, word := range args {
		if word == "" || strings.ContainsAny(word, " \t\r\n'\"$`!&();<>|*?[]{}\\#~") {
			args[i] = "'" + strings.ReplaceAll(word, "'", "'\\''") + "'"
		}
	}
	return strings.Join(args, " ")
}

func (c *client) showResult(command string, result any, text string, noop bool) int {
	var err error
	switch {
	case c.flags.json:
		status := "success"
		if noop {
			status = "success-noop"
		}
		err = c.printJSON(map[string]any{"schemaVersion": 1, "ok": true, "command": command, "status": status, "result": result, "warnings": c.warnings})
	case !c.flags.quiet && text != "":
		_, err = fmt.Fprintln(c.Out, text)
	}
	if err != nil {
		fmt.Fprintln(c.Err, err)
		return exitGeneral
	}
	return 0
}

func (c *client) showText(text string) int {
	if _, err := fmt.Fprintln(c.Out, text); err != nil {
		fmt.Fprintln(c.Err, err)
		return exitGeneral
	}
	return 0
}

func (c *client) warn(message string) {
	c.warnings = append(c.warnings, message)
	fmt.Fprintln(c.Err, "Warning: "+message)
}

// Run executes one application CLI invocation and returns the protocol exit status.
func Run(ctx context.Context, args []string, options Options) int {
	if options.Bin == "" {
		options.Bin = "nocobase-app"
	}
	if options.EnvPrefix == "" {
		options.EnvPrefix = strings.ToUpper(strings.Trim(envPart.ReplaceAllString(options.Bin, "_"), "_"))
	}
	defaults := []struct {
		field *string
		value string
	}{
		{&options.DisplayName, "NocoBase"}, {&options.StateDir, "." + options.Bin},
		{&options.ManifestPath, "/api/cli/manifest"},
		{&options.AuthBasePath, "/api/auth"}, {&options.ClientID, "nocobase-cli"},
	}
	for _, item := range defaults {
		if *item.field == "" {
			*item.field = item.value
		}
	}
	if options.HomeEnv == "" {
		options.HomeEnv = options.EnvPrefix + "_HOME"
	}
	if options.KeychainEnv == "" {
		options.KeychainEnv = options.EnvPrefix + "_KEYCHAIN"
	}
	if options.KeychainService == "" {
		options.KeychainService = options.Bin + "-cli"
	}
	if options.RunCredentialsFile == "" {
		options.RunCredentialsFile = filepath.Join(options.StateDir, "run.json")
	}
	if options.LookupEnv == nil {
		options.LookupEnv = os.LookupEnv
	}
	if options.Cwd == "" {
		options.Cwd, _ = os.Getwd()
	}
	if options.In == nil {
		options.In = os.Stdin
	}
	if options.Out == nil {
		options.Out = os.Stdout
	}
	if options.Err == nil {
		options.Err = os.Stderr
	}
	if options.HTTPClient == nil {
		options.HTTPClient = http.DefaultClient
	}
	c := &client{Options: options, ctx: ctx, warnings: []string{}, input: bufio.NewReader(options.In)}
	c.loadCLIInstalledBrand()
	c.resolveHome()
	args, err := c.globals(args)
	if err != nil {
		return c.showError(strings.Join(words(args), " "), err)
	}
	return c.run(args)
}

func words(args []string) []string {
	var leading []string
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			break
		}
		leading = append(leading, strings.Split(arg, ":")...)
	}
	return leading
}

func (c *client) globals(args []string) ([]string, *failure) {
	for _, word := range args {
		if word == "--" {
			break
		}
		if word == "--json" {
			c.flags.json = true
		}
	}
	rest := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		word := args[i]
		name, value, inline := strings.Cut(word, "=")
		switch {
		case word == "--":
			return append(rest, args[i:]...), nil
		case name == "--profile":
			if !inline && i+1 < len(args) {
				i++
				value = args[i]
			}
			if value == "" || strings.HasPrefix(value, "-") {
				return args, usage("--profile needs a profile name.")
			}
			c.flags.profile = value
		case word == "--json":
		case word == "--help" || word == "-h":
			c.flags.help = true
		case word == "--quiet" || word == "-q":
			c.flags.quiet = true
		case word == "--yes" || word == "-y":
			c.flags.yes = true
		case word == "--dry-run":
			c.flags.dry = true
		case word == "--no-color":
		default:
			rest = append(rest, word)
		}
	}
	return rest, nil
}

var staticHelp = map[string]string{
	"login":                 "Sign in to a server. [--server <url>] [--api-key-stdin | --token <key>] [--no-browser] [--skip-verify]",
	"logout":                "Forget the selected credential and close a browser sign-in session.",
	"whoami":                "Show the signed-in identity and its permissions. [--missing]",
	"profile:list":          "List the signed-in profiles.",
	"profile:use":           "Make a profile current. <name>",
	"profile:remove":        "Forget a profile. <name> [--yes]",
	"docs":                  "Show documentation for the CLI or a server command. [command]",
	"completion":            "Print a shell completion script. <bash|zsh|fish>",
	"logs:timeline":         "Merge a diagnostics archive locally. <bundle> [--out <file>] [--level <level>] [--request-id <id>]",
	"logs:export":           "Export application and runner logs. --out <file> [--days <count> | --since <date> --until <date>]",
	"acp:start":             "Run your agent sessions on this computer. [--name <name>] [--root <directory>]",
	"acp:service:install":   "Connect this computer at login. [--root <directory>] [--pass-env <name>] [--dry-run]",
	"acp:service:status":    "Show the status of the background connection.",
	"acp:service:uninstall": "Remove the background connection.",
	"acp:service:restart":   "Restart running background connections for all profiles.",
	"skills:install":        "Install the packaged Skills. [--tool <claude|codex|all>] [--dry-run]",
	"skills:status":         "Compare local copies with the packaged Skills. [--tool <claude|codex|all>]",
	"update":                "Update the installed CLI. [--check]",
}

func commandName(id string) string { return strings.ReplaceAll(id, ":", " ") }

func (c *client) run(args []string) int {
	if len(args) == 1 && (args[0] == "--version" || args[0] == "-v") {
		return c.showText(strings.TrimSpace(c.Bin + " " + c.Version))
	}
	if len(args) > 0 && args[0] == "help" {
		c.flags.help = true
		args = args[1:]
	}
	id, rest := resolveID(args, func(id string) bool { _, ok := staticHelp[id]; return ok })
	if len(args) == 0 {
		return c.rootHelp()
	}
	if id == "" && c.flags.help {
		if list := c.staticList(strings.Join(words(args), ":") + ":"); list != "" {
			return c.showText(list)
		}
	}
	if id != "" && c.flags.help {
		return c.showText(c.Bin + " " + commandName(id) + "\n\n" + staticHelp[id])
	}
	if id == "" && args[0] == "__complete" {
		return c.complete(restForCompletion(args[1:]))
	}
	if id == "completion" {
		return c.completion(rest)
	}
	if id == "docs" {
		if static, tail := resolveID(rest, func(id string) bool { _, ok := staticHelp[id]; return ok }); static != "" && len(tail) == 0 {
			text := staticHelp[static]
			return c.showResult("docs", map[string]any{"command": static, "summary": text, "description": nil, "examples": []string{}, "flags": []string{}}, c.Bin+" "+commandName(static)+"\n\n"+text, false)
		}
	}
	switch {
	case strings.HasPrefix(id, "logs:"):
		return c.logsCommand(id, rest)
	case strings.HasPrefix(id, "skills:"):
		return c.skillsCommand(id, rest)
	case strings.HasPrefix(id, "acp:"):
		return c.acpCommand(id, rest)
	case id == "update":
		return c.updateCommand(rest)
	}
	if id != "" && id != "docs" && id != "whoami" {
		return c.identityCommand(id, rest)
	}
	s, err := c.currentSession()
	name := id
	if name == "" {
		name = strings.Join(words(args), ":")
	}
	if err != nil {
		return c.showError(commandName(name), err)
	}
	if s == nil {
		message := fmt.Sprintf("Sign in with `%s login` or set %s_SERVER and %s_API_KEY.", c.Bin, c.EnvPrefix, c.EnvPrefix)
		if id == "whoami" || id == "docs" {
			return c.showError(id, fail("INVALID_USAGE", message, exitAuth))
		}
		return c.showError(commandName(name), c.unknown(args, nil, message))
	}
	m, err := c.loadManifest(s, c.flags.help || id == "docs")
	if err != nil {
		return c.showError(commandName(name), err)
	}
	if id == "whoami" {
		return c.whoami(rest, s, m)
	}
	if id == "docs" {
		return c.docs(rest, m)
	}
	defer c.startCLIUpdateHint(s)()
	id, rest = resolveID(args, func(id string) bool { return m.command(id) != nil })
	if cmd := m.command(id); cmd != nil {
		return c.business(s, cmd, rest)
	}
	if c.flags.help {
		if text := listCommands(m.Commands, name); text != "" {
			return c.showText(text)
		}
	}
	if denied := c.withheld(args, m); denied != nil {
		return c.showError(commandName(name), denied)
	}
	return c.showError(commandName(name), c.unknown(args, m, ""))
}

func resolveID(args []string, exists func(string) bool) (string, []string) {
	var id, best string
	used := 0
	for i, arg := range args {
		if strings.HasPrefix(arg, "-") {
			break
		}
		if i > 0 {
			id += ":"
		}
		id += arg
		if exists(id) {
			best, used = id, i+1
		}
	}
	return best, args[used:]
}

func (c *client) rootHelp() int {
	text := c.DisplayName + " application CLI\n\nUsage: " + c.Bin + " <command> [options]\n\n" + c.staticList("")
	if s, err := c.currentSession(); err == nil && s != nil {
		if m, err := c.loadManifest(s, true); err == nil && len(m.Commands) > 0 {
			text += "\n\n" + listCommands(m.Commands, "")
		}
	}
	return c.showText(text)
}

func (c *client) staticList(prefix string) string {
	var lines []string
	for id, help := range staticHelp {
		if strings.HasPrefix(id, prefix) {
			lines = append(lines, fmt.Sprintf("  %-17s  %s", commandName(id), help))
		}
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

func (c *client) unknown(args []string, m *manifest, extra string) *failure {
	typed := strings.Join(words(args), " ")
	err := fail("INVALID_USAGE", fmt.Sprintf("Unknown command: %s %s.", c.Bin, typed), exitNotFound)
	if extra != "" {
		err.Message += " " + extra
	}
	var names []string
	for id := range staticHelp {
		names = append(names, id)
	}
	if m != nil {
		for _, cmd := range m.Commands {
			names = append(names, cmd.ID)
		}
	}
	sort.Strings(names)
	best := 3
	for _, id := range slices.Compact(names) {
		name := commandName(id)
		if distance := editDistance(typed, name); distance < best {
			best = distance
			err.Suggestions = []suggestion{c.hint("Did you mean "+name+"?", append(strings.Fields(name), "--help")...)}
		}
	}
	err.Suggestions = append(err.Suggestions, c.hint("List available commands.", "--help"))
	return err
}

func editDistance(a, b string) int {
	left, right := []rune(a), []rune(b)
	row := make([]int, len(right)+1)
	for i := range row {
		row[i] = i
	}
	for i, ch := range left {
		previous := row[0]
		row[0] = i + 1
		for j, other := range right {
			same := 0
			if ch != other {
				same = 1
			}
			next := min(row[j]+1, row[j+1]+1, previous+same)
			previous, row[j+1] = row[j+1], next
		}
	}
	return row[len(right)]
}

var envPart = regexp.MustCompile(`[^A-Za-z0-9]+`)

const requestTimeout = 30 * time.Second
