package host

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// WorkSignal broadcasts committed queue changes within one application instance.
type WorkSignal struct {
	mu      sync.Mutex
	next    chan struct{}
	timer   *time.Timer
	due     time.Time
	waiting atomic.Int64
}

// Subscribe before the first scan so a commit during the scan cannot be lost.
func (s *WorkSignal) Subscribe() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.next == nil {
		s.next = make(chan struct{})
	}
	return s.next
}

func (s *WorkSignal) Notify() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notifyLocked()
}

func (s *WorkSignal) notifyLocked() {
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	if s.next != nil {
		close(s.next)
		s.next = nil
	}
}

// Later polls read the next due time from the queue. Only this generation needs a timer.
func (s *WorkSignal) NotifyAt(at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.next == nil || s.timer != nil && !at.Before(s.due) {
		return
	}
	if s.timer != nil {
		s.timer.Stop()
	}
	generation := s.next
	s.due = at
	s.timer = time.AfterFunc(time.Until(at), func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if generation == s.next && s.due.Equal(at) {
			s.notifyLocked()
		}
	})
}

func (s *WorkSignal) Waiting() int64 { return s.waiting.Load() }

func (s *WorkSignal) Wait(ctx context.Context, change <-chan struct{}, deadline time.Time) error {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	s.waiting.Add(1)
	defer s.waiting.Add(-1)
	select {
	case <-change:
	case <-timer.C:
	case <-ctx.Done():
	}
	return ctx.Err()
}
