package caching

import (
	"bytes"
	"container/list"
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"
)

type memoryProvider struct {
	maxSize                           int
	defaultTTL, maxTTL, checkInterval time.Duration
	clone                             bool
	caches                            map[string]*cache
	counters                          map[string]*memoryCounter
	filters                           map[string]*memoryBloom
	stop                              chan struct{}
	done                              chan struct{}
	mu                                sync.Mutex
}

func openMemory(_ string, opts map[string]any) (Provider, error) {
	ttl, maxTTL, err := cacheDurations(opts)
	if err != nil {
		return nil, err
	}
	interval, err := configuredDuration(opts, "checkInterval")
	if err != nil {
		return nil, err
	}
	maxSize, err := configuredInt(opts, "maxSize", 2000, 1, math.MaxInt32)
	if err != nil {
		return nil, err
	}
	clone := true
	if raw, exists := opts["useClone"]; exists {
		var ok bool
		clone, ok = raw.(bool)
		if !ok {
			return nil, errors.New("useClone must be a boolean")
		}
	}
	p := &memoryProvider{maxSize: maxSize, defaultTTL: ttl, maxTTL: maxTTL, checkInterval: interval, clone: clone,
		caches: make(map[string]*cache), counters: make(map[string]*memoryCounter), filters: make(map[string]*memoryBloom)}
	if interval != 0 {
		p.stop, p.done = make(chan struct{}), make(chan struct{})
		go p.prune()
	}
	return p, nil
}

func (p *memoryProvider) Cache(namespace string, defaultTTL time.Duration) (Cache, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return selectCache(p.caches, namespace, defaultTTL, p.defaultTTL, p.maxTTL, func() cacheOperations {
		return &memoryCache{store: newMemoryStore[[]byte](p.maxSize), clone: p.clone}
	})
}

func (p *memoryProvider) Counter(namespace string) (Counter, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	counter := p.counters[namespace]
	if counter == nil {
		counter = &memoryCounter{store: newMemoryStore[int64](p.maxSize)}
		p.counters[namespace] = counter
	}
	return counter, nil
}

func (p *memoryProvider) BloomFilter(namespace string) (BloomFilter, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	filter := p.filters[namespace]
	if filter == nil {
		filter = &memoryBloom{entries: make(map[string]*bloomEntry)}
		p.filters[namespace] = filter
	}
	return filter, nil
}

func (p *memoryProvider) prune() {
	defer close(p.done)
	ticker := time.NewTicker(p.checkInterval)
	defer ticker.Stop()
	for {
		select {
		case now := <-ticker.C:
			p.mu.Lock()
			for _, c := range p.caches {
				c.ops.(*memoryCache).store.prune(now)
			}
			for _, c := range p.counters {
				c.store.prune(now)
			}
			p.mu.Unlock()
		case <-p.stop:
			return
		}
	}
}

func (p *memoryProvider) Close() error {
	if p.stop != nil {
		close(p.stop)
		<-p.done
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.caches {
		c.ops.(*memoryCache).store.close()
	}
	for _, c := range p.counters {
		c.store.close()
	}
	for _, f := range p.filters {
		f.close()
	}
	clear(p.caches)
	clear(p.counters)
	clear(p.filters)
	return nil
}

type memoryStore[T any] struct {
	mu      sync.Mutex
	values  map[string]*list.Element
	order   list.List
	maxSize int
	closed  bool
}

type memoryEntry[T any] struct {
	key     string
	value   T
	expires time.Time
}

func newMemoryStore[T any](size int) *memoryStore[T] {
	return &memoryStore[T]{values: make(map[string]*list.Element), maxSize: size}
}

func (s *memoryStore[T]) lookup(key string, now time.Time, take bool) *memoryEntry[T] {
	item := s.values[key]
	if item == nil {
		return nil
	}
	entry := item.Value.(*memoryEntry[T])
	if !entry.expires.IsZero() && !entry.expires.After(now) {
		s.remove(item)
		return nil
	}
	if take {
		s.remove(item)
	} else {
		s.order.MoveToFront(item)
	}
	return entry
}

func (s *memoryStore[T]) put(key string, value T, expires time.Time) {
	if item := s.values[key]; item != nil {
		entry := item.Value.(*memoryEntry[T])
		entry.value, entry.expires = value, expires
		s.order.MoveToFront(item)
		return
	}
	if len(s.values) >= s.maxSize {
		s.remove(s.order.Back())
	}
	s.values[key] = s.order.PushFront(&memoryEntry[T]{key, value, expires})
}

func (s *memoryStore[T]) remove(item *list.Element) {
	delete(s.values, item.Value.(*memoryEntry[T]).key)
	s.order.Remove(item)
}

func (s *memoryStore[T]) prune(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, item := range s.values {
		entry := item.Value.(*memoryEntry[T])
		if !entry.expires.IsZero() && !entry.expires.After(now) {
			s.remove(item)
		}
	}
}

func (s *memoryStore[T]) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	clear(s.values)
	s.order.Init()
}

