// Package tsjobs connects TS plugin jobs and schedules to the native services.
package tsjobs

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"nocobase.local/server/internal/jobs"
	"nocobase.local/server/internal/scheduler"
	"nocobase.local/server/internal/script"
)

//go:embed jobs.js
var Module string

type Invoke func(context.Context, json.RawMessage) (json.RawMessage, error)

type Bridge struct {
	service   *jobs.Service
	scheduler *scheduler.Service
	owner     string
	invoke    Invoke

	mu        sync.Mutex
	stopping  bool
	selected  map[*jobs.Executor]uint64
	executors map[uint64]*executor
	nextSub   uint64
	schedule  *scheduleExecutor
	stopOnce  sync.Once
	stopped   chan struct{}
	stopErr   error
}

type executor struct {
	id            uint64
	native        *jobs.Executor
	definitions   map[string]*jobs.JobType
	subscriptions map[uint64]func()
	closed        chan struct{}
	closeErr      error
}

func New(service *jobs.Service, owner string) *Bridge {
	return &Bridge{service: service, owner: owner, selected: make(map[*jobs.Executor]uint64), executors: make(map[uint64]*executor)}
}

// BindScheduler installs the application's durable scheduler before Bind.
func (b *Bridge) BindScheduler(service *scheduler.Service) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.scheduler = service
}

// Bind installs the callback entry point before the plugin lifecycle begins.
func (b *Bridge) Bind(invoke Invoke) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.invoke = invoke
}

type request struct {
	Executor uint64
	Scope    string
	Backend  string
	Name     string
	Payload  json.RawMessage
	Consume  *bool
	Sub      uint64
	Run      string
	Progress *float64
}

var unavailable = errors.New("the TS jobs service is unavailable")

type rebindKey struct{}

// Rebind marks provider lifecycle calls that reconnect existing job definitions.
func Rebind(ctx context.Context) context.Context {
	return context.WithValue(ctx, rebindKey{}, true)
}

