package cliclient

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"
)

func (c *client) commandHelp(cmd *command) string {
	var text strings.Builder
	text.WriteString(cmd.Summary)
	if cmd.Description != "" {
		text.WriteString("\n\n" + cmd.Description)
	}
	fmt.Fprintf(&text, "\n\nUSAGE\n  $ %s %s", c.Bin, commandName(cmd.ID))
	for _, i := range positional(cmd) {
		p := cmd.Parameters[i]
		if p.Required {
			fmt.Fprintf(&text, " <%s>", p.Name)
		} else {
			fmt.Fprintf(&text, " [<%s>]", p.Name)
		}
	}
	text.WriteString(" [flags]\n")
	if pos := positional(cmd); len(pos) > 0 {
		text.WriteString("\nARGUMENTS\n")
		for _, i := range pos {
			writeParameterHelp(&text, cmd.Parameters[i])
		}
	}
	text.WriteString("\nFLAGS\n")
	for _, p := range cmd.Parameters {
		if p.Position == nil {
			writeParameterHelp(&text, p)
		}
		if p.ContentFile {
			fmt.Fprintf(&text, "  --%s-file <path>    Read this value from a file.\n", p.Name)
		}
	}
	if cmd.Body != nil && cmd.Body.File != "" {
		fmt.Fprintf(&text, "  --%s <file.json>    Read the JSON request body from a file.\n", cmd.Body.File)
	}
	if cmd.Output.Kind == "download" {
		text.WriteString("  --out <path>    Save to this file or directory.\n")
	}
	if cmd.Idempotency != nil {
		text.WriteString("  --operation-key <key>    Reuse an operation key for the same request.\n  --dry-run    Validate locally without sending the request.\n")
	}
	if cmd.Confirm != "" {
		text.WriteString("  -y, --yes    Go ahead without asking.\n")
	}
	for _, p := range cmd.Parameters {
		if p.FromEnv != "" {
			text.WriteString("  --from-env    Read the value from the named environment variable.\n")
			break
		}
	}
	text.WriteString("  --json    Print one JSON document.\n  --profile <name>    Act as this profile.\n  -q, --quiet    Suppress human-readable success output.\n  --no-color    Print plain text.\n")
	if len(cmd.Examples) != 0 {
		text.WriteString("\nEXAMPLES\n")
		for _, example := range cmd.Examples {
			fmt.Fprintf(&text, "  $ %s %s\n", c.Bin, example)
		}
	}
	return strings.TrimRight(text.String(), "\n")
}

func writeParameterHelp(text *strings.Builder, p parameter) {
	flag := label(p)
	if p.Position == nil && p.Type != "boolean" {
		flag += " <" + p.Type + ">"
	}
	if p.Alias != "" {
		flag += ", -" + p.Alias
	}
	fmt.Fprintf(text, "  %-26s  %s", flag, p.Description)
	if p.Required {
		text.WriteString(" (required)")
	}
	if len(p.Enum) != 0 {
		text.WriteString(" (" + strings.Join(p.Enum, ", ") + ")")
	}
	if len(p.Default) != 0 {
		text.WriteString(" (default: " + string(p.Default) + ")")
	}
	text.WriteByte('\n')
}

func listCommands(commands []command, prefix string) string {
	var lines []string
	for _, cmd := range commands {
		if prefix != "" && !strings.HasPrefix(cmd.ID, prefix+":") {
			continue
		}
		lines = append(lines, fmt.Sprintf("  %-30s  %s", commandName(cmd.ID), cmd.Summary))
	}
	if len(lines) == 0 {
		return ""
	}
	sort.Strings(lines)
	return "COMMANDS\n" + strings.Join(lines, "\n")
}

func (c *client) docs(args []string, m *manifest) int {
	id, _ := resolveID(args, func(id string) bool { return m.command(id) != nil })
	if cmd := m.command(id); cmd != nil {
		text := c.commandHelp(cmd) + "\n\nOUTPUT\n  " + outputHelp(cmd.Output) + "\n\nWHO\n  " + strings.Join(cmd.Identities, ", ")
		if cmd.Action != "" {
			text += "\n  Requires the action " + cmd.Action + "."
		}
		if len(cmd.RequiresAll) != 0 {
			text += "\n  Requires all of " + strings.Join(cmd.RequiresAll, ", ") + "."
		}
		if len(cmd.RequiresAny) != 0 {
			text += "\n  Requires one of " + strings.Join(cmd.RequiresAny, ", ") + "."
		}
		if cmd.Confirm != "" {
			text += "\n\nCONFIRMATION\n  Asks \"" + cmd.Confirm + "\" unless --yes is given."
		}
		text += "\n\nREQUEST\n  " + cmd.Method + " " + cmd.Path
		if cmd.OperationID != "" {
			text += " (" + cmd.OperationID + ")"
		}
		return c.showResult("docs", map[string]any{"command": cmd, "text": text}, text, false)
	}
	if err := c.withheld(args, m); err != nil {
		return c.showError("docs", err)
	}
	prefix := strings.Join(words(args), ":")
	out := make([]map[string]string, 0, len(m.Commands))
	for _, cmd := range m.Commands {
		if prefix == "" || strings.HasPrefix(cmd.ID, prefix+":") {
			out = append(out, map[string]string{"command": commandName(cmd.ID), "summary": cmd.Summary})
		}
	}
	result := map[string]any{"commands": out}
	text := listCommands(m.Commands, prefix)
	if len(args) == 0 {
		result["identity"] = m.Identity
		text = fmt.Sprintf("%s on the command line. Commands offered to %s.\n\n%s", c.DisplayName, m.Identity.DisplayName, text)
	} else if len(out) == 0 {
		return c.showError("docs", fail("INVALID_USAGE", "No command `"+c.Bin+" "+commandName(prefix)+"`.", exitNotFound))
	}
	return c.showResult("docs", result, text, false)
}

