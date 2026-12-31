package tsjobs_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/jobs"
	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/tsroutes"
)

func TestMoeJobTimersAndShutdown(t *testing.T) {
	const scope = "@test/job-timers"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	directory := t.TempDir()
	dependencies, err := filepath.Abs("../../../../examples/app-plugin-routes-example/node_modules")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dependencies, filepath.Join(directory, "node_modules")); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(directory, "plugin.ts")
	if err := os.WriteFile(entry, []byte(`
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { jobExecutorServiceToken } from '@nocobase/app-server/jobs';
import { Job } from '@nocobase/jobs';
import { ServiceProvider } from '@nocobase/service-provider';

let executor;
class FirstJob extends Job {
  static jobName = 'first';
  async execute() {
    const canceled = setTimeout(() => executor.addJob(new CanceledJob({})), 15).unref();
    clearTimeout(canceled);
    await new Promise(resolve => setTimeout(resolve, 5));
    setTimeout(() => executor.addJob(new FollowUpJob({})), 20).unref();
  }
}
class FollowUpJob extends Job {
  static jobName = 'follow-up';
  async execute({ reportProgress }) {
    await reportProgress(50);
    await executor.addJob(new BlockingJob({}));
  }
}
class BlockingJob extends Job {
  static jobName = 'blocking';
  async execute({ signal, reportProgress }) {
    const interrupted = new Promise((resolve, reject) => {
      const timer = setTimeout(resolve, 60_000);
      signal.addEventListener('abort', () => {
        clearTimeout(timer);
        reportProgress(25).then(() => reject(signal.reason), reject);
      }, { once: true });
    });
    await reportProgress(10);
    await interrupted;
  }
}
class CanceledJob extends Job {
  static jobName = 'canceled';
  async execute() {}
}
class Provider extends ServiceProvider {
  name = 'timer-jobs';
  async start() {
    executor = this.app.container.resolve(jobExecutorServiceToken).getJobExecutor('`+scope+`');
    executor.registerJob(FirstJob);
    await executor.setup();
    await executor.addJob(new FirstJob({}));
  }
  async shutdown() { await executor?.shutdown(); }
}
export default defineServerPlugin({
  packageName: '`+scope+`', baseDir: import.meta.dirname, serviceProviders: [Provider],
});`), 0600); err != nil {
		t.Fatal(err)
	}

	var cfg config.Config
	cfg.App.Name = "tsjobs-test"
	cfg.Paths.Storage = directory
	service, err := jobs.NewService(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := service.Shutdown(); err != nil {
			t.Error(err)
		}
	})
	native, err := service.GetJobExecutor(scope)
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan jobs.Event, 10)
	_, err = native.Subscribe(func(event jobs.Event) error {
		events <- event
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	plugin, err := tsroutes.Prepare(ctx, tsroutes.Options{Entry: entry, Compiler: moe.Compiler{}, Jobs: service})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := plugin.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if err := plugin.Boot(ctx); err != nil {
		t.Fatal(err)
	}
	if err := plugin.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := plugin.Ready(ctx); err != nil {
		t.Fatal(err)
	}

	assertEvent := func(job string, kind jobs.EventName, progress float64, reason jobs.ErrorReason) {
		t.Helper()
		select {
		case event := <-events:
			if event.JobName != job || event.Name != kind {
				t.Fatalf("got %s for %s (%v), want %s for %s", event.Name, event.JobName, event.Err, kind, job)
			}
			if event.Progress != progress || event.Reason != reason {
				t.Fatalf("%s for %s has progress %v and reason %q, want %v and %q", kind, job, event.Progress, event.Reason, progress, reason)
			}
		case <-ctx.Done():
			t.Fatalf("waiting for %s for %s: %v", kind, job, ctx.Err())
		}
	}
	assertEvent("first", jobs.JobStart, 0, "")
	assertEvent("first", jobs.JobEnd, 0, "")
	assertEvent("follow-up", jobs.JobStart, 0, "")
	assertEvent("follow-up", jobs.JobProgress, 50, "")
	assertEvent("follow-up", jobs.JobEnd, 0, "")
	assertEvent("blocking", jobs.JobStart, 0, "")
	assertEvent("blocking", jobs.JobProgress, 10, "")
	if err := plugin.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	assertEvent("blocking", jobs.JobProgress, 25, "")
	assertEvent("blocking", jobs.JobError, 0, jobs.Interrupted)
}
