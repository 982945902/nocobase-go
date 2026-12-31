package queue

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestMemoryRestartsWithLegacyState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "queue.WyJhcHAiLCJyZXBvcnRzIl0.state.json")
	fixture := `{"version":1,"namespace":"app","queue":"reports","jobs":[{"jobId":"legacy-job","channel":"generate","message":"{\"report\":42}","priority":0,"attempts":3,"backoff":5,"removeOnComplete":true,"removeOnFail":{"age":12},"started":1,"failures":1}]}`
	if err := os.WriteFile(path, []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	defaults := Defaults{AppName: "app", StoragePath: dir, NodeEnv: "test"}
	first := testService(t, map[string]any{"default": "renamed", "backends": map[string]any{"renamed": map[string]any{"adapter": "inMemory"}}}, defaults)
	consumer, err := first.Consumer("reports")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	seen := make(chan any, 1)
	if _, err := consumer.Consume(func(_ context.Context, channel string, message any) error {
		if channel != "generate" {
			return errors.New("wrong channel")
		}
		seen <- message
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := first.Setup(ctx); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, ctx, seen); !reflect.DeepEqual(got, map[string]any{"report": float64(42)}) {
		t.Fatalf("restored message = %#v", got)
	}
	if err := first.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved memoryState
	if err := json.Unmarshal(data, &saved); err != nil || saved.Jobs == nil || len(saved.Jobs) != 0 {
		t.Fatalf("settled state = %s, %v", data, err)
	}
}

func TestMemoryShutdownRequeuesInterruptedJob(t *testing.T) {
	defaults := Defaults{AppName: "app", StoragePath: t.TempDir(), NodeEnv: "test"}
	raw := map[string]any{"default": "memory", "backends": map[string]any{"memory": map[string]any{"adapter": "inMemory", "shutdownTimeoutMs": 10, "cancellationGraceMs": 1000}}}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	first := testService(t, raw, defaults)
	consumer, err := first.Consumer("reports")
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan error, 1)
	interrupted := make(chan error, 1)
	type contextKey struct{}
	if _, err := consumer.Consume(func(ctx context.Context, _ string, _ any) error {
		if ctx.Value(contextKey{}) != "app context" {
			entered <- errors.New("startup context was lost")
		} else {
			entered <- nil
		}
		<-ctx.Done()
		interrupted <- context.Cause(ctx)
		return ctx.Err()
	}); err != nil {
		t.Fatal(err)
	}
	if err := first.Setup(context.WithValue(ctx, contextKey{}, "app context")); err != nil {
		t.Fatal(err)
	}
	producer, err := first.Producer("reports")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := producer.Publish(ctx, "run", "first"); err != nil {
		t.Fatal(err)
	}
	if err := receive(t, ctx, entered); err != nil {
		t.Fatal(err)
	}
	if err := first.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if err := receive(t, ctx, interrupted); !errors.Is(err, ErrInterrupted) {
		t.Fatalf("cause = %v", err)
	}
	second := testService(t, raw, defaults)
	consumer, err = second.Consumer("reports")
	if err != nil {
		t.Fatal(err)
	}
	restored := make(chan any, 1)
	if _, err := consumer.Consume(func(_ context.Context, _ string, message any) error { restored <- message; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := second.Setup(ctx); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, ctx, restored); got != "first" {
		t.Fatalf("restored message = %#v", got)
	}
	if err := second.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestPublishBatchFailureAndDispatcherIsolation(t *testing.T) {
	service := testService(t, nil, Defaults{AppName: "app", StoragePath: t.TempDir(), NodeEnv: "development"})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	producer, err := service.Producer("reports")
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Setup(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := producer.PublishMany(ctx, []PublishEntry{{"run", map[string]any{"report": 1}}, {"run", make(chan int)}}); err == nil {
		t.Fatal("invalid batch succeeded")
	}
	consumer, err := service.Consumer("reports")
	if err != nil {
		t.Fatal(err)
	}
	mutated := make(chan struct{}, 1)
	if _, err := consumer.Consume(func(_ context.Context, _ string, message any) error {
		message.(map[string]any)["report"] = 99
		mutated <- struct{}{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	seen := make(chan any, 1)
	if _, err := consumer.Consume(func(ctx context.Context, _ string, message any) error {
		select {
		case <-mutated:
		case <-ctx.Done():
			return ctx.Err()
		}
		seen <- message.(map[string]any)["report"]
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := producer.Publish(ctx, "run", map[string]any{"report": 42}); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, ctx, seen); got != float64(42) {
		t.Fatalf("received %v, wanted only the valid message with an isolated payload", got)
	}
	if err := service.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestCancelJobDoesNotRetryAndStillDeduplicates(t *testing.T) {
	service := testService(t, nil, Defaults{AppName: "app", StoragePath: t.TempDir(), NodeEnv: "development"})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	manager, err := service.Manager("reports")
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Configure(ctx, RuntimeOptions{JobOptions: JobOptions{
		Attempts: 3, JobIDProducer: func(_, _ string, message any) string { return message.(string) },
	}}); err != nil {
		t.Fatal(err)
	}
	consumer, err := service.Consumer("reports")
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan string, 4)
	var cause error
	reason := errors.New("operator cancelled the job")
	if _, err := consumer.Consume(func(ctx context.Context, _ string, message any) error {
		name := message.(string)
		entered <- name
		if name == "job-cancelled" {
			<-ctx.Done()
			cause = context.Cause(ctx)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	producer, err := service.Producer("reports")
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Setup(ctx); err != nil {
		t.Fatal(err)
	}
	receipt, err := producer.Publish(ctx, "run", "job-cancelled")
	if err != nil {
		t.Fatal(err)
	}
	if got := receive(t, ctx, entered); got != "job-cancelled" {
		t.Fatalf("first job = %q", got)
	}
	if !manager.CancelJob(receipt.JobID, reason) {
		t.Fatal("running job was not cancelled")
	}
	if _, err := producer.Publish(ctx, "run", "job-settled"); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, ctx, entered); got != "job-settled" {
		t.Fatalf("job retried after cancellation: %q", got)
	}
	if !errors.Is(cause, reason) {
		t.Fatalf("cancellation cause = %v", cause)
	}
	if duplicate, err := producer.Publish(ctx, "run", "job-cancelled"); err != nil || duplicate != receipt {
		t.Fatalf("duplicate publication returned %#v, %v", duplicate, err)
	}
	if _, err := producer.Publish(ctx, "run", "job-final"); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, ctx, entered); got != "job-final" {
		t.Fatalf("retained cancelled job was republished: %q", got)
	}
}

func TestMemoryDrainsDelayedAndRetriesInPriorityOrder(t *testing.T) {
	service := testService(t, nil, Defaults{AppName: "app", StoragePath: t.TempDir(), NodeEnv: "development"})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	producer, err := service.Producer("reports")
	if err != nil {
		t.Fatal(err)
	}
	manager, err := service.Manager("reports")
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Setup(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := producer.Publish(ctx, "run", "delayed", PublishOptions{Delay: 10000}); err != nil {
		t.Fatal(err)
	}
	if _, err := producer.Publish(ctx, "run", "waiting"); err != nil {
		t.Fatal(err)
	}
	if err := manager.Drain(ctx, true); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		message  string
		priority int64
	}{{"later", 3}, {"first", 0}, {"retry", 2}} {
		options := PublishOptions{Priority: item.priority, JobOptions: JobOptions{Attempts: 2}}
		if _, err := producer.Publish(ctx, "run", item.message, options); err != nil {
			t.Fatal(err)
		}
	}
	consumer, err := service.Consumer("reports")
	if err != nil {
		t.Fatal(err)
	}
	seen := make(chan string, 5)
	var failed bool
	if _, err := consumer.Consume(func(_ context.Context, _ string, message any) error {
		name := message.(string)
		seen <- name
		if name == "retry" && !failed {
			failed = true
			return errors.New("retry the same message")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"first", "retry", "retry", "later"} {
		if got := receive(t, ctx, seen); got != want {
			t.Fatalf("dispatch = %q, want %q", got, want)
		}
	}
	if err := service.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	file, err := memoryStatePath(service.defaults.StoragePath, "app", "reports")
	if err != nil {
		t.Fatal(err)
	}
	if jobs, err := readMemoryState(file, "app", "reports"); err != nil || len(jobs) != 0 {
		t.Fatalf("drain left pending jobs: %#v, %v", jobs, err)
	}
}

func testService(t *testing.T, raw any, defaults Defaults) *Service {
	t.Helper()
	service, err := NewService(raw, defaults)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := service.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	return service
}

func receive[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		var zero T
		return zero
	}
}
