// Package jobs runs ordinary application jobs on the local memory queue.
package jobs

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"
)

var (
	ErrClosed      = errors.New("the job executor has been shut down")
	ErrNotReady    = errors.New("call Setup before adding a job")
	ErrInterrupted = errors.New("the job execution was interrupted")
	ErrNoRetry     = errors.New("the job attempt cannot be retried safely")
	ErrDeferred    = errors.New("the job handler became unavailable before execution")
)

type Handler func(ctx context.Context, payload json.RawMessage, run Execution) error

// JobType defines the stable name and handler used to run an ordinary job.
// Use the same definition to register a handler and to submit its payloads.
type JobType struct {
	name    string
	handler Handler
}

func NewJobType(name string, handler Handler) (*JobType, error) {
	if !validJobName(name) || handler == nil {
		return nil, errors.New("a job requires a handler and a non-empty name without whitespace or colons")
	}
	return &JobType{name: name, handler: handler}, nil
}

func validJobName(name string) bool {
	return name != "" && strings.IndexFunc(name, func(r rune) bool {
		return r == ':' || jobWhitespace(r)
	}) < 0
}

func jobWhitespace(r rune) bool {
	return r != '\u0085' && (unicode.IsSpace(r) || r == '\uFEFF')
}

type Receipt struct {
	JobID      string    `json:"jobId"`
	JobName    string    `json:"jobName"`
	EnqueuedAt time.Time `json:"enqueuedAt"`
}

type Execution struct {
	Receipt
	RunAt          time.Time
	Attempt        int64
	ReportProgress func(float64) error
}

type EventName string

const (
	JobStart    EventName = "JobStart"
	JobProgress EventName = "JobProgress"
	JobEnd      EventName = "JobEnd"
	JobError    EventName = "JobError"
)

type ErrorReason string

const (
	HandlerNotRegistered ErrorReason = "handler-not-registered"
	ExecuteFailed        ErrorReason = "execute-failed"
	Interrupted          ErrorReason = "interrupted"
)

type Event struct {
	Receipt
	Name     EventName
	RunAt    time.Time
	Attempt  int64
	Progress float64
	Reason   ErrorReason
	Err      error
}

type Subscriber func(Event) error

// SetupOptions can open an executor as a producer. Setup without options consumes jobs.
type SetupOptions struct{ Consume bool }

type executorState uint8

const (
	created executorState = iota
	ready
	closed
)

type subscription struct {
	id uint64
	fn Subscriber
}

type delivery struct {
	event       Event
	subscribers []subscription
}

type Executor struct {
	config memoryConfig
	logger *slog.Logger

	mu            sync.Mutex
	state         executorState
	consume       bool
	ctx           context.Context
	cancel        context.CancelCauseFunc
	jobs          map[string]*JobType
	queue         []*pendingJob
	interrupted   []*pendingJob
	sequence      uint64
	working       sync.WaitGroup
	active        int
	failed        int
	pumpScheduled bool

	subscribers []subscription
	nextSub     uint64
	deliveries  []delivery
	delivering  bool
	delivered   sync.WaitGroup

	closeOnce sync.Once
	closeErr  error
}

func newExecutor(config memoryConfig, logger *slog.Logger) *Executor {
	return &Executor{config: config, logger: logger, jobs: make(map[string]*JobType)}
}

// Backend returns the selected backend configuration name.
func (e *Executor) Backend() string { return e.config.backend }

func (e *Executor) RegisterJob(job *JobType) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.state == closed {
		return ErrClosed
	}
	return e.registerLocked(job)
}

func (e *Executor) registerLocked(job *JobType) error {
	if job == nil || job.handler == nil {
		return errors.New("a job type is required")
	}
	if prior := e.jobs[job.name]; prior != nil && prior != job {
		return fmt.Errorf("a different handler is already registered for job %q", job.name)
	}
	e.jobs[job.name] = job
	return nil
}

// Setup reads pending jobs before accepting submissions. The first successful setup fixes the mode.
func (e *Executor) Setup(options ...SetupOptions) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch e.state {
	case closed:
		return ErrClosed
	case ready:
		return nil
	}
	pending, err := e.config.readState()
	if err != nil {
		return err
	}
	for _, job := range pending {
		job.sequence = e.sequence
		e.sequence++
	}
	e.queue = pending
	e.ctx, e.cancel = context.WithCancelCause(context.Background())
	e.consume = len(options) == 0 || options[0].Consume
	e.state = ready
	e.schedulePumpLocked()
	return nil
}

