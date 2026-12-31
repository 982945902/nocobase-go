package tsjobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"nocobase.local/server/internal/jobs"
	"nocobase.local/server/internal/scheduler"
)

type scheduleExecutor struct {
	backend  string
	pending  map[string]pendingRule
	attached map[string]struct{}
	ready    bool
	consume  bool
	closed   bool
	closeErr error
	lifetime context.Context
	cancel   context.CancelFunc
	running  sync.WaitGroup
}

type pendingRule struct {
	job          scheduler.Job
	registerOnly bool
}

type scheduleRequest struct {
	Scope        string
	Backend      string
	Name         string
	Payload      json.RawMessage
	Options      scheduleOptions
	RegisterOnly bool
	AllowOverlap bool
	Consume      *bool
	Start, End   int
}

type scheduleOptions struct {
	Every       int64      `json:"every,omitempty"`
	Cron        string     `json:"cron,omitempty"`
	Limit       *int       `json:"limit,omitempty"`
	TZ          string     `json:"tz,omitempty"`
	StartDate   *time.Time `json:"startDate,omitempty"`
	EndDate     *time.Time `json:"endDate,omitempty"`
	Immediately bool       `json:"immediately,omitempty"`
}

type scheduleReceipt struct {
	JobName     string     `json:"jobName"`
	Code        int        `json:"code"`
	Message     string     `json:"message"`
	ScheduledAt *time.Time `json:"scheduledAt,omitempty"`
}

type scheduleRule struct {
	JobName   string          `json:"jobName"`
	Options   scheduleOptions `json:"options"`
	Payload   *any            `json:"payload,omitempty"`
	NextRunAt *time.Time      `json:"nextRunAt,omitempty"`
}

const (
	scheduleUpserted          = 1000
	scheduleRemoved           = 2000
	scheduleNotExisted        = 3000
	scheduleHandlerRegistered = 4000
	schedulePayloadKey        = "payload"
)

// scheduleCall is called with b.mu held. Native scheduler operations never
// call JavaScript synchronously. The worker dispatches only after taking and
// releasing b.mu to join the executor lifetime.
func (b *Bridge) scheduleCall(ctx context.Context, method string, input scheduleRequest) (any, error) {
	if (method == "get" || input.Scope != "") && (input.Scope == "" || input.Scope != b.owner) {
		return nil, fmt.Errorf("schedule scope %q must match TS plugin package %q", input.Scope, b.owner)
	}
	if method == "get" {
		if b.stopping {
			return nil, jobs.ErrClosed
		}
		if b.scheduler == nil {
			// Packaging can resolve the handle without opening a backend.
			return nil, nil
		}
		backend, err := b.scheduler.RuleBackend(input.Backend)
		if err != nil {
			return nil, err
		}
		if b.schedule == nil {
			b.schedule = &scheduleExecutor{backend: backend, pending: make(map[string]pendingRule)}
		} else if backend != b.schedule.backend {
			return nil, fmt.Errorf("TS schedule scope %q already uses backend %q", b.owner, b.schedule.backend)
		}
		return nil, nil
	}
	e := b.schedule
	if method == "shutdown" {
		if e == nil {
			return nil, nil
		}
		return nil, e.shutdown(b.scheduler, b.owner)
	}
	if b.scheduler == nil || e == nil || b.invoke == nil {
		return nil, errors.New("the TS schedule service is unavailable")
	}
	if b.stopping || e.closed {
		return nil, jobs.ErrClosed
	}
	switch method {
	case "add", "remove", "read":
		if input.Name == "" || strings.ContainsAny(input.Name, ":\x00") {
			return nil, errors.New("a schedule job name must be non-empty and contain neither a colon nor a NUL character")
		}
	}
	if method == "add" {
		job, err := b.scheduleJob(e, input)
		if err != nil {
			return nil, err
		}
		receipt := scheduleReceipt{JobName: input.Name, Code: scheduleUpserted, Message: "Job upserted"}
		if input.RegisterOnly {
			receipt.Code, receipt.Message = scheduleHandlerRegistered, "Handler registered"
		}
		registerOnly := input.RegisterOnly || ctx.Value(rebindKey{}) == true
		if !e.ready {
			e.pending[input.Name] = pendingRule{job: job, registerOnly: registerOnly}
			return receipt, nil
		}
		if err := e.put(ctx, b.scheduler, job, registerOnly); err != nil {
			return nil, err
		}
		if !input.RegisterOnly {
			rules, err := b.scheduler.ListRules(ctx, b.owner)
			if err != nil {
				return nil, err
			}
			if rule := findRule(rules, input.Name); rule != nil {
				receipt.ScheduledAt = optionalDate(rule.NextRunAt)
			}
		}
		return receipt, nil
	}
	if method == "setup" {
		return nil, e.setup(ctx, b.scheduler, b.owner, input.Consume == nil || *input.Consume)
	}
	if !e.ready {
		return nil, fmt.Errorf("call setup() before %s: the schedule executor is not ready", method)
	}
	switch method {
	case "remove", "read", "count", "list":
		rules, err := b.scheduler.ListRules(ctx, b.owner)
		if err != nil {
			return nil, err
		}
		switch method {
		case "remove":
			if findRule(rules, input.Name) == nil {
				return scheduleReceipt{JobName: input.Name, Code: scheduleNotExisted, Message: "Job not existed"}, nil
			}
			if err := b.scheduler.RemoveRule(ctx, b.owner, input.Name); err != nil {
				return nil, err
			}
			return scheduleReceipt{JobName: input.Name, Code: scheduleRemoved, Message: "Job removed"}, nil
		case "read":
			if rule := findRule(rules, input.Name); rule != nil {
				return ruleView(*rule), nil
			}
			return nil, nil
		case "count":
			return len(rules), nil
		case "list":
			return schedulePage(rules, input.Start, input.End), nil
		}
	}
	return nil, fmt.Errorf("unsupported TS schedule host method %q", method)
}

