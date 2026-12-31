package concurrency

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"sync"

	"nocobase.local/server/internal/database"
)

type Options struct {
	NodeEnv string
	Report  Reporter
	// SkipSchemaInstall uses lease tables prepared outside this instance.
	SkipSchemaInstall bool
}

type Instance interface {
	Manager() Manager
	Start(context.Context) error
	Shutdown(context.Context) error
}

type Implementation struct {
	Sharing  string
	Validate func(BackendConfig) error
	// Create returns a fresh instance pointer. Network and database setup
	// belongs in Start. Start and Shutdown may overlap.
	Create func(BackendConfig) (Instance, error)
}

type BackendDescription struct {
	Name       string `json:"name"`
	Adapter    string `json:"adapter"`
	Sharing    string `json:"sharing"`
	Registered bool   `json:"registered"`
}

type Selection struct {
	Backend string `json:"backend"`
}

type Description struct {
	Default    string               `json:"default"`
	Adapter    string               `json:"adapter"`
	Sharing    string               `json:"sharing"`
	Registered bool                 `json:"registered"`
	Backends   []BackendDescription `json:"backends"`
	Selections []Selection          `json:"selections"`
}

type servicePhase int

const (
	registering servicePhase = iota
	booted
	starting
	started
	stopping
	closed
)

type instanceState struct {
	created  chan struct{}
	done     chan struct{}
	instance Instance
	manager  Manager
	err      error
	closed   bool
}

type shutdownAttempt struct {
	done chan struct{}
	err  error
}

type Service struct {
	appName string
	options Options
	ctx     context.Context
	cancel  context.CancelFunc

	mu              sync.Mutex
	phase           servicePhase
	implementations map[string]Implementation
	config          *configuration
	states          map[string]*instanceState
	order           []string
	instances       map[Instance]struct{}
	mutexNamespaces map[string]struct{}
	shutdown        *shutdownAttempt
	localReported   bool
	reloadReported  bool
}

func New(db *sql.DB, appName string, options Options) *Service {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		appName: appName, options: options, ctx: ctx, cancel: cancel,
		implementations: NativeImplementations(db, options), states: make(map[string]*instanceState),
		instances: make(map[Instance]struct{}), mutexNamespaces: make(map[string]struct{}),
	}
	return s
}

func NativeImplementations(db *sql.DB, options Options) map[string]Implementation {
	implementations := make(map[string]Implementation)
	implementations["mutex"] = Implementation{
		Sharing:  "local",
		Validate: func(BackendConfig) error { return nil },
		Create:   func(entry BackendConfig) (Instance, error) { return newManager(entry, nil), nil },
	}
	if db != nil {
		adapter := "sqlite"
		switch {
		case database.IsMySQL(db):
			adapter = "mysql"
		case database.IsPostgres(db):
			adapter = "postgres"
		case database.IsOracle(db):
			adapter = "oracle"
		}
		implementation := Implementation{
			Sharing:  "shared",
			Validate: func(BackendConfig) error { return nil },
			Create: func(entry BackendConfig) (Instance, error) {
				return newManager(entry, databaseStore{db: db, report: entry.Report, adapter: adapter, skipSchemaInstall: options.SkipSchemaInstall}), nil
			},
		}
		implementations[adapter] = implementation
		if adapter == "mysql" {
			implementations["mariadb"] = implementation
		}
	}
	return implementations
}

func (s *Service) RegisterImplementation(adapter string, impl Implementation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, duplicate := s.implementations[adapter]
	if s.phase != registering || adapter == "" || duplicate || impl.Validate == nil || impl.Create == nil {
		return fmt.Errorf("%w: invalid, duplicate or late concurrency implementation registration", ErrConfiguration)
	}
	if impl.Sharing != "" && impl.Sharing != "local" && impl.Sharing != "shared" {
		return fmt.Errorf("%w: unknown concurrency sharing %q", ErrConfiguration, impl.Sharing)
	}
	s.implementations[adapter] = impl
	return nil
}