// AddJob snapshots the payload and automatically registers its job definition.
func (e *Executor) AddJob(job *JobType, payload any) (Receipt, error) {
	if err := e.registerSubmission(job); err != nil {
		return Receipt{}, err
	}
	// Encode outside the lock because custom Go JSON encoders may execute user code.
	data, err := json.Marshal(payload)
	if err != nil {
		return Receipt{}, fmt.Errorf("encode job payload: %w", err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.state == closed {
		return Receipt{}, ErrClosed
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return Receipt{}, fmt.Errorf("allocate job ID: %w", err)
	}
	receipt := Receipt{JobID: id.String(), JobName: job.name, EnqueuedAt: time.Now().UTC().Truncate(time.Millisecond)}
	e.queue = append(e.queue, &pendingJob{
		JobID: receipt.JobID, JobName: receipt.JobName, Payload: data, EnqueuedAt: receipt.EnqueuedAt.UnixMilli(),
		Attempts: int64(e.config.attempts), sequence: e.sequence,
	})
	e.sequence++
	e.schedulePumpLocked()
	return receipt, nil
}

func (e *Executor) registerSubmission(job *JobType) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch e.state {
	case created:
		return ErrNotReady
	case closed:
		return ErrClosed
	default:
		return e.registerLocked(job)
	}
}

func (e *Executor) Subscribe(fn Subscriber) (unsubscribe func(), err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.state == closed {
		return nil, ErrClosed
	}
	if fn == nil {
		return nil, errors.New("a job event subscriber is required")
	}
	id := e.nextSub
	e.nextSub++
	e.subscribers = append(e.subscribers, subscription{id: id, fn: fn})
	return func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		for i, sub := range e.subscribers {
			if sub.id == id {
				e.subscribers = slices.Delete(e.subscribers, i, i+1)
				return
			}
		}
	}, nil
}

func (e *Executor) Counts() QueueCounts {
	counts, _ := e.describe()
	return counts
}

func (e *Executor) describe() (QueueCounts, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return QueueCounts{Waiting: len(e.queue), Active: e.active, Failed: e.failed}, e.state == ready
}

// Shutdown cancels consumers, waits for active handlers and saves unfinished jobs atomically.
func (e *Executor) Shutdown() error {
	e.closeOnce.Do(func() {
		e.mu.Lock()
		opened := e.state == ready
		e.state = closed
		if opened {
			e.cancel(ErrInterrupted)
		}
		e.mu.Unlock()

		e.working.Wait()
		if opened {
			e.mu.Lock()
			slices.SortFunc(e.interrupted, func(a, b *pendingJob) int {
				return cmp.Compare(a.sequence, b.sequence)
			})
			pending := append(e.queue, e.interrupted...)
			e.queue, e.interrupted = nil, nil
			e.mu.Unlock()
			e.closeErr = e.config.writeState(pending)
		}
		e.delivered.Wait()
		e.mu.Lock()
		e.jobs = nil
		e.subscribers = nil
		e.mu.Unlock()
	})
	return e.closeErr
}

func (e *Executor) schedulePumpLocked() {
	if e.state != ready || !e.consume || e.pumpScheduled || len(e.queue) == 0 || e.active >= e.config.concurrency {
		return
	}
	e.pumpScheduled = true
	go e.pump()
}

func (e *Executor) pump() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pumpScheduled = false
	for e.state == ready && e.active < e.config.concurrency && len(e.queue) > 0 {
		job := e.queue[0]
		e.queue[0] = nil
		e.queue = e.queue[1:]
		if len(e.queue) == 0 {
			e.queue = nil
		}
		job.Started++
		e.active++
		base := Event{
			Receipt: Receipt{JobID: job.JobID, JobName: job.JobName, EnqueuedAt: time.UnixMilli(job.EnqueuedAt).UTC()},
			Name:    JobStart, RunAt: time.Now().UTC().Truncate(time.Millisecond), Attempt: job.Started,
		}
		definition := e.jobs[job.JobName]
		e.emitLocked(base)
		e.working.Go(func() { e.run(job, definition, base) })
	}
}

