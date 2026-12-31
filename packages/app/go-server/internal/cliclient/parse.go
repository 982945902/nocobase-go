package cliclient

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
)

type localFile struct {
	path, name string
	size       int64
}

type call struct {
	values            map[int]any
	fields            map[string]any
	uploads           map[int][]localFile
	ticket            *localFile
	operationKey, out string
	dry               bool
}

func positional(cmd *command) []int {
	var result []int
	for i, p := range cmd.Parameters {
		if p.Position != nil {
			result = append(result, i)
		}
	}
	sort.SliceStable(result, func(i, j int) bool { return *cmd.Parameters[result[i]].Position < *cmd.Parameters[result[j]].Position })
	return result
}

func label(p parameter) string {
	if p.Position != nil {
		return "<" + p.Name + ">"
	}
	return "--" + p.Name
}

func parseScalar(p parameter, raw string) (any, *failure) {
	switch p.Type {
	case "number", "integer", "number[]":
		text := strings.TrimSpace(raw)
		var value float64
		var err error
		if hasPrefix(strings.ToLower(text), "0x", "0o", "0b") {
			var integer uint64
			integer, err = strconv.ParseUint(text, 0, 64)
			value = float64(integer)
		} else {
			value, err = strconv.ParseFloat(text, 64)
		}
		if err != nil || math.IsInf(value, 0) || math.IsNaN(value) || strings.Contains(text, "_") {
			return nil, usage("%s must be a number.", label(p))
		}
		if p.Type == "integer" && math.Trunc(value) != value {
			return nil, usage("%s must be a whole number.", label(p))
		}
		return value, nil
	case "boolean":
		if raw != "true" && raw != "false" {
			return nil, usage("%s must be true or false.", label(p))
		}
		return raw == "true", nil
	case "json":
		var value any
		if decodeJSON([]byte(raw), &value) == nil {
			return value, nil
		}
		return raw, nil
	default:
		if len(p.Enum) != 0 && !slices.Contains(p.Enum, raw) {
			return nil, usage("%s must be one of %s.", label(p), strings.Join(p.Enum, ", "))
		}
		return raw, nil
	}
}

func collect(p parameter, previous any, raw string) (any, *failure) {
	value, err := parseScalar(p, raw)
	if err != nil {
		return nil, err
	}
	if p.Type == "string[]" || p.Type == "number[]" {
		list, _ := previous.([]any)
		return append(list, value), nil
	}
	if p.Type == "json" {
		if _, ok := value.(string); ok {
			if name, data, found := strings.Cut(raw, "="); found && name != "" {
				fields, ok := previous.(map[string]any)
				if !ok {
					fields = make(map[string]any)
				}
				fields[name] = data
				return fields, nil
			}
		}
	}
	return value, nil
}