func (b *Bridge) Call(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.HasPrefix(method, "jobs.schedule.") {
		var input scheduleRequest
		if err := json.Unmarshal(payload, &input); err != nil {
			return nil, fmt.Errorf("decode %s: %w", method, err)
		}
		b.mu.Lock()
		result, err := b.scheduleCall(ctx, strings.TrimPrefix(method, "jobs.schedule."), input)
		b.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return json.Marshal(result)
	}
	var input request
	if err := json.Unmarshal(payload, &input); err != nil {
		return nil, fmt.Errorf("decode %s: %w", method, err)
	}
	var result any
	var err error
	switch method {
	case "jobs.active":
		if run, ok := ctx.Value(runKey{}).(*execution); ok {
			result = run.id
		}
	case "jobs.cancellation", "jobs.progress":
		run, ok := ctx.Value(runKey{}).(*execution)
		if !ok || run.id != input.Run {
			return nil, errors.New("no matching TS job attempt is active")
		}
		if method == "jobs.cancellation" {
			result = run.ctx.Err() != nil
		} else if run.report == nil {
			err = errors.New("only ordinary jobs may report progress")
		} else if input.Progress == nil {
			err = errors.New("job progress must be a number from 0 to 100")
		} else {
			err = run.report(*input.Progress)
		}
	default:
		b.mu.Lock()
		result, err = b.executorCall(method, input)
		b.mu.Unlock()
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

func (b *Bridge) executorCall(method string, input request) (any, error) {
	if method == "jobs.get" {
		return b.get(input.Scope, input.Backend)
	}
	e := b.executors[input.Executor]
	if e == nil || b.invoke == nil {
		return nil, unavailable
	}
	switch method {
	case "jobs.shutdown":
		done := e.beginShutdown()
		// A call from JS already holds the VM. Stop joins the drain outside it.
		select {
		case <-done:
			return nil, e.closeErr
		default:
			return nil, nil
		}
	case "jobs.unsubscribe":
		if unsubscribe := e.subscriptions[input.Sub]; unsubscribe != nil {
			unsubscribe()
			delete(e.subscriptions, input.Sub)
		}
		return nil, nil
	}
	if b.stopping || e.closed != nil {
		return nil, jobs.ErrClosed
	}
	switch method {
	case "jobs.register":
		_, err := e.register(b.invoke, input.Name)
		return nil, err
	case "jobs.add":
		if input.Payload == nil {
			return nil, errors.New("a job payload must serialize to JSON")
		}
		definition := e.definitions[input.Name]
		if definition == nil {
			return nil, errors.New("a job class must be registered before submission")
		}
		return e.native.AddJob(definition, input.Payload)
	case "jobs.setup":
		return nil, e.native.Setup(jobs.SetupOptions{Consume: input.Consume == nil || *input.Consume})
	case "jobs.subscribe":
		b.nextSub++
		id := b.nextSub
		invoke := b.invoke
		unsubscribe, err := e.native.Subscribe(func(event jobs.Event) error {
			return deliverEvent(invoke, id, event)
		})
		if err != nil {
			return nil, err
		}
		e.subscriptions[id] = unsubscribe
		return id, nil
	default:
		return nil, fmt.Errorf("unsupported TS jobs host method %q", method)
	}
}

func (b *Bridge) get(scope, backend string) (uint64, error) {
	if scope != b.owner || scope == "" {
		return 0, fmt.Errorf("jobs scope %q must match TS plugin package %q", scope, b.owner)
	}
	if b.stopping {
		return 0, jobs.ErrClosed
	}
	if b.service == nil {
		// Packaging may resolve a handle without opening an executor.
		return 0, nil
	}
	native, err := b.service.GetJobExecutor(scope, backend)
	if err != nil {
		return 0, err
	}
	if id := b.selected[native]; id != 0 {
		return id, nil
	}
	id := uint64(len(b.executors) + 1)
	b.selected[native] = id
	b.executors[id] = &executor{id: id, native: native, definitions: make(map[string]*jobs.JobType), subscriptions: make(map[uint64]func())}
	return id, nil
}

func (e *executor) register(invoke Invoke, name string) (*jobs.JobType, error) {
	if definition := e.definitions[name]; definition != nil {
		return definition, nil
	}
	definition, err := jobs.NewJobType(name, func(ctx context.Context, payload json.RawMessage, run jobs.Execution) error {
		return execute(invoke, ctx, e.id, payload, run)
	})
	if err != nil {
		return nil, err
	}
	if err := e.native.RegisterJob(definition); err != nil {
		return nil, err
	}
	e.definitions[name] = definition
	return definition, nil
}

// Stop interrupts native consumers and drains callbacks before closing the VM.
func (b *Bridge) Stop(ctx context.Context) error {
	b.stopOnce.Do(func() {
		b.stopped = make(chan struct{})
		go func() {
			b.stopErr = b.drain()
			close(b.stopped)
		}()
	})
	select {
	case <-b.stopped:
		return b.stopErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *Bridge) drain() error {
	b.mu.Lock()
	b.stopping = true
	executors := make([]*executor, 0, len(b.executors))
	for _, e := range b.executors {
		e.beginShutdown()
		executors = append(executors, e)
	}
	schedule := b.schedule
	var err error
	if schedule != nil {
		err = schedule.shutdown(b.scheduler, b.owner)
	}
	b.mu.Unlock()
	if schedule != nil {
		schedule.running.Wait()
	}
	for _, e := range executors {
		<-e.closed
		if e.closeErr == nil {
			err = errors.Join(err, b.service.ReleaseJobExecutor(e.native))
		} else {
			err = errors.Join(err, e.closeErr)
		}
	}
	return err
}

func (e *executor) beginShutdown() <-chan struct{} {
	if e.closed == nil {
		e.closed = make(chan struct{})
		go func() {
			e.closeErr = e.native.Shutdown()
			close(e.closed)
		}()
	}
	return e.closed
}

type runKey struct{}

type execution struct {
	id     string
	ctx    context.Context
	report func(float64) error
}

type delivery struct {
	Kind     string `json:"kind"`
	Run      string `json:"run,omitempty"`
	Executor uint64 `json:"executor,omitempty"`
	Sub      uint64 `json:"sub,omitempty"`
	jobs.Receipt
	RunAt    time.Time        `json:"runAt,omitempty"`
	Attempt  int64            `json:"attempt,omitempty"`
	Payload  json.RawMessage  `json:"payload,omitempty"`
	Name     jobs.EventName   `json:"name,omitempty"`
	Progress *float64         `json:"progress,omitempty"`
	Reason   jobs.ErrorReason `json:"reason,omitempty"`
	Error    string           `json:"error,omitempty"`
}

func dispatch(invoke Invoke, ctx context.Context, job any) (json.RawMessage, error) {
	input, err := json.Marshal(struct {
		Job any `json:"job"`
	}{Job: job})
	if err != nil {
		return nil, err
	}
	return invoke(ctx, input)
}

func deliverEvent(invoke Invoke, id uint64, e jobs.Event) error {
	job := delivery{Kind: "event", Sub: id, Receipt: e.Receipt, RunAt: e.RunAt, Attempt: e.Attempt, Name: e.Name, Reason: e.Reason}
	if e.Name == jobs.JobProgress {
		job.Progress = &e.Progress
	}
	if e.Err != nil {
		job.Error = e.Err.Error()
	}
	_, err := dispatch(invoke, context.Background(), job)
	return err
}

func execute(invoke Invoke, ctx context.Context, executor uint64, payload json.RawMessage, run jobs.Execution) error {
	attempt := &execution{id: run.JobID, ctx: ctx, report: run.ReportProgress}
	job := delivery{Kind: "execute", Run: attempt.id, Executor: executor, Receipt: run.Receipt, RunAt: run.RunAt, Attempt: run.Attempt, Payload: payload}
	_, err := runAttempt(invoke, attempt, job)
	return err
}

func runAttempt(invoke Invoke, attempt *execution, job any) (map[string]any, error) {
	// Give JS a chance to observe interruption and perform its own cleanup.
	// Passing the canceled context directly would interrupt the whole VM.
	ctx := attempt.ctx
	vmCtx := context.WithValue(context.WithoutCancel(ctx), runKey{}, attempt)
	started := false
	for {
		value, err := dispatch(invoke, vmCtx, job)
		if err != nil {
			switch {
			case errors.Is(err, script.ErrPoisoned), started && errors.Is(err, script.ErrClosed):
				err = errors.Join(jobs.ErrNoRetry, err)
			case errors.Is(err, script.ErrClosed):
				err = errors.Join(jobs.ErrDeferred, err)
			}
			return nil, err
		}
		started = true
		var outcome struct {
			State   string
			Next    *int64
			Aborted bool
			Error   string
			Reason  string
			Result  map[string]any
		}
		if err := json.Unmarshal(value, &outcome); err != nil {
			return nil, fmt.Errorf("decode TS job result: %w", err)
		}
		switch outcome.State {
		case "complete":
			return outcome.Result, nil
		case "interrupted":
			return nil, jobs.ErrInterrupted
		case "failed":
			if outcome.Reason == "handler-not-registered" {
				return nil, scheduleHandlerError(outcome.Error)
			}
			return nil, errors.New(outcome.Error)
		case "pending":
			job = delivery{Kind: "resume", Run: attempt.id}
			if ctx.Err() != nil && !outcome.Aborted {
				// Cancellation may arrive after this invocation checked the signal.
				// Resume once more so the handler can observe the abort event.
				continue
			}
			if outcome.Aborted || outcome.Next == nil {
				_, discardErr := dispatch(invoke, vmCtx, delivery{Kind: "discard", Run: attempt.id})
				if errors.Is(discardErr, script.ErrPoisoned) || errors.Is(discardErr, script.ErrClosed) {
					return nil, errors.Join(jobs.ErrNoRetry, discardErr)
				}
				if outcome.Aborted {
					return nil, errors.Join(jobs.ErrInterrupted, discardErr)
				}
				return nil, errors.Join(errors.New("TS job is waiting on an unsupported asynchronous operation"), discardErr)
			}
			waitForTimer(ctx, time.UnixMilli(*outcome.Next))
		default:
			return nil, fmt.Errorf("unexpected TS job state %q", outcome.State)
		}
	}
}

func waitForTimer(ctx context.Context, at time.Time) {
	if delay := time.Until(at); delay > 0 {
		t := time.NewTimer(delay)
		defer t.Stop()
		select {
		case <-ctx.Done():
		case <-t.C:
		}
	}
}
