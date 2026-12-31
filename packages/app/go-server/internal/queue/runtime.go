package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
)

type PublishEntry struct {
	Channel string
	Message any
}

type PublishReceipt struct {
	JobID string `json:"jobId"`
}

// PreparedJob contains the serialized message and policies for a backend write.
// An empty JobID asks the backend to assign one.
type PreparedJob struct {
	JobID, Channel, Text string
	Options              ResolvedJobOptions
}

type DispatchedJob struct{ ID, Channel, Text string }

type DispatchKind string

const (
	Completed DispatchKind = "completed"
	Failed    DispatchKind = "failed"
	Cancelled DispatchKind = "cancelled"
	Requeue   DispatchKind = "requeue"
)

type DispatchOutcome struct {
	Kind DispatchKind
	Err  error
}

// Dispatch is the only consumer capability made available to a backend.
type Dispatch func(context.Context, DispatchedJob) DispatchOutcome

type RuntimeContext struct {
	Queue    string
	Config   ResolvedConfig
	Dispatch Dispatch
	Logger   *slog.Logger
	// Context carries application startup values, independently of request cancellation.
	Context context.Context
}

// Runtime is one physical queue. Implementations must tolerate Close before
// Open finishes and a second Close if initialization returns late.
type Runtime interface {
	Open(context.Context) error
	Add(context.Context, []PreparedJob) ([]string, error)
	StartConsuming(context.Context, int64) error
	PauseConsuming(context.Context) error
	SetConcurrency(int64)
	SetRateLimit(context.Context, *RateLimit) error
	Drain(context.Context, bool) error
	StopConsuming(context.Context) error
	Close(context.Context) error
}

type Sharing string

const (
	Local   Sharing = "local"
	Shared  Sharing = "shared"
	Unknown Sharing = "unknown"
)

type Implementation struct {
	Sharing        Sharing
	ValidateConfig func(ResolvedConfig) error
	CreateRuntime  func(RuntimeContext) (Runtime, error)
}

// Handler receives a private JSON-decoded message and a context for this execution.
type Handler func(ctx context.Context, channel string, message any) error

type UnregisterHandler func(context.Context) error

// WithChannel runs handler only for the given channels.
func WithChannel(handler Handler, channels ...string) Handler {
	accepted := make(map[string]struct{}, len(channels))
	for _, channel := range channels {
		accepted[channel] = struct{}{}
	}
	return func(ctx context.Context, channel string, message any) error {
		if _, ok := accepted[channel]; !ok {
			return nil
		}
		return handler(ctx, channel, message)
	}
}

var (
	ErrCancelled   = errors.New("the queue job was cancelled")
	ErrInterrupted = errors.New("the queue service is shutting down")
	ErrNoRetry     = errors.New("the queue handler cannot be retried safely")
)

type registration struct {
	handler Handler
	running sync.WaitGroup
}

type dispatchCall struct {
	cancel    context.CancelCauseFunc
	cancelled error
}

type dispatcher struct {
	mu          sync.Mutex
	handlers    []*registration
	active      map[string]*dispatchCall
	interrupted bool
}

func (d *dispatcher) hasHandlers() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.handlers) > 0
}

func (d *dispatcher) dispatch(ctx context.Context, job DispatchedJob) DispatchOutcome {
	text := []byte(job.Text)
	var first any
	parseErr := json.Unmarshal(text, &first)
	d.mu.Lock()
	if len(d.handlers) == 0 || d.interrupted {
		d.mu.Unlock()
		return DispatchOutcome{Kind: Requeue}
	}
	if parseErr != nil {
		d.mu.Unlock()
		return DispatchOutcome{Kind: Cancelled, Err: parseErr}
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	call := &dispatchCall{cancel: cancel}
	if d.active == nil {
		d.active = make(map[string]*dispatchCall)
	}
	d.active[job.ID] = call
	handlers := append([]*registration(nil), d.handlers...)
	for _, handler := range handlers {
		handler.running.Add(1)
	}
	d.mu.Unlock()
	var failures error
	if len(handlers) == 1 {
		failures = invokeHandler(ctx, handlers[0], job.Channel, first)
	} else {
		results := make(chan error, len(handlers))
		for i, handler := range handlers {
			var message any
			if i == 0 {
				message = first
			} else {
				_ = json.Unmarshal(text, &message)
			}
			go func() { results <- invokeHandler(ctx, handler, job.Channel, message) }()
		}
		for range handlers {
			if err := <-results; err != nil {
				failures = errors.Join(failures, err)
			}
		}
	}
	d.mu.Lock()
	delete(d.active, job.ID)
	interrupted, cancelled := d.interrupted, call.cancelled
	d.mu.Unlock()
	switch {
	case cancelled != nil:
		return DispatchOutcome{Kind: Cancelled, Err: cancelled}
	case failures == nil:
		return DispatchOutcome{Kind: Completed}
	case errors.Is(failures, ErrNoRetry):
		return DispatchOutcome{Kind: Cancelled, Err: failures}
	case interrupted:
		return DispatchOutcome{Kind: Requeue}
	default:
		return DispatchOutcome{Kind: Failed, Err: failures}
	}
}

func invokeHandler(ctx context.Context, entry *registration, channel string, message any) (err error) {
	defer entry.running.Done()
	defer func() {
		if failure := recover(); failure != nil {
			err = fmt.Errorf("queue handler panic: %v", failure)
		}
	}()
	return entry.handler(ctx, channel, message)
}

func (d *dispatcher) cancel(jobID string, all bool, reason error) bool {
	if reason == nil {
		reason = ErrCancelled
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !all {
		call := d.active[jobID]
		if call == nil {
			return false
		}
		if call.cancelled == nil {
			call.cancelled = reason
			call.cancel(reason)
		}
		return true
	}
	for _, call := range d.active {
		if call.cancelled == nil {
			call.cancelled = reason
			call.cancel(reason)
		}
	}
	return true
}

func (d *dispatcher) interrupt() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.interrupted = true
	for _, call := range d.active {
		call.cancel(ErrInterrupted)
	}
	return len(d.active)
}
