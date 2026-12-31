package moe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"nocobase.local/server/internal/script"
)

type hostContextKey struct{}

func TestMaintenanceDeadlineIsInvocationLocal(t *testing.T) {
	p, err := (Compiler{}).Compile("deadline.ts", `export function run() { return __nocobaseHost('remaining', {}).value; }`, "run")
	if err != nil {
		t.Fatal(err)
	}
	instance := instantiateWithHost(t, p, func(ctx context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
		deadline, ok := ctx.Deadline()
		if !ok {
			return nil, errors.New("missing deadline")
		}
		return json.Marshal(time.Until(deadline))
	})
	defer instance.Close()
	check := func(ctx context.Context, min, max time.Duration) {
		t.Helper()
		out, err := instance.Invoke(ctx, json.RawMessage(`null`))
		var remaining time.Duration
		if err != nil || json.Unmarshal(out, &remaining) != nil || remaining <= min || remaining > max {
			t.Fatalf("remaining %s outside (%s, %s]: %v", remaining, min, max, err)
		}
	}
	check(script.Maintenance(t.Context()), executionTimeout, maintenanceTimeout)
	check(t.Context(), 0, executionTimeout)
	short, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	check(script.Maintenance(short), 0, 500*time.Millisecond)
}

func TestHostInstanceIsolation(t *testing.T) {
	p, err := (Compiler{}).Compile("service.ts", `
		let calls = 0;
		export function run(input) {
			if (typeof __nocobaseHost === 'undefined') {
				return [typeof require, typeof process, typeof fetch, typeof Deno];
			}
			if (input.method === 'bad-payload') return __nocobaseHost(input.method, []);
			if (input.method === 'cyclic-payload') {
				const payload = {};
				payload.self = payload;
				return __nocobaseHost(input.method, payload);
			}
			return __nocobaseHost(input.method, { calls: ++calls, input });
		}
	`, "run")
	if err != nil {
		t.Fatal(err)
	}

	var workers sync.WaitGroup
	for _, app := range []string{"first", "second"} {
		instance := instantiateWithHost(t, p, func(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
			if ctx.Value(hostContextKey{}) != app {
				return nil, errors.New("wrong invocation context")
			}
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > executionTimeout {
				return nil, errors.New("host callback has no execution deadline")
			}
			if method == "fail" {
				return nil, errors.New("operation failed")
			}
			if method == "invalid" {
				return json.RawMessage(`{`), nil
			}
			return fmt.Appendf(nil, `{"app":%q,"payload":%s}`, app, payload), nil
		})
		workers.Go(func() {
			ctx := context.WithValue(t.Context(), hostContextKey{}, app)
			for _, tc := range []struct{ input, want string }{
				{`{"method":"count"}`, fmt.Sprintf(`{"value":{"app":%q,"payload":{"calls":1,"input":{"method":"count"}}}}`, app)},
				{`{"method":"fail"}`, `{"error":"operation failed"}`},
				{`{"method":"invalid"}`, `{"error":"host returned invalid JSON"}`},
				{`{"method":"bad-payload"}`, `{"error":"host payload is not a JSON object"}`},
				{`{"method":"cyclic-payload"}`, `{"error":"host payload is not a JSON object"}`},
				{`{"method":"count"}`, fmt.Sprintf(`{"value":{"app":%q,"payload":{"calls":4,"input":{"method":"count"}}}}`, app)},
			} {
				out, err := instance.Invoke(ctx, json.RawMessage(tc.input))
				if err != nil || string(out) != tc.want {
					t.Errorf("%s invoking %s: got %s, %v, want %s", app, tc.input, out, err, tc.want)
				}
			}
		})
	}

	const noAmbient = `["undefined","undefined","undefined","undefined"]`
	out, err := p.Call(t.Context(), json.RawMessage(`null`))
	if err != nil || string(out) != noAmbient {
		t.Errorf("stateless call got %s, %v, want %s", out, err, noAmbient)
	}
	plain, err := p.(script.Instantiator).Instantiate(t.Context())
	if err != nil {
		t.Error(err)
	} else {
		defer plain.Close()
		out, err := plain.Invoke(t.Context(), json.RawMessage(`null`))
		if err != nil || string(out) != noAmbient {
			t.Errorf("plain instance got %s, %v, want %s", out, err, noAmbient)
		}
	}
	workers.Wait()
}

func TestHostInstanceInitialization(t *testing.T) {
	p, err := (Compiler{}).Compile("service.ts", `
		const initial = __nocobaseHost('initialize', {});
		export function run() { return initial; }
	`, "run")
	if err != nil {
		t.Fatal(err)
	}
	var initContext context.Context
	instance := instantiateWithHost(t, p, func(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
		initContext = ctx
		if method != "initialize" || string(payload) != `{}` {
			return nil, errors.New("unexpected initialization request")
		}
		return json.RawMessage(`null`), nil
	})
	if initContext == nil || !errors.Is(initContext.Err(), context.Canceled) {
		t.Fatal("initialization context was not canceled after loading")
	}
	out, err := instance.Invoke(t.Context(), json.RawMessage(`null`))
	if err != nil || string(out) != `{"value":null}` {
		t.Fatalf("initialized instance got %s, %v", out, err)
	}
}

