package tsroutes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"nocobase.local/server/internal/notification"
	"nocobase.local/server/internal/queue"
	"nocobase.local/server/internal/script"
	"nocobase.local/server/internal/tsjobs"
)

const providerRecoveryTimeout = 15 * time.Second

type providerGeneration struct {
	locks lockInstances
	script.Instance
	runtime         *serviceRuntime
	queue           *queueBridge
	realtime        *realtimeBridge
	jobs            *tsjobs.Bridge
	consumers       brokerConsumers
	statusListeners map[string]context.CancelFunc
	statusReady     chan struct{}
	rebinding       bool
	lifetime        context.Context
	cancel          context.CancelFunc

	poisoned    atomic.Bool
	recovered   chan struct{}
	recoveryErr error // published by closing recovered
	closed      bool  // guarded by the runtime's lifecycle lock
}

func (s *serviceRuntime) newGeneration(ctx context.Context) (*providerGeneration, error) {
	g := &providerGeneration{runtime: s, recovered: make(chan struct{})}
	if s.options.Notifications != nil {
		g.statusReady = make(chan struct{})
	}
	var instance script.Instance
	var err error
	if s.selectorHost != nil {
		g.realtime = newRealtimeBridge(s.options.Realtime)
		g.jobs = tsjobs.New(s.options.Jobs, s.owner)
		g.jobs.BindScheduler(s.options.Scheduler)
		if s.options.Queue != nil {
			g.queue = &queueBridge{service: s.options.Queue, registrations: make(map[uint64]queue.UnregisterHandler)}
		}
		instance, err = s.selectorHost.InstantiateWithHost(ctx, g.call)
	} else {
		instance, err = s.instantiate(ctx)
	}
	if err != nil {
		return nil, err
	}
	if s.options.Query != nil || s.options.Notifications != nil || s.options.Concurrency != nil {
		instance = scopedInstance{instance}
	}
	g.Instance = instance
	g.lifetime, g.cancel = context.WithCancel(s.lifetime)
	if g.realtime != nil {
		g.realtime.instance = g
		g.jobs.Bind(func(ctx context.Context, input json.RawMessage) (json.RawMessage, error) {
			return invokeService(ctx, g, input)
		})
	}
	if g.queue != nil {
		g.queue.instance = g
	}
	return g, nil
}

func (g *providerGeneration) Invoke(ctx context.Context, input json.RawMessage) (json.RawMessage, error) {
	if g.poisoned.Load() {
		return nil, script.ErrClosed
	}
	if g.runtime.owner == notification.PackageName && ctx.Value(noticeKey{}) == nil {
		call := &noticeRequest{service: g.runtime.options.Notifications, ctx: ctx, action: "timer"}
		ctx = context.WithValue(ctx, noticeKey{}, call)
		defer call.close()
	}
	var selectors selectorUse
	if g.runtime.options.Authorization != nil {
		ctx = context.WithValue(ctx, selectorUseKey{}, &selectors)
	}
	if _, approval := ctx.Value(approvalCallKey{}).(approvalCall); !approval && ctx.Value(signInReadKey{}) == nil && ctx.Value(isolatedReadKey{}) == nil {
		ctx = script.CooperativeCancellation(ctx)
	}
	out, err := g.Instance.Invoke(ctx, input)
	if errors.Is(err, script.ErrPoisoned) && g.poisoned.CompareAndSwap(false, true) {
		g.cancel()
		// A callback that poisoned the VM may itself be part of the drain.
		go g.runtime.recoverGeneration(g)
	}
	if selectors.err != nil {
		return nil, errors.Join(err, selectors.err)
	}
	return out, err
}

func (g *providerGeneration) requestContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	if g.lifetime.Err() != nil {
		cancel()
	}
	stop := context.AfterFunc(g.lifetime, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

func (s *serviceRuntime) acquire(ctx context.Context) (*providerGeneration, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		g := s.current.Load()
		if g == nil || s.lifetime.Err() != nil {
			return nil, script.ErrClosed
		}
		if !g.poisoned.Load() {
			return g, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.lifetime.Done():
			return nil, script.ErrClosed
		case <-g.recovered:
			if g.recoveryErr != nil {
				return nil, g.recoveryErr
			}
		}
	}
}

