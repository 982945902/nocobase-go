package concurrency

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

var errWaitBudget = errors.New("concurrency wait budget expired")

type lockStore interface {
	start(context.Context) error
	acquire(context.Context, string, time.Duration, bool) (nativeLease, error)
}

type managedManager struct {
	store     lockStore
	namespace string
	ttl       time.Duration
	report    Reporter
	ctx       context.Context
	cancel    context.CancelFunc

	mu        sync.Mutex
	resources map[string]*resourceQueue
	active    map[*managedLease]struct{}
	pending   sync.WaitGroup
}

func newManager(entry BackendConfig, store lockStore) *managedManager {
	ctx, cancel := context.WithCancel(context.Background())
	return &managedManager{
		store: store, namespace: entry.Namespace, ttl: entry.TTL, report: entry.Report,
		ctx: ctx, cancel: cancel, resources: make(map[string]*resourceQueue), active: make(map[*managedLease]struct{}),
	}
}

func (m *managedManager) Manager() Manager { return m }

func (m *managedManager) Start(ctx context.Context) error {
	if m.store != nil {
		return m.store.start(ctx)
	}
	return ctx.Err()
}

func (m *managedManager) Shutdown(context.Context) error {
	m.mu.Lock()
	m.cancel()
	m.mu.Unlock()
	m.pending.Wait()

	m.mu.Lock()
	leases := make([]*managedLease, 0, len(m.active))
	for lease := range m.active {
		leases = append(leases, lease)
	}
	clear(m.resources)
	m.mu.Unlock()

	var cleanup sync.WaitGroup
	for _, lease := range leases {
		cleanup.Go(func() {
			if err := lease.Release(); err != nil {
				reportSafely(m.report, Event{Phase: "cleanup", Cause: err})
			}
		})
	}
	cleanup.Wait()
	// A failed database release remains retryable by the holder. Stop renewing
	// it so that a closed manager cannot keep the resource occupied forever.
	for _, lease := range leases {
		lease.stopRenewal()
	}
	m.mu.Lock()
	clear(m.active)
	m.mu.Unlock()
	return nil
}

func (m *managedManager) CreateLock(name string, options ...LockOptions) (Lock, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx.Err() != nil {
		return nil, ErrAbort
	}
	if name == "" {
		return nil, fmt.Errorf("%w: resource name must be a non-empty string", ErrConfiguration)
	}
	ttl := m.ttl
	if len(options) > 1 || (len(options) == 1 && !validDuration(options[0].TTL, true)) {
		return nil, fmt.Errorf("%w: invalid lease duration", ErrConfiguration)
	}
	if len(options) == 1 && options[0].TTL != 0 {
		ttl = options[0].TTL
	}
	queue := m.resources[name]
	if queue == nil {
		queue = &resourceQueue{}
		m.resources[name] = queue
	}
	key := name
	if m.store != nil {
		key = EncodeResourceKey(m.namespace, name)
	}
	return &managedLock{manager: m, queue: queue, key: key, ttl: ttl}, nil
}

func (m *managedManager) CreateSynchronous(name string, options ...LockOptions) (SynchronousExecutor, error) {
	lock, err := m.CreateLock(name, options...)
	if err != nil {
		return nil, err
	}
	return NewSynchronousExecutor(lock, m.report), nil
}

type managedLock struct {
	manager *managedManager
	queue   *resourceQueue
	key     string
	ttl     time.Duration
}

func (l *managedLock) Lock(ctx context.Context) (Lease, error) {
	return l.acquire(ctx, false, 0)
}

func (l *managedLock) TryLock(ctx context.Context, timeout time.Duration) (Lease, error) {
	if !validDuration(timeout, true) {
		return nil, fmt.Errorf("%w: invalid acquisition timeout", ErrConfiguration)
	}
	return l.acquire(ctx, timeout == 0, timeout)
}

