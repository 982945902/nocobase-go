package runner

import (
	"context"
	"encoding/json"
	"errors"
	"nocobase.local/server/internal/agentprotocol"
	"strings"
	"time"
)

// An absent end body aborts a preview. An explicitly empty snapshot is durable.
func (e *event) UnmarshalJSON(data []byte) error {
	type wireEvent event
	var v struct {
		*wireEvent
		Content *string `json:"content"`
	}
	v.wireEvent = (*wireEvent)(e)
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	e.hasContent = v.Content != nil
	if e.hasContent {
		e.Content = *v.Content
	}
	return nil
}
func (e event) MarshalJSON() ([]byte, error) {
	type wireEvent event
	if e.hasContent && e.Content == "" {
		return json.Marshal(struct {
			wireEvent
			Content string `json:"content"`
		}{wireEvent(e), ""})
	}
	return json.Marshal(wireEvent(e))
}

type liveOutput struct {
	seq     int
	batch   []event
	filters map[string]*agentprotocol.OutputFilter
	stopped bool
}

func (x *exchange) outputEvent(w *workspace, src event, enabled bool) error {
	part, ok := agentprotocol.ParseOutput(src.Type, src.Meta["output"])
	if !enabled || !ok {
		return errors.New("unexpected plugin output block")
	}
	redact := w.runRedactor()
	id := agentprotocol.MaskOutput(redact.Replace(part.ID))
	if id == "" {
		return errors.New("empty output block ID")
	}
	e := event{Type: src.Type, At: stamp(), Meta: fields{"output": fields{"phase": part.Phase, "blockId": id}}}
	live := &x.live
	if part.Phase == "end" {
		delete(live.filters, id)
		if src.hasContent || src.Content != "" {
			e.hasContent = true
			e.Content, e.Truncated = agentprotocol.LimitOutput(agentprotocol.MaskOutput(redact.Replace(src.Content)))
			e.Truncated = e.Truncated || src.Truncated
			e.Seq = x.seq
			x.seq++
			x.events = append(x.events, e)
			return nil
		}
	}
	if live.stopped {
		return nil
	}
	if part.Phase == "delta" {
		if live.filters == nil {
			live.filters = make(map[string]*agentprotocol.OutputFilter)
		}
		f := live.filters[id]
		if f == nil {
			if len(live.filters) >= 64 {
				return nil
			}
			f = &agentprotocol.OutputFilter{}
			live.filters[id] = f
		}
		s := strings.ReplaceAll(src.Content, "\x00", "")
		if b := w.git.broker; b != nil {
			b.mu.Lock()
			e.Content = f.Write(s, b.secrets, b.redact.Load())
			b.mu.Unlock()
		} else {
			e.Content = f.Write(s, w.secrets, redact)
		}
		if e.Content == "" {
			return nil
		}
	}
	live.seq++
	e.Seq = live.seq
	live.batch = append(live.batch, e)
	return nil
}

func (x *exchange) flushOutput(ctx context.Context) error {
	if len(x.live.batch) == 0 {
		return nil
	}
	var state runState
	req, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	err := x.attempt.post(req, "events", fields{"events": x.live.batch}, &state)
	clear(x.live.batch)
	x.live.batch = x.live.batch[:0]
	if err != nil {
		if transient(err) {
			x.live.stopped = true
			return nil
		}
		return err
	}
	return x.update(state)
}
