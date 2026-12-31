package moe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/engine"
	"github.com/MoeForge/moejs/eventloop"
	"github.com/MoeForge/moejs/webapi"
	"nocobase.local/server/internal/script"
)

const (
	executionTimeout   = time.Second
	maintenanceTimeout = 15 * time.Second
	runtimeMemoryLimit = 16 << 20
)

func executionContext(ctx context.Context) (context.Context, context.CancelFunc) {
	limit := executionTimeout
	if script.IsMaintenance(ctx) {
		limit = maintenanceTimeout
	}
	return context.WithTimeout(ctx, limit)
}

type Compiler struct{}

func (Compiler) Compile(name, source, export string) (script.Program, error) {
	return compile(name, source, export, false)
}

func (Compiler) CompileHTTP(name, source, export string) (script.Program, error) {
	return compile(name, source, export, true)
}

func compile(name, source, export string, httpObjects bool) (script.Program, error) {
	mod, err := moejs.CompileTS(name, source)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", script.ErrCompile, err)
	}
	hook, err := mod.Hook(export)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", script.ErrCompile, err)
	}
	return &program{mod: mod, hook: hook, httpObjects: httpObjects}, nil
}

type program struct {
	mod         *moejs.Module
	hook        moejs.Hook
	httpObjects bool
}

func (p *program) Call(ctx context.Context, input json.RawMessage) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateInput(input); err != nil {
		return nil, err
	}
	ctx, cancel := executionContext(ctx)
	defer cancel()
	rt := newRuntime()
	stop := interruptOnCancel(ctx, rt)
	defer stop()
	api, err := p.load(rt)
	if api != nil {
		defer api.Close()
	}
	if err != nil {
		return nil, executionError(ctx, err)
	}
	out, err := p.run(rt, input)
	if err := executionError(ctx, err); err != nil {
		return nil, err
	}
	return out, nil
}

func (p *program) load(rt *moejs.Runtime) (*webapi.API, error) {
	if !p.httpObjects {
		return nil, rt.Load(p.mod)
	}
	loop, err := eventloop.New(rt, eventloop.Options{})
	if err != nil {
		return nil, err
	}
	api, err := webapi.Install(loop, webapi.Options{})
	if err != nil {
		return nil, err
	}
	// Buffered bodies settle on the runtime's promise queue. External work
	// and timers remain exclusively controlled by the provider host.
	r := rt.Realm()
	for _, name := range []string{"fetch", "setTimeout", "setInterval", "setImmediate", "clearTimeout", "clearInterval", "clearImmediate"} {
		if !r.Global.Delete(r, r.KeyFromGoString(name)) {
			return api, fmt.Errorf("cannot disable script global %s", name)
		}
	}
	signal, err := rt.Get(engine.ObjectValue(r.Global), "AbortSignal")
	if err != nil {
		return api, err
	}
	if !signal.IsObject() || !signal.AsObject().Delete(r, r.KeyFromGoString("timeout")) {
		return api, errors.New("cannot disable AbortSignal.timeout")
	}
	if err := installHTTPForms(rt); err != nil {
		return api, err
	}
	return api, rt.Load(p.mod)
}

func newRuntime() *moejs.Runtime {
	return moejs.NewRuntime(moejs.Options{DisableDynamicCode: true, MemoryLimit: runtimeMemoryLimit})
}

func interruptOnCancel(ctx context.Context, rt *moejs.Runtime) func() bool {
	return context.AfterFunc(ctx, func() { rt.Interrupt(ctx.Err()) })
}

func validateInput(input json.RawMessage) error {
	if len(input) > runtimeMemoryLimit {
		return script.ErrMemory
	}
	if !json.Valid(input) {
		return script.ErrInput
	}
	return nil
}

func executionError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if errors.Is(err, moejs.ErrMemoryLimit) {
		return script.ErrMemory
	}
	if err != nil {
		return fmt.Errorf("%w: %v", script.ErrExecution, err)
	}
	return nil
}

func (p *program) execute(rt *moejs.Runtime, input json.RawMessage) (moejs.Value, error) {
	arg, err := rt.ParseJSON(input)
	if err != nil {
		return moejs.Undefined(), err
	}
	return rt.Call(p.hook, arg)
}

func (p *program) run(rt *moejs.Runtime, input json.RawMessage) (json.RawMessage, error) {
	res, err := p.execute(rt, input)
	if err != nil {
		return nil, err
	}
	return encodeJSON(rt, res)
}

func encodeJSON(rt *moejs.Runtime, value moejs.Value) (json.RawMessage, error) {
	out, err := rt.AppendJSON(nil, value)
	if err != nil {
		return nil, err
	}
	if len(out) > runtimeMemoryLimit {
		return nil, &moejs.InterruptedError{Value: moejs.ErrMemoryLimit}
	}
	return out, nil
}
