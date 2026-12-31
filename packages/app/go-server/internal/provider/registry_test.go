package provider

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
)

func recordedProvider(name string, calls *[]string, failures map[string]error) Provider {
	hook := func(phase string) Hook {
		return func(context.Context, *Scope) error {
			*calls = append(*calls, name+":"+phase)
			return failures[phase]
		}
	}
	return Provider{Name: name, Register: hook("register"), Boot: hook("boot"), Start: hook("start"), Ready: hook("ready"), Shutdown: hook("shutdown")}
}

func TestRegistryRunsLifecycleInOrder(t *testing.T) {
	ctx := t.Context()
	var registry Registry
	var calls []string
	must(t, registry.Add(recordedProvider("first", &calls, nil)))
	must(t, registry.Add(recordedProvider("second", &calls, nil)))
	wantError(t, registry.Add(Provider{Name: "first"}), `Service provider "first" is already registered.`)
	wantError(t, registry.StartAll(ctx), `Cannot run provider phase from state "new"; expected "booted".`)
	must(t, registry.RegisterAll(ctx))
	wantError(t, registry.Add(Provider{Name: "late"}), "Providers can only be added before registration.")
	must(t, registry.BootAll(ctx, nil))
	must(t, registry.StartAll(ctx))
	must(t, registry.ReadyAll(ctx))
	must(t, registry.Shutdown(ctx))
	wantCalls(t, calls, "first:register", "second:register", "first:boot", "second:boot", "first:start", "second:start", "first:ready", "second:ready", "second:shutdown", "first:shutdown")
}

func TestRegistryBootFirst(t *testing.T) {
	for _, test := range []struct {
		name  string
		first string
		boot  []string
	}{
		{"existing provider", "second", []string{"second:boot", "after-first", "first:boot"}},
		{"absent provider", "absent", []string{"after-first", "first:boot", "second:boot"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			var registry Registry
			var calls []string
			must(t, registry.Add(recordedProvider("first", &calls, nil)))
			must(t, registry.Add(recordedProvider("second", &calls, nil)))
			must(t, registry.RegisterAll(ctx))
			must(t, registry.BootAll(ctx, &BootOptions{First: test.first, AfterFirst: func(context.Context) error {
				calls = append(calls, "after-first")
				return nil
			}}))
			must(t, registry.Shutdown(ctx))
			expected := append([]string{"first:register", "second:register"}, test.boot...)
			wantCalls(t, calls, append(expected, "second:shutdown", "first:shutdown")...)
		})
	}
}

func TestRegistryCleansUpStartupFailures(t *testing.T) {
	for _, test := range []struct {
		phase string
		calls []string
	}{
		{"boot", []string{"first:boot", "second:boot"}},
		{"after-first", []string{"second:boot", "after-first"}},
		{"start", []string{"first:boot", "second:boot", "third:boot", "first:start", "second:start"}},
		{"ready", []string{"first:boot", "second:boot", "third:boot", "first:start", "second:start", "third:start", "first:ready", "second:ready"}},
	} {
		t.Run(test.phase, func(t *testing.T) {
			ctx := t.Context()
			var registry Registry
			var calls []string
			failure := errors.New(test.phase + " failed")
			must(t, registry.Add(recordedProvider("first", &calls, nil)))
			must(t, registry.Add(recordedProvider("second", &calls, map[string]error{test.phase: failure})))
			must(t, registry.Add(recordedProvider("third", &calls, nil)))
			must(t, registry.RegisterAll(ctx))
			var options *BootOptions
			if test.phase == "after-first" {
				options = &BootOptions{First: "second", AfterFirst: func(context.Context) error {
					calls = append(calls, "after-first")
					return failure
				}}
			}
			err := registry.BootAll(ctx, options)
			if err == nil {
				err = registry.StartAll(ctx)
			}
			if err == nil {
				err = registry.ReadyAll(ctx)
			}
			if err != failure {
				t.Fatalf("startup error = %v, want %v", err, failure)
			}
			must(t, registry.Shutdown(ctx))
			expected := append([]string{"first:register", "second:register", "third:register"}, test.calls...)
			wantCalls(t, calls, append(expected, "third:shutdown", "second:shutdown", "first:shutdown")...)
		})
	}
}

func TestRegistryRegisterFailureLeavesCleanupToCaller(t *testing.T) {
	ctx := t.Context()
	var registry Registry
	var calls []string
	failure := errors.New("register failed")
	must(t, registry.Add(recordedProvider("first", &calls, nil)))
	must(t, registry.Add(recordedProvider("second", &calls, map[string]error{"register": failure})))
	must(t, registry.Add(recordedProvider("third", &calls, nil)))
	if err := registry.RegisterAll(ctx); err != failure {
		t.Fatalf("register error = %v", err)
	}
	wantCalls(t, calls, "first:register", "second:register")
	must(t, registry.Shutdown(ctx))
	wantCalls(t, calls, "first:register", "second:register", "second:shutdown", "first:shutdown")
}

