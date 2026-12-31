package queue

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

type opening struct {
	done    chan struct{}
	runtime Runtime
	err     error
}

type slot struct {
	host           *Service
	name           string
	config         ResolvedConfig
	dispatcher     dispatcher
	mu, operations sync.Mutex
	defaults       JobOptions
	concurrency    int64
	rate           *RateLimit
	rateSet        bool
	runtime        Runtime
	opening        *opening
	consuming      bool // protected by operations
	accepting      bool
	publishing     sync.WaitGroup
	closeOnce      sync.Once
	closeErr       error
}

type Producer struct{ q *slot }
type Consumer struct{ q *slot }
type Manager struct{ q *slot }

func (p *Producer) Publish(ctx context.Context, channel string, message any, options ...PublishOptions) (PublishReceipt, error) {
	receipts, err := p.PublishMany(ctx, []PublishEntry{{Channel: channel, Message: message}}, options...)
	if err != nil {
		return PublishReceipt{}, err
	}
	return receipts[0], nil
}

// PublishMany prepares the whole batch before the backend receives any entries.
func (p *Producer) PublishMany(ctx context.Context, entries []PublishEntry, options ...PublishOptions) ([]PublishReceipt, error) {
	q := p.q
	ctx, cancel := context.WithTimeout(ctx, publishBudget)
	defer cancel()
	q.mu.Lock()
	state := q.host.state.Load()
	accepting := q.accepting && (state == running || state == stopping && q.runtime != nil)
	defaults := q.defaults
	q.mu.Unlock()
	if !accepting {
		if state == idle || state == starting {
			return nil, fmt.Errorf("queue %q cannot publish before setup", q.name)
		}
		return nil, fmt.Errorf("queue %q no longer accepts jobs", q.name)
	}
	var opts PublishOptions
	if len(options) > 0 {
		opts = options[0]
	}
	jobs, err := prepareJobs(q.name, entries, defaults, opts)
	if err != nil {
		return nil, err
	}
	if len(jobs) == 0 {
		return []PublishReceipt{}, nil
	}
	runtime, err := q.ensureOpen(ctx)
	if err != nil {
		return nil, err
	}
	q.mu.Lock()
	if err := ctx.Err(); err != nil {
		q.mu.Unlock()
		return nil, err
	}
	if !q.accepting {
		q.mu.Unlock()
		return nil, fmt.Errorf("queue %q no longer accepts jobs", q.name)
	}
	q.publishing.Add(1)
	q.mu.Unlock()
	type written struct {
		ids []string
		err error
	}
	result := make(chan written, 1)
	go func() {
		defer q.publishing.Done()
		ids, err := runtime.Add(ctx, jobs)
		result <- written{ids: ids, err: err}
	}()
	select {
	case write := <-result:
		if write.err != nil {
			return nil, write.err
		}
		if len(write.ids) != len(jobs) {
			return nil, fmt.Errorf("queue %q backend returned %d IDs for %d jobs", q.name, len(write.ids), len(jobs))
		}
		receipts := make([]PublishReceipt, len(write.ids))
		for i, id := range write.ids {
			receipts[i] = PublishReceipt{JobID: id}
		}
		return receipts, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("publishing to queue %q stopped before acknowledgement; jobs may have been written: %w", q.name, ctx.Err())
	}
}

// Consume attaches a handler synchronously. Unregister excludes it from future
// dispatch snapshots and waits for calls that were already accepted to settle.
func (c *Consumer) Consume(handler Handler) (UnregisterHandler, error) {
	if handler == nil {
		return nil, errors.New("a queue handler must be a function")
	}
	q := c.q
	d := &q.dispatcher
	d.mu.Lock()
	state := q.host.state.Load()
	if state != idle && state != starting && state != running {
		d.mu.Unlock()
		return nil, errors.New("the queue service is not accepting handlers")
	}
	entry := &registration{handler: handler}
	d.handlers = append(d.handlers, entry)
	first := len(d.handlers) == 1
	d.mu.Unlock()
	if first && state == running {
		go q.activate()
	}
	var once sync.Once
	done := make(chan struct{})
	return func(ctx context.Context) error {
		once.Do(func() {
			d.mu.Lock()
			index := slices.Index(d.handlers, entry)
			d.handlers = slices.Delete(d.handlers, index, index+1)
			last := len(d.handlers) == 0
			d.mu.Unlock()
			if last {
				go q.requestConsumption()
			}
			go func() { entry.running.Wait(); close(done) }()
		})
		return await(ctx, done)
	}, nil
}