func (s *Service) Boot(value any) error {
	s.mu.Lock()
	if s.phase != registering {
		s.mu.Unlock()
		return fmt.Errorf("%w: concurrency service has already booted", ErrConfiguration)
	}
	s.phase = booted
	s.mu.Unlock()

	resolved, err := resolveConfig(value, s.appName)
	if err != nil {
		return err
	}
	for _, key := range resolved.keys {
		entry := resolved.entries[key]
		if impl, ok := s.implementations[entry.Adapter]; ok {
			if err := impl.Validate(entry.clone()); err != nil {
				return fmt.Errorf("%w: backend %q validation: %w", ErrConfiguration, entry.Key, err)
			}
		}
	}
	if _, ok := s.implementations[resolved.entries[resolved.selected].Adapter]; !ok {
		return fmt.Errorf("%w: selected concurrency adapter is not registered", ErrConfiguration)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.phase != booted {
		return ErrAbort
	}
	s.config = &resolved
	return nil
}

func (s *Service) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.phase != booted || s.config == nil {
		s.mu.Unlock()
		return fmt.Errorf("%w: concurrency service is not booted", ErrAcquire)
	}
	s.phase = starting
	state, err := s.initialize(s.config.selected)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if _, err := s.await(ctx, state); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.phase >= stopping {
		return ErrAbort
	}
	s.phase = started
	return nil
}

func (s *Service) GetManager(ctx context.Context, names ...string) (Manager, error) {
	s.mu.Lock()
	if s.phase >= stopping || ctx.Err() != nil {
		s.mu.Unlock()
		return nil, abortError(ctx)
	}
	if s.phase != started {
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: concurrency service is not started", ErrAcquire)
	}
	key := s.config.selected
	if len(names) > 0 {
		key = names[0]
		if len(names) > 1 || key == "" || key == "default" {
			s.mu.Unlock()
			return nil, fmt.Errorf("%w: unknown concurrency configuration name", ErrConfiguration)
		}
	}
	state, err := s.initialize(key)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.await(ctx, state)
}

func (s *Service) await(ctx context.Context, state *instanceState) (Manager, error) {
	select {
	case <-state.done:
	case <-ctx.Done():
	case <-s.ctx.Done():
	}
	if ctx.Err() != nil || s.ctx.Err() != nil {
		return nil, abortError(ctx)
	}
	return state.manager, state.err
}

// initialize reserves a manager under s.mu before running adapter code.
func (s *Service) initialize(key string) (*instanceState, error) {
	if previous := s.states[key]; previous != nil {
		return previous, nil
	}
	entry, ok := s.config.entries[key]
	if !ok {
		return nil, fmt.Errorf("%w: unknown concurrency configuration name", ErrConfiguration)
	}
	impl, ok := s.implementations[entry.Adapter]
	if !ok {
		return nil, fmt.Errorf("%w: selected concurrency adapter is not registered", ErrConfiguration)
	}
	if entry.Adapter == "mutex" {
		if _, exists := s.mutexNamespaces[entry.Namespace]; exists {
			return nil, fmt.Errorf("%w: another mutex configuration owns this namespace", ErrConfiguration)
		}
		s.mutexNamespaces[entry.Namespace] = struct{}{}
	}
	entry.Report = func(event Event) { s.report(entry, event) }
	state := &instanceState{created: make(chan struct{}), done: make(chan struct{})}
	s.states[key] = state
	s.order = append(s.order, key)
	go s.startInstance(state, entry, impl)
	return state, nil
}

func (s *Service) startInstance(state *instanceState, entry BackendConfig, impl Implementation) {
	err := s.createInstance(state, entry, impl)
	close(state.created)
	if err == nil {
		if s.ctx.Err() != nil {
			err = ErrAbort
		} else {
			err = state.instance.Start(s.ctx)
		}
	}
	local := false
	if s.ctx.Err() != nil {
		state.err = ErrAbort
	} else if err != nil {
		state.err = fmt.Errorf("%w: concurrency initialization failed: %w", ErrConfiguration, err)
	} else if entry.Adapter == "mutex" && s.options.NodeEnv != "develop" && s.options.NodeEnv != "development" {
		s.mu.Lock()
		local = !s.localReported
		s.localReported = true
		s.mu.Unlock()
	}
	close(state.done)
	if state.err != nil && !errors.Is(state.err, ErrAbort) {
		s.report(entry, Event{Phase: "initialize", Cause: err})
	}
	if local {
		s.report(entry, Event{Phase: "local"})
	}
}

