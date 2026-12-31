// Package configcli implements operator configuration commands without starting the server.
package configcli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

type object = map[string]any

type spec struct {
	options, booleans, repeated, choices string
	min, max                             int
	run                                  func(context.Context, *command) (object, *failure)
}

var commands = map[string]spec{
	"check":        {booleans: "connect no-connect strict", run: check},
	"env":          {options: "section", booleans: "missing-required", repeated: "section", run: env},
	"get":          {booleans: "explain", max: -1, run: get},
	"init":         {options: "dialect config", booleans: "force", choices: "dialect=sqlite,postgres,mysql,mariadb,oracle,mssql", run: initialize},
	"list":         {options: "section path editable status", repeated: "section path", choices: "editable=true,false status=default,customized,pendingRestart,lockedByEnv,readonly", run: get},
	"manifest":     {options: "out section", repeated: "section", run: manifest},
	"set":          {options: "target if-revision from-file", booleans: "dry-run fail-on-shadowed from-env json-value stdin literal", choices: "target=auto,file,store", max: -1, run: write},
	"status":       {run: status},
	"store clear":  {options: "path if-revision", booleans: "dry-run", repeated: "path", run: clearStore},
	"store export": {options: "file", run: exportStore},
	"store import": {options: "if-revision", booleans: "dry-run", min: 1, max: 1, run: importStore},
	"unset":        {options: "target if-revision", booleans: "dry-run fail-on-shadowed entry", choices: "target=auto,file,store", max: -1, run: write},
	"variables":    {options: "out", run: variables},
}

type command struct {
	name, root string
	args       []string
	flags      map[string][]string
	json, noop bool
	stdout     io.Writer
	warnings   []string
	printErr   error
}

type failure struct {
	Code        string `json:"code"`
	Message     string `json:"message"`
	Suggestions []any  `json:"suggestions"`
	Details     any    `json:"details,omitempty"`
	exit        int
}

func fail(exit int, code, message string) *failure {
	return &failure{Code: code, Message: message, Suggestions: []any{}, exit: exit}
}
func (f *failure) Error() string { return f.Message }

func (c *command) opt(name string) string {
	values := c.flags[name]
	if len(values) == 0 {
		return ""
	}
	return values[len(values)-1]
}
func (c *command) has(name string) bool { return len(c.flags[name]) > 0 }
func (c *command) say(format string, args ...any) {
	if !c.json && c.printErr == nil {
		_, c.printErr = fmt.Fprintf(c.stdout, format+"\n", args...)
	}
}

// Run handles the config topic. args starts with config.
func Run(ctx context.Context, root string, args []string, stdout, stderr io.Writer) (int, error) {
	c := command{name: "config", stdout: stdout, flags: make(map[string][]string), warnings: []string{}, json: strings.EqualFold(os.Getenv("NOCOBASE_CONTENT_TYPE"), "json")}
	var err error
	c.root, err = filepath.Abs(root)
	if err != nil {
		return 1, err
	}
	if len(args) > 0 && args[0] == "config" {
		args = args[1:]
	}
	if len(args) > 0 && args[0] != "--help" && args[0] != "-h" {
		name := args[0]
		for candidate := range commands {
			first, _, _ := strings.Cut(candidate, " ")
			if name == first {
				c.name += " " + name
				break
			}
		}
		if c.name != "config" {
			args = args[1:]
		}
	}
	if c.name == "config store" && len(args) > 0 {
		if _, ok := commands["store "+args[0]]; ok {
			c.name += " " + args[0]
			args = args[1:]
		}
	}
	name := strings.TrimPrefix(c.name, "config ")
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if arg == "--json" {
			c.json = true
		}
		if arg == "--help" || arg == "-h" {
			return c.help(name)
		}
	}
	if name == "config" || name == "store" {
		if len(args) == 0 || len(args) == 1 && args[0] == "--json" {
			return c.help(name)
		}
	}
	definition, known := commands[name]
	if !known {
		return c.report(stderr, nil, fail(2, "COMMAND_NOT_FOUND", "Unknown configuration command."))
	}
	if failure := c.parse(args, definition); failure != nil {
		return c.report(stderr, nil, failure)
	}
	result, failure := definition.run(ctx, &c)
	return c.report(stderr, result, failure)
}