func outputHelp(output outputSpec) string {
	switch output.Kind {
	case "list":
		if len(output.Columns) != 0 {
			return "A table of " + strings.Join(output.Columns, ", ") + ". JSON includes every field and paging metadata."
		}
		return "A list. JSON includes every field and paging metadata."
	case "download":
		return "A file saved in the current directory or the path specified by --out."
	case "empty":
		return "Prints Done. on success."
	default:
		return "One record. JSON includes the record in result.data."
	}
}

func renderAnswer(cmd *command, result answer) string {
	truncated := false
	cell := func(value any) string {
		if value == nil {
			return ""
		}
		text := requestText(value)
		line := strings.Join(strings.Fields(text), " ")
		if hasPrefix(text, "http://", "https://") && line == text && !strings.ContainsRune(text, ' ') {
			return text
		}
		if utf8.RuneCountInString(line) <= 80 {
			return line
		}
		truncated = true
		return string([]rune(line)[:79]) + "…"
	}
	message := textOf(result.Meta["message"])
	var text string
	switch data := result.Data.(type) {
	case []any:
		columns := cmd.Output.Columns
		if len(columns) == 0 && len(data) != 0 {
			if first, ok := data[0].(map[string]any); ok {
				for _, key := range orderedKeys(first, result.fieldOrder) {
					switch first[key].(type) {
					case []any, map[string]any:
					default:
						columns = append(columns, key)
					}
				}
				columns = columns[:min(len(columns), 6)]
			}
		}
		if len(columns) == 0 {
			columns = []string{"value"}
		}
		if len(data) == 0 {
			text = "(none)"
		} else {
			text = renderTable(data, columns, cell)
		}
		if message != "" {
			text = message + "\n" + text
		}
		if next := textOf(result.Meta["nextPageToken"]); next != "" {
			text += "\n(more: --page-token " + next + ")"
		}
	case map[string]any:
		if message != "" {
			return message
		}
		if len(data) == 0 {
			return "(empty)"
		}
		keys := orderedKeys(data, result.fieldOrder)
		width := 0
		for _, key := range keys {
			width = max(width, utf8.RuneCountInString(key))
		}
		lines := make([]string, 0, len(keys))
		for _, key := range keys {
			lines = append(lines, fmt.Sprintf("%-*s  %s", width, key, cell(data[key])))
		}
		text = strings.Join(lines, "\n")
	case nil:
		if message != "" {
			return message
		}
		return "Done."
	default:
		if message != "" {
			return message
		}
		return requestText(data)
	}
	if truncated {
		text += "\n(Some fields were truncated. Use --json for the complete output.)"
	}
	return text
}

// responseFieldOrder reads the data record (or first record in a list) in wire order.
func responseFieldOrder(raw []byte) []string {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	open, err := decoder.Token()
	if err != nil || open != json.Delim('{') {
		return nil
	}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return nil
		}
		if key == "data" {
			break
		}
		if decoder.Decode(new(json.RawMessage)) != nil {
			return nil
		}
	}
	open, err = decoder.Token()
	if open == json.Delim('[') && decoder.More() {
		open, err = decoder.Token()
	}
	if err != nil || open != json.Delim('{') {
		return nil
	}
	var order []string
	var skip json.RawMessage
	for decoder.More() {
		key, err := decoder.Token()
		name, ok := key.(string)
		if err != nil || !ok || decoder.Decode(&skip) != nil {
			return nil
		}
		if !slices.Contains(order, name) {
			order = append(order, name)
		}
	}
	return order
}

