package runner

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPluginUsage(t *testing.T) {
	r := redactor([]string{"sensitive"})
	usage := func() fields {
		return fields{"tool": "codex", "inputTokens": float64(12), "outputTokens": float64(4), "reasoningTokens": float64(1), "model": "sensitive", "extra": "sensitive"}
	}
	snapshot := func(values ...any) (event, bool) {
		return sanitizeEvent(event{Type: "usage", Meta: fields{"usage": values, "sessionId": "sensitive"}}, 2, r)
	}
	current := usage()
	current["model"] = strings.Repeat("𐐀", 100)
	current["cacheReadTokens"] = float64(1<<53 - 1)
	e, ok := snapshot(usage(), current)
	if !ok || e.Seq != 2 || len(e.Meta) != 1 || len(e.Meta["usage"].([]any)) != 2 {
		t.Fatal("valid usage rejected")
	}
	raw, _ := json.Marshal(e)
	if strings.Contains(string(raw), "sensitive") || strings.Contains(string(raw), "extra") || !strings.Contains(string(raw), "[redacted]") {
		t.Fatal("usage leaked fields")
	}
	for _, bad := range []fields{{"tool": "other"}, {"inputTokens": nil}, {"inputTokens": -1.0}, {"outputTokens": 0.5}, {"cacheReadTokens": float64(1 << 53)}, {"cacheWriteTokens": "3"}, {"reasoningTokens": true}, {"model": strings.Repeat("𐐀", 101)}, {"model": nil}} {
		next := usage()
		for k, v := range bad {
			next[k] = v
		}
		if _, ok := snapshot(usage(), next); ok {
			t.Fatal("invalid usage accepted", bad)
		}
	}
	if _, ok := snapshot(nil); ok {
		t.Fatal("null usage accepted")
	}
	empty, ok := pluginUsage([]any{}, r)
	if !ok || empty == nil {
		t.Fatal("empty terminal total lost")
	}
	status := func(report fields) fields {
		e, _ := sanitizeEvent(event{Type: "status", Meta: fields{"execution": report, "orphaned": true}}, 1, r)
		return e.Meta
	}
	m := status(fields{"effort": nil, "source": " sensitive ", "fault": "ignored"})
	v, ok := m["execution"].(fields)
	if len(m) != 1 || !ok || len(v) != 2 || v["source"] != "[redacted]" || v["effort"] != nil {
		t.Fatal("bad effort metadata")
	}
	for _, bad := range []fields{{"source": "plugin"}, {"effort": true, "source": "plugin"}, {"effort": "  ", "source": "plugin"}, {"effort": "high", "source": ""}} {
		if status(bad) != nil {
			t.Fatal("accepted invalid effort", bad)
		}
	}
}
