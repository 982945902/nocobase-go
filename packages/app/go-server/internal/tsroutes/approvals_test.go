package tsroutes

import (
	"context"
	"errors"
	"testing"
	"time"

	"nocobase.local/server/internal/approvals/functions"
	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/script"
)

func TestApprovalFunctionDeadline(t *testing.T) {
	entry := writeRouteFixtureWithModules(t, "../../../../templates/app-template-default/node_modules", `
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { ServiceProvider } from '@nocobase/service-provider';
import { defineApprovalFunction, approvalFunctionsToken } from '@nocobase/app-plugin-approvals/server';
import { z } from 'zod';
class Deadline extends ServiceProvider {
  name = 'approval/deadline';
  async boot() {
    let reason = '', late = false;
    this.app.container.resolve(approvalFunctionsToken).register(defineApprovalFunction({
      name:'fixture.check', title:'Await', readOnly:true, delivery:'both', timeoutMs:150,
      args:z.string(), result:z.string(), async run(ctx, mode) {
        if (mode === 'spin') { while (true) {} }
        if (mode === 'status') return late ? 'escaped' : reason;
        if (mode === 'wait') {
          ctx.signal.addEventListener('abort', () => { reason = ctx.signal.reason.message; }, {once:true});
          return new Promise(() => {});
        }
        if (mode === 'cancel') {
          ctx.signal.addEventListener('abort', () => { reason = ctx.signal.reason.name; }, {once:true});
          await ctx.db.repository('requests').count();
          return new Promise(() => {});
        }
        const clear = setTimeout(() => { late = true; }, 0);
        clearTimeout(clear);
        await new Promise(resolve => setTimeout(resolve, 5).unref());
        if (ctx.delivery === 'async') { reason = 'delivered'; return mode; }
        return String(await ctx.db.repository('requests').count());
      }
    }));
  }
}
export default defineServerPlugin({packageName:'@test/approval-deadline',baseDir:import.meta.dirname,serviceProviders:[Deadline]});`)
	registry := &functions.Registry{}
	plugin, err := Prepare(t.Context(), Options{Entry: entry, Compiler: moe.Compiler{}, ApprovalFunctions: registry})
	if err != nil {
		t.Fatal(err)
	}
	startServiceRoutes(t, plugin)
	invoke := func(ctx context.Context, mode string, async bool, ready chan struct{}) (any, error) {
		answer, err := registry.Invoke(ctx, functions.Call{Name: "fixture.check", Args: mode, Async: async, Repository: func(ctx context.Context, collection, op string, _ map[string]any) (any, error) {
			if collection != "requests" || op != "count" {
				return nil, errors.New("wrong approval repository")
			}
			if ready != nil {
				close(ready)
			}
			return 23, ctx.Err()
		}})
		return answer.Value, err
	}
	check := func(mode, want string) {
		t.Helper()
		if got, err := invoke(t.Context(), mode, false, nil); err != nil || got != want {
			t.Fatalf("%s: got %v, want %q: %v", mode, got, want, err)
		}
	}
	check("timer", "23")
	if _, err := invoke(t.Context(), "timer", true, nil); err != nil {
		t.Fatal(err)
	}
	check("status", "delivered")
	if _, err := invoke(t.Context(), "wait", true, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("suspended delivery: %v", err)
	}
	check("status", "Approval function timed out.")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() { _, err := invoke(ctx, "cancel", false, ready); done <- err }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("cancellation did not reach host: %v", err)
	}
	check("timer", "23")
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("suspended cancellation: %v", err)
	}
	check("status", "AbortError")
	start := time.Now()
	if _, err := invoke(t.Context(), "spin", false, nil); !errors.Is(err, script.ErrPoisoned) || !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 750*time.Millisecond {
		t.Fatalf("unbounded execution: %v after %s", err, time.Since(start))
	}
	check("timer", "23")
}
