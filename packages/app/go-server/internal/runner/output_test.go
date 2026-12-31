package runner

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPluginOutputBlocks(t *testing.T) {
	batches := make(chan []fields, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Attempt int
			Events  []fields
		}
		if json.NewDecoder(r.Body).Decode(&b) != nil || b.Attempt != 2 || r.URL.Path != runnerRoute+"/runs/r/events" {
			t.Error("bad preview route or lease")
		}
		batches <- b.Events
		if len(b.Events) > 0 && b.Events[0]["seq"] == float64(1) {
			io.WriteString(w, `{"data":{"accepted":0,"duplicates":0,"inputs":[{"id":"late","text":"another"}]}}`)
		} else {
			io.WriteString(w, `{"data":{"accepted":2,"duplicates":0}}`)
		}
	}))
	defer server.Close()
	api, err := newAPI(server.URL, "local")
	if err != nil {
		t.Fatal(err)
	}
	defer api.http.CloseIdleConnections()
	attempt := &workAttempt{link: &link{api: api}, record: workRecord{ID: "r", Attempt: 2}, dir: t.TempDir()}
	x := exchange{attempt: attempt, seq: 7, lease: time.Now().Add(time.Minute), pending: map[string]bool{}}
	w := &workspace{secrets: []string{"hidden-local-value"}}
	w.redact = redactor(w.secrets)
	send := func(phase, block string, content ...string) {
		t.Helper()
		v := fields{"type": "text", "meta": fields{"output": fields{"blockId": block, "phase": phase}, "unsafe": true}}
		if len(content) > 0 {
			v["content"] = content[0]
		}
		raw, _ := json.Marshal(v)
		var e event
		if json.Unmarshal(raw, &e) != nil || x.outputEvent(w, e, false) == nil || x.outputEvent(w, e, true) != nil {
			t.Fatal("invalid negotiation")
		}
	}
	send("delta", "a", "before hidden-lo")
	send("delta", "a", "cal-value!")
	send("end", "lost")
	if err := x.flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if x.seq != 7 || len(attempt.record.Events) != 0 || len(x.queue) != 1 || x.queue[0].ID != "late" {
		t.Fatal("preview changed receipt or lost input")
	}
	live := <-batches
	var result string
	for i, e := range live {
		if e["seq"] != float64(i+1) || len(e["meta"].(fields)) != 1 {
			t.Fatal("invalid preview sequence or metadata")
		}
		if s, ok := e["content"].(string); ok {
			result += s
		}
	}
	if result != "before [redacted]!" || live[len(live)-1]["content"] != nil {
		t.Fatal("unsafe preview or missing abort")
	}
	send("end", "a", "before hidden-local-value!")
	send("end", "b", "")
	if err := x.flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	durable := <-batches
	if len(durable) != 2 || durable[0]["seq"] != float64(7) || durable[1]["content"] != "" || durable[0]["content"] != result || strings.Contains(string(attempt.record.Events), "hidden-") || attempt.record.Next != 9 {
		t.Fatal("invalid snapshot receipt")
	}
}