func (m *Manager) Configure(ctx context.Context, options RuntimeOptions) error {
	overrides, err := mergeJobOptions(JobOptions{}, options.JobOptions)
	if err != nil {
		return err
	}
	if options.Concurrency < 0 || options.Concurrency > maxSafeInteger {
		return errors.New("queue concurrency must be a positive integer")
	}
	var rate *RateLimit
	if options.RateLimit != nil {
		copy := *options.RateLimit
		if options.ClearRateLimit || copy.Max < 1 || copy.Duration < 1 || copy.Max > maxSafeInteger || copy.Duration > maxSafeInteger {
			return errors.New("queue rateLimit requires positive integer max and duration or a clear operation")
		}
		rate = &copy
	}
	q := m.q
	q.operations.Lock()
	defer q.operations.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	state := q.host.state.Load()
	if state != idle && state != starting && state != running {
		return fmt.Errorf("queue %q can no longer be configured", q.name)
	}
	q.mu.Lock()
	// The overrides are already normalized and validated above.
	if overrides.Attempts != 0 {
		q.defaults.Attempts = overrides.Attempts
	}
	if overrides.Backoff != nil {
		q.defaults.Backoff = overrides.Backoff
	}
	if overrides.RemoveOnComplete != nil {
		q.defaults.RemoveOnComplete = overrides.RemoveOnComplete
	}
	if overrides.RemoveOnFail != nil {
		q.defaults.RemoveOnFail = overrides.RemoveOnFail
	}
	if overrides.JobIDProducer != nil {
		q.defaults.JobIDProducer = overrides.JobIDProducer
	}
	if options.Concurrency != 0 {
		q.concurrency = options.Concurrency
	}
	runtime := q.runtime
	setRate := rate != nil || options.ClearRateLimit
	if setRate {
		q.rate, q.rateSet = rate, true
	}
	q.mu.Unlock()
	if runtime != nil && options.Concurrency != 0 {
		runtime.SetConcurrency(options.Concurrency)
	}
	if !setRate || state == idle {
		return nil
	}
	if runtime == nil {
		runtime, err = q.ensureOpen(ctx)
		if err != nil {
			return err
		}
	}
	limit, cancel := context.WithTimeout(ctx, q.config.SetupTimeout)
	defer cancel()
	return bounded(limit, func() error { return runtime.SetRateLimit(limit, rate) })
}

func (m *Manager) Drain(ctx context.Context, delayed bool) error {
	q := m.q
	if q.host.state.Load() != running {
		return fmt.Errorf("queue %q can be drained only while the service runs", q.name)
	}
	q.operations.Lock()
	defer q.operations.Unlock()
	if q.host.state.Load() != running {
		return fmt.Errorf("queue %q can be drained only while the service runs", q.name)
	}
	runtime, err := q.ensureOpen(ctx)
	if err != nil {
		return err
	}
	limit, cancel := context.WithTimeout(ctx, q.config.SetupTimeout)
	defer cancel()
	return bounded(limit, func() error { return runtime.Drain(limit, delayed) })
}

func (m *Manager) CancelJob(jobID string, reason error) bool {
	return m.q.dispatcher.cancel(jobID, false, reason)
}
func (m *Manager) CancelAllJobs(reason error) { m.q.dispatcher.cancel("", true, reason) }

func (q *slot) ensureOpen(ctx context.Context) (Runtime, error) {
	q.mu.Lock()
	if q.runtime != nil {
		runtime := q.runtime
		q.mu.Unlock()
		return runtime, nil
	}
	attempt := q.opening
	if attempt == nil {
		state := q.host.state.Load()
		if state != starting && state != running {
			q.mu.Unlock()
			return nil, fmt.Errorf("queue %q is not available to open", q.name)
		}
		attempt = &opening{done: make(chan struct{})}
		q.opening = attempt
		go q.open(attempt)
	}
	q.mu.Unlock()
	if err := await(ctx, attempt.done); err != nil {
		return nil, err
	}
	return attempt.runtime, attempt.err
}

func (q *slot) open(attempt *opening) {
	runtime, err := q.initialize()
	q.mu.Lock()
	q.runtime = runtime
	if runtime != nil {
		runtime.SetConcurrency(q.concurrency)
	}
	q.opening = nil
	attempt.runtime, attempt.err = runtime, err
	close(attempt.done)
	q.mu.Unlock()
	if runtime != nil && q.host.state.Load() == running {
		q.requestConsumption()
	}
}

