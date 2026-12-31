package chat

import (
	"nocobase.local/server/internal/agentprotocol"
	"strings"
	"testing"
)

func TestRunnerOutputContinuity(t *testing.T) {
	tr := &turn{updated: make(chan struct{})}
	tr.output.run = "r"
	s := service{active: map[string]*turn{"c": tr}}
	send := func(attempt, seq int, id, content string) {
		s.runnerPreview("c", "r", attempt, agentprotocol.Output{ID: id, Seq: seq, Kind: "thinking", Phase: "delta", Content: content}, func(f *agentprotocol.OutputFilter) string { return f.Write(content, nil, nil) })
	}
	send(1, 1, "a", "前。")
	send(1, 1, "a", "duplicate!")
	send(1, 3, "a", "gap!")
	send(1, 2, "a", "missing!")
	tr.output.snapshot(tr, agentprotocol.Output{ID: "a", Kind: "thinking", Phase: "end", Content: "前。后。"})
	send(2, 1, "b", "新。")
	send(1, 4, "a", "late!")
	send(3, 1, "c", "换。")
	tr.output.snapshot(tr, agentprotocol.Output{ID: "c", Kind: "thinking", Phase: "end", Content: "不同。"})
	tr.output.finish(tr)
	send(4, 1, "d", "late!")
	body := strings.Join(tr.chunks, "")
	if strings.Count(body, "reasoning-start") != 3 || strings.Count(body, "reasoning-end") != 3 || strings.Count(body, "reasoning-delta") != 4 || strings.Contains(body, "!") || strings.Contains(body, "不同") || strings.Count(body, "前。") != 1 || strings.Count(body, "后。") != 1 {
		t.Fatal("unexpected preview reconciliation", body)
	}
}
