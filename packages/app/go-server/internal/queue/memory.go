package queue

import (
	"container/heap"
	"context"
	"errors"
	"math"
	"sync"
	"time"

	"github.com/google/uuid"
)

type memoryJob struct {
	PreparedJob
	started, failures int64
	sequence          uint64
	due               int64 // Unix milliseconds, zero when waiting or active.
}

type finishedJob struct {
	id string
	at int64
}

type jobHeap struct {
	jobs    []*memoryJob
	delayed bool
}

func (h jobHeap) Len() int { return len(h.jobs) }
func (h jobHeap) Less(i, j int) bool {
	a, b := h.jobs[i], h.jobs[j]
	if h.delayed {
		if a.due != b.due {
			return a.due < b.due
		}
	} else if a.Options.Priority != b.Options.Priority {
		return a.Options.Priority < b.Options.Priority
	}
	return a.sequence < b.sequence
}
func (h jobHeap) Swap(i, j int)   { h.jobs[i], h.jobs[j] = h.jobs[j], h.jobs[i] }
func (h *jobHeap) Push(value any) { h.jobs = append(h.jobs, value.(*memoryJob)) }
func (h *jobHeap) Pop() any {
	last := len(h.jobs) - 1
	job := h.jobs[last]
	h.jobs[last] = nil
	h.jobs = h.jobs[:last]
	return job
}

type memoryRuntime struct {
	context                             RuntimeContext
	file                                string
	mu                                  sync.Mutex
	opened, closed, consuming, stopping bool
	jobs                                map[string]*memoryJob
	waiting, delayed                    jobHeap
	active                              map[string]*memoryJob
	finished                            map[string]struct{}
	completed, failed                   []finishedJob
	sequence                            uint64
	concurrency                         int64
	limit                               *RateLimit
	windowStart, windowCount            int64
	timer                               *time.Timer
	timerDue                            int64
	stopped                             chan struct{}
}

var memoryImplementation = Implementation{
	Sharing: Local,
	ValidateConfig: func(config ResolvedConfig) error {
		if config.PersistencePath == "" {
			return errors.New("an inMemory queue needs a persistence path")
		}
		return nil
	},
	CreateRuntime: func(c RuntimeContext) (Runtime, error) {
		path, err := memoryStatePath(c.Config.PersistencePath, c.Config.Namespace, c.Queue)
		if err != nil {
			return nil, err
		}
		return &memoryRuntime{context: c, file: path, concurrency: c.Config.Concurrency, delayed: jobHeap{delayed: true},
			jobs: make(map[string]*memoryJob), active: make(map[string]*memoryJob), finished: make(map[string]struct{}), stopped: make(chan struct{})}, nil
	},
}

func (r *memoryRuntime) Open(ctx context.Context) error {
	jobs, err := readMemoryState(r.file, r.context.Config.Namespace, r.context.Queue)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.closed {
		return errors.New("the memory queue is closed")
	}
	now := time.Now().UnixMilli()
	for _, job := range jobs {
		r.jobs[job.JobID] = job
		if job.due <= now {
			job.due = 0
		}
		r.enqueue(job, true)
	}
	r.opened = true
	r.schedule(now)
	return nil
}

func (r *memoryRuntime) Add(ctx context.Context, entries []PreparedJob) ([]string, error) {
	ids := make([]string, len(entries))
	for i, entry := range entries {
		id := entry.JobID
		if id == "" {
			random, err := uuid.NewRandom()
			if err != nil {
				return nil, err
			}
			id = random.String()
		}
		ids[i] = id
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !r.opened {
		return nil, errors.New("the memory queue is not open")
	}
	now := time.Now().UnixMilli()
	r.promote(now)
	for i, entry := range entries {
		id := ids[i]
		if _, done := r.finished[id]; done || r.jobs[id] != nil {
			continue
		}
		entry.JobID = id
		job := &memoryJob{PreparedJob: entry}
		if entry.Options.Delay > 0 {
			job.due = dueAt(now, entry.Options.Delay)
		}
		r.jobs[id] = job
		r.enqueue(job, true)
	}
	r.pump(now)
	return ids, nil
}

func (r *memoryRuntime) StartConsuming(ctx context.Context, concurrency int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	r.concurrency = concurrency
	r.consuming = r.opened && !r.stopping
	r.pump(time.Now().UnixMilli())
	return nil
}

func (r *memoryRuntime) PauseConsuming(context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.consuming = false
	r.schedule(time.Now().UnixMilli())
	return nil
}

func (r *memoryRuntime) SetConcurrency(concurrency int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.concurrency = concurrency
	r.pump(time.Now().UnixMilli())
}

func (r *memoryRuntime) SetRateLimit(ctx context.Context, rate *RateLimit) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	r.limit = rate
	r.windowStart, r.windowCount = 0, 0
	r.pump(time.Now().UnixMilli())
	return nil
}

func (r *memoryRuntime) Drain(ctx context.Context, delayed bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	r.promote(now)
	r.discard(&r.waiting)
	if delayed {
		r.discard(&r.delayed)
	}
	r.schedule(now)
	return nil
}

func (r *memoryRuntime) discard(h *jobHeap) {
	for _, job := range h.jobs {
		delete(r.jobs, job.JobID)
	}
	h.jobs = nil
}