func (s *Service) createInstance(state *instanceState, entry BackendConfig, impl Implementation) error {
	if s.ctx.Err() != nil {
		return ErrAbort
	}
	instance, err := impl.Create(entry.clone())
	if err != nil {
		return err
	}
	value := reflect.ValueOf(instance)
	if value.Kind() != reflect.Pointer || value.IsNil() {
		return errors.New("concurrency implementation must create a fresh instance pointer")
	}
	s.mu.Lock()
	_, duplicate := s.instances[instance]
	if !duplicate {
		s.instances[instance] = struct{}{}
		state.instance = instance
	}
	s.mu.Unlock()
	if duplicate {
		return errors.New("concurrency implementation reused an instance")
	}
	state.manager = instance.Manager()
	if state.manager == nil {
		return errors.New("concurrency instance has no manager")
	}
	return nil
}

func (s *Service) Describe() (Description, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.config == nil {
		return Description{}, fmt.Errorf("%w: concurrency service is not booted", ErrConfiguration)
	}
	selected := s.describe(s.config.entries[s.config.selected])
	description := Description{
		Default: selected.Name, Adapter: selected.Adapter, Sharing: selected.Sharing, Registered: selected.Registered,
		Backends: make([]BackendDescription, 0, len(s.config.keys)), Selections: make([]Selection, 0, len(s.order)),
	}
	for _, key := range s.config.keys {
		description.Backends = append(description.Backends, s.describe(s.config.entries[key]))
	}
	for _, key := range s.order {
		if key != s.config.selected {
			description.Selections = append(description.Selections, Selection{Backend: key})
		}
	}
	return description, nil
}

func (s *Service) describe(entry BackendConfig) BackendDescription {
	impl, registered := s.implementations[entry.Adapter]
	sharing := impl.Sharing
	if sharing == "" {
		sharing = "unknown"
	}
	return BackendDescription{Name: entry.Key, Adapter: entry.Adapter, Sharing: sharing, Registered: registered}
}

// SelectDefault applies only the default key. Existing and lazy backends
// continue to use the startup snapshot.
func (s *Service) SelectDefault(value any) error {
	resolved, err := resolveConfig(value, s.appName)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.config == nil {
		return fmt.Errorf("%w: concurrency service is not booted", ErrConfiguration)
	}
	entry, ok := s.config.entries[resolved.selected]
	if !ok {
		return fmt.Errorf("%w: selected concurrency backend requires a restart", ErrConfiguration)
	}
	if _, registered := s.implementations[entry.Adapter]; !registered {
		return fmt.Errorf("%w: selected concurrency adapter is not registered", ErrConfiguration)
	}
	s.config.selected = resolved.selected
	return nil
}

func (s *Service) ConfigurationChanged() {
	s.mu.Lock()
	report := s.config != nil && !s.reloadReported
	s.reloadReported = s.reloadReported || report
	s.mu.Unlock()
	if report {
		reportSafely(s.options.Report, Event{Phase: "reload"})
	}
}

func (s *Service) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	if s.phase == closed {
		s.mu.Unlock()
		return nil
	}
	attempt := s.shutdown
	if attempt == nil {
		s.phase = stopping
		s.cancel()
		attempt = &shutdownAttempt{done: make(chan struct{})}
		s.shutdown = attempt
		go s.stopInstances(attempt)
	}
	s.mu.Unlock()
	select {
	case <-attempt.done:
		return attempt.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Service) stopInstances(attempt *shutdownAttempt) {
	failures := make([]error, len(s.order))
	var cleanup sync.WaitGroup
	for i, key := range s.order {
		state := s.states[key]
		cleanup.Go(func() {
			<-state.created
			if state.instance != nil && !state.closed {
				failures[i] = state.instance.Shutdown(context.Background())
				state.closed = failures[i] == nil
			}
			<-state.done
		})
	}
	cleanup.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := errors.Join(failures...); err != nil {
		attempt.err = fmt.Errorf("%w: %w", ErrClose, err)
	} else {
		s.phase = closed
	}
	s.shutdown = nil
	close(attempt.done)
}

func (s *Service) report(entry BackendConfig, event Event) {
	event.ConfigKey = entry.Key
	event.Adapter = entry.Adapter
	event.Namespace = entry.Namespace
	reportSafely(s.options.Report, event)
}
