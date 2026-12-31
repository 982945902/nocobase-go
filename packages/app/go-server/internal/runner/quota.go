package runner

import (
	"slices"
	"strings"

	"nocobase.local/server/internal/agentprotocol"
)

func recordQuota(previous []agentprotocol.QuotaWindow, e *event, value any, redact *strings.Replacer) []agentprotocol.QuotaWindow {
	report, ok := agentprotocol.ParseQuota(value)
	if !ok {
		return previous
	}
	for i := range report.Windows {
		item := &report.Windows[i]
		item.Target = redact.Replace(item.Target)
		item.Window = redact.Replace(item.Window)
	}
	if e.Meta == nil {
		e.Meta = fields{}
	}
	e.Meta["quota"] = report
	for _, item := range report.Windows {
		if !item.Exhausted {
			continue
		}
		index := slices.IndexFunc(previous, func(old agentprotocol.QuotaWindow) bool {
			return item.Scope == old.Scope && item.Target == old.Target && item.Window == old.Window
		})
		if index >= 0 {
			previous[index] = item
		} else if len(previous) < 20 {
			previous = append(previous, item)
		}
	}
	return previous
}
