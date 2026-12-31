package chat

import (
	"context"
	"maps"
	"slices"
	"strings"

	"nocobase.local/server/internal/agents/models"
	"nocobase.local/server/internal/agents/online"
	"nocobase.local/server/internal/authorization"
)

// ChatTool describes a server-registered model tool. Permissions, validation,
// and public projections come from trusted application code.
type ChatTool struct {
	Definition   models.Tool
	Version      string
	Approval     bool
	Action       authorization.Check
	RecordID     func(object) string
	Validate     func(object) error
	PublicInput  func(object) (any, error)
	PublicOutput func(any) (any, error)
	Execute      func(context.Context, string, object) (any, error)
	DemoReadOnly bool
	DemoMock     string
}

type boundTool struct {
	definition   models.Tool
	tool         online.Tool
	version      string
	approval     bool
	publicInput  func(object) (any, error)
	publicOutput func(any) (any, error)
}

func (s *service) snapshotOnlineTools(ctx context.Context, config object) error {
	versions := object{}
	if !s.options.Demo.Enabled() {
		versions["bash"], versions["skill"] = "1", "1"
		ids, err := s.options.Online.DefaultSkillIDs(ctx)
		if err != nil {
			return err
		}
		config["skill"] = ids
	} else {
		config["skill"] = []string{}
	}
	for name, tool := range s.options.Tools {
		if tool.Execute != nil || s.options.Demo.Enabled() && tool.DemoMock != "" {
			versions[name] = chatToolVersion(tool)
		}
	}
	names := slices.Sorted(maps.Keys(versions))
	if names == nil {
		names = []string{}
	}
	config["tool"] = names
	config["toolVersions"] = versions
	return nil
}

func chatToolVersion(tool ChatTool) string {
	if tool.Version == "" {
		return "1"
	}
	return tool.Version
}

func sandboxTools(exec *online.Execution) map[string]boundTool {
	return map[string]boundTool{
		"bash":  {definition: models.Tool{Name: "bash", Description: "Run Bash in a virtual sandbox. Scratch files are under /tmp and skills are read-only under /skills. Use virtual commands such as cat, ls, grep, find, head and wc.", Parameters: singleStringSchema("command")}, tool: exec.BashTool(), version: "1"},
		"skill": {definition: models.Tool{Name: "skill", Description: "Read a selected skill's SKILL.md and list its files.", Parameters: singleStringSchema("name")}, tool: exec.SkillTool(), version: "1"},
	}
}

func singleStringSchema(key string) object {
	return object{"type": "object", "properties": object{key: object{"type": "string"}}, "required": []string{key}, "additionalProperties": false}
}

func configuredStrings(value any) []string {
	if items, ok := value.([]string); ok {
		return items
	}
	items, _ := value.([]any)
	result := make([]string, 0, len(items))
	for _, item := range items {
		if name, ok := item.(string); ok {
			result = append(result, name)
		}
	}
	return result
}

func (s *service) bindOnlineTools(ctx context.Context, c conversation, exec *online.Execution) (map[string]boundTool, []models.Tool, string, error) {
	active := make(map[string]boundTool, len(s.options.Tools)+2)
	if !s.options.Demo.Enabled() {
		maps.Copy(active, sandboxTools(exec))
	}
	for name, registered := range s.options.Tools {
		version := chatToolVersion(registered)
		call := func(ctx context.Context, args object) (any, error) {
			if !s.options.Demo.Enabled() {
				return registered.Execute(ctx, c.owner, args)
			}
			return s.options.Demo.ExecuteChatTool(ctx, name, registered.DemoReadOnly && registered.Execute != nil, registered.DemoMock, args, func(ctx context.Context) (any, error) { return registered.Execute(ctx, c.owner, args) })
		}
		if s.options.Demo.Enabled() {
			policy, err := s.options.Demo.ChatToolPolicy(ctx, name)
			if err != nil {
				return nil, nil, "", err
			}
			if !((policy == "" || policy == "read") && registered.DemoReadOnly && registered.Execute != nil || (policy == "" || policy == "mock") && registered.DemoMock != "") {
				continue
			}
		} else if registered.Execute == nil {
			continue
		}
		active[name] = boundTool{definition: registered.Definition, tool: online.Tool{Name: name, Action: registered.Action, RecordID: registered.RecordID, Validate: registered.Validate, Execute: call}, version: version, approval: registered.Approval, publicInput: registered.PublicInput, publicOutput: registered.PublicOutput}
	}
	_, binding, _ := onlineMetadata(c)
	config := obj(binding["config"])
	if selection, present := config["tool"]; present {
		chosen := configuredStrings(selection)
		for name := range active {
			if !slices.Contains(chosen, name) {
				delete(active, name)
			}
		}
		for _, name := range chosen {
			if _, ok := active[name]; !ok && !s.options.Demo.Enabled() {
				return nil, nil, "", invalid("A configured tool has changed or is unavailable.")
			}
		}
	}
	versions := obj(config["toolVersions"])
	definitions := make([]models.Tool, 0, len(active))
	for _, name := range slices.Sorted(maps.Keys(active)) {
		tool := active[name]
		if version, has := versions[name]; has && version != tool.version {
			return nil, nil, "", invalid("A configured tool has changed or is unavailable.")
		}
		definitions = append(definitions, tool.definition)
	}
	var instructions string
	if _, hasBash := active["bash"]; hasBash || active["skill"].tool.Name != "" {
		var err error
		instructions, err = exec.Instructions(ctx)
		if err != nil {
			return nil, nil, "", err
		}
	}
	return active, definitions, instructions, nil
}

