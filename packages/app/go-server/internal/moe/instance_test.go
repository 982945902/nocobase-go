package moe

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"nocobase.local/server/internal/script"
)

func TestHostInstanceHTTPBindings(t *testing.T) {
	const source = `export function inspect(stop) {
	  if (stop) for (;;) {}
	  const controller = new AbortController();
	  controller.abort();
	  return [controller.signal.aborted, typeof AbortSignal.timeout, typeof fetch, typeof setTimeout, new URL('https://example.test/a').pathname];
	}`
	p, err := (Compiler{}).CompileHTTP("http.ts", source, "inspect")
	if err != nil {
		t.Fatal(err)
	}
	const expected = `[true,"undefined","undefined","undefined","/a"]`
	if out, err := p.Call(t.Context(), []byte("false")); err != nil || string(out) != expected {
		t.Fatalf("one-shot HTTP globals: %s %v", out, err)
	}
	for _, interrupt := range []bool{false, true} {
		vm, err := p.(script.Instantiator).Instantiate(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if out, err := vm.Invoke(t.Context(), []byte("false")); err != nil || string(out) != expected {
				t.Fatalf("persistent HTTP globals: %s %v", out, err)
			}
		}
		if interrupt {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
			_, err = vm.Invoke(ctx, []byte("true"))
			cancel()
			if !errors.Is(err, script.ErrPoisoned) || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("HTTP interruption: %v", err)
			}
		} else if err := vm.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := vm.Invoke(t.Context(), []byte("false")); !errors.Is(err, script.ErrClosed) {
			t.Fatalf("reused disposed HTTP runtime: %v", err)
		}
		if err := vm.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestInstances(t *testing.T) {
	p, err := (Compiler{}).Compile("counter.ts", `let count=0; export function next(arg:string) { if (arg==='hang') for(;;) {} return ++count; }`, "next")
	if err != nil {
		t.Fatal(err)
	}
	create := func() script.Instance {
		v, err := p.(script.Instantiator).Instantiate(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { v.Close() })
		return v
	}
	a, b := create(), create()
	values := make(chan int, 24)
	for range cap(values) {
		go func() {
			out, err := a.Invoke(t.Context(), []byte(`null`))
			if err != nil {
				t.Error(err)
			}
			n, _ := strconv.Atoi(string(out))
			values <- n
		}()
	}
	seen := map[int]bool{}
	for range cap(values) {
		n := <-values
		if n < 1 || n > cap(values) || seen[n] {
			t.Fatalf("unexpected count %d", n)
		}
		seen[n] = true
	}
	if out, err := b.Invoke(t.Context(), []byte(`null`)); err != nil || string(out) != "1" {
		t.Fatalf("state escaped into another instance: %s %v", out, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer cancel()
	if _, err := a.Invoke(ctx, []byte(`"hang"`)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	b.Close()
	for _, v := range []script.Instance{a, b} {
		if _, err := v.Invoke(t.Context(), []byte(`null`)); !errors.Is(err, script.ErrClosed) {
			t.Fatal(err)
		}
	}
}