func (q *slot) initialize() (Runtime, error) {
	if err := q.host.validateBackend(q.config); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(q.host.lifecycle, q.config.SetupTimeout)
	defer cancel()
	type result struct {
		runtime Runtime
		err     error
	}
	done := make(chan result, 1)
	created := make(chan Runtime, 1)
	go func() {
		implementation := q.host.implementations[q.config.Adapter]
		runtime, err := implementation.CreateRuntime(RuntimeContext{Queue: q.name, Config: q.config, Logger: q.host.logger, Context: q.host.lifecycle, Dispatch: q.dispatcher.dispatch})
		created <- runtime
		if err == nil && runtime == nil {
			err = errors.New("queue implementation returned no runtime")
		}
		if err == nil {
			err = runtime.Open(ctx)
		}
		if err == nil {
			q.mu.Lock()
			rate, set := q.rate, q.rateSet
			q.mu.Unlock()
			if set {
				err = runtime.SetRateLimit(ctx, rate)
			}
		}
		done <- result{runtime: runtime, err: err}
	}()
	select {
	case initialized := <-done:
		if initialized.err == nil {
			return initialized.runtime, nil
		}
		return nil, errors.Join(initialized.err, q.release(initialized.runtime))
	case <-ctx.Done():
		var cleanup error
		select {
		case runtime := <-created:
			cleanup = q.release(runtime)
		default:
		}
		go func() {
			initialized := <-done
			if err := q.release(initialized.runtime); err != nil {
				q.host.logger.Error("Late queue initialization cleanup failed", "queue", q.name, "error", err)
			}
		}()
		return nil, errors.Join(fmt.Errorf("queue %q did not initialize in %s: %w", q.name, q.config.SetupTimeout, ctx.Err()), cleanup)
	}
}

func (q *slot) activate() {
	if _, err := q.ensureOpen(q.host.lifecycle); err != nil {
		if q.host.state.Load() == running {
			q.host.logger.Error("Queue failed to initialize for its consumer", "queue", q.name, "error", err)
		}
		return
	}
	q.requestConsumption()
}

func (q *slot) requestConsumption() {
	if err := q.syncConsumption(); err != nil {
		q.host.logger.Error("Queue failed to change consumption", "queue", q.name, "error", err)
	}
}

func (q *slot) syncConsumption() error {
	q.operations.Lock()
	defer q.operations.Unlock()
	q.mu.Lock()
	runtime, concurrency := q.runtime, q.concurrency
	q.mu.Unlock()
	if runtime == nil || q.host.state.Load() != running {
		return nil
	}
	desired := q.dispatcher.hasHandlers()
	if desired == q.consuming {
		return nil
	}
	ctx, cancel := context.WithTimeout(q.host.lifecycle, q.config.SetupTimeout)
	defer cancel()
	err := bounded(ctx, func() error {
		if desired {
			return runtime.StartConsuming(ctx, concurrency)
		}
		return runtime.PauseConsuming(ctx)
	})
	if err == nil {
		q.consuming = desired
	}
	return err
}

func (q *slot) release(runtime Runtime) error {
	if runtime == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(q.host.lifecycle, cleanupBudget)
	defer cancel()
	if err := bounded(ctx, func() error { return runtime.Close(ctx) }); err != nil {
		return fmt.Errorf("queue %q close: %w", q.name, err)
	}
	return nil
}

func (q *slot) shutdown() error {
	q.closeOnce.Do(func() { q.closeErr = q.stop() })
	return q.closeErr
}

func (q *slot) stop() error {
	q.mu.Lock()
	attempt := q.opening
	q.mu.Unlock()
	if attempt != nil {
		<-attempt.done
	}
	// Configuration and consumption changes complete before stopping the runtime.
	q.operations.Lock()
	q.mu.Lock()
	runtime := q.runtime
	if runtime == nil {
		q.accepting = false
	}
	q.mu.Unlock()
	q.operations.Unlock()
	if runtime == nil {
		return nil
	}
	var failures error
	ctx, cancel := context.WithCancel(q.host.lifecycle)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- runtime.StopConsuming(ctx) }()
	err, timedOut := waitStop(result, q.config.ShutdownTimeout)
	if timedOut {
		active := q.dispatcher.interrupt()
		err, timedOut = waitStop(result, q.config.CancellationGrace)
		if timedOut {
			err = fmt.Errorf("queue %q still had work running after the shutdown grace period (%d active when interrupted)", q.name, active)
		}
	}
	failures = errors.Join(failures, err)
	cancel()
	q.mu.Lock()
	q.accepting = false
	q.mu.Unlock()
	budget, cancelWrites := context.WithTimeout(q.host.lifecycle, cleanupBudget)
	defer cancelWrites()
	if err := bounded(budget, func() error { q.publishing.Wait(); return nil }); err != nil {
		failures = errors.Join(failures, fmt.Errorf("queue %q still has unfinished publications: %w", q.name, err))
	}
	failures = errors.Join(failures, q.release(runtime))
	q.mu.Lock()
	q.runtime = nil
	q.mu.Unlock()
	return failures
}

func waitStop(result <-chan error, duration time.Duration) (error, bool) {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case err := <-result:
		return err, false
	case <-timer.C:
		return nil, true
	}
}
