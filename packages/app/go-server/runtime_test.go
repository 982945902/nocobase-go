package main

import (
	"context"
	"errors"
	"nocobase.local/server/internal/approvals"
	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/script"
	"os"
	"testing"
	"time"
)

func TestRuntime(t *testing.T) { testContract(t, moe.Compiler{}) }
func testContract(t *testing.T, c script.Compiler) {
	if _, err := c.Compile("invalid.ts", "export function (", "run"); !errors.Is(err, script.ErrCompile) {
		t.Fatal(err)
	}
	p, err := c.Compile("test.ts", `
let count = 0;
export function run(x: number) {
  if (x === 1) for (;;) {}
  if (x === 2) throw Error('bad');
  if (x === 3) {
    const retained = [];
    for (;;) retained.push(new Array(4096).fill(42));
  }
  if (x === 4) return new ArrayBuffer(33554432);
  return ++count;
}`, "run")
	if err != nil {
		t.Fatal(err)
	}
	for input, want := range map[string]error{"1": context.DeadlineExceeded, "2": script.ErrExecution, "3": script.ErrMemory, "4": script.ErrExecution, "x": script.ErrInput} {
		timeout := time.Second
		if input == "1" {
			timeout = 50 * time.Millisecond
		}
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		_, err := p.Call(ctx, []byte(input))
		cancel()
		if !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", input, err, want)
		}
	}
	for range 4 {
		t.Run("isolation", func(t *testing.T) {
			t.Parallel()
			out, err := p.Call(t.Context(), []byte("0"))
			if err != nil || string(out) != "1" {
				t.Fatal(string(out), err)
			}
		})
	}
}
func TestApprovals(t *testing.T) {
	src, err := os.ReadFile("../../plugins/app-plugin-approvals/shared/expressions.ts")
	if err != nil {
		t.Fatal(err)
	}
	p, err := approvals.CompileCondition(moe.Compiler{}, string(src))
	if err != nil {
		t.Fatal(err)
	}
	for in, want := range map[string]string{
		`{"expression":"values.total > 10000","values":{"total":"9000.50"}}`:                                                                     "false",
		`{"expression":"values.products hasAll ['A','B']","values":{"products":[{"code":"B"},{"code":"A"}]},"relationKeys":{"products":"code"}}`: "true",
		`{"expression":"steps.review.outcome == 'approved'","steps":{"review":{"outcome":"approved"}}}`:                                          "true",
		`{"expression":"values.total >"}`: "error",
	} {
		out, err := p.Call(t.Context(), []byte(in))
		if want == "error" && errors.Is(err, script.ErrExecution) {
			continue
		}
		if err != nil || string(out) != want {
			t.Errorf("%s: %s %v", in, out, err)
		}
	}
}