func orderedKeys(object map[string]any, fieldOrder []string) []string {
	if len(fieldOrder) == len(object) {
		return fieldOrder
	}
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func renderTable(items []any, columns []string, cell func(any) string) string {
	rows := make([][]string, len(items)+1)
	rows[0] = make([]string, len(columns))
	widths := make([]int, len(columns))
	for i, column := range columns {
		rows[0][i] = strings.ToUpper(column)
		widths[i] = utf8.RuneCountInString(rows[0][i])
	}
	for i, item := range items {
		row := make([]string, len(columns))
		for j, column := range columns {
			value := valueAt(item, column)
			if column == "value" {
				if _, ok := item.(map[string]any); !ok {
					value = item
				}
			}
			row[j] = cell(value)
			widths[j] = max(widths[j], utf8.RuneCountInString(row[j]))
		}
		rows[i+1] = row
	}
	var text strings.Builder
	for i, row := range rows {
		if i != 0 {
			text.WriteByte('\n')
		}
		last := len(row) - 1
		for last > 0 && row[last] == "" {
			last--
		}
		for j, value := range row[:last+1] {
			text.WriteString(value)
			if j != last {
				text.WriteString(strings.Repeat(" ", widths[j]-utf8.RuneCountInString(value)+2))
			}
		}
	}
	return text.String()
}

var safeBin = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

func (c *client) completion(args []string) int {
	if len(args) != 1 || !safeBin.MatchString(c.Bin) {
		return c.showError("completion", usage("Give one shell: bash, zsh, or fish."))
	}
	bin := c.Bin
	fn := "_" + strings.NewReplacer("-", "_", ".", "_").Replace(bin) + "_complete"
	var script string
	switch args[0] {
	case "bash":
		script = fmt.Sprintf("%s() {\n  local IFS=$'\\n'\n  COMPREPLY=($(%s __complete -- \"${COMP_WORDS[@]:1:COMP_CWORD-1}\" \"${COMP_WORDS[COMP_CWORD]}\" 2>/dev/null))\n}\ncomplete -o default -F %s %s", fn, bin, fn, bin)
	case "zsh":
		script = fmt.Sprintf("#compdef %s\n%s() {\n  local -a completions\n  completions=(\"${(@f)$(%s __complete -- \"${words[@]:1:CURRENT-2}\" \"${words[CURRENT]}\" 2>/dev/null)}\")\n  compadd -a completions\n}\ncompdef %s %s", bin, fn, bin, fn, bin)
	case "fish":
		script = fmt.Sprintf("complete -c %s -f -a '(%s __complete -- (commandline -opc)[2..-1] (commandline -ct) 2>/dev/null)'", bin, bin)
	default:
		return c.showError("completion", usage("Unsupported shell %s.", args[0]))
	}
	return c.showText(script)
}

func restForCompletion(args []string) []string {
	if len(args) != 0 && args[0] == "--" {
		return args[1:]
	}
	return args
}

func (c *client) complete(args []string) int {
	var current string
	if len(args) != 0 {
		current, args = args[len(args)-1], args[:len(args)-1]
	}
	var cmds []command
	if s, err := c.currentSession(); err == nil && s != nil {
		if _, _, cached := c.manifestCache(s); cached != nil {
			cmds = cached.Manifest.Commands
		}
	}
	var choices []string
	if strings.HasPrefix(current, "-") {
		choices = []string{"--profile", "--json", "--help", "--quiet", "--dry-run", "--no-color", "--yes"}
		for i := range cmds {
			cmd := &cmds[i]
			if !slices.Equal(strings.Split(cmd.ID, ":"), args) {
				continue
			}
			for _, p := range cmd.Parameters {
				if p.Position == nil {
					choices = append(choices, "--"+p.Name)
				}
				if p.ContentFile {
					choices = append(choices, "--"+p.Name+"-file")
				}
			}
			if cmd.Idempotency != nil {
				choices = append(choices, "--operation-key")
			}
			if cmd.Body != nil && cmd.Body.File != "" {
				choices = append(choices, "--"+cmd.Body.File)
			}
			if cmd.Output.Kind == "download" {
				choices = append(choices, "--out")
			}
		}
	} else {
		appendNext := func(id string) {
			parts := strings.Split(id, ":")
			if len(parts) > len(args) && slices.Equal(parts[:len(args)], args) {
				choices = append(choices, parts[len(args)])
			}
		}
		for id := range staticHelp {
			appendNext(id)
		}
		for _, cmd := range cmds {
			appendNext(cmd.ID)
		}
		if len(args) == 1 && args[0] == "completion" {
			choices = append(choices, "bash", "zsh", "fish")
		}
		if len(args) != 0 && strings.HasPrefix(args[len(args)-1], "--") {
			last := strings.TrimPrefix(args[len(args)-1], "--")
			for _, cmd := range cmds {
				if strings.Join(words(args), ":") != cmd.ID {
					continue
				}
				for _, p := range cmd.Parameters {
					if p.Name == last {
						choices = append(choices, p.Enum...)
					}
				}
			}
		}
	}
	sort.Strings(choices)
	for _, value := range slices.Compact(choices) {
		if strings.HasPrefix(value, current) {
			fmt.Fprintln(c.Out, value)
		}
	}
	return 0
}