func (c *client) parseCall(cmd *command, args []string) (*call, *failure) {
	out := &call{values: make(map[int]any), fields: make(map[string]any), uploads: make(map[int][]localFile), dry: c.flags.dry}
	flags := make(map[string]int)
	content := make(map[string]int)
	filePaths := make(map[int][]string)
	contentPaths := make(map[int]string)
	var positionalArgs []string
	var bodyPath *string
	fromEnv, selectedFromEnv, changedFlag := -1, false, -1
	for i, p := range cmd.Parameters {
		if p.Position == nil {
			flags[p.Name] = i
			if p.Alias != "" {
				flags[p.Alias] = i
			}
		}
		if p.FromEnv != "" && fromEnv == -1 {
			fromEnv = i
		}
		if p.ContentFile {
			content[p.Name+"-file"] = i
		}
	}
	for i := 0; i < len(args); i++ {
		word := args[i]
		if word == "--" {
			positionalArgs = append(positionalArgs, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(word, "-") || word == "-" {
			positionalArgs = append(positionalArgs, word)
			continue
		}
		name, inline, hasInline := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(word, "-"), "-"), "=")
		next := func() (string, *failure) {
			if hasInline {
				return inline, nil
			}
			if i+1 == len(args) {
				return "", usage("--%s needs a value.", name)
			}
			i++
			return args[i], nil
		}
		index, known := flags[name]
		switch {
		case name == "operation-key" && cmd.Idempotency != nil:
			if out.operationKey != "" {
				return nil, usage("--operation-key may only be specified once.")
			}
			value, err := next()
			if err != nil {
				return nil, err
			}
			if err := checkOperationKey(cmd.Idempotency, value); err != nil {
				return nil, err
			}
			out.operationKey = value
		case word == "--from-env" && fromEnv >= 0:
			selectedFromEnv = true
		case known:
			p := cmd.Parameters[index]
			switch {
			case p.Changed != nil:
				switch {
				case !hasInline || inline == "true":
					changedFlag = index
				case inline == "false":
					changedFlag = -1
				default:
					return nil, usage("--%s must be true or false.", name)
				}
			case p.Type == "boolean" && !p.Binary && !hasInline:
				out.values[index] = true
			default:
				value, err := next()
				if err != nil {
					return nil, err
				}
				if p.In == "file" || p.Binary || p.Ticket != nil {
					filePaths[index] = append(filePaths[index], value)
					continue
				}
				collected, err := collect(p, out.values[index], value)
				if err != nil {
					return nil, err
				}
				out.values[index] = collected
			}
		default:
			if neg, ok := flags[strings.TrimPrefix(name, "no-")]; ok && strings.HasPrefix(name, "no-") {
				p := cmd.Parameters[neg]
				if p.Changed != nil {
					changedFlag = -1
					continue
				}
				if p.Type == "boolean" {
					out.values[neg] = false
					continue
				}
			}
			if at, ok := content[name]; ok {
				value, err := next()
				if err != nil {
					return nil, err
				}
				contentPaths[at] = value
				continue
			}
			if cmd.Body != nil && cmd.Body.File != "" && name == cmd.Body.File {
				value, err := next()
				if err != nil {
					return nil, err
				}
				bodyPath = &value
				continue
			}
			if cmd.Output.Kind == "download" && name == "out" {
				value, err := next()
				if err != nil {
					return nil, err
				}
				if value == "" {
					return nil, usage("--out needs a path.")
				}
				out.out = c.localPath(value)
				continue
			}
			return nil, usage("Unknown flag %s. Run `%s %s --help`.", strings.Split(word, "=")[0], c.Bin, commandName(cmd.ID))
		}
	}
	positions := positional(cmd)
	if len(positionalArgs) > len(positions) {
		return nil, usage("Too many arguments: %s %s takes %d.", c.Bin, commandName(cmd.ID), len(positions))
	}
	for i, raw := range positionalArgs {
		index := positions[i]
		value, err := parseScalar(cmd.Parameters[index], raw)
		if err != nil {
			return nil, err
		}
		out.values[index] = value
	}
	for i, p := range cmd.Parameters {
		if path, ok := contentPaths[i]; ok {
			if _, exists := out.values[i]; exists {
				return nil, usage("Give --%s or --%s-file, not both.", p.Name, p.Name)
			}
			data, err := os.ReadFile(c.localPath(path))
			if err != nil {
				return nil, usage("--%s-file: cannot read %s.", p.Name, path)
			}
			if p.ContentFileNonEmpty && strings.TrimSpace(string(data)) == "" {
				return nil, usage("--%s-file: %s must not be empty or whitespace-only.", p.Name, path)
			}
			var value any = string(data)
			if p.Type == "json" && decodeJSON(data, &value) != nil {
				return nil, usage("--%s-file: %s is not valid JSON.", p.Name, path)
			}
			out.values[i] = value
		}
		if paths := filePaths[i]; len(paths) > 0 {
			if len(paths) > 1 && (p.Ticket != nil || (!p.Binary && (p.Upload == nil || !p.Upload.Multiple))) {
				return nil, usage("--%s takes one file.", p.Name)
			}
			var maxBytes *int64
			var accept []string
			if p.Ticket != nil {
				maxBytes, accept = &p.Ticket.MaxBytes, p.Ticket.Accept
			}
			if p.Upload != nil {
				maxBytes = p.Upload.MaxBytes
			}
			files := make([]localFile, 0, len(paths))
			for _, path := range paths {
				file, err := c.getFile(path, maxBytes, accept)
				if err != nil {
					return nil, err
				}
				files = append(files, file)
			}
			switch {
			case p.Ticket != nil:
				out.ticket = &files[0]
			case p.Upload != nil:
				out.uploads[i] = files
			default:
				out.values[i] = files
			}
		}
	}
	if changedFlag >= 0 {
		p := cmd.Parameters[changedFlag]
		files, err := c.changedFiles(p.Changed, p.Name)
		if err != nil {
			return nil, err
		}
		out.values[changedFlag] = files
	}
	if selectedFromEnv {
		p := cmd.Parameters[fromEnv]
		if _, exists := out.values[fromEnv]; exists {
			return nil, usage("Give %s or --from-env, not both.", label(p))
		}
		var name, source string
		for i, param := range cmd.Parameters {
			if param.Field == p.FromEnv {
				name, source = textOf(out.values[i]), label(param)
				break
			}
		}
		if source == "" {
			source = p.FromEnv
		}
		if name == "" {
			return nil, usage("--from-env reads the environment variable named by %s; give it.", source)
		}
		value, found := c.LookupEnv(name)
		if !found {
			return nil, usage("--from-env: %s is not set in this environment.", name)
		}
		out.values[fromEnv] = value
	}
	if bodyPath != nil {
		data, err := os.ReadFile(c.localPath(*bodyPath))
		if err != nil {
			return nil, usage("--%s: cannot read %s.", cmd.Body.File, *bodyPath)
		}
		if !json.Valid(data) {
			return nil, usage("%s is not valid JSON.", *bodyPath)
		}
		if decodeJSON(data, &out.fields) != nil || out.fields == nil {
			return nil, usage("%s must hold a JSON object.", *bodyPath)
		}
		for i, p := range cmd.Parameters {
			if value, there := out.fields[p.Field]; p.In == "body" && p.ContentFileNonEmpty && there && value == nil {
				if _, set := out.values[i]; set {
					return nil, usage("Cannot clear %s in --%s and also give --%s or --%s-file.", p.Field, cmd.Body.File, p.Name, p.Name)
				}
			}
		}
	}
	if err := c.completeArguments(cmd, out, bodyPath != nil); err != nil {
		return nil, err
	}
	return out, nil
}

