package provider

import (
	"context"
	"fmt"
	"slices"
	"sync"
)

type Hook func(context.Context, *Scope) error

// Provider declares lifecycle hooks. Nil hooks have no work to do. Requires
// names providers that must precede this provider in the lifecycle order.
type Provider struct {
	Name     string
	Requires []string
	Register Hook
	Boot     Hook
	Start    Hook
	Ready    Hook
	Shutdown Hook
}

// BootOptions lets an application boot one provider before the others, for
// example to load settings from the database. AfterFirst also runs when no
// provider matches First.
type BootOptions struct {
	First      string
	AfterFirst func(context.Context) error
}

type phase string

const (
	newPhase         phase = "new"
	registeringPhase phase = "registering"
	registeredPhase  phase = "registered"
	bootingPhase     phase = "booting"
	bootedPhase      phase = "booted"
	startingPhase    phase = "starting"
	startedPhase     phase = "started"
	readyingPhase    phase = "readying"
	readyPhase       phase = "ready"
	failedPhase      phase = "failed"
	shuttingPhase    phase = "shutting-down"
	shutdownPhase    phase = "shutdown"
)

type registration struct {
	provider  Provider
	scope     Scope
	order     int
	attempted bool
}

// Registry runs lifecycle hooks in registration order and shuts down in
// reverse registration order. Its zero value is ready to use. Lifecycle
// calls are serialized. Hooks must return before another phase can run.
type Registry struct {
	container Container
	lifecycle sync.Mutex
	mu        sync.Mutex
	state     phase
	providers []*registration
	byName    map[string]*registration
	stopErr   error
}

func (r *Registry) Container() *Container { return &r.container }

func (r *Registry) Add(provider Provider) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state != "" && r.state != newPhase {
		return fmt.Errorf("Providers can only be added before registration.")
	}
	if _, exists := r.byName[provider.Name]; exists {
		return fmt.Errorf("Service provider %q is already registered.", provider.Name)
	}
	provider.Requires = slices.Clone(provider.Requires)
	entry := &registration{
		provider: provider,
		scope:    Scope{container: &r.container, name: provider.Name},
		order:    len(r.providers),
	}
	if r.byName == nil {
		r.byName = make(map[string]*registration)
	}
	r.byName[provider.Name] = entry
	r.providers = append(r.providers, entry)
	return nil
}

// RegisterAll registers providers in order. A register failure leaves attempted
// providers eligible for a later explicit Shutdown, as in the TS registry.
func (r *Registry) RegisterAll(ctx context.Context) error {
	r.lifecycle.Lock()
	defer r.lifecycle.Unlock()
	if err := r.begin(newPhase, registeringPhase, r.checkOrder); err != nil {
		return err
	}
	for _, entry := range r.providers {
		entry.attempted = true
		if err := invokeHook(ctx, &entry.scope, entry.provider.Register); err != nil {
			r.setPhase(failedPhase)
			return err
		}
	}
	r.setPhase(registeredPhase)
	return nil
}