func (b *Bridge) scheduleJob(e *scheduleExecutor, input scheduleRequest) (scheduler.Job, error) {
	opts := input.Options
	if opts.Every < 0 || opts.Every > int64((1<<63-1)/time.Millisecond) || (opts.Every == 0) == (opts.Cron == "") {
		return scheduler.Job{}, errors.New("a schedule requires a cron expression or a positive millisecond interval")
	}
	if opts.Limit != nil && *opts.Limit < 1 {
		return scheduler.Job{}, errors.New("a schedule limit must be a positive integer")
	}
	if opts.StartDate != nil && opts.EndDate != nil && !opts.EndDate.After(*opts.StartDate) {
		return scheduler.Job{}, errors.New("schedule endDate must be later than startDate")
	}
	immediately := opts.Cron != "" && opts.Immediately
	if immediately && opts.StartDate != nil {
		return scheduler.Job{}, errors.New("schedule immediately cannot be combined with startDate")
	}
	var payload map[string]any
	if input.Payload != nil {
		var value any
		if err := json.Unmarshal(input.Payload, &value); err != nil {
			return scheduler.Job{}, fmt.Errorf("decode schedule job payload: %w", err)
		}
		// The scheduler stores a map. Preserve JSON payloads of any shape.
		payload = map[string]any{schedulePayloadKey: value}
	}
	name := input.Name
	job := scheduler.Job{
		Scope: b.owner, Name: name, Backend: e.backend, Internal: true,
		Cron: opts.Cron, Every: time.Duration(opts.Every) * time.Millisecond, Timezone: opts.TZ,
		Limit: opts.Limit, Immediately: immediately, Payload: payload, AllowOverlap: input.AllowOverlap,
		Execute: func(ctx context.Context, run scheduler.Run) (map[string]any, error) {
			return b.executeSchedule(ctx, e, name, run)
		},
	}
	if opts.StartDate != nil {
		job.From = *opts.StartDate
	}
	if opts.EndDate != nil {
		job.To = *opts.EndDate
	}
	return job, nil
}

func (e *scheduleExecutor) setup(ctx context.Context, service *scheduler.Service, scope string, consume bool) error {
	if e.ready {
		return nil
	}
	e.lifetime, e.cancel = context.WithCancel(context.Background())
	e.consume = consume
	e.attached = make(map[string]struct{})
	for _, rule := range e.pending {
		if err := e.put(ctx, service, rule.job, rule.registerOnly); err != nil {
			e.cancel()
			return errors.Join(err, e.detach(service, scope))
		}
	}
	e.pending = nil
	e.ready = true
	return nil
}

func (e *scheduleExecutor) put(ctx context.Context, service *scheduler.Service, job scheduler.Job, registerOnly bool) error {
	job.PersistOnly = !e.consume
	if err := service.PutRule(ctx, job, registerOnly); err != nil {
		return err
	}
	if e.consume {
		e.attached[job.Name] = struct{}{}
	}
	return nil
}

// shutdown detaches this instance without removing any durable rule. The VM
// caller cannot wait for callbacks it owns. Bridge.Stop waits outside the VM.
func (e *scheduleExecutor) shutdown(service *scheduler.Service, scope string) error {
	if !e.closed {
		e.closed = true
		e.pending = nil
		if e.cancel != nil {
			e.cancel()
		}
		e.closeErr = e.detach(service, scope)
	}
	return e.closeErr
}

