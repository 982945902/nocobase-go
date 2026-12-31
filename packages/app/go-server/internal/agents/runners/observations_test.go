package runners

import (
	"testing"
	"time"

	"nocobase.local/server/internal/agentprotocol"
)

func TestQuotaLeaseScopes(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		tool, model, scope, target string
		want                       bool
	}{
		{"pi", "vendor/one", "provider", "vendor", true}, {"opencode", "vendor/one", "provider", "other", false}, {"pi", "vendor/one", "tool", "", false}, {"opencode", "vendor/one", "model", "vendor/one", false},
		{"antigravity", "claude-opus", "provider", "3p", true}, {"antigravity", "gemini-pro", "provider", "3p", false}, {"antigravity", "custom", "model", "custom", true}, {"antigravity", "gemini-pro", "tool", "", false}, {"claude", "", "model", "guess", true}, {"codex", "", "model", "guess", false}, {"codex", "specific", "model", "other", false}, {"codex", "specific", "tool", "ignored", true},
	} {
		q := observedQuota{marks: []any{object{"tool": tc.tool, "model": tc.target, "reason": "modelUnavailable"}}}
		r := agentprotocol.QuotaReport{Windows: []agentprotocol.QuotaWindow{{Scope: tc.scope, Window: "daily", Target: tc.target, Exhausted: true}}}
		q.merge(tc.tool, tc.model, r, now)
		if q.changed != tc.want || q.notify != tc.want || QuotaBlocksModel(tc.tool, tc.model, q.marks, nil, q.usage, now) != tc.want {
			t.Fatal("lease did not determine target", tc)
		}
		q.changed, q.notify = false, false
		q.merge(tc.tool, tc.model, r, now.Add(time.Minute))
		if q.changed || q.notify {
			t.Fatal("same sample rewrote state", tc)
		}
		r.Windows[0].Exhausted = false
		q.merge(tc.tool, tc.model, r, now.Add(time.Hour))
		if len(q.marks) != 1 || mapping(q.marks[0])["reason"] != "modelUnavailable" || q.notify != tc.want {
			t.Fatal("quota recovery touched independent model block", tc)
		}
	}
}