func (r *memoryRuntime) stop() {
	if r.stopping {
		return
	}
	r.stopping = true
	r.consuming = false
	if len(r.active) == 0 {
		close(r.stopped)
	}
}

func (r *memoryRuntime) StopConsuming(ctx context.Context) error {
	r.mu.Lock()
	r.stop()
	r.schedule(time.Now().UnixMilli())
	r.mu.Unlock()
	return await(ctx, r.stopped)
}

func (r *memoryRuntime) Close(context.Context) error {
	r.mu.Lock()
	r.stop()
	r.closed = true
	r.stopTimer()
	if !r.opened {
		r.mu.Unlock()
		return nil
	}
	r.opened = false
	jobs := r.snapshot()
	r.mu.Unlock()
	return writeMemoryState(r.file, r.context.Config.Namespace, r.context.Queue, jobs)
}

func (r *memoryRuntime) enqueue(job *memoryJob, newPosition bool) {
	if newPosition {
		r.sequence++
		job.sequence = r.sequence
	}
	if job.due != 0 {
		heap.Push(&r.delayed, job)
	} else {
		heap.Push(&r.waiting, job)
	}
}

func (r *memoryRuntime) promote(now int64) {
	for len(r.delayed.jobs) > 0 && r.delayed.jobs[0].due <= now {
		job := heap.Pop(&r.delayed).(*memoryJob)
		job.due = 0
		r.enqueue(job, true)
	}
}

func (r *memoryRuntime) pump(now int64) {
	if !r.opened {
		return
	}
	r.promote(now)
	for r.consuming && int64(len(r.active)) < r.concurrency && len(r.waiting.jobs) > 0 {
		if r.limit != nil {
			if now >= r.windowStart+r.limit.Duration {
				r.windowStart, r.windowCount = now, 0
			}
			if r.windowCount >= r.limit.Max {
				break
			}
			if r.windowCount == 0 {
				r.windowStart = now
			}
			r.windowCount++
		}
		job := heap.Pop(&r.waiting).(*memoryJob)
		job.started++
		r.active[job.JobID] = job
		go r.execute(job)
	}
	r.schedule(now)
}

func (r *memoryRuntime) schedule(now int64) {
	if !r.opened {
		r.stopTimer()
		return
	}
	var next int64
	if len(r.delayed.jobs) > 0 {
		next = r.delayed.jobs[0].due
	}
	if r.consuming && int64(len(r.active)) < r.concurrency && len(r.waiting.jobs) > 0 && r.limit != nil && r.windowCount >= r.limit.Max {
		deadline := r.windowStart + r.limit.Duration
		if next == 0 || deadline < next {
			next = deadline
		}
	}
	if r.timer != nil && r.timerDue == next {
		return
	}
	r.stopTimer()
	if next == 0 {
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(milliseconds(float64(max(0, next-now))), func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.timer != timer {
			return
		}
		r.timer = nil
		r.pump(time.Now().UnixMilli())
	})
	r.timer = timer
	r.timerDue = next
}

func (r *memoryRuntime) stopTimer() {
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
}

func (r *memoryRuntime) execute(job *memoryJob) {
	outcome := r.context.Dispatch(r.context.Context, DispatchedJob{ID: job.JobID, Channel: job.Channel, Text: job.Text})
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.active, job.JobID)
	if r.stopping && len(r.active) == 0 {
		close(r.stopped)
	}
	if !r.opened {
		return
	}
	now := time.Now().UnixMilli()
	switch outcome.Kind {
	case Completed:
		r.finish(job, now, &r.completed, job.Options.RemoveOnComplete)
	case Cancelled:
		r.finish(job, now, &r.failed, job.Options.RemoveOnFail)
	case Requeue:
		job.started--
		r.enqueue(job, false)
	case Failed:
		job.failures++
		if job.failures >= job.Options.Attempts {
			r.finish(job, now, &r.failed, job.Options.RemoveOnFail)
		} else {
			if delay := retryDelay(job.Options.Backoff, job.failures); delay > 0 {
				job.due = dueAt(now, delay)
			}
			r.enqueue(job, true)
		}
	}
	r.pump(now)
}

func (r *memoryRuntime) finish(job *memoryJob, now int64, history *[]finishedJob, policy Retention) {
	delete(r.jobs, job.JobID)
	if policy.Immediate {
		return
	}
	// A count of zero trims existing history, just as finishing with count: 0 does.
	*history = append(*history, finishedJob{job.JobID, now})
	r.finished[job.JobID] = struct{}{}
	keep := len(*history)
	if policy.Count != nil {
		keep = int(min(int64(keep), *policy.Count))
	}
	start := len(*history) - keep
	if policy.Age != nil {
		cutoff := now - *policy.Age*1000
		for start < len(*history) && (*history)[start].at < cutoff {
			start++
		}
	}
	for _, item := range (*history)[:start] {
		delete(r.finished, item.id)
	}
	clear((*history)[:start])
	*history = (*history)[start:]
}

func dueAt(now int64, delay float64) int64 {
	return now + int64(min(math.Ceil(delay), float64(maxSafeInteger-now)))
}