var errClosed = errors.New("cache provider is closed")

func expiration(now time.Time, ttl time.Duration) time.Time {
	if ttl == 0 {
		return time.Time{}
	}
	return now.Add(ttl)
}

type memoryCache struct {
	store *memoryStore[[]byte]
	clone bool
}

func (c *memoryCache) read(_ context.Context, key string, take bool) ([]byte, error) {
	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	if c.store.closed {
		return nil, errClosed
	}
	entry := c.store.lookup(key, time.Now(), take)
	if entry == nil {
		return nil, nil
	}
	if c.clone && !take {
		return bytes.Clone(entry.value), nil
	}
	return entry.value, nil
}

func (c *memoryCache) write(_ context.Context, key string, value []byte, ttl time.Duration) error {
	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	if c.store.closed {
		return errClosed
	}
	if value == nil {
		value = []byte{}
	}
	if c.clone {
		value = bytes.Clone(value)
	}
	c.store.put(key, value, expiration(time.Now(), ttl))
	return nil
}

func (c *memoryCache) delete(_ context.Context, key string) (bool, error) {
	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	if c.store.closed {
		return false, errClosed
	}
	return c.store.lookup(key, time.Now(), true) != nil, nil
}

func (c *memoryCache) has(_ context.Context, key string) (bool, error) {
	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	if c.store.closed {
		return false, errClosed
	}
	return c.store.lookup(key, time.Now(), false) != nil, nil
}

type memoryCounter struct{ store *memoryStore[int64] }

func (c *memoryCounter) Get(_ context.Context, key string) (int64, error) {
	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	if c.store.closed {
		return 0, errClosed
	}
	if entry := c.store.lookup(key, time.Now(), false); entry != nil {
		return entry.value, nil
	}
	return 0, nil
}

func (c *memoryCounter) Increment(_ context.Context, key string, amount int64, ttl time.Duration) (CounterValue, error) {
	if ttl < 0 {
		return CounterValue{}, errTTL
	}
	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	if c.store.closed {
		return CounterValue{}, errClosed
	}
	now := time.Now()
	entry := c.store.lookup(key, now, false)
	if entry == nil {
		c.store.put(key, amount, expiration(now, ttl))
		return CounterValue{amount, ttl}, nil
	}
	if amount > 0 && entry.value > math.MaxInt64-amount || amount < 0 && entry.value < math.MinInt64-amount {
		return CounterValue{}, fmt.Errorf("counter %q overflow", key)
	}
	entry.value += amount
	remaining := time.Duration(0)
	if !entry.expires.IsZero() {
		remaining = entry.expires.Sub(now)
	}
	return CounterValue{entry.value, remaining}, nil
}

func (c *memoryCounter) Reset(_ context.Context, key string) error {
	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	if c.store.closed {
		return errClosed
	}
	if item := c.store.values[key]; item != nil {
		c.store.remove(item)
	}
	return nil
}