func (c *command) parse(args []string, definition spec) *failure {
	invalid := func(message string) *failure { return fail(2, "INVALID_USAGE", message) }
	options, booleans, repeated := strings.Fields(definition.options), strings.Fields(definition.booleans), strings.Fields(definition.repeated)
	for index := 0; index < len(args); index++ {
		arg := args[index]
		if arg == "--" {
			c.args = append(c.args, args[index+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") {
			c.args = append(c.args, arg)
			continue
		}
		if !strings.HasPrefix(arg, "--") {
			return invalid("Unsupported short option.")
		}
		key, value, explicit := strings.Cut(arg[2:], "=")
		if key == "json" || slices.Contains(booleans, key) {
			if explicit {
				return invalid("A boolean option cannot take a value.")
			}
			if key != "json" {
				c.flags[key] = []string{"true"}
			}
			continue
		}
		if !slices.Contains(options, key) {
			return invalid("Unknown configuration option.")
		}
		if !explicit {
			index++
			if index == len(args) || strings.HasPrefix(args[index], "--") {
				return invalid("A configuration option is missing its value.")
			}
			value = args[index]
		}
		if !slices.Contains(repeated, key) && c.has(key) {
			return invalid("A configuration option was provided more than once.")
		}
		for _, choice := range strings.Fields(definition.choices) {
			name, values, _ := strings.Cut(choice, "=")
			if key == name && !slices.Contains(strings.Split(values, ","), value) {
				return invalid("Invalid option value. Expected one of: " + values + ".")
			}
		}
		c.flags[key] = append(c.flags[key], value)
	}
	if len(c.args) < definition.min || definition.max >= 0 && len(c.args) > definition.max {
		return invalid("Unexpected number of configuration arguments.")
	}
	if c.has("connect") && c.has("no-connect") {
		return invalid("Use one connection mode.")
	}
	return nil
}

func (c *command) help(name string) (int, error) {
	catalog := c.helpEntries()
	entry := catalog[c.name]
	var text strings.Builder
	if entry.Summary != "" {
		fmt.Fprintln(&text, entry.Summary)
	}
	fmt.Fprintf(&text, "\nUSAGE\n  $ nocobase %s", c.name)
	for _, arg := range entry.Args {
		if arg.Required {
			fmt.Fprintf(&text, " %s", strings.ToUpper(arg.Name))
		} else {
			fmt.Fprintf(&text, " [%s]", strings.ToUpper(arg.Name))
		}
	}
	if len(entry.Args) == 0 {
		if name == "store import" {
			text.WriteString(" FILE")
		}
		if name == "get" || name == "unset" {
			text.WriteString(" [PATH...]")
		}
		if name == "set" {
			text.WriteString(" [PATH=VALUE...]")
		}
	}
	text.WriteString(" [flags]\n")
	if definition, ok := commands[name]; ok {
		if entry.Description != "" {
			fmt.Fprintf(&text, "\nDESCRIPTION\n  %s\n", entry.Description)
		}
		text.WriteString("\nFLAGS\n")
		if len(entry.Flags) > 0 {
			for _, flag := range entry.Flags {
				fmt.Fprintf(&text, "  --%s  %s\n", flag.Name, flag.Description)
			}
		} else {
			for _, flag := range strings.Fields(definition.options + " " + definition.booleans) {
				fmt.Fprintf(&text, "  --%s\n", flag)
			}
		}
		text.WriteString("  --json  Format output as JSON.\n  --help  Show command help.\n")
		if len(entry.Examples) > 0 {
			text.WriteString("\nEXAMPLES\n")
			for _, example := range entry.Examples {
				fmt.Fprintf(&text, "  $ %s\n", example.Command)
			}
		}
	} else {
		text.WriteString("\nCOMMANDS\n")
		for _, candidate := range sortedKeys(commands) {
			if name == "config" || strings.HasPrefix(candidate, "store ") {
				id := "config " + candidate
				fmt.Fprintf(&text, "  %s", id)
				if summary := catalog[id].Summary; summary != "" {
					fmt.Fprintf(&text, "  %s", summary)
				}
				text.WriteByte('\n')
			}
		}
	}
	if _, err := io.WriteString(c.stdout, strings.TrimLeft(text.String(), "\n")); err != nil {
		return 1, err
	}
	return 0, nil
}

type helpEntry struct {
	ID, Summary, Description string
	Args                     []struct {
		Name     string
		Required bool
	}
	Flags    []struct{ Name, Description string }
	Examples []struct{ Command string }
}

func (c *command) helpEntries() map[string]helpEntry {
	out := map[string]helpEntry{}
	data, err := os.ReadFile(filepath.Join(deploymentDir(c.root), "runtime", "management.json"))
	if err != nil {
		return out
	}
	var metadata struct {
		Catalog struct{ Commands []helpEntry }
	}
	if json.Unmarshal(data, &metadata) != nil {
		return out
	}
	for _, entry := range metadata.Catalog.Commands {
		if strings.HasPrefix(entry.ID, "config ") {
			out[entry.ID] = entry
		}
	}
	return out
}

func (c *command) report(stderr io.Writer, result object, failure *failure) (int, error) {
	if c.printErr != nil {
		return 1, c.printErr
	}
	code := 0
	if failure != nil {
		code = failure.exit
	}
	if c.json {
		status := "success"
		if c.noop {
			status = "success-noop"
		}
		doc := object{"schemaVersion": 1, "command": c.name, "ok": failure == nil, "status": status, "warnings": c.warnings}
		if failure == nil {
			doc["result"] = result
		} else {
			doc["status"], doc["error"] = "failure", failure
		}
		encoder := json.NewEncoder(c.stdout)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(doc); err != nil {
			return 1, err
		}
		return code, nil
	}
	for _, warning := range c.warnings {
		if _, err := fmt.Fprintln(stderr, warning); err != nil {
			return 1, err
		}
	}
	if failure != nil {
		return code, failure
	}
	return code, nil
}

var namePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func validPath(path string) bool {
	parts := strings.Split(path, ".")
	if len(parts) > 16 {
		return false
	}
	for _, part := range parts {
		if !namePattern.MatchString(part) || part == "__proto__" || part == "prototype" || part == "constructor" {
			return false
		}
	}
	return true
}

func matches(path string, prefixes []string) bool {
	return len(prefixes) == 0 || slices.ContainsFunc(prefixes, func(prefix string) bool { return path == prefix || strings.HasPrefix(path, prefix+".") })
}
