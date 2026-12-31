package provider

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
)

func TestContainerResolvesInstancesAndSingletons(t *testing.T) {
	var container Container
	instance := NewToken[*int]("instance")
	singleton := NewToken[*int]("singleton")
	// Two tokens with the same name identify independent services.
	sameName := NewToken[any]("instance")
	value := 42
	must(t, Instance(&container, instance, &value))
	must(t, Instance(&container, sameName, nil))
	var calls atomic.Int32
	must(t, Singleton(&container, singleton, func(resolver Resolver) (*int, error) {
		calls.Add(1)
		return Resolve(resolver, instance)
	}))
	if !Has(&container, singleton) {
		t.Fatal("pending singleton is missing")
	}
	if _, ok := ResolveIfCreated(&container, singleton); ok {
		t.Fatal("pending singleton reported as created")
	}
	if got, ok := ResolveIfCreated(&container, sameName); !ok || got != nil {
		t.Fatalf("created nil = %v, %t", got, ok)
	}
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() {
			if got, err := Resolve(&container, singleton); got != &value || err != nil {
				t.Errorf("resolved singleton = %v, %v", got, err)
			}
		})
	}
	group.Wait()
	if got := calls.Load(); got != 1 {
		t.Fatalf("singleton factory called %d times", got)
	}
	if got, ok := ResolveIfCreated(&container, singleton); !ok || got != &value {
		t.Fatalf("created singleton = %v, %t", got, ok)
	}
}

func TestContainerReportsMissingDuplicateAndCircularServices(t *testing.T) {
	var container Container
	first := NewToken[int]("first")
	left := NewToken[int]("circular-first")
	right := NewToken[int]("circular-second")
	_, err := Resolve(&container, first)
	wantError(t, err, `Service "first" is not registered.`)
	must(t, Instance(&container, first, 1))
	wantError(t, Instance(&container, first, 2), `Service "first" is already registered.`)
	must(t, Singleton(&container, left, func(resolver Resolver) (int, error) {
		return Resolve(resolver, right)
	}))
	must(t, Singleton(&container, right, func(resolver Resolver) (int, error) {
		return Resolve(resolver, left)
	}))
	_, err = Resolve(&container, left)
	wantError(t, err, "Circular service dependency detected: circular-first -> circular-second -> circular-first.")
	if _, rightErr := Resolve(&container, right); rightErr != err {
		t.Fatalf("cycle failure was not shared: %v", rightErr)
	}
}

func TestContainerCachesFailedSingleton(t *testing.T) {
	var container Container
	token := NewToken[string]("failed-singleton")
	failure := errors.New("factory failed")
	calls := 0
	must(t, Singleton(&container, token, func(Resolver) (string, error) {
		calls++
		return "partial result", failure
	}))
	for range 2 {
		if value, err := Resolve(&container, token); value != "" || err != failure {
			t.Fatalf("failed singleton returned %q, %v", value, err)
		}
	}
	if calls != 1 {
		t.Fatalf("factory called %d times", calls)
	}
	if _, ok := ResolveIfCreated(&container, token); ok {
		t.Fatal("failed singleton reported as created")
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantError(t *testing.T, err error, message string) {
	t.Helper()
	if err == nil || err.Error() != message {
		t.Fatalf("error = %v, want %q", err, message)
	}
}