func (s *serviceRuntime) recoverGeneration(old *providerGeneration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer close(old.recovered)
	if s.current.Load() != old || s.lifetime.Err() != nil || s.phase < providersRoutesPrepared || s.phase == providersStopped {
		old.recoveryErr = script.ErrClosed
		return
	}
	ctx, cancel := context.WithTimeout(s.lifetime, providerRecoveryTimeout)
	defer cancel()
	if err := old.shutdown(ctx); err != nil {
		old.recoveryErr = fmt.Errorf("drain TS service providers for %s: %w", s.owner, err)
		return
	}
	replacement, err := s.restart(ctx)
	if err != nil {
		old.recoveryErr = fmt.Errorf("recover TS service providers for %s: %w", s.owner, err)
		return
	}
	s.current.Store(replacement)
	if s.phase == providersReady {
		replacement.consumers.start(replacement, s.options.Logger)
		if replacement.statusReady != nil {
			close(replacement.statusReady)
		}
	}
}

func (s *serviceRuntime) restart(ctx context.Context) (_ *providerGeneration, err error) {
	ctx = tsjobs.Rebind(ctx)
	maintenance := script.Maintenance(ctx)
	g, err := s.newGeneration(maintenance)
	if err != nil {
		return nil, err
	}
	g.rebinding = true
	defer func() {
		if err != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), providerRecoveryTimeout)
			defer cancel()
			err = errors.Join(err, g.shutdown(cleanup))
		}
	}()
	booted, err := g.lifecycle(maintenance, "boot")
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(s.bootManifest, booted) {
		return nil, errors.New("provider boot declarations changed during recovery")
	}
	routes, err := g.lifecycle(maintenance, "routes")
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(s.routeManifest, routes) {
		return nil, errors.New("plugin declarations changed during provider recovery")
	}
	if len(s.subscriptions) > 0 {
		if err := g.consumers.bind(s.options.Broker, s.subscriptions); err != nil {
			return nil, err
		}
	}
	if s.phase >= providersStarted {
		if _, err := g.lifecycle(ctx, "start"); err != nil {
			return nil, err
		}
	}
	if s.phase == providersReady {
		if _, err := g.lifecycle(ctx, "ready"); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if g.poisoned.Load() {
		return nil, script.ErrPoisoned
	}
	return g, nil
}

type startupPhaseKey struct{}

type startupPhase struct {
	command  string
	replayed map[startupWrite]int
}

type startupWrite struct {
	command, method string
	payload         [sha256.Size]byte
}

type startupReceipt struct {
	response json.RawMessage
	err      error
}

// Keep the receipts from startup submissions so rebuilding providers can
// reconnect handles without submitting those jobs or messages a second time.
func (g *providerGeneration) startupWrite(ctx context.Context, phase *startupPhase, method string, payload json.RawMessage) (json.RawMessage, error) {
	s := g.runtime
	key := startupWrite{command: phase.command, method: method, payload: sha256.Sum256(payload)}
	if g.rebinding {
		if phase.replayed == nil {
			phase.replayed = make(map[startupWrite]int)
		}
		index := phase.replayed[key]
		receipts := s.startupWrites[key]
		if index >= len(receipts) {
			return nil, fmt.Errorf("%s submission differs from original provider startup", method)
		}
		phase.replayed[key] = index + 1
		return receipts[index].response, receipts[index].err
	}
	response, err := g.dispatchHost(ctx, method, payload)
	if s.startupWrites == nil {
		s.startupWrites = make(map[startupWrite][]startupReceipt)
	}
	s.startupWrites[key] = append(s.startupWrites[key], startupReceipt{response: response, err: err})
	return response, err
}

func (g *providerGeneration) shutdown(ctx context.Context) error {
	if g.closed {
		return nil
	}
	g.closed = true
	g.cancel()
	err := g.consumers.stop(ctx)
	if g.queue != nil {
		err = errors.Join(err, g.queue.stop(ctx))
	}
	if g.jobs != nil {
		err = errors.Join(err, g.jobs.Stop(ctx))
	}
	if g.realtime != nil {
		g.realtime.stop()
	}
	if !g.poisoned.Load() {
		_, shutdownErr := g.lifecycle(ctx, "shutdown")
		err = errors.Join(err, shutdownErr)
	}
	err = errors.Join(err, g.locks.close(context.WithoutCancel(ctx)))
	err = errors.Join(err, g.Close())
	if g.realtime != nil {
		g.realtime.close()
	}
	return err
}
