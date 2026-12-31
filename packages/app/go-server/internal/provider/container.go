package provider

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
)

type tokenKey struct{ name string }

// Token identifies a service by identity. Its name is only used in diagnostics.
// Copying a token preserves its identity.
type Token[T any] struct {
	key *tokenKey
	_   [0]*T
}

// NewToken creates a token. An empty or whitespace-only name is a programming error.
func NewToken[T any](name string) Token[T] {
	if strings.TrimSpace(name) == "" {
		panic(errEmptyToken)
	}
	return Token[T]{key: &tokenKey{name: name}}
}

var errEmptyToken = errors.New("Service token name must not be empty.")

type Resolver interface {
	lookup(*tokenKey) (bindingState, any)
	resolve(*tokenKey) (any, error)
}

// Registrar adds bindings to a container, optionally on behalf of a provider.
type Registrar interface {
	bind(*tokenKey, *binding) error
}

// Factory constructs a singleton. Resolve dependencies synchronously through
// the supplied Resolver during this call.
type Factory[T any] func(Resolver) (T, error)

func Instance[T any](registrar Registrar, token Token[T], value T) error {
	return registrar.bind(token.key, &binding{state: created, value: value})
}

func Singleton[T any](registrar Registrar, token Token[T], factory Factory[T]) error {
	if factory == nil {
		return errors.New("service factory must not be nil")
	}
	return registrar.bind(token.key, &binding{
		factory: func(resolver Resolver) (any, error) { return factory(resolver) },
	})
}

func Has[T any](resolver Resolver, token Token[T]) bool {
	state, _ := resolver.lookup(token.key)
	return state != missing
}

func Resolve[T any](resolver Resolver, token Token[T]) (T, error) {
	value, err := resolver.resolve(token.key)
	if err != nil || value == nil {
		var zero T
		return zero, err
	}
	return value.(T), nil
}

// ResolveIfCreated returns a value without invoking its factory.
func ResolveIfCreated[T any](resolver Resolver, token Token[T]) (T, bool) {
	state, value := resolver.lookup(token.key)
	if state != created || value == nil {
		var zero T
		return zero, state == created
	}
	return value.(T), true
}

// Owner reports the provider that registered the binding. Container-level
// bindings have an empty owner and still return true.
func Owner[T any](container *Container, token Token[T]) (string, bool) {
	container.mu.RLock()
	defer container.mu.RUnlock()
	entry, ok := container.bindings[token.key]
	if !ok || entry.owner == nil {
		return "", ok
	}
	return entry.owner.name, true
}

type bindingState int

const (
	missing bindingState = iota - 1
	pending
	creating
	created
	failed
)

type binding struct {
	state   bindingState
	owner   *Scope
	factory Factory[any]
	value   any
	err     error
}

// Container stores application-wide service bindings. Its zero value is ready
// for use. A factory must use its supplied Resolver for nested resolutions.
type Container struct {
	mu        sync.RWMutex
	factories sync.Mutex
	bindings  map[*tokenKey]*binding
}

func (c *Container) bind(key *tokenKey, entry *binding) error {
	return c.addBinding(key, entry, nil)
}

func (c *Container) addBinding(key *tokenKey, entry *binding, owner *Scope) error {
	if key == nil {
		return errEmptyToken
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if owner != nil && owner.closed {
		return fmt.Errorf("service provider %q has shut down", owner.name)
	}
	if _, ok := c.bindings[key]; ok {
		return fmt.Errorf("Service %q is already registered.", key.name)
	}
	if c.bindings == nil {
		c.bindings = make(map[*tokenKey]*binding)
	}
	entry.owner = owner
	c.bindings[key] = entry
	if owner != nil {
		owner.owned = append(owner.owned, key)
	}
	return nil
}

func (c *Container) lookup(key *tokenKey) (bindingState, any) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if entry := c.bindings[key]; entry != nil {
		return entry.state, entry.value
	}
	return missing, nil
}

// Only one resolution chain creates factories at a time. Cached services
// bypass this lock, while the factory resolver carries the dependency chain.
func (c *Container) resolve(key *tokenKey) (any, error) {
	if key == nil {
		return nil, errEmptyToken
	}
	if value, err, done := c.resolved(key); done {
		return value, err
	}
	c.factories.Lock()
	defer c.factories.Unlock()
	return (resolution{container: c}).resolve(key)
}

func (c *Container) resolved(key *tokenKey) (any, error, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	entry := c.bindings[key]
	if entry == nil {
		return nil, fmt.Errorf("Service %q is not registered.", key.name), true
	}
	return entry.value, entry.err, entry.state == created || entry.state == failed
}

type resolution struct {
	container *Container
	key       *tokenKey
	parent    *resolution
}

func (r resolution) lookup(key *tokenKey) (bindingState, any) {
	return r.container.lookup(key)
}

func (r resolution) resolve(key *tokenKey) (any, error) {
	if key == nil {
		return nil, errEmptyToken
	}
	c := r.container
	c.mu.Lock()
	entry := c.bindings[key]
	if entry == nil {
		c.mu.Unlock()
		return nil, fmt.Errorf("Service %q is not registered.", key.name)
	}
	switch entry.state {
	case created, failed:
		value, err := entry.value, entry.err
		c.mu.Unlock()
		return value, err
	case creating:
		c.mu.Unlock()
		var path []string
		for current := &r; current.key != nil; current = current.parent {
			path = append(path, current.key.name)
		}
		slices.Reverse(path)
		return nil, fmt.Errorf("Circular service dependency detected: %s.", strings.Join(append(path, key.name), " -> "))
	}
	entry.state = creating
	c.mu.Unlock()

	value, err := invokeFactory(entry.factory, resolution{container: c, key: key, parent: &r})
	c.mu.Lock()
	defer c.mu.Unlock()
	entry.factory = nil
	if err != nil {
		entry.err, entry.state = err, failed
		return nil, err
	}
	entry.value, entry.state = value, created
	return value, nil
}

func invokeFactory(factory Factory[any], resolver Resolver) (value any, err error) {
	defer catchPanic(&err)
	return factory(resolver)
}

func catchPanic(err *error) {
	if recovered := recover(); recovered != nil {
		if cause, ok := recovered.(error); ok {
			*err = cause
		} else {
			*err = fmt.Errorf("panic: %v", recovered)
		}
	}
}

// Scope gives lifecycle hooks access to the shared container and records which
// bindings a provider owns. The registry releases those bindings after that
// provider's shutdown hook has finished.
type Scope struct {
	container *Container
	name      string
	owned     []*tokenKey
	closed    bool
}

func (s *Scope) bind(key *tokenKey, entry *binding) error {
	return s.container.addBinding(key, entry, s)
}

func (s *Scope) lookup(key *tokenKey) (bindingState, any) {
	return s.container.lookup(key)
}

func (s *Scope) resolve(key *tokenKey) (any, error) {
	return s.container.resolve(key)
}

func (s *Scope) close() {
	c := s.container
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, key := range s.owned {
		delete(c.bindings, key)
	}
	s.owned = nil
	s.closed = true
}
