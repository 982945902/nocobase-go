package caching

import (
	"bytes"
	"os"
	"sync"
	"testing"
	"time"
)

func TestMemoryIsolationEvictionAndCounterWindow(t *testing.T) {
	s, err := New(map[string]any{"default": "local", "providers": map[string]any{
		"local": map[string]any{"driver": "memory", "maxSize": 2},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()
	a, err := s.GetCache("a", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.GetCache("b", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	value := []byte("first")
	if err := a.Set(ctx, "first", value, 0); err != nil {
		t.Fatal(err)
	}
	value[0] = 'x'
	if err := a.Set(ctx, "second", []byte("second"), 0); err != nil {
		t.Fatal(err)
	}
	if got, err := a.Get(ctx, "first"); err != nil || string(got) != "first" {
		t.Fatalf("stored value = %q, %v", got, err)
	}
	if err := a.Set(ctx, "third", []byte("third"), 0); err != nil {
		t.Fatal(err)
	}
	if got, err := a.Get(ctx, "second"); err != nil || got != nil {
		t.Fatalf("evicted value = %q, %v", got, err)
	}
	if got, err := b.Get(ctx, "first"); err != nil || got != nil {
		t.Fatalf("second namespace value = %q, %v", got, err)
	}
	c, err := s.GetCounter("a", "")
	if err != nil {
		t.Fatal(err)
	}
	assertCounterWindow(t, c, c)
}

func assertCounterWindow(t *testing.T, a, b Counter) {
	t.Helper()
	const key = "fixed-window"
	const duration = 5 * time.Second
	first, err := a.Increment(t.Context(), key, 1, duration)
	if err != nil || first.Count != 1 || first.TTL <= 0 || first.TTL > duration {
		t.Fatalf("first increment = %+v, %v", first, err)
	}
	second, err := b.Increment(t.Context(), key, 2, 2*duration)
	if err != nil || second.Count != 3 || second.TTL <= 0 || second.TTL > duration {
		t.Fatalf("second increment = %+v, %v", second, err)
	}
	if err := b.Reset(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	if count, err := a.Get(t.Context(), key); err != nil || count != 0 {
		t.Fatalf("count after reset = %d, %v", count, err)
	}
}

func TestRedisCacheAcrossClients(t *testing.T) {
	path := os.Getenv("NOCOBASE_TEST_CACHE_REDIS_SOCKET")
	if path == "" {
		t.Skip("requires an isolated Redis Unix socket")
	}
	ctx := t.Context()
	open := func(scope string) *Service {
		t.Helper()
		s, err := New(map[string]any{"default": "remote", "providers": map[string]any{
			"remote": map[string]any{"driver": "redis", "connection": map[string]any{"path": path}},
		}}, scope)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	cacheOf := func(s *Service) Cache {
		t.Helper()
		c, err := s.GetCache("auth", "", 0)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	counterOf := func(s *Service) Counter {
		t.Helper()
		c, err := s.GetCounter("auth", "")
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	scope := t.TempDir()
	x, y := open(scope), open(scope)
	assertCounterWindow(t, counterOf(x), counterOf(y))
	a, b := cacheOf(x), cacheOf(y)
	key, value := "test-state", []byte{0, 's', 't', 'a', 't', 'e'}
	if err := a.Set(ctx, key, value, time.Minute); err != nil {
		t.Fatal(err)
	}
	if other, err := cacheOf(open(scope+"-other")).Get(ctx, key); err != nil || other != nil {
		t.Fatalf("different app value = %q, %v", other, err)
	}
	if actual, err := b.Get(ctx, key); err != nil || !bytes.Equal(actual, value) {
		t.Fatalf("shared value = %q, %v", actual, err)
	}
	var wg sync.WaitGroup
	results := make(chan []byte, 2)
	for _, c := range []Cache{a, b} {
		wg.Go(func() {
			v, err := c.Take(ctx, key)
			if err != nil {
				t.Error(err)
			}
			results <- v
		})
	}
	wg.Wait()
	close(results)
	taken := 0
	for result := range results {
		if bytes.Equal(result, value) {
			taken++
		}
	}
	if taken != 1 {
		t.Fatalf("the value was consumed %d times", taken)
	}
}
