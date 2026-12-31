// Package caching provides app-scoped caches, counters, and Bloom filters.
package caching

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	Local   = "local"
	Shared  = "shared"
	Unknown = "unknown"
)

// Cache stores byte values. A nil result denotes a miss. Zero TTL uses the cache default.
type Cache interface {
	Get(context.Context, string) ([]byte, error)
	GetMany(context.Context, []string) ([][]byte, error)
	Has(context.Context, string) (bool, error)
	Set(context.Context, string, []byte, time.Duration) error
	SetMany(context.Context, []Entry) error
	Delete(context.Context, string) (bool, error)
	DeleteMany(context.Context, []string) (int, error)
	Take(context.Context, string) ([]byte, error)
	Wrap(context.Context, string, func(context.Context) ([]byte, error), time.Duration) ([]byte, error)
}

type Entry struct {
	Key   string
	Value []byte
	TTL   time.Duration
}

type Counter interface {
	Get(context.Context, string) (int64, error)
	// Increment preserves the expiration set by the first increment in the window.
	Increment(context.Context, string, int64, time.Duration) (CounterValue, error)
	Reset(context.Context, string) error
}

type CounterValue struct {
	Count int64
	TTL   time.Duration
}

type BloomFilter interface {
	Reserve(context.Context, string, int, float64) error
	Add(context.Context, string, string) error
	AddMany(context.Context, string, []string) error
	Has(context.Context, string, string) (bool, error)
	Delete(context.Context, string) error
}

type Provider interface {
	Cache(namespace string, defaultTTL time.Duration) (Cache, error)
	Counter(namespace string) (Counter, error)
	BloomFilter(namespace string) (BloomFilter, error)
	Close() error
}

type Driver struct {
	Name, Sharing string
	Open          func(name string, options map[string]any) (Provider, error)
}

type Backend struct {
	Name       string `json:"name"`
	Adapter    string `json:"adapter"`
	Sharing    string `json:"sharing"`
	Registered bool   `json:"registered"`
}

type Selection struct {
	Consumer string `json:"consumer"`
	Backend  string `json:"backend"`
}

type Description struct {
	Default    string      `json:"default"`
	Adapter    string      `json:"adapter"`
	Sharing    string      `json:"sharing"`
	Registered bool        `json:"registered"`
	Backends   []Backend   `json:"backends"`
	Selections []Selection `json:"selections"`
}

type Service struct {
	mu          sync.Mutex
	defaultName string
	definitions map[string]map[string]any
	drivers     map[string]Driver
	providers   map[string]Provider
	selections  []Selection
	closed      bool
}

// New configures a lazy caching service from the application's caching section.
// The optional app scope isolates the built-in Redis keys across applications.
func New(section map[string]any, scope ...string) (*Service, error) {
	if section == nil {
		section = map[string]any{"default": "memory", "providers": map[string]any{"memory": map[string]any{"driver": "memory"}}}
	}
	name, _ := section["default"].(string)
	definitions, ok := section["providers"].(map[string]any)
	if name == "" || !ok {
		return nil, errors.New("caching requires a default name and provider definitions")
	}
	prefix := "nocobase-cache:"
	if len(scope) > 0 {
		prefix += keyPart(scope[0])
	}
	s := &Service{
		defaultName: name, definitions: make(map[string]map[string]any, len(definitions)), providers: make(map[string]Provider),
		drivers: map[string]Driver{
			"memory": {Name: "memory", Sharing: Local, Open: openMemory},
			"redis": {Name: "redis", Sharing: Shared, Open: func(name string, opts map[string]any) (Provider, error) {
				return openRedis(prefix+keyPart(name), opts)
			}},
		},
	}
	for provider, raw := range definitions {
		opts, _ := raw.(map[string]any)
		driver, _ := opts["driver"].(string)
		if strings.TrimSpace(driver) == "" {
			return nil, fmt.Errorf("cache provider %q requires a nonempty driver name", provider)
		}
		s.definitions[provider] = maps.Clone(opts)
		if connection, ok := opts["connection"].(map[string]any); ok {
			cloned := maps.Clone(connection)
			if tlsOptions, ok := connection["tls"].(map[string]any); ok {
				cloned["tls"] = maps.Clone(tlsOptions)
			}
			s.definitions[provider]["connection"] = cloned
		}
	}
	if s.definitions[name] == nil {
		return nil, fmt.Errorf("default cache provider %q is not configured", name)
	}
	return s, nil
}

