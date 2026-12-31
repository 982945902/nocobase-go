package jobs

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"nocobase.local/server/internal/config"
)

type QueueCounts struct {
	Waiting int `json:"waiting"`
	Active  int `json:"active"`
	Failed  int `json:"failed"`
}

type QueueDescription struct {
	Scope   string      `json:"scope"`
	Backend string      `json:"backend"`
	Counts  QueueCounts `json:"counts"`
}

type selection struct {
	name, scope string
	builtIn     bool
}

type Service struct {
	appName, storagePath string
	defaultBackend       string
	backends             map[string]map[string]any
	logger               *slog.Logger
	reportFallback       bool

	mu         sync.Mutex
	closed     bool
	selected   map[selection]*Executor
	memory     map[string]*Executor
	queueOrder []string
	closeOnce  sync.Once
	closeErr   error
}

func NewService(cfg config.Config) (*Service, error) {
	raw, configured, env := cfg.JobQueueSettings()
	if configured && raw == nil {
		return nil, errors.New("jobs must be an object")
	}
	return newService(cfg.App.Name, filepath.Join(cfg.Paths.Storage, "jobs"), raw, env, slog.Default().With("module", "jobs"))
}

func newService(appName, storagePath string, raw any, env string, logger *slog.Logger) (*Service, error) {
	service := &Service{
		appName: appName, storagePath: storagePath, logger: logger,
		reportFallback: env != "develop" && env != "development",
		selected:       make(map[selection]*Executor), memory: make(map[string]*Executor),
	}
	if raw == nil {
		return service, nil
	}
	section, ok := raw.(map[string]any)
	if !ok {
		return nil, errors.New("jobs must be an object")
	}
	for key := range section {
		if key != "default" && key != "backends" {
			return nil, fmt.Errorf("jobs.%s is an unknown top-level field; configure backends in jobs.backends", key)
		}
	}
	if rawBackends, exists := section["backends"]; exists {
		backends, ok := rawBackends.(map[string]any)
		if !ok {
			return nil, errors.New("jobs.backends must be an object")
		}
		service.backends = make(map[string]map[string]any, len(backends))
		for name, value := range backends {
			entry, ok := value.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("jobs.backends[%q] must be an object", name)
			}
			adapter, ok := entry["adapter"].(string)
			if !ok || strings.TrimSpace(adapter) == "" {
				return nil, fmt.Errorf("jobs.backends[%q].adapter must be a non-empty string", name)
			}
			service.backends[name] = entry
		}
	}
	if rawDefault, exists := section["default"]; exists {
		name, ok := rawDefault.(string)
		if !ok || strings.TrimSpace(name) == "" || name == "default" || service.backends[name] == nil {
			return nil, errors.New("jobs.default must name an existing configuration in jobs.backends")
		}
		service.defaultBackend = name
	}
	return service, nil
}

// GetJobExecutor selects a named backend, falling back to jobs.default or built-in memory.
func (s *Service) GetJobExecutor(scope string, name ...string) (*Executor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errors.New("the jobs service has been shut down")
	}
	if !validScope(scope) {
		return nil, fmt.Errorf("invalid jobs scope %q: use a package name without colons, whitespace or path separators other than the one in @scope/name", scope)
	}
	key := s.defaultBackend
	var raw map[string]any
	if key != "" {
		raw = s.backends[key]
	}
	if len(name) != 0 && name[0] != "default" && s.backends[name[0]] != nil {
		key, raw = name[0], s.backends[name[0]]
	}
	identity := selection{name: key, scope: scope, builtIn: raw == nil}
	if existing := s.selected[identity]; existing != nil {
		return existing, nil
	}
	cfg, err := s.resolveMemory(key, scope, raw)
	if err != nil {
		return nil, err
	}
	file := cfg.filePath()
	if existing := s.memory[file]; existing != nil {
		if existing.config.concurrency != cfg.concurrency || existing.config.attempts != cfg.attempts {
			return nil, fmt.Errorf("jobs configurations %q and %q share the memory task file %s for scope %q but set different concurrency or attempts", existing.config.backend, cfg.backend, file, scope)
		}
		s.selected[identity] = existing
		return existing, nil
	}
	executor := newExecutor(cfg, s.logger)
	s.selected[identity], s.memory[file] = executor, executor
	// A replacement provider reopens the same queue at its original position.
	if !slices.Contains(s.queueOrder, file) {
		s.queueOrder = append(s.queueOrder, file)
	}
	if raw == nil && s.reportFallback && s.logger != nil {
		s.logger.Warn("Scope runs on the built-in memory jobs configuration; jobs are local to this process and reach storage on shutdown", "scope", scope)
	}
	return executor, nil
}