func (tool boundTool) input(raw string) (any, error) {
	args, err := online.DecodeInput(raw)
	if err != nil {
		return nil, err
	}
	if tool.tool.Validate != nil {
		if err := tool.tool.Validate(args); err != nil {
			return nil, err
		}
	}
	var value any = args
	if tool.publicInput != nil {
		value, err = tool.publicInput(args)
		if err != nil {
			return nil, err
		}
	}
	return online.Snapshot(value)
}

func (tool boundTool) output(value any) (any, error) {
	if tool.publicOutput == nil {
		return value, nil
	}
	copy, err := online.Snapshot(value)
	if err != nil {
		return nil, err
	}
	result, err := tool.publicOutput(copy)
	if err != nil {
		return nil, err
	}
	return online.Snapshot(result)
}

func legacyToolName(part object) string {
	kind := text(part["type"])
	if kind == "dynamic-tool" {
		return text(part["toolName"])
	}
	if strings.HasPrefix(kind, "tool-") {
		return strings.TrimPrefix(kind, "tool-")
	}
	return ""
}

// Older native messages stored the SDK's private assistant parts. Only
// projected values and the public tool state may leave the message store.
func (s *service) projectLegacyTools(parts []any) []any {
	result := make([]any, 0, len(parts))
	for _, item := range parts {
		part := obj(item)
		if part == nil {
			continue
		}
		kind := text(part["type"])
		name := legacyToolName(part)
		if kind != "dynamic-tool" && !strings.HasPrefix(kind, "tool-") {
			result = append(result, item)
			continue
		}
		id := text(part["toolCallId"])
		if !online.ValidToolIdentity(name, id) {
			continue
		}
		projected := object{"type": kind, "toolCallId": id, "state": part["state"]}
		if kind == "dynamic-tool" {
			projected["toolName"] = name
		}
		tool := s.options.Tools[name]
		if raw := obj(part["input"]); raw != nil {
			if tool.PublicInput != nil {
				bound := boundTool{tool: online.Tool{Validate: tool.Validate}, publicInput: tool.PublicInput}
				if value, err := bound.input(encode(raw)); err == nil {
					projected["input"] = value
				}
			} else if name == "bash" || name == "skill" {
				if value, err := online.Snapshot(raw); err == nil {
					projected["input"] = value
				}
			}
		}
		if part["state"] == "output-available" {
			var value any
			var err error
			switch {
			case tool.PublicOutput != nil:
				value, err = (boundTool{publicOutput: tool.PublicOutput}).output(part["output"])
			case name == "bash" || name == "skill":
				value, err = online.Snapshot(part["output"])
			}
			if err == nil {
				projected["output"] = value
			}
		} else if part["state"] == "output-error" {
			projected["errorText"] = "The tool could not complete."
		}
		if approval := obj(part["approval"]); approval != nil {
			if value, err := online.Snapshot(approval); err == nil {
				projected["approval"] = value
			}
		}
		result = append(result, projected)
	}
	return result
}

func legacyApproval(previous message, approvalID string, versions object) (object, string) {
	original := obj(jsonObject(previous.content)["original"])
	inputID := text(obj(original["metadata"])["sourceUserMessageId"])
	if inputID == "" {
		inputID = text(jsonObject(previous.metadata)["sourceUserMessageId"])
	}
	parts, _ := original["parts"].([]any)
	for _, item := range parts {
		part := obj(item)
		if (part["state"] != "approval-requested" && part["state"] != "approval-responded") || obj(part["approval"])["id"] != approvalID {
			continue
		}
		name, id := legacyToolName(part), text(part["toolCallId"])
		args := encode(part["input"])
		if _, err := online.DecodeInput(args); err != nil || !online.ValidToolIdentity(name, id) {
			return nil, ""
		}
		return object{"id": approvalID, "name": name, "toolCallId": id, "arguments": args, "version": versions[name]}, inputID
	}
	return nil, ""
}
