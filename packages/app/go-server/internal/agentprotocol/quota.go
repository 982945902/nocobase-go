package agentprotocol

import (
	"strings"
	"time"
)

type QuotaWindow struct {
	Scope       string   `json:"scope"`
	Target      string   `json:"target"`
	Window      string   `json:"window"`
	ResetsAt    *string  `json:"resetsAt"`
	UsedPercent *float64 `json:"usedPercent,omitempty"`
	Exhausted   bool     `json:"exhausted"`
}

type QuotaReport struct {
	ReplacesUsage bool          `json:"replacesUsage,omitempty"`
	Windows       []QuotaWindow `json:"windows"`
}

func ParseQuota(value any) (QuotaReport, bool) {
	report, _ := value.(map[string]any)
	windows, _ := report["windows"].([]any)
	if len(windows) == 0 || len(windows) > 20 {
		return QuotaReport{}, false
	}
	if replace, exists := report["replacesUsage"]; exists && replace != true {
		return QuotaReport{}, false
	}
	out := QuotaReport{ReplacesUsage: report["replacesUsage"] == true, Windows: make([]QuotaWindow, 0, len(windows))}
	for _, v := range windows {
		raw, _ := v.(map[string]any)
		scope, _ := raw["scope"].(string)
		name, _ := raw["window"].(string)
		target, hasTarget := raw["target"].(string)
		exhausted, ok := raw["exhausted"].(bool)
		if !ok || scope != "tool" && scope != "model" && scope != "provider" || name == "" || !WithinUnits(name, 100) || !WithinUnits(target, 200) {
			return QuotaReport{}, false
		}
		if _, exists := raw["target"]; exists && !hasTarget {
			return QuotaReport{}, false
		}
		item := QuotaWindow{Scope: scope, Window: name, Target: target, Exhausted: exhausted}
		if reset, exists := raw["resetsAt"]; !exists {
			return QuotaReport{}, false
		} else if reset != nil {
			stamp, _ := reset.(string)

			if !strings.HasSuffix(stamp, "Z") || strings.Contains(stamp, ",") || QuotaTime(stamp).IsZero() {
				return QuotaReport{}, false
			}
			item.ResetsAt = &stamp
		}
		if percent, exists := raw["usedPercent"]; exists {
			value, ok := percent.(float64)
			if !ok || value < 0 || value > 100 {
				return QuotaReport{}, false
			}
			item.UsedPercent = &value
		}
		out.Windows = append(out.Windows, item)
	}
	return out, true
}

func QuotaTime(stamp string) time.Time {
	if len(stamp) == 17 {
		t, _ := time.Parse("2006-01-02T15:04Z", stamp)
		return t
	}
	t, _ := time.Parse(time.RFC3339Nano, stamp)
	return t
}
