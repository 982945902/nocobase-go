package runner

import (
	"nocobase.local/server/internal/agentprotocol"
	"slices"
	"strings"
)

// The decoder owns these objects. Only protocol fields may reach the journal or application.
func pluginUsage(value any, redact *strings.Replacer) ([]any, bool) {
	reports, ok := value.([]any)
	if !ok || reports == nil {
		return nil, false
	}
	for _, candidate := range reports {
		report, ok := candidate.(fields)
		if !ok {
			return nil, false
		}
		tool, _ := report["tool"].(string)
		if !slices.Contains(toolKinds, tool) {
			return nil, false
		}
		for k, v := range report {
			switch k {
			case "tool", "inputTokens", "outputTokens", "cacheReadTokens", "cacheWriteTokens", "reasoningTokens":
			case "model":
				if model, ok := v.(string); ok {
					report[k] = redact.Replace(model)
				}
			default:
				delete(report, k)
			}
		}
		if !agentprotocol.ValidUsage(report) {
			return nil, false
		}
	}
	return reports, true
}

func pluginEffort(meta fields, redact *strings.Replacer) fields {
	raw, _ := meta["execution"].(fields)
	effort, source, ok := agentprotocol.Effort(raw)
	if !ok {
		return nil
	}
	if name, ok := effort.(string); ok {
		effort = redact.Replace(name)
	}
	report := fields{"source": redact.Replace(source), "effort": effort}
	if _, _, ok = agentprotocol.Effort(report); !ok {
		return nil
	}
	return fields{"execution": report}
}
