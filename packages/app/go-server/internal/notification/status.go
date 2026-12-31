package notification

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
)

type statusWatch struct {
	id, key string
	wake    chan struct{}
}

func (s *Service) statusChanged(id, key string) {
	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	for w := range s.watchers {
		if id != "" && (w.id != "" && w.id != id || w.key != "" && w.key != key) {
			continue
		}
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}
}

// One reader per subscription keeps the initial snapshot and later updates ordered.
// A slow callback consumes the latest committed state without blocking the sender.
func (p PluginSender) Watch(ctx context.Context, id, key string, listener func(map[string]any)) {
	s := p.Service
	w := &statusWatch{id: id, key: key, wake: make(chan struct{}, 1)}
	w.wake <- struct{}{}
	s.statusMu.Lock()
	if s.watchers == nil {
		s.watchers = make(map[*statusWatch]struct{})
	}
	s.watchers[w] = struct{}{}
	s.statusMu.Unlock()
	go func() {
		defer func() {
			s.statusMu.Lock()
			delete(s.watchers, w)
			s.statusMu.Unlock()
		}()
		var last []byte
		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
				return
			case <-w.wake:
			}
			state, err := p.Status(ctx, id, key)
			if err != nil && ctx.Err() == nil {
				slog.Warn("Could not load notification status for listener", "owner", p.Owner)
			}
			if state == nil || ctx.Err() != nil || id != "" && state["notificationId"] != id || key != "" && state["idempotencyKey"] != key {
				continue
			}
			// Deliveries can change without advancing the millisecond-resolution receipt timestamp.
			snapshot, err := json.Marshal(state)
			if err != nil || bytes.Equal(snapshot, last) {
				continue
			}
			last = snapshot
			listener(state)
		}
	}()
}
