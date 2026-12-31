package queue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	idle uint32 = iota
	starting
	running
	stopping
	stopped
	failed
)

const (
	publishBudget = 10 * time.Second
	cleanupBudget = 5 * time.Second
)

type BackendStatus struct {
	Adapter    string  `json:"adapter"`
	Sharing    Sharing `json:"sharing"`
	Registered bool    `json:"registered"`
}

type BackendDescription struct {
	Name string `json:"name"`
	BackendStatus
}

type Selection struct {
	Consumer string `json:"consumer"`
	Backend  string `json:"backend"`
}

type Description struct {
	Default *string `json:"default"`
	BackendStatus
	Backends   []BackendDescription `json:"backends"`
	Selections []Selection          `json:"selections"`
}

// Service owns one application's queue configuration, implementations and slots.
type Service struct {
	config                  configuration
	defaults                Defaults
	logger                  *slog.Logger
	mu                      sync.Mutex
	state                   atomic.Uint32
	implementations         map[string]Implementation
	slots                   map[string]*slot
	fallbackReported        bool
	lifecycle               context.Context
	setupDone, shutdownDone chan struct{}
	setupErr, shutdownErr   error
}

// NewService validates the queue section without opening any storage or workers.
func NewService(raw any, defaults Defaults) (*Service, error) {
	config, err := parseConfig(raw, defaults)
	if err != nil {
		return nil, err
	}
	logger := defaults.Logger
	if logger == nil {
		logger = slog.Default().With("module", "queue")
	}
	return &Service{config: config, defaults: defaults, logger: logger,
		implementations: map[string]Implementation{InMemoryAdapter: memoryImplementation}, slots: make(map[string]*slot)}, nil
}