func TestHostInstanceCancellation(t *testing.T) {
	p, err := (Compiler{}).Compile("service.ts", `
		export function run(method) {
			try { return __nocobaseHost(method, {}); } catch { return 'caught'; }
		}
	`, "run")
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	aborting := make(chan struct{})
	instance := instantiateWithHost(t, p, func(ctx context.Context, method string, _ json.RawMessage) (json.RawMessage, error) {
		switch method {
		case "wait":
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		case "abort":
			close(aborting)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return json.RawMessage(`true`), nil
	})

	first := make(chan error, 1)
	go func() {
		_, err := instance.Invoke(t.Context(), json.RawMessage(`"wait"`))
		first <- err
	}()
	select {
	case <-entered:
	case err := <-first:
		t.Fatalf("host was not entered: %v", err)
	}

	canceledCtx, cancelBeforeEntry := context.WithCancel(t.Context())
	cancelBeforeEntry()
	if _, err := instance.Invoke(canceledCtx, json.RawMessage(`"queued"`)); !errors.Is(err, context.Canceled) {
		t.Errorf("pre-canceled invocation got %v, want cancellation", err)
	}
	waitCtx, cancelWait := context.WithTimeout(t.Context(), 20*time.Millisecond)
	_, queuedErr := instance.Invoke(waitCtx, json.RawMessage(`"queued"`))
	cancelWait()
	close(release)
	if !errors.Is(queuedErr, context.DeadlineExceeded) {
		t.Errorf("queued invocation got %v, want deadline exceeded", queuedErr)
	}
	if err := <-first; err != nil {
		t.Fatalf("queued cancellation interrupted active invocation: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	active := make(chan error, 1)
	go func() {
		_, err := instance.Invoke(ctx, json.RawMessage(`"abort"`))
		active <- err
	}()
	select {
	case <-aborting:
	case err := <-active:
		t.Fatalf("host was not entered after queued cancellation: %v", err)
	}
	cancel()
	if err := <-active; !errors.Is(err, context.Canceled) {
		t.Errorf("active invocation got %v, want cancellation", err)
	}
	if _, err := instance.Invoke(t.Context(), json.RawMessage(`"next"`)); !errors.Is(err, script.ErrClosed) {
		t.Errorf("invocation after abort got %v, want ErrClosed", err)
	}
}

func TestHostWaitScope(t *testing.T) {
	p, err := (Compiler{}).Compile("wait.ts", `
		export function run(input) {
			const context = () => __nocobaseHost('context', {}).value;
			if (input === 'callback') return context();
			const output = [context()];
			(async () => {
				await __nocobaseHost(input, {}).value;
				output.push(context());
				await __nocobaseHost('fail', {}).value.catch(message => output.push(message));
				output.push(context());
			})();
			return output;
		}
	`, "run")
	if err != nil {
		t.Fatal(err)
	}
	var vm script.Instance
	vm = instantiateWithHost(t, p, func(ctx context.Context, method string, _ json.RawMessage) (json.RawMessage, error) {
		switch method {
		case "context":
			return json.Marshal(ctx.Value(hostContextKey{}))
		case "nested":
			return script.Await(ctx, func(wait context.Context) error {
				child := context.WithValue(t.Context(), hostContextKey{}, "inner")
				out, err := vm.Invoke(script.Callback(child), json.RawMessage(`"callback"`))
				if err != nil || string(out) != `"inner"` || wait.Value(hostContextKey{}) != "outer" {
					return fmt.Errorf("callback context: %s %v", out, err)
				}
				return nil
			})
		case "timeout":
			return script.Await(ctx, func(wait context.Context) error { <-wait.Done(); return wait.Err() })
		default:
			return script.Await(ctx, func(context.Context) error { return errors.New("rejected") })
		}
	})
	defer vm.Close()
	ctx := context.WithValue(t.Context(), hostContextKey{}, "outer")
	if out, err := vm.Invoke(ctx, json.RawMessage(`"nested"`)); err != nil || string(out) != `["outer","outer","rejected","outer"]` {
		t.Fatalf("resumed output: %s %v", out, err)
	}
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := vm.Invoke(short, json.RawMessage(`"timeout"`)); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, script.ErrPoisoned) {
		t.Fatalf("suspended runtime exceeded deadline: %v", err)
	}
	if _, err := vm.Invoke(ctx, json.RawMessage(`"callback"`)); !errors.Is(err, script.ErrClosed) {
		t.Fatalf("reused expired runtime: %v", err)
	}
}

func TestHostInstanceMemoryLimit(t *testing.T) {
	p, err := (Compiler{}).Compile("service.ts", `
		export function run(method) {
			try {
				const payload = method === 'payload' ? { text: Array(4096).fill('a'.repeat(10240)) } : {};
				return __nocobaseHost(method, payload);
			} catch { return 'caught'; }
		}
	`, "run")
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"payload", "response"} {
		t.Run(method, func(t *testing.T) {
			instance := instantiateWithHost(t, p, func(_ context.Context, called string, _ json.RawMessage) (json.RawMessage, error) {
				if called != "response" {
					t.Error("oversized payload reached host")
					return nil, errors.New("unexpected payload")
				}
				return make(json.RawMessage, runtimeMemoryLimit+1), nil
			})
			out, err := instance.Invoke(t.Context(), json.RawMessage(fmt.Sprintf(`%q`, method)))
			if out != nil || !errors.Is(err, script.ErrMemory) {
				t.Errorf("oversized %s got length %d, %v, want ErrMemory", method, len(out), err)
			}
			if _, err := instance.Invoke(t.Context(), json.RawMessage(`"next"`)); !errors.Is(err, script.ErrClosed) {
				t.Errorf("invocation after memory exhaustion got %v, want ErrClosed", err)
			}
		})
	}
}

func instantiateWithHost(t *testing.T, p script.Program, call script.HostCall) script.Instance {
	t.Helper()
	instance, err := p.(script.HostInstantiator).InstantiateWithHost(t.Context(), call)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { instance.Close() })
	return instance
}
