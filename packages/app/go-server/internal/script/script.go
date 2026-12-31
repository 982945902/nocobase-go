package script

import (
	"context"
	"encoding/json"
	"errors"
)

var (
	ErrCompile   = errors.New("cannot compile script or resolve export")
	ErrInput     = errors.New("invalid JSON input")
	ErrExecution = errors.New("script execution failed")
	ErrMemory    = errors.New("script memory limit exceeded")
	ErrClosed    = errors.New("script instance closed")
	// ErrPoisoned accompanies the failure that made an instance unusable.
	ErrPoisoned = errors.New("script instance poisoned")
)

type maintenanceKey struct{}

// Maintenance marks host-initiated provider setup and database tasks, never HTTP requests.
func Maintenance(ctx context.Context) context.Context {
	return context.WithValue(ctx, maintenanceKey{}, true)
}

func IsMaintenance(ctx context.Context) bool {
	return ctx.Value(maintenanceKey{}) == true
}

type cooperativeKey struct{}

// CooperativeCancellation cancels host calls with the caller's context while
// allowing script code to unwind under its own execution limit.
func CooperativeCancellation(ctx context.Context) context.Context {
	return context.WithValue(ctx, cooperativeKey{}, true)
}

func IsCooperativeCancellation(ctx context.Context) bool {
	return ctx.Value(cooperativeKey{}) == true
}

type callbackKey struct{}

// Callback permits a host callback to run while the same instance awaits it.
func Callback(ctx context.Context) context.Context {
	return context.WithValue(ctx, callbackKey{}, true)
}

func IsCallback(ctx context.Context) bool {
	return ctx.Value(callbackKey{}) == true
}

type BinaryKey struct{}

// BinaryExchange borrows input for this call and transfers the returned bytes to the VM.
type BinaryExchange func(key string, input []byte) ([]byte, error)

type waitKey struct{}
type Wait func(context.Context) error

func WithWaitHandler(ctx context.Context, register func(Wait) error) context.Context {
	return context.WithValue(ctx, waitKey{}, register)
}

// Await returns a promise to the script and runs work outside JavaScript execution.
func Await(ctx context.Context, work Wait) (json.RawMessage, error) {
	register, _ := ctx.Value(waitKey{}).(func(Wait) error)
	if register == nil {
		return nil, errors.New("this invocation cannot await host callbacks")
	}
	return nil, register(work)
}

// Compiler binds one synchronous export of a self-contained TypeScript module.
type Compiler interface {
	Compile(name, source, export string) (Program, error)
}

// HTTPCompiler supplies in-memory Web Request and Response objects without network access.
type HTTPCompiler interface {
	CompileHTTP(name, source, export string) (Program, error)
}

// Program accepts and returns JSON. Concurrent calls have independent globals.
// Cancellation and deadlines return the corresponding context error.
type Program interface {
	Call(context.Context, json.RawMessage) (json.RawMessage, error)
}

// Instantiator is an optional capability for application-scoped services only.
type Instantiator interface {
	Instantiate(context.Context) (Instance, error)
}

// HostCall dispatches a synchronous request from a trusted service instance.
// The context bounds the call and must be honored by the host implementation.
type HostCall func(context.Context, string, json.RawMessage) (json.RawMessage, error)

// HostInstantiator is an optional capability for trusted application services.
type HostInstantiator interface {
	InstantiateWithHost(context.Context, HostCall) (Instance, error)
}

// Instance serializes invocations over private, persistent module state. A
// runtime interruption or memory exhaustion closes it to prevent partial reuse.
type Instance interface {
	Invoke(context.Context, json.RawMessage) (json.RawMessage, error)
	Close() error
}