// RegisterImplementation registers an application-owned backend before setup.
func (s *Service) RegisterImplementation(adapter string, implementation Implementation) error {
	if strings.TrimSpace(adapter) == "" {
		return errors.New("a queue adapter name must be a non-empty string")
	}
	if implementation.ValidateConfig == nil || implementation.CreateRuntime == nil {
		return errors.New("a queue implementation needs config validation and a runtime factory")
	}
	if implementation.Sharing != "" && implementation.Sharing != Local && implementation.Sharing != Shared {
		return fmt.Errorf("unknown queue sharing %q", implementation.Sharing)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.Load() != idle {
		return errors.New("queue implementations must be registered before setup starts")
	}
	if _, exists := s.implementations[adapter]; exists {
		return fmt.Errorf("queue implementation %q is already registered", adapter)
	}
	s.implementations[adapter] = implementation
	return nil
}

func (s *Service) Describe() Description {
	s.mu.Lock()
	defer s.mu.Unlock()
	describe := func(adapter string) BackendStatus {
		implementation, registered := s.implementations[adapter]
		sharing := implementation.Sharing
		if sharing == "" {
			sharing = Unknown
		}
		return BackendStatus{Adapter: adapter, Sharing: sharing, Registered: registered}
	}
	result := Description{BackendStatus: describe(s.config.selectBackend("default").Adapter), Backends: make([]BackendDescription, 0, len(s.config.keys)), Selections: []Selection{}}
	if s.config.defaultKey != builtInKey {
		key := s.config.defaultKey
		result.Default = &key
	}
	for _, key := range s.config.keys {
		result.Backends = append(result.Backends, BackendDescription{Name: key, BackendStatus: describe(s.config.entries[key].Adapter)})
	}
	for name, q := range s.slots {
		if q.config.Key != s.config.defaultKey {
			result.Selections = append(result.Selections, Selection{Consumer: name, Backend: q.config.Key})
		}
	}
	slices.SortFunc(result.Selections, func(a, b Selection) int { return strings.Compare(a.Consumer, b.Consumer) })
	return result
}

func (s *Service) Producer(name string, key ...string) (*Producer, error) {
	q, err := s.bind(name, key)
	if err != nil {
		return nil, err
	}
	return &Producer{q: q}, nil
}

func (s *Service) Consumer(name string, key ...string) (*Consumer, error) {
	q, err := s.bind(name, key)
	if err != nil {
		return nil, err
	}
	return &Consumer{q: q}, nil
}

func (s *Service) Manager(name string, key ...string) (*Manager, error) {
	q, err := s.bind(name, key)
	if err != nil {
		return nil, err
	}
	return &Manager{q: q}, nil
}

func (s *Service) bind(name string, key []string) (*slot, error) {
	if err := validateName("name", name); err != nil {
		return nil, err
	}
	selected := "default"
	if len(key) > 0 {
		selected = key[0]
	}
	config := s.config.selectBackend(selected)
	s.mu.Lock()
	if existing := s.slots[name]; existing != nil {
		s.mu.Unlock()
		if existing.config.Key != config.Key {
			return nil, fmt.Errorf("queue %q is bound to %q and cannot also use %q", name, existing.config.Key, config.Key)
		}
		return existing, nil
	}
	state := s.state.Load()
	if state == failed || state == stopping || state == stopped {
		s.mu.Unlock()
		return nil, errors.New("the queue service is not available")
	}
	if state != idle && s.implementations[config.Adapter].CreateRuntime == nil {
		s.mu.Unlock()
		return nil, missingBackend(config)
	}
	q := &slot{host: s, name: name, config: config, defaults: config.JobDefaults, concurrency: config.Concurrency,
		rate: config.RateLimit, rateSet: config.RateLimitSet, accepting: true}
	s.slots[name] = q
	report := config.BuiltIn && !s.fallbackReported
	s.fallbackReported = s.fallbackReported || report
	s.mu.Unlock()
	if report {
		if s.defaults.OnFallback != nil {
			s.defaults.OnFallback()
		}
		if s.defaults.NodeEnv != "develop" && s.defaults.NodeEnv != "development" && s.defaults.OnFallback == nil {
			s.logger.Warn("Queues run on the built-in memory configuration. Jobs reach storage only on clean shutdown. Set queue.default to a shared backend configuration to run more than one instance.")
		}
	}
	return q, nil
}

// Setup freezes registration, opens requested queues, then enables consumption.
func (s *Service) Setup(ctx context.Context) error {
	s.mu.Lock()
	if s.setupDone == nil {
		if s.state.Load() != idle {
			s.mu.Unlock()
			return errors.New("the queue service has been shut down")
		}
		s.lifecycle = context.WithoutCancel(ctx)
		s.state.Store(starting)
		s.setupDone = make(chan struct{})
		go func() { s.setupErr = s.setup(); close(s.setupDone) }()
	}
	done := s.setupDone
	s.mu.Unlock()
	if err := await(ctx, done); err != nil {
		return err
	}
	return s.setupErr
}

func (s *Service) setup() (err error) {
	defer func() {
		if err == nil {
			return
		}
		s.mu.Lock()
		if s.state.Load() != stopping {
			s.state.Store(failed)
		}
		slots := s.allSlotsLocked()
		s.mu.Unlock()
		err = errors.Join(err, runSlots(slots, func(q *slot) error { return q.shutdown() }))
	}()
	config := s.config.selectBackend("default")
	if err := s.validateBackend(config); err != nil {
		return err
	}
	for _, key := range s.config.keys {
		if key == s.config.defaultKey {
			continue
		}
		config := s.config.entries[key]
		if s.implementations[config.Adapter].CreateRuntime == nil {
			s.logger.Warn("Queue backend validation deferred until its implementation is registered", "backend", key, "adapter", config.Adapter)
			continue
		}
		if err := s.validateBackend(config); err != nil {
			return err
		}
	}
	opened := make(map[*slot]struct{})
	for {
		s.mu.Lock()
		if s.state.Load() != starting {
			s.mu.Unlock()
			return nil
		}
		var pending []*slot
		for _, q := range s.slots {
			if _, ok := opened[q]; !ok {
				pending = append(pending, q)
				opened[q] = struct{}{}
			}
		}
		if len(pending) == 0 {
			slots := s.allSlotsLocked()
			s.state.Store(running)
			s.mu.Unlock()
			return runSlots(slots, func(q *slot) error { return q.syncConsumption() })
		}
		s.mu.Unlock()
		if err := runSlots(pending, func(q *slot) error { _, err := q.ensureOpen(s.lifecycle); return err }); err != nil {
			return err
		}
	}
}

// Shutdown is repeatable. It stops claiming work, joins handlers and saves pending jobs.
func (s *Service) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	if s.shutdownDone == nil {
		s.state.Store(stopping)
		s.shutdownDone = make(chan struct{})
		setup := s.setupDone
		go func() {
			if setup != nil {
				<-setup
			}
			s.mu.Lock()
			slots := s.allSlotsLocked()
			s.mu.Unlock()
			s.shutdownErr = runSlots(slots, func(q *slot) error { return q.shutdown() })
			s.state.Store(stopped)
			if s.shutdownErr != nil {
				s.logger.Error("The queue service did not shut down cleanly", "error", s.shutdownErr)
			}
			close(s.shutdownDone)
		}()
	}
	done := s.shutdownDone
	s.mu.Unlock()
	if err := await(ctx, done); err != nil {
		return err
	}
	return s.shutdownErr
}

func (s *Service) allSlotsLocked() []*slot {
	slots := make([]*slot, 0, len(s.slots))
	for _, q := range s.slots {
		slots = append(slots, q)
	}
	return slots
}

func (s *Service) validateBackend(c ResolvedConfig) error {
	implementation := s.implementations[c.Adapter]
	if implementation.CreateRuntime == nil {
		return missingBackend(c)
	}
	if err := implementation.ValidateConfig(c); err != nil {
		return fmt.Errorf("queue configuration %q: %w", c.Key, err)
	}
	return nil
}

func missingBackend(c ResolvedConfig) error {
	return fmt.Errorf("queue configuration %q uses adapter %q, which is not registered; register its server implementation", c.Key, c.Adapter)
}

func runSlots(slots []*slot, fn func(*slot) error) error {
	var group sync.WaitGroup
	results := make([]error, len(slots))
	for i, q := range slots {
		group.Go(func() { results[i] = fn(q) })
	}
	group.Wait()
	return errors.Join(results...)
}

func await(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		return nil
	default:
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func bounded(ctx context.Context, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	result := make(chan error, 1)
	go func() { result <- fn() }()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