func (l *managedLock) acquire(ctx context.Context, immediate bool, timeout time.Duration) (Lease, error) {
	m := l.manager
	m.mu.Lock()
	if m.ctx.Err() != nil || ctx.Err() != nil {
		m.mu.Unlock()
		return nil, abortError(ctx)
	}
	m.pending.Add(1)
	m.mu.Unlock()
	defer m.pending.Done()

	waitCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(m.ctx, cancel)
	defer cancel()
	defer stop()
	if timeout > 0 {
		var stopBudget context.CancelFunc
		waitCtx, stopBudget = context.WithTimeoutCause(waitCtx, timeout, errWaitBudget)
		defer stopBudget()
	}

	var native nativeLease
	var err error
	if l.queue.take(waitCtx, immediate) {
		if m.store == nil {
			native.release = func() error { return nil }
		} else {
			native, err = m.store.acquire(waitCtx, l.key, l.ttl, immediate)
		}
		if native.release == nil {
			l.queue.release()
		}
	}
	if native.release == nil {
		switch {
		case m.ctx.Err() != nil || ctx.Err() != nil:
			return nil, abortError(ctx)
		case errors.Is(context.Cause(waitCtx), errWaitBudget) && (err == nil || errors.Is(err, context.DeadlineExceeded)):
			return nil, nil
		case err != nil:
			return nil, fmt.Errorf("%w: %w", ErrAcquire, err)
		default:
			return nil, nil
		}
	}

	lease := &managedLease{native: native, manager: m, queue: l.queue}
	m.mu.Lock()
	m.active[lease] = struct{}{}
	aborted := m.ctx.Err() != nil || ctx.Err() != nil
	m.mu.Unlock()
	if aborted {
		if err := lease.Release(); err != nil {
			reportSafely(m.report, Event{Phase: "cleanup", Cause: err})
		}
		return nil, abortError(ctx)
	}
	if native.start != nil {
		native.start()
	}
	return lease, nil
}

// resourceQueue serializes native acquisitions and transfers the turn directly
// to the oldest waiter, so an immediate try cannot overtake a queued request.
type resourceQueue struct {
	mu       sync.Mutex
	occupied bool
	waiting  list.List
}

type waitRequest struct {
	ctx     context.Context
	ready   chan struct{}
	element *list.Element
	granted bool
}

func (q *resourceQueue) take(ctx context.Context, immediate bool) bool {
	q.mu.Lock()
	if ctx.Err() != nil {
		q.mu.Unlock()
		return false
	}
	if !q.occupied {
		q.occupied = true
		q.mu.Unlock()
		return true
	}
	if immediate {
		q.mu.Unlock()
		return false
	}
	request := &waitRequest{ctx: ctx, ready: make(chan struct{})}
	request.element = q.waiting.PushBack(request)
	q.mu.Unlock()

	select {
	case <-request.ready:
	case <-ctx.Done():
	}
	q.mu.Lock()
	if request.element != nil {
		q.waiting.Remove(request.element)
	}
	granted := request.granted
	q.mu.Unlock()
	return granted
}

func (q *resourceQueue) release() {
	q.mu.Lock()
	q.pass()
	q.mu.Unlock()
}

func (q *resourceQueue) pass() {
	for next := q.waiting.Front(); next != nil; next = q.waiting.Front() {
		q.waiting.Remove(next)
		request := next.Value.(*waitRequest)
		request.element = nil
		request.granted = request.ctx.Err() == nil
		close(request.ready)
		if request.granted {
			return
		}
	}
	q.occupied = false
}

type nativeLease struct {
	release func() error
	start   func()
	stop    func()
}

type managedLease struct {
	native   nativeLease
	manager  *managedManager
	queue    *resourceQueue
	mu       sync.Mutex
	released bool
	attempt  *releaseAttempt
}

type releaseAttempt struct {
	done chan struct{}
	err  error
}

func (l *managedLease) Release() error {
	l.mu.Lock()
	if l.released {
		l.mu.Unlock()
		return nil
	}
	if attempt := l.attempt; attempt != nil {
		l.mu.Unlock()
		<-attempt.done
		return attempt.err
	}
	attempt := &releaseAttempt{done: make(chan struct{})}
	l.attempt = attempt
	l.mu.Unlock()

	err := l.native.release()
	if err == nil {
		l.stopRenewal()
		l.manager.mu.Lock()
		delete(l.manager.active, l)
		l.manager.mu.Unlock()
		l.queue.release()
	} else {
		err = fmt.Errorf("%w: %w", ErrRelease, err)
	}
	l.mu.Lock()
	l.released = err == nil
	l.attempt = nil
	attempt.err = err
	close(attempt.done)
	l.mu.Unlock()
	return err
}

func (l *managedLease) stopRenewal() {
	if l.native.stop != nil {
		l.native.stop()
	}
}