func (s *Service) RegisterDriver(driver Driver) error {
	if strings.TrimSpace(driver.Name) == "" || driver.Open == nil || (driver.Sharing != "" && driver.Sharing != Local && driver.Sharing != Shared) {
		return errors.New("invalid cache provider driver")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("caching is closed")
	}
	if _, exists := s.drivers[driver.Name]; exists {
		return fmt.Errorf("cache provider driver %q is already registered", driver.Name)
	}
	s.drivers[driver.Name] = driver
	return nil
}

func (s *Service) Describe() Description {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := Description{Default: s.defaultName, Backends: make([]Backend, 0, len(s.definitions)), Selections: append([]Selection{}, s.selections...)}
	for name, opts := range s.definitions {
		adapter := opts["driver"].(string)
		driver, registered := s.drivers[adapter]
		sharing := driver.Sharing
		if sharing == "" {
			sharing = Unknown
		}
		result.Backends = append(result.Backends, Backend{name, adapter, sharing, registered})
		if name == s.defaultName {
			result.Adapter, result.Sharing, result.Registered = adapter, sharing, registered
		}
	}
	sort.Slice(result.Backends, func(i, j int) bool { return result.Backends[i].Name < result.Backends[j].Name })
	return result
}

func (s *Service) GetCache(namespace, provider string, defaultTTL time.Duration) (Cache, error) {
	return useProvider(s, namespace, provider, func(p Provider) (Cache, error) { return p.Cache(namespace, defaultTTL) })
}

func (s *Service) GetCounter(namespace, provider string) (Counter, error) {
	return useProvider(s, namespace, provider, func(p Provider) (Counter, error) { return p.Counter(namespace) })
}

func (s *Service) GetBloomFilter(namespace, provider string) (BloomFilter, error) {
	return useProvider(s, namespace, provider, func(p Provider) (BloomFilter, error) { return p.BloomFilter(namespace) })
}

func useProvider[T any](s *Service, namespace, name string, use func(Provider) (T, error)) (T, error) {
	var zero T
	if strings.TrimSpace(namespace) == "" {
		return zero, errors.New("cache namespace must not be empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return zero, errors.New("caching is closed")
	}
	if name == "" {
		name = s.defaultName
	}
	p := s.providers[name]
	if p == nil {
		opts := s.definitions[name]
		if opts == nil {
			return zero, fmt.Errorf("cache provider %q is not configured", name)
		}
		adapter := opts["driver"].(string)
		driver, ok := s.drivers[adapter]
		if !ok {
			return zero, fmt.Errorf("cache provider driver %q is not registered", adapter)
		}
		var err error
		p, err = driver.Open(name, maps.Clone(opts))
		if err != nil {
			return zero, fmt.Errorf("initialize cache provider %q: %w", name, err)
		}
		s.providers[name] = p
	}
	if name != s.defaultName {
		s.recordSelection(namespace, name)
	}
	return use(p)
}

func (s *Service) recordSelection(namespace, name string) {
	count := 0
	for _, selected := range s.selections {
		if selected.Backend == name {
			if selected.Consumer == namespace {
				return
			}
			count++
		}
	}
	if count < 20 {
		s.selections = append(s.selections, Selection{namespace, name})
	}
}

func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	var err error
	for _, p := range s.providers {
		err = errors.Join(err, p.Close())
	}
	clear(s.providers)
	return err
}
