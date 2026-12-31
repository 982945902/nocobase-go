package host

import (
	"log/slog"
	"slices"
	"sync"
)

type Event struct {
	Type     string  `json:"type"`
	RunnerID string  `json:"runnerId,omitempty"`
	Notice   *Notice `json:"notice,omitempty"`
}

type Notice struct {
	Key     string            `json:"key,omitempty"`
	Type    string            `json:"type"`
	Subject map[string]string `json:"subject"`
	UserIDs []string          `json:"userIds,omitempty"`
	Title   string            `json:"title,omitempty"`
	Body    string            `json:"body,omitempty"`
	Params  map[string]any    `json:"params,omitempty"`
}

type subscription struct {
	kind string
	fn   func(Event)
}

// EventBus delivers committed events in registration order. A callback can
// unsubscribe during delivery without changing the current snapshot.
type EventBus struct {
	mu          sync.RWMutex
	subscribers []*subscription
}

func (b *EventBus) On(kind string, fn func(Event)) func() {
	sub := &subscription{kind, fn}
	b.mu.Lock()
	b.subscribers = append(b.subscribers, sub)
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if i := slices.Index(b.subscribers, sub); i >= 0 {
			b.subscribers = slices.Concat(b.subscribers[:i], b.subscribers[i+1:])
		}
	}
}
func (b *EventBus) OnAny(fn func(Event)) func() { return b.On("", fn) }
func (b *EventBus) snapshot() []*subscription {
	if b == nil {
		return nil
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.subscribers
}
func (b *EventBus) Listening(kind string) bool {
	for _, s := range b.snapshot() {
		if s.kind == "" || s.kind == kind {
			return true
		}
	}
	return false
}
func (b *EventBus) Emit(e Event) {
	for _, s := range b.snapshot() {
		if s.kind == "" || s.kind == e.Type {
			deliverEvent(s.fn, e)
		}
	}
}
func deliverEvent(fn func(Event), e Event) {
	defer func() {
		if recover() != nil {
			slog.Error("Agent event listener failed", "type", e.Type)
		}
	}()
	fn(e)
}
