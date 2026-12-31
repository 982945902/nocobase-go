package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"nocobase.local/server/internal/config"
)

func testService(t *testing.T, directory string, config map[string]any) *Service {
	t.Helper()
	var raw any
	if config != nil {
		raw = config
	}
	service, err := newService("app", directory, raw, "development", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := service.Shutdown(); err != nil {
			t.Error(err)
		}
	})
	return service
}

func testExecutor(t *testing.T, service *Service, scope string, name ...string) *Executor {
	t.Helper()
	executor, err := service.GetJobExecutor(scope, name...)
	if err != nil {
		t.Fatal(err)
	}
	return executor
}

func testJob(t *testing.T, name string, handler Handler) *JobType {
	t.Helper()
	job, err := NewJobType(name, handler)
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func receive[T any](t *testing.T, events <-chan T) T {
	t.Helper()
	select {
	case value := <-events:
		return value
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for the job executor")
		var zero T
		return zero
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func memoryBackends(name string, concurrency, attempts int) map[string]any {
	return map[string]any{"default": name, "backends": map[string]any{
		name: map[string]any{"adapter": "memory", "concurrency": concurrency, "attempts": attempts},
	}}
}

func TestExecutorRunsJobsWithRetriesAndOrderedProgress(t *testing.T) {
	service := testService(t, t.TempDir(), memoryBackends("local", 1, 2))
	executor := testExecutor(t, service, "@pkg/queue")
	one := errors.New("try again")
	payloads := make(chan string, 2)
	progressReports := make(chan func(float64) error, 2)
	job := testJob(t, "export.report", func(_ context.Context, payload json.RawMessage, run Execution) error {
		payloads <- string(payload)
		payload[0] = 'x'
		progressReports <- run.ReportProgress
		if err := run.ReportProgress(math.Inf(1)); err == nil {
			return errors.New("infinite progress was accepted")
		}
		if err := run.ReportProgress(float64(run.Attempt) * 10); err != nil {
			return err
		}
		if run.Attempt == 1 {
			return one
		}
		return nil
	})
	if _, err := executor.AddJob(job, nil); !errors.Is(err, ErrNotReady) {
		t.Fatalf("submission before setup = %v", err)
	}
	must(t, executor.RegisterJob(job))
	must(t, executor.RegisterJob(job))
	duplicate := testJob(t, "export.report", job.handler)
	if err := executor.RegisterJob(duplicate); err == nil {
		t.Fatal("different handler definition under the same name was accepted")
	}
	if queues := service.DescribeQueues(); len(queues) != 0 {
		t.Fatalf("unopened queues = %+v", queues)
	}
	// A subscriber error must not stop delivery to later subscribers.
	_, err := executor.Subscribe(func(Event) error { return errors.New("subscriber failed") })
	must(t, err)
	events := make(chan Event, 8)
	_, err = executor.Subscribe(func(event Event) error { events <- event; return nil })
	must(t, err)
	must(t, executor.Setup())
	submission := map[string][]int{"rows": {7}}
	receipt, err := executor.AddJob(job, submission)
	must(t, err)
	submission["rows"][0] = 100
	want := []struct {
		name     EventName
		attempt  int64
		progress float64
		reason   ErrorReason
	}{
		{JobStart, 1, 0, ""}, {JobProgress, 1, 10, ""}, {JobError, 1, 0, ExecuteFailed},
		{JobStart, 2, 0, ""}, {JobProgress, 2, 20, ""}, {JobEnd, 2, 0, ""},
	}
	for _, expected := range want {
		event := receive(t, events)
		if event.Receipt != receipt || event.Name != expected.name || event.Attempt != expected.attempt || event.Progress != expected.progress || event.Reason != expected.reason || event.RunAt.Before(receipt.EnqueuedAt) {
			t.Fatalf("event = %+v, want %+v for receipt %+v", event, expected, receipt)
		}
		if event.Reason == ExecuteFailed && !errors.Is(event.Err, one) {
			t.Fatalf("retry event error = %v", event.Err)
		}
	}
	for range 2 {
		if payload := receive(t, payloads); payload != `{"rows":[7]}` {
			t.Fatalf("attempt payload = %s", payload)
		}
		if err := receive(t, progressReports)(99); err == nil {
			t.Fatal("progress after the attempt was accepted")
		}
	}
	if queues := service.DescribeQueues(); !reflect.DeepEqual(queues, []QueueDescription{{Scope: "@pkg/queue", Backend: "local"}}) {
		t.Fatalf("ready queues = %+v", queues)
	}
}

func TestExecutorRecoversWaitingAndInterruptedJobs(t *testing.T) {
	directory := t.TempDir()
	first := testService(t, directory, nil)
	executor := testExecutor(t, first, "@pkg/queue")
	started := make(chan Execution, 1)
	job := testJob(t, "report", func(ctx context.Context, _ json.RawMessage, run Execution) error {
		started <- run
		<-ctx.Done()
		return context.Cause(ctx)
	})
	events := make(chan Event, 3)
	_, err := executor.Subscribe(func(event Event) error { events <- event; return nil })
	must(t, err)
	must(t, executor.Setup())
	active, err := executor.AddJob(job, "active")
	must(t, err)
	if run := receive(t, started); run.Receipt != active || run.Attempt != 1 {
		t.Fatalf("initial run = %+v", run)
	}
	waiting, err := executor.AddJob(job, "waiting")
	must(t, err)
	if counts := executor.Counts(); counts != (QueueCounts{Waiting: 1, Active: 1}) {
		t.Fatalf("busy counts = %+v", counts)
	}
	path := filepath.Join(directory, "jobs.WyJhcHAiLCJAcGtnL3F1ZXVlIl0.state.json")
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("memory queue wrote state before shutdown: %v", err)
	}
	must(t, first.Shutdown())
	if event := receive(t, events); event.Name != JobStart || event.Receipt != active {
		t.Fatalf("start event = %+v", event)
	}
	if event := receive(t, events); event.Reason != Interrupted || !errors.Is(event.Err, ErrInterrupted) {
		t.Fatalf("interruption event = %+v", event)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	if len(first.DescribeQueues()) != 0 {
		t.Fatal("closed queues are still advertised")
	}
	if _, err := executor.AddJob(job, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("submission after shutdown = %v", err)
	}

	// Explicit configuration under a new key must still read the original file.
	second := testService(t, directory, memoryBackends("renamed", 1, 1))
	recovered := testExecutor(t, second, "@pkg/queue")
	type execution struct {
		Receipt
		attempt int64
		payload string
	}
	runs := make(chan execution, 2)
	must(t, recovered.RegisterJob(testJob(t, "report", func(_ context.Context, payload json.RawMessage, run Execution) error {
		runs <- execution{run.Receipt, run.Attempt, string(payload)}
		return nil
	})))
	must(t, recovered.Setup())
	if run := receive(t, runs); run != (execution{waiting, 1, `"waiting"`}) {
		t.Fatalf("recovered waiting run = %+v", run)
	}
	if run := receive(t, runs); run != (execution{active, 2, `"active"`}) {
		t.Fatalf("recovered interrupted run = %+v", run)
	}
	must(t, second.Shutdown())
	third := testService(t, directory, nil)
	after := testExecutor(t, third, "@pkg/queue")
	must(t, after.Setup(SetupOptions{Consume: false}))
	if counts := after.Counts(); counts != (QueueCounts{}) {
		t.Fatalf("finished jobs persisted: %+v", counts)
	}
}

func TestExecutorProducerAndTerminalFailures(t *testing.T) {
	directory := t.TempDir()
	config := memoryBackends("local", 2, 2)
	producer := testService(t, directory, config)
	writer := testExecutor(t, producer, "test")
	must(t, writer.Setup(SetupOptions{Consume: false}))
	must(t, writer.Setup())
	for _, name := range []string{"missing", "failing"} {
		job := testJob(t, name, func(context.Context, json.RawMessage, Execution) error {
			t.Error("the producer attempted consumption")
			return nil
		})
		_, err := writer.AddJob(job, nil)
		must(t, err)
	}
	if counts := writer.Counts(); counts != (QueueCounts{Waiting: 2}) {
		t.Fatalf("producer counts = %+v", counts)
	}
	must(t, producer.Shutdown())

	consumer := testService(t, directory, config)
	reader := testExecutor(t, consumer, "test")
	must(t, reader.RegisterJob(testJob(t, "failing", func(context.Context, json.RawMessage, Execution) error {
		return ErrInterrupted // Without an aborted context, this is a normal failure.
	})))
	events := make(chan Event, 3)
	_, err := reader.Subscribe(func(event Event) error {
		if event.Name == JobError {
			events <- event
		}
		return nil
	})
	must(t, err)
	must(t, reader.Setup())
	failures := map[string][]Event{}
	for range 3 {
		event := receive(t, events)
		failures[event.JobName] = append(failures[event.JobName], event)
	}
	missing := failures["missing"]
	failing := failures["failing"]
	if len(missing) != 1 || missing[0].Attempt != 1 || missing[0].Reason != HandlerNotRegistered ||
		len(failing) != 2 || failing[0].Attempt != 1 || failing[1].Attempt != 2 || failing[1].Reason != ExecuteFailed {
		t.Fatalf("failure history = %+v", failures)
	}
	if counts := reader.Counts(); counts != (QueueCounts{Failed: 2}) {
		t.Fatalf("terminal counts = %+v", counts)
	}
}

func TestCorruptStateStaysIntactAndSetupCanRetry(t *testing.T) {
	service := testService(t, t.TempDir(), nil)
	executor := testExecutor(t, service, "test")
	path := executor.config.filePath()
	corrupt := `{"version":1,"namespace":"app","scope":"test","jobs":[{"jobId":"x","jobName":"sample","payload":null,"enqueuedAt":1,"attempts":1,"failures":0}]}`
	must(t, os.WriteFile(path, []byte(corrupt), 0o600))
	if err := executor.Setup(); err == nil {
		t.Fatal("state with missing attempt metadata was accepted")
	}
	must(t, executor.Shutdown())
	data, err := os.ReadFile(path)
	must(t, err)
	if string(data) != corrupt {
		t.Fatalf("corrupt state was overwritten: %s", data)
	}

	recovery := testService(t, filepath.Dir(path), nil)
	reader := testExecutor(t, recovery, "test")
	if err := reader.Setup(); err == nil {
		t.Fatal("corrupt state was accepted")
	}
	must(t, os.WriteFile(path, []byte(`{"version":1,"namespace":"app","scope":"test","jobs":[]}`), 0o600))
	must(t, reader.Setup())
}

func TestApplicationConfigKeepsQueuedAttemptBudget(t *testing.T) {
	root := t.TempDir()
	settings := filepath.Join(root, "config.json")
	persistence := filepath.Join(root, "queued")
	load := func(name string, attempts int) *Service {
		t.Helper()
		contents := fmt.Sprintf(`{"jobs":{"default":%q,"backends":{%q:{"adapter":"memory","namespace":"tenant","attempts":%d,"persistence":{"path":%q}}}}}`, name, name, attempts, persistence)
		must(t, os.WriteFile(settings, []byte(contents), 0o600))
		cfg, err := config.Load(config.Options{Root: root, BaseEnv: map[string]string{"NODE_ENV": "development"}})
		must(t, err)
		service, err := NewService(cfg)
		must(t, err)
		t.Cleanup(func() { must(t, service.Shutdown()) })
		return service
	}

	producer := load("first", 2)
	writer := testExecutor(t, producer, "tasks")
	must(t, writer.Setup(SetupOptions{Consume: false}))
	attempts := make(chan int64, 2)
	job := testJob(t, "replay", func(_ context.Context, _ json.RawMessage, execution Execution) error {
		attempts <- execution.Attempt
		if execution.Attempt == 1 {
			return errors.New("retry using the original attempt budget")
		}
		return nil
	})
	_, err := writer.AddJob(job, nil)
	must(t, err)
	must(t, producer.Shutdown())
	if _, err := os.Stat(filepath.Join(persistence, "jobs.WyJ0ZW5hbnQiLCJ0YXNrcyJd.state.json")); err != nil {
		t.Fatalf("configured persistence file: %v", err)
	}

	consumer := load("renamed", 1)
	reader := testExecutor(t, consumer, "tasks")
	must(t, reader.RegisterJob(job))
	must(t, reader.Setup())
	for want := int64(1); want <= 2; want++ {
		if got := receive(t, attempts); got != want {
			t.Fatalf("attempt = %d, want %d", got, want)
		}
	}
}

func TestExecutorKeepsSuccessfulWorkCompletedAfterAbort(t *testing.T) {
	directory := t.TempDir()
	service := testService(t, directory, nil)
	writer := testExecutor(t, service, "test")
	started := make(chan struct{})
	finished := make(chan Event, 1)
	job := testJob(t, "successful", func(ctx context.Context, _ json.RawMessage, _ Execution) error {
		close(started)
		<-ctx.Done()
		return nil
	})
	_, err := writer.Subscribe(func(event Event) error {
		if event.Name == JobEnd || event.Name == JobError {
			finished <- event
		}
		return nil
	})
	must(t, err)
	must(t, writer.Setup())
	_, err = writer.AddJob(job, nil)
	must(t, err)
	receive(t, started)
	must(t, service.Shutdown())
	if event := receive(t, finished); event.Name != JobEnd {
		t.Fatalf("shutdown outcome = %+v", event)
	}
	reader := testExecutor(t, testService(t, directory, nil), "test")
	must(t, reader.Setup(SetupOptions{Consume: false}))
	if counts := reader.Counts(); counts != (QueueCounts{}) {
		t.Fatalf("completed job was restored: %+v", counts)
	}
}

func TestQueueOrderSurvivesProviderRecovery(t *testing.T) {
	service := testService(t, t.TempDir(), nil)
	first := testExecutor(t, service, "@pkg/first")
	second := testExecutor(t, service, "@pkg/second")
	must(t, first.Setup(SetupOptions{}))
	must(t, second.Setup(SetupOptions{}))
	must(t, service.ReleaseJobExecutor(first))
	if queues := service.DescribeQueues(); len(queues) != 1 || queues[0].Scope != "@pkg/second" {
		t.Fatalf("drained queue still visible: %+v", queues)
	}
	replacement := testExecutor(t, service, "@pkg/first")
	must(t, replacement.Setup(SetupOptions{}))
	must(t, service.ReleaseJobExecutor(first))
	if queues := service.DescribeQueues(); len(queues) != 2 || queues[0].Scope != "@pkg/first" || queues[1].Scope != "@pkg/second" {
		t.Fatalf("queue identity changed on replacement: %+v", queues)
	}
}

func TestNamedMemoryQueuesSharePersistenceIdentity(t *testing.T) {
	directory := t.TempDir()
	cfg := memoryBackends("first", 1, 1)
	entries := cfg["backends"].(map[string]any)
	entries["alias"] = map[string]any{"adapter": "memory", "persistence": map[string]any{"path": directory}}
	entries["conflict"] = map[string]any{"adapter": "memory", "attempts": 2}
	entries["separate"] = map[string]any{"adapter": "memory", "namespace": "other"}
	entries["remote"] = map[string]any{"adapter": "redis"}
	service := testService(t, directory, cfg)
	first := testExecutor(t, service, "test", "missing")
	if first != testExecutor(t, service, "test", "default") || first != testExecutor(t, service, "test", "alias") {
		t.Fatal("same queue has multiple executors")
	}
	if first == testExecutor(t, service, "test", "separate") {
		t.Fatal("different namespaces unexpectedly share a queue")
	}
	for _, name := range []string{"conflict", "remote"} {
		if _, err := service.GetJobExecutor("test", name); err == nil {
			t.Fatalf("invalid selected backend %q was accepted", name)
		}
	}
	must(t, first.Setup(SetupOptions{Consume: false}))
	if queues := service.DescribeQueues(); !reflect.DeepEqual(queues, []QueueDescription{{Scope: "test", Backend: "first"}}) {
		t.Fatalf("aliased queues = %+v", queues)
	}
}