func (e *scheduleExecutor) detach(service *scheduler.Service, scope string) error {
	var err error
	for name := range e.attached {
		err = errors.Join(err, service.DetachRule(scope, name))
	}
	e.attached = nil
	return err
}

func findRule(rules []scheduler.Rule, name string) *scheduler.Rule {
	for i := range rules {
		if rules[i].Name == name {
			return &rules[i]
		}
	}
	return nil
}

func ruleView(rule scheduler.Rule) scheduleRule {
	view := scheduleRule{
		JobName: rule.Name, NextRunAt: optionalDate(rule.NextRunAt),
		Options: scheduleOptions{Every: rule.Every.Milliseconds(), Cron: rule.Cron, Limit: rule.Limit,
			TZ: rule.Timezone, StartDate: optionalDate(rule.From), EndDate: optionalDate(rule.To)},
	}
	if payload, exists := rule.Payload[schedulePayloadKey]; exists {
		view.Payload = &payload
	}
	return view
}

func schedulePage(rules []scheduler.Rule, start, end int) []scheduleRule {
	// End is inclusive. A negative end is counted back from the list length.
	start = min(max(0, start), len(rules))
	if end < 0 {
		end += len(rules)
	}
	stop := max(start, min(end, len(rules)-1)+1)
	page := make([]scheduleRule, 0, stop-start)
	for _, rule := range rules[start:stop] {
		page = append(page, ruleView(rule))
	}
	return page
}

func optionalDate(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

type scheduleDelivery struct {
	Kind        string          `json:"kind"`
	Run         string          `json:"run,omitempty"`
	Name        string          `json:"name,omitempty"`
	Scope       string          `json:"scope"`
	BackendName string          `json:"backendName"`
	JobID       string          `json:"jobId"`
	JobName     string          `json:"jobName"`
	Trigger     string          `json:"trigger"`
	ScheduledAt time.Time       `json:"scheduledAt"`
	RunAt       time.Time       `json:"runAt"`
	NextRunAt   *time.Time      `json:"nextRunAt,omitempty"`
	Attempt     int             `json:"attempt"`
	DurationMs  *int64          `json:"durationMs,omitempty"`
	Result      *map[string]any `json:"result,omitempty"`
	Error       string          `json:"error,omitempty"`
	Reason      string          `json:"reason,omitempty"`
}

type scheduleHandlerError string

func (e scheduleHandlerError) Error() string { return string(e) }

func (b *Bridge) executeSchedule(ctx context.Context, e *scheduleExecutor, name string, run scheduler.Run) (map[string]any, error) {
	b.mu.Lock()
	if e.closed || !e.ready || !e.consume {
		b.mu.Unlock()
		return nil, jobs.ErrInterrupted
	}
	e.running.Add(1)
	invoke, lifetime := b.invoke, e.lifetime
	b.mu.Unlock()
	defer e.running.Done()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(lifetime, cancel)
	defer stop()
	if lifetime.Err() != nil {
		cancel()
	}

	job := scheduleDelivery{
		Kind: "scheduleEvent", Name: "ScheduleStart", Scope: b.owner, BackendName: e.backend,
		JobID: run.ID, JobName: name, Trigger: run.Trigger, ScheduledAt: run.ScheduledAt,
		RunAt: run.RunAt, NextRunAt: optionalDate(run.NextRunAt), Attempt: 1,
	}
	eventCtx := context.WithoutCancel(ctx)
	emit := func(event scheduleDelivery) {
		if _, err := dispatch(invoke, eventCtx, event); err != nil {
			slog.ErrorContext(eventCtx, "TS schedule subscriber failed", "scope", b.owner, "job", name, "event", event.Name, "error", err)
		}
	}
	emit(job)
	call := job
	call.Kind, call.Run = "scheduleExecute", "schedule:"+run.ID
	result, err := runAttempt(invoke, &execution{id: call.Run, ctx: ctx}, call)
	duration := max(0, time.Since(run.RunAt).Milliseconds())
	job.Name, job.DurationMs = "ScheduleEnd", &duration
	if result != nil {
		job.Result = &result
	}
	if err != nil {
		job.Name, job.Error, job.Reason = "ScheduleError", err.Error(), "execute-failed"
		var missing scheduleHandlerError
		switch {
		case errors.Is(err, jobs.ErrInterrupted):
			job.Reason = "interrupted"
		case errors.As(err, &missing):
			job.Reason = "handler-not-registered"
		}
	}
	emit(job)
	return result, err
}
