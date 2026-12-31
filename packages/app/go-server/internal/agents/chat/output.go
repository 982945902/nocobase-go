package chat

import (
	"bytes"
	"crypto/sha256"
	"hash"
	"sync"
	"time"

	"nocobase.local/server/internal/agentprotocol"
)

type outputPart struct {
	kind   string
	digest hash.Hash
	size   int
	filter agentprotocol.OutputFilter
}

type runnerOutput struct {
	mu           sync.Mutex
	run          string
	attempt, seq int
	last         time.Time
	interrupted  bool
	parts        map[string]*outputPart
	closed       map[string]bool
}

func (s *service) runnerPreview(conversation, run string, attempt int, event agentprotocol.Output, filter func(*agentprotocol.OutputFilter) string) {
	t := s.current(conversation)
	if t == nil {
		return
	}
	o := &t.output
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.run != run || attempt < o.attempt {
		return
	}
	if attempt > o.attempt {
		o.advance(t, attempt)
	}
	if event.Seq <= o.seq || o.interrupted {
		return
	}
	if event.Seq != o.seq+1 || o.seq > 0 && time.Since(o.last) > 5*time.Minute {
		o.interrupted = true
		return
	}
	o.last = time.Now()
	o.seq = event.Seq
	o.write(t, event, filter)
}

func (o *runnerOutput) advance(t *turn, attempt int) {
	if attempt <= o.attempt {
		return
	}
	o.closeParts(t)
	o.attempt = attempt
	o.seq = 0
	o.interrupted = false
}
func (o *runnerOutput) closeParts(t *turn) {
	for id, p := range o.parts {
		o.closePart(t, id, p)
	}
}
func (o *runnerOutput) closePart(t *turn, id string, p *outputPart) {
	if p.digest != nil {
		t.emit(object{"type": p.kind + "-end", "id": id})
	}
	delete(o.parts, id)
	o.closed[id] = true
}
func (o *runnerOutput) finish(t *turn) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.closeParts(t)
	o.run = ""
}
func (o *runnerOutput) snapshot(t *turn, event agentprotocol.Output) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.write(t, event, nil)
}
func (o *runnerOutput) write(t *turn, event agentprotocol.Output, filter func(*agentprotocol.OutputFilter) string) {
	id := "output:" + event.ID
	if o.closed[id] {
		return
	}
	p := o.parts[id]
	if p == nil {
		if len(o.parts) >= 64 || len(o.closed) >= 1024 {
			return
		}
		if o.parts == nil {
			o.parts = make(map[string]*outputPart)
			o.closed = make(map[string]bool)
		}
		kind := "text"
		if event.Kind == "thinking" {
			kind = "reasoning"
		}
		p = &outputPart{kind: kind}
		o.parts[id] = p
	}
	value := event.Content
	if filter != nil && event.Phase == "delta" {
		value = filter(&p.filter)
		if value == "" {
			return
		}
	}
	if p.digest == nil {
		p.digest = sha256.New()
		t.emit(object{"type": p.kind + "-start", "id": id})
	} else if filter == nil {
		if len(value) < p.size {
			o.closeParts(t)
			return
		}
		prefix := sha256.Sum256([]byte(value[:p.size]))
		if !bytes.Equal(prefix[:], p.digest.Sum(nil)) {
			o.closeParts(t)
			return
		}
		value = value[p.size:]
	}
	if value != "" {
		t.emit(object{"type": p.kind + "-delta", "id": id, "delta": value})
		if event.Phase == "delta" {
			p.digest.Write([]byte(value))
			p.size += len(value)
		}
	}
	if event.Phase == "end" {
		o.closePart(t, id, p)
	}
}