func TestRegistryShutdownAggregatesErrorsOnce(t *testing.T) {
	ctx := t.Context()
	var registry Registry
	var calls []string
	first := errors.New("first shutdown failed")
	second := errors.New("second shutdown failed")
	must(t, registry.Add(recordedProvider("first", &calls, map[string]error{"shutdown": first})))
	must(t, registry.Add(recordedProvider("second", &calls, map[string]error{"shutdown": second})))
	must(t, registry.RegisterAll(ctx))
	var group sync.WaitGroup
	results := make([]error, 4)
	for i := range results {
		group.Go(func() { results[i] = registry.Shutdown(ctx) })
	}
	group.Wait()
	wantCauses(t, results[0], "Failed to shut down service providers.", second, first)
	for _, result := range results[1:] {
		if result != results[0] {
			t.Fatalf("shutdown result = %v, want cached %v", result, results[0])
		}
	}
	wantCalls(t, calls, "first:register", "second:register", "second:shutdown", "first:shutdown")
}

func TestRegistryPreservesStartupAndCleanupErrors(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var registry Registry
	cleanupError := errors.New("cleanup failed")
	must(t, registry.Add(Provider{
		Name: "failing",
		Start: func(context.Context, *Scope) error {
			cancel()
			return ctx.Err()
		},
		Shutdown: func(ctx context.Context, _ *Scope) error {
			if err := ctx.Err(); err != nil {
				t.Errorf("cleanup inherited cancellation: %v", err)
			}
			return cleanupError
		},
	}))
	must(t, registry.RegisterAll(ctx))
	must(t, registry.BootAll(ctx, nil))
	wantCauses(t, registry.StartAll(ctx), "Provider startup and shutdown both failed.", context.Canceled, cleanupError)
	if err := registry.Shutdown(ctx); err != cleanupError {
		t.Fatalf("cached shutdown error = %v", err)
	}
}

func TestRegistryScopesBindingsToProviderLifetime(t *testing.T) {
	ctx := t.Context()
	var registry Registry
	root := NewToken[bool]("root")
	database := NewToken[string]("database")
	consumer := NewToken[int]("consumer")
	var savedScope *Scope
	must(t, Instance(registry.Container(), root, true))
	must(t, registry.Add(Provider{
		Name: "database",
		Register: func(_ context.Context, scope *Scope) error {
			savedScope = scope
			return Instance(scope, database, "db")
		},
		Shutdown: func(_ context.Context, scope *Scope) error {
			if Has(scope, consumer) || !Has(scope, database) {
				t.Error("database cleanup must see its own binding after consumer releases its binding")
			}
			return nil
		},
	}))
	must(t, registry.Add(Provider{
		Name: "consumer", Requires: []string{"database"},
		Boot: func(_ context.Context, scope *Scope) error {
			return Singleton(scope, consumer, func(resolver Resolver) (int, error) {
				value, err := Resolve(resolver, database)
				return len(value), err
			})
		},
		Shutdown: func(_ context.Context, scope *Scope) error {
			if value, ok := ResolveIfCreated(scope, consumer); !ok || value != 2 || !Has(scope, database) {
				t.Error("consumer cleanup must see its created service and its dependency")
			}
			return nil
		},
	}))
	must(t, registry.RegisterAll(ctx))
	owner, ok := Owner(registry.Container(), database)
	if owner != "database" || !ok {
		t.Fatalf("database owner = %q, %t", owner, ok)
	}
	wantError(t, registry.BootAll(ctx, &BootOptions{First: "consumer"}), `Service provider "consumer" cannot boot first because it requires "database".`)
	must(t, registry.BootAll(ctx, nil))
	value, err := Resolve(registry.Container(), consumer)
	must(t, err)
	if value != 2 {
		t.Fatalf("consumer = %d, want 2", value)
	}
	must(t, registry.Shutdown(ctx))
	if Has(registry.Container(), database) || Has(registry.Container(), consumer) || !Has(registry.Container(), root) {
		t.Fatal("shutdown should release provider bindings and preserve application-level bindings")
	}
	wantError(t, Instance(savedScope, database, "late"), `service provider "database" has shut down`)
}

func TestRegistryRejectsMissingAndOutOfOrderDependencies(t *testing.T) {
	var registry Registry
	var calls []string
	consumer := recordedProvider("consumer", &calls, nil)
	consumer.Requires = []string{"database"}
	must(t, registry.Add(consumer))
	consumer.Requires[0] = "mutated"
	wantError(t, registry.RegisterAll(t.Context()), `Service provider "consumer" requires unregistered provider "database".`)
	must(t, registry.Add(recordedProvider("database", &calls, nil)))
	wantError(t, registry.RegisterAll(t.Context()), `Service provider "consumer" must be registered after its dependency "database".`)
	wantCalls(t, calls)
}

func wantCalls(t *testing.T, calls []string, want ...string) {
	t.Helper()
	if !slices.Equal(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
}

func wantCauses(t *testing.T, err error, message string, causes ...error) {
	t.Helper()
	wantError(t, err, message)
	aggregate, ok := err.(interface{ Unwrap() []error })
	if !ok || !slices.Equal(aggregate.Unwrap(), causes) {
		t.Fatalf("causes = %v, want %v", err, causes)
	}
	for _, cause := range causes {
		if !errors.Is(err, cause) {
			t.Fatalf("aggregate does not wrap %v", cause)
		}
	}
}