func (e *Executor) run(job *pendingJob, definition *JobType, base Event) {
	ended := false // guarded by e.mu, including calls from child goroutines of a handler
	run := Execution{Receipt: base.Receipt, RunAt: base.RunAt, Attempt: base.Attempt, ReportProgress: func(progress float64) error {
		if math.IsNaN(progress) || progress < 0 || progress > 100 {
			return errors.New("job progress must be a number from 0 to 100")
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		if ended {
			return errors.New("the job attempt has already finished")
		}
		event := base
		event.Name, event.Progress = JobProgress, progress
		e.emitLocked(event)
		return nil
	}}
	outcome := base
	outcome.Name = JobEnd
	if definition == nil {
		outcome.Name, outcome.Reason = JobError, HandlerNotRegistered
		outcome.Err = fmt.Errorf("no handler is registered for job %q (%s) on this instance", job.JobName, job.JobID)
	} else if err := callHandler(e.ctx, definition.handler, slices.Clone(job.Payload), run); err != nil {
		outcome.Name, outcome.Reason, outcome.Err = JobError, ExecuteFailed, err
		switch {
		case errors.Is(err, ErrNoRetry):
		case errors.Is(err, ErrDeferred), e.ctx.Err() != nil && (errors.Is(err, ErrInterrupted) || errors.Is(err, e.ctx.Err())):
			outcome.Reason, outcome.Err = Interrupted, ErrInterrupted
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	ended = true
	e.emitLocked(outcome)
	e.active--
	switch outcome.Reason {
	case Interrupted:
		e.interrupted = append(e.interrupted, job)
	case HandlerNotRegistered:
		e.failed++
	case ExecuteFailed:
		job.Failures++
		if errors.Is(outcome.Err, ErrNoRetry) || job.Failures >= job.Attempts {
			e.failed++
		} else {
			e.queue = append(e.queue, job)
		}
	}
	e.schedulePumpLocked()
}

func callHandler(ctx context.Context, handler Handler, payload json.RawMessage, run Execution) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("job handler panicked: %v", p)
		}
	}()
	return handler(ctx, payload, run)
}

func (e *Executor) emitLocked(event Event) {
	if len(e.subscribers) == 0 && (e.logger == nil || event.Name == JobProgress || event.Reason == Interrupted) {
		return
	}
	e.deliveries = append(e.deliveries, delivery{event: event, subscribers: slices.Clone(e.subscribers)})
	if !e.delivering {
		e.delivering = true
		e.delivered.Go(e.deliver)
	}
}

func (e *Executor) deliver() {
	for {
		e.mu.Lock()
		if len(e.deliveries) == 0 {
			e.delivering = false
			e.mu.Unlock()
			return
		}
		item := e.deliveries[0]
		e.deliveries[0] = delivery{}
		e.deliveries = e.deliveries[1:]
		if len(e.deliveries) == 0 {
			e.deliveries = nil
		}
		e.mu.Unlock()
		e.notify(item)
	}
}

func (e *Executor) notify(item delivery) {
	event := item.event
	canLog := e.logger != nil && safelyLog(func() {
		switch {
		case event.Name == JobError && event.Reason != Interrupted:
			e.logger.Error(string(event.Name), "scope", e.config.scope, "jobId", event.JobID, "jobName", event.JobName, "attempt", event.Attempt, "reason", event.Reason, "error", event.Err)
		case event.Name == JobStart || event.Name == JobEnd:
			e.logger.Debug(string(event.Name), "scope", e.config.scope, "jobId", event.JobID, "jobName", event.JobName, "attempt", event.Attempt)
		}
	})
	for _, sub := range item.subscribers {
		if err := callSubscriber(sub.fn, event); err != nil && canLog {
			canLog = safelyLog(func() {
				e.logger.Error("job event subscriber failed", "event", event.Name, "jobId", event.JobID, "error", err)
			})
		}
	}
}

func safelyLog(log func()) (ok bool) {
	defer func() { _ = recover() }()
	log()
	return true
}

func callSubscriber(sub Subscriber, event Event) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("job event subscriber panicked: %v", p)
		}
	}()
	return sub(event)
}