// ReleaseJobExecutor drains an executor before allowing its configuration to reopen.
// Compare by identity so an old bridge cannot release a replacement executor.
func (s *Service) ReleaseJobExecutor(executor *Executor) error {
	if err := executor.Shutdown(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	for selection, selected := range s.selected {
		if selected == executor {
			delete(s.selected, selection)
		}
	}
	file := executor.config.filePath()
	if s.memory[file] == executor {
		delete(s.memory, file)
	}
	return nil
}

func validScope(scope string) bool {
	if !validJobName(scope) || strings.ContainsRune(scope, '\\') {
		return false
	}
	first, second, scoped := strings.Cut(scope, "/")
	if !scoped {
		return scope != "." && scope != ".."
	}
	prefix, hasPrefix := strings.CutPrefix(first, "@")
	return hasPrefix && prefix != "" && prefix != "." && prefix != ".." &&
		second != "" && second != "." && second != ".." && !strings.ContainsRune(second, '/')
}

func (s *Service) resolveMemory(key, scope string, raw map[string]any) (memoryConfig, error) {
	cfg := memoryConfig{
		backend: key, scope: scope, namespace: s.appName, storagePath: s.storagePath, concurrency: 1, attempts: 1,
	}
	if raw == nil {
		cfg.backend = "memory"
	} else if raw["adapter"] != "memory" {
		return memoryConfig{}, fmt.Errorf("jobs backend %q for configuration %q is not registered", raw["adapter"], key)
	}
	if rawNamespace := raw["namespace"]; rawNamespace != nil {
		cfg.namespace, _ = rawNamespace.(string)
	}
	if cfg.namespace == "" {
		return memoryConfig{}, errors.New("a jobs namespace must be a non-empty string")
	}
	var err error
	if cfg.concurrency, err = positiveInteger(raw["concurrency"], "concurrency"); err != nil {
		return memoryConfig{}, err
	}
	if cfg.attempts, err = positiveInteger(raw["attempts"], "attempts"); err != nil {
		return memoryConfig{}, err
	}
	if option, exists := raw["persistence"]; exists {
		persistence, ok := option.(map[string]any)
		if !ok {
			return memoryConfig{}, errors.New("jobs persistence must be an object")
		}
		if path, exists := persistence["path"]; exists {
			name, ok := path.(string)
			if !ok {
				return memoryConfig{}, errors.New("jobs persistence.path must be a string")
			}
			if name != "" {
				cfg.storagePath = name
			}
		}
	}
	cfg.storagePath, err = filepath.Abs(cfg.storagePath)
	return cfg, err
}

func positiveInteger(raw any, field string) (int, error) {
	if raw == nil {
		return 1, nil
	}
	var value float64
	switch number := raw.(type) {
	case int:
		value = float64(number)
	case int64:
		value = float64(number)
	case float64:
		value = number
	}
	if value >= 1 && value <= maxSafeInteger && value == math.Trunc(value) {
		return int(value), nil
	}
	return 0, fmt.Errorf("jobs %s must be a positive integer", field)
}

// DescribeQueues returns the ordinary queues that finished setup on this process.
func (s *Service) DescribeQueues() []QueueDescription {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make([]QueueDescription, 0, len(s.memory))
	if !s.closed {
		for _, file := range s.queueOrder {
			executor := s.memory[file]
			if executor == nil {
				continue
			}
			if counts, ready := executor.describe(); ready {
				result = append(result, QueueDescription{Scope: executor.config.scope, Backend: executor.config.backend, Counts: counts})
			}
		}
	}
	return result
}

func PersistencePaths(cfg config.Config) ([]string, error) {
	s, err := NewService(cfg)
	if err != nil {
		return nil, err
	}
	var paths []string
	for name, backend := range s.backends {
		if backend["adapter"] != "memory" {
			continue
		}
		settings, err := s.resolveMemory(name, name, backend)
		if err != nil {
			return nil, err
		}
		paths = append(paths, settings.storagePath)
	}
	return paths, nil
}

func (s *Service) Shutdown() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		order := s.queueOrder
		s.mu.Unlock()

		// All executors should receive cancellation even when another is still draining.
		var group sync.WaitGroup
		failures := make([]error, len(order))
		for index, file := range order {
			if executor := s.memory[file]; executor != nil {
				group.Go(func() { failures[index] = executor.Shutdown() })
			}
		}
		group.Wait()
		s.closeErr = errors.Join(failures...)
	})
	return s.closeErr
}