func checkOperationKey(spec *operationSpec, value string) *failure {
	if len(value) < spec.MinLength || (spec.MaxLength != nil && len(value) > *spec.MaxLength) || strings.TrimSpace(value) != value || strings.IndexFunc(value, func(ch rune) bool { return ch < 32 || ch > 126 }) >= 0 {
		return usage("Invalid --operation-key: use a printable ASCII value satisfying the declared length constraints, without surrounding whitespace.")
	}
	return nil
}

func (c *client) completeArguments(cmd *command, call *call, bodyGiven bool) *failure {
	dryIndex := -1
	for i, p := range cmd.Parameters {
		if p.Name == "dry-run" && p.Type == "boolean" {
			dryIndex = i
		}
		_, set := call.values[i]
		_, inBody := call.fields[p.Field]
		if set || (p.In == "body" && inBody) || len(p.Env) == 0 {
			continue
		}
		if raw := c.envDefault(p.Env); raw != "" {
			value, err := collect(p, nil, raw)
			if err != nil {
				return err
			}
			call.values[i] = value
		}
	}
	if call.dry && dryIndex < 0 && cmd.Idempotency == nil {
		err := fail("DRY_RUN_UNSUPPORTED", fmt.Sprintf("The server offers no dry run of `%s %s`; nothing was sent.", c.Bin, commandName(cmd.ID)), exitValidation)
		err.Suggestions = []suggestion{c.hint("Read what it does before running it without --dry-run.", append(strings.Split(cmd.ID, ":"), "--help")...)}
		return err
	}
	if call.dry && dryIndex >= 0 {
		call.values[dryIndex] = true
	}
	var missing []parameter
	for i, p := range cmd.Parameters {
		if !p.Required {
			continue
		}
		_, set := call.values[i]
		_, inBody := call.fields[p.Field]
		if set || (p.In == "body" && inBody) || len(call.uploads[i]) != 0 || (p.Ticket != nil && call.ticket != nil) || len(p.Default) != 0 {
			continue
		}
		if c.interactive() && p.In != "file" && !p.Binary && p.Ticket == nil {
			prompt := label(p)
			if p.Description != "" {
				prompt += ", " + strings.TrimSuffix(p.Description, ".")
			}
			if len(p.Enum) != 0 {
				prompt += " (" + strings.Join(p.Enum, ", ") + ")"
			}
			if text := c.ask(prompt + ": "); text != "" {
				value, err := collect(p, nil, text)
				if err != nil {
					return err
				}
				call.values[i] = value
				continue
			}
		}
		missing = append(missing, p)
	}
	if len(missing) != 0 {
		return c.missingArguments(cmd, missing)
	}
	if cmd.Body != nil && cmd.Body.Required && cmd.Body.File != "" && !bodyGiven {
		for i := range call.values {
			if cmd.Parameters[i].In == "body" {
				return nil
			}
		}
		return usage("--%s <file.json> is required.", cmd.Body.File)
	}
	return nil
}

func (c *client) missingArguments(cmd *command, missing []parameter) *failure {
	names := make([]string, 0, len(missing))
	labels := make([]string, 0, len(missing))
	suggestions := make([]suggestion, 0, len(missing)+1)
	for _, p := range missing {
		name := label(p)
		switch {
		case p.Ticket != nil:
			name += " <file>"
		case p.ContentFile && p.Position == nil:
			name += " (or --" + p.Name + "-file <path>)"
		}
		names = append(names, p.Name)
		labels = append(labels, name)
		message := "Pass " + name + "."
		if p.Description != "" {
			message = "Pass " + name + ": " + p.Description
		}
		suggestions = append(suggestions, suggestion{Message: message})
	}
	err := fail("MISSING_ARGUMENT", fmt.Sprintf("%s %s needs %s.", c.Bin, commandName(cmd.ID), strings.Join(labels, ", ")), exitValidation)
	err.Suggestions = append(suggestions, c.hint("See its arguments and flags.", append(strings.Split(cmd.ID, ":"), "--help")...))
	err.Details = map[string]any{"missing": names}
	return err
}

func (c *client) envDefault(sources []json.RawMessage) string {
	for _, source := range sources {
		var name string
		if json.Unmarshal(source, &name) == nil {
			if value, _ := c.LookupEnv(name); value != "" {
				return value
			}
			continue
		}
		var spec struct{ File, Path string }
		if json.Unmarshal(source, &spec) != nil {
			continue
		}
		path, _ := c.LookupEnv(spec.File)
		if path == "" {
			continue
		}
		data, err := os.ReadFile(c.localPath(path))
		if err != nil {
			continue
		}
		var decoded any
		if decodeJSON(data, &decoded) != nil {
			continue
		}
		switch value := valueAt(decoded, spec.Path).(type) {
		case string:
			if value != "" {
				return value
			}
		case json.Number:
			return value.String()
		}
	}
	return ""
}
