package moe

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/webapi"
	"nocobase.local/server/internal/script"
)

type instance struct {
	gate   chan struct{}
	resume chan struct{}
	wait   script.Wait
	queue  []pendingWait
	rt     *moejs.Runtime
	api    *webapi.API
	p      *program
	active context.Context // hard execution limit, visible only during VM execution
	host   context.Context // per-invocation context for synchronous host calls
}

func (p *program) Instantiate(ctx context.Context) (script.Instance, error) {
	return p.InstantiateWithHost(ctx, nil)
}

func (p *program) InstantiateWithHost(ctx context.Context, host script.HostCall) (script.Instance, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := executionContext(ctx)
	defer cancel()
	rt := newRuntime()
	i := &instance{gate: make(chan struct{}, 1), resume: make(chan struct{}, 1), rt: rt, p: p, active: ctx, host: ctx}
	stop := interruptOnCancel(ctx, rt)
	var err error
	if host != nil {
		err = i.installHost(host)
	}
	if err == nil {
		i.api, err = p.load(rt)
	}
	if err == nil {
		err = rt.RebaseAllocation(nil)
	}
	i.active, i.host = nil, nil
	// Disarm the interrupt before publishing the runtime. If it has already
	// started, the canceled context below prevents the runtime from being used.
	stop()
	if err := executionError(ctx, err); err != nil {
		i.dispose()
		return nil, err
	}
	return i, nil
}

func (i *instance) dispose() {
	if i.api != nil {
		i.api.Close()
		i.api = nil
	}
	i.rt = nil
}

func (i *instance) Close() error {
	i.gate <- struct{}{}
	i.dispose()
	<-i.gate
	return nil
}

func (i *instance) Invoke(ctx context.Context, input json.RawMessage) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateInput(input); err != nil {
		return nil, err
	}
	vmParent := ctx
	if script.IsCooperativeCancellation(ctx) {
		vmParent = context.WithoutCancel(ctx)
	}
	vmCtx, cancel := executionContext(vmParent)
	defer cancel()
	var resume chan struct{}
	if script.IsCallback(ctx) {
		resume = i.resume
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-vmCtx.Done():
		return nil, vmCtx.Err()
	case i.gate <- struct{}{}:
		defer func() { <-i.gate }()
		resume = nil
	case <-resume:
		defer func() { resume <- struct{}{} }()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := vmCtx.Err(); err != nil {
		return nil, err
	}
	rt := i.rt
	if rt == nil {
		return nil, script.ErrClosed
	}
	hostCtx := vmCtx
	if script.IsCooperativeCancellation(ctx) {
		deadline, _ := vmCtx.Deadline()
		var cancelHost context.CancelFunc
		hostCtx, cancelHost = context.WithDeadline(ctx, deadline)
		defer cancelHost()
	}
	hostCtxWithoutWait := hostCtx
	if resume == nil {
		hostCtx = script.WithWaitHandler(hostCtx, i.registerWait)
	}
	i.active, i.host = vmCtx, hostCtx
	stop := interruptOnCancel(vmCtx, rt)
	value, err := i.p.execute(rt, input)
	if len(i.queue) != 0 {
		err = i.drain(rt, value, &stop, err)
	}
	var out json.RawMessage
	if err == nil {
		i.host = hostCtxWithoutWait
		out, err = encodeJSON(rt, value)
	}
	i.active, i.host = nil, nil
	if i.rt != nil && vmCtx.Err() == nil && !runtimeAborted(err) {
		rt.ReleaseCallData()
		if rebaseErr := rt.RebaseAllocation(nil); rebaseErr != nil {
			err = rebaseErr
		}
	}
	interrupted := !stop()
	runErr := executionError(vmCtx, err)
	if interrupted || vmCtx.Err() != nil || runtimeAborted(err) {
		i.dispose()
		return nil, errors.Join(script.ErrPoisoned, runErr, ctx.Err())
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if runErr != nil {
		return nil, runErr
	}
	return out, nil
}

type pendingWait struct {
	work    script.Wait
	resolve func(moejs.Value) error
	reject  func(moejs.Value) error
	unroot  func()
}

func (i *instance) registerWait(work script.Wait) error {
	if len(i.queue) >= 128 || i.wait != nil {
		return errors.New("too many pending host operations")
	}
	i.wait = work
	return nil
}

func (i *instance) drain(rt *moejs.Runtime, output moejs.Value, stop *func() bool, err error) error {
	defer rt.AddLiveRoots(func(add func(moejs.Value)) { add(output) })()
	defer func() {
		for _, pending := range i.queue {
			pending.unroot()
		}
		i.queue = nil
	}()
	for err == nil && len(i.queue) > 0 {
		if !(*stop)() {
			return i.active.Err()
		}
		// Keep the outer gate and deadline. Only callbacks can borrow the idle
		// runtime, each with its own host scope and interrupt handler.
		active, host, queue := i.active, i.host, i.queue
		i.active, i.host, i.queue = nil, nil, nil
		i.resume <- struct{}{}
		waitErr := queue[0].work(host)
		<-i.resume
		i.active, i.host, i.queue = active, host, queue[1:]
		pending := queue[0]
		queue[0] = pendingWait{}
		if i.rt == nil || active.Err() != nil {
			pending.unroot()
			return errors.Join(script.ErrClosed, active.Err())
		}
		*stop = interruptOnCancel(active, rt)
		if waitErr == nil {
			err = pending.resolve(moejs.Undefined())
		} else {
			err = pending.reject(moejs.String(waitErr.Error()))
		}
		pending.unroot()
	}
	return err
}

func runtimeAborted(err error) bool {
	var interrupted *moejs.InterruptedError
	return errors.Is(err, moejs.ErrMemoryLimit) || errors.As(err, &interrupted)
}