func (r *Registry) BootAll(ctx context.Context, options *BootOptions) error {
	r.lifecycle.Lock()
	defer r.lifecycle.Unlock()
	var first *registration
	if err := r.begin(registeredPhase, bootingPhase, func() error {
		if options != nil {
			first = r.byName[options.First]
			if first != nil && len(first.provider.Requires) > 0 {
				return fmt.Errorf("Service provider %q cannot boot first because it requires %q.", first.provider.Name, first.provider.Requires[0])
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if first != nil {
		if err := invokeHook(ctx, &first.scope, first.provider.Boot); err != nil {
			return r.startupFailure(ctx, err)
		}
	}
	if options != nil && options.AfterFirst != nil {
		if err := invokeAfterFirst(ctx, options.AfterFirst); err != nil {
			return r.startupFailure(ctx, err)
		}
	}
	for _, entry := range r.providers {
		if entry == first {
			continue
		}
		if err := invokeHook(ctx, &entry.scope, entry.provider.Boot); err != nil {
			return r.startupFailure(ctx, err)
		}
	}
	r.setPhase(bootedPhase)
	return nil
}

func (r *Registry) StartAll(ctx context.Context) error {
	return r.advance(ctx, bootedPhase, startingPhase, startedPhase, func(p *Provider) Hook { return p.Start })
}

func (r *Registry) ReadyAll(ctx context.Context) error {
	return r.advance(ctx, startedPhase, readyingPhase, readyPhase, func(p *Provider) Hook { return p.Ready })
}

func (r *Registry) advance(ctx context.Context, expected, running, completed phase, hook func(*Provider) Hook) error {
	r.lifecycle.Lock()
	defer r.lifecycle.Unlock()
	if err := r.begin(expected, running, nil); err != nil {
		return err
	}
	for _, entry := range r.providers {
		if err := invokeHook(ctx, &entry.scope, hook(&entry.provider)); err != nil {
			return r.startupFailure(ctx, err)
		}
	}
	r.setPhase(completed)
	return nil
}

// Shutdown runs each attempted provider's cleanup once and returns the cached
// result to subsequent callers, including callers that overlap shutdown.
func (r *Registry) Shutdown(ctx context.Context) error {
	r.lifecycle.Lock()
	defer r.lifecycle.Unlock()
	return r.shutdown(ctx)
}

func (r *Registry) startupFailure(ctx context.Context, startupErr error) error {
	if stopErr := r.shutdown(context.WithoutCancel(ctx)); stopErr != nil {
		return &lifecycleError{
			message: "Provider startup and shutdown both failed.",
			causes:  []error{startupErr, stopErr},
		}
	}
	return startupErr
}

func (r *Registry) shutdown(ctx context.Context) error {
	r.mu.Lock()
	if r.state == shutdownPhase {
		r.mu.Unlock()
		return r.stopErr
	}
	r.state = shuttingPhase
	r.mu.Unlock()

	var errs []error
	for i := len(r.providers) - 1; i >= 0; i-- {
		entry := r.providers[i]
		if !entry.attempted {
			continue
		}
		if err := invokeHook(ctx, &entry.scope, entry.provider.Shutdown); err != nil {
			errs = append(errs, err)
		}
		entry.scope.close()
	}
	if len(errs) == 1 {
		r.stopErr = errs[0]
	} else if len(errs) > 1 {
		r.stopErr = &lifecycleError{message: "Failed to shut down service providers.", causes: errs}
	}
	r.setPhase(shutdownPhase)
	return r.stopErr
}

func (r *Registry) checkOrder() error {
	for _, entry := range r.providers {
		for _, name := range entry.provider.Requires {
			dependency := r.byName[name]
			if dependency == nil {
				return fmt.Errorf("Service provider %q requires unregistered provider %q.", entry.provider.Name, name)
			}
			if dependency.order >= entry.order {
				return fmt.Errorf("Service provider %q must be registered after its dependency %q.", entry.provider.Name, name)
			}
		}
	}
	return nil
}

func (r *Registry) begin(expected, next phase, check func() error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	current := r.state
	if current == "" {
		current = newPhase
	}
	if current != expected {
		return fmt.Errorf("Cannot run provider phase from state %q; expected %q.", current, expected)
	}
	if check != nil {
		if err := check(); err != nil {
			return err
		}
	}
	r.state = next
	return nil
}

func (r *Registry) setPhase(next phase) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.state = next
}

func invokeHook(ctx context.Context, scope *Scope, hook Hook) (err error) {
	if hook == nil {
		return nil
	}
	defer catchPanic(&err)
	return hook(ctx, scope)
}

func invokeAfterFirst(ctx context.Context, hook func(context.Context) error) (err error) {
	defer catchPanic(&err)
	return hook(ctx)
}

type lifecycleError struct {
	message string
	causes  []error
}

func (e *lifecycleError) Error() string   { return e.message }
func (e *lifecycleError) Unwrap() []error { return e.causes }
