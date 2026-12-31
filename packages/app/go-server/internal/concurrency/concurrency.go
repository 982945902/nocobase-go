// Package concurrency coordinates work on named resources.
package concurrency

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
)

var (
	ErrConfiguration = errors.New("concurrency configuration error")
	ErrAcquire       = errors.New("concurrency acquisition failed")
	ErrAbort         = errors.New("concurrency acquisition was aborted")
	ErrRelease       = errors.New("concurrency release failed")
	ErrClose         = errors.New("concurrency shutdown failed")
)

const maxDuration = 2147483647 * time.Millisecond

// LockOptions overrides the renewable lease duration. Mutex ignores TTL.
// Zero uses the backend's configuration.
type LockOptions struct{ TTL time.Duration }

type Lease interface{ Release() error }

type Lock interface {
	Lock(context.Context) (Lease, error)
	// TryLock returns a nil lease and nil error only when the resource is busy
	// and the wait budget is exhausted. A zero budget never joins the queue.
	TryLock(context.Context, time.Duration) (Lease, error)
}

type Manager interface {
	CreateLock(string, ...LockOptions) (Lock, error)
	CreateSynchronous(string, ...LockOptions) (SynchronousExecutor, error)
}

type TryRunResult struct {
	Acquired bool
	Value    any
}

type SynchronousExecutor interface {
	Run(context.Context, func() (any, error)) (any, error)
	TryRun(context.Context, time.Duration, func() (any, error)) (TryRunResult, error)
}

type Event struct {
	Phase     string
	ConfigKey string
	Adapter   string
	Namespace string
	Cause     error
}

type Reporter func(Event)

func reportSafely(report Reporter, event Event) {
	if report != nil {
		defer func() { _ = recover() }()
		report(event)
	}
}

type executor struct {
	lock   Lock
	report Reporter
}

func NewSynchronousExecutor(lock Lock, report Reporter) SynchronousExecutor {
	return executor{lock: lock, report: report}
}

func (e executor) Run(ctx context.Context, runner func() (any, error)) (any, error) {
	lease, err := e.lock.Lock(ctx)
	if err != nil {
		return nil, err
	}
	return e.run(lease, runner)
}

func (e executor) TryRun(ctx context.Context, timeout time.Duration, runner func() (any, error)) (TryRunResult, error) {
	lease, err := e.lock.TryLock(ctx, timeout)
	if err != nil || lease == nil {
		return TryRunResult{}, err
	}
	value, err := e.run(lease, runner)
	return TryRunResult{Acquired: true, Value: value}, err
}

func (e executor) run(lease Lease, runner func() (any, error)) (any, error) {
	defer func() {
		if err := lease.Release(); err != nil {
			reportSafely(e.report, Event{Phase: "release", Cause: err})
		}
	}()
	return runner()
}

// EncodeResourceKey encodes the same UTF-8 JSON tuple as the TypeScript plugin.
func EncodeResourceKey(namespace, name string) string {
	var key strings.Builder
	key.WriteByte('[')
	writeJSONString(&key, namespace)
	key.WriteByte(',')
	writeJSONString(&key, name)
	key.WriteByte(']')
	return "nb-concurrency:v2:" + base64.RawURLEncoding.EncodeToString([]byte(key.String()))
}

func writeJSONString(dst *strings.Builder, value string) {
	dst.WriteByte('"')
	for _, r := range value {
		switch r {
		case '"', '\\':
			dst.WriteByte('\\')
			dst.WriteRune(r)
		case '\b':
			dst.WriteString(`\b`)
		case '\f':
			dst.WriteString(`\f`)
		case '\n':
			dst.WriteString(`\n`)
		case '\r':
			dst.WriteString(`\r`)
		case '\t':
			dst.WriteString(`\t`)
		default:
			if r < 32 {
				const hex = "0123456789abcdef"
				dst.WriteString(`\u00`)
				dst.WriteByte(hex[r>>4])
				dst.WriteByte(hex[r&15])
			} else {
				dst.WriteRune(r)
			}
		}
	}
	dst.WriteByte('"')
}

func validDuration(value time.Duration, zero bool) bool {
	return value >= 0 && (zero || value > 0) && value <= maxDuration && value%time.Millisecond == 0
}

func abortError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", ErrAbort, err)
	}
	return ErrAbort
}
