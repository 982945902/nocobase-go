package caching

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

var errTTL = errors.New("cache TTL must be positive when supplied")

type cacheOperations interface {
	read(ctx context.Context, key string, take bool) ([]byte, error)
	write(context.Context, string, []byte, time.Duration) error
	delete(context.Context, string) (bool, error)
	has(context.Context, string) (bool, error)
}

type cache struct {
	ops                cacheOperations
	defaultTTL, maxTTL time.Duration
	mu                 sync.Mutex
	pending            map[string]*cacheLoad
}

type cacheLoad struct {
	done  chan struct{}
	value []byte
	err   error
}

func selectCache(caches map[string]*cache, namespace string, requested, fallback, maxTTL time.Duration, ops func() cacheOperations) (Cache, error) {
	if requested < 0 {
		return nil, errTTL
	}
	if requested == 0 {
		requested = fallback
	}
	current := caches[namespace]
	if current == nil {
		current = &cache{ops: ops(), defaultTTL: requested, maxTTL: maxTTL}
		caches[namespace] = current
	} else if current.defaultTTL != requested {
		return nil, fmt.Errorf("cache namespace %q already uses a different default TTL", namespace)
	}
	return current, nil
}

func (c *cache) Get(ctx context.Context, key string) ([]byte, error) {
	return c.ops.read(ctx, key, false)
}
func (c *cache) Take(ctx context.Context, key string) ([]byte, error) {
	return c.ops.read(ctx, key, true)
}
func (c *cache) Has(ctx context.Context, key string) (bool, error)    { return c.ops.has(ctx, key) }
func (c *cache) Delete(ctx context.Context, key string) (bool, error) { return c.ops.delete(ctx, key) }

func (c *cache) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if ttl < 0 {
		return errTTL
	}
	if ttl == 0 {
		ttl = c.defaultTTL
	}
	if c.maxTTL > 0 && (ttl == 0 || ttl > c.maxTTL) {
		ttl = c.maxTTL
	}
	return c.ops.write(ctx, key, value, ttl)
}

func (c *cache) GetMany(ctx context.Context, keys []string) ([][]byte, error) {
	values := make([][]byte, len(keys))
	for index, key := range keys {
		value, err := c.Get(ctx, key)
		if err != nil {
			return nil, err
		}
		values[index] = value
	}
	return values, nil
}

func (c *cache) SetMany(ctx context.Context, entries []Entry) error {
	for _, entry := range entries {
		if err := c.Set(ctx, entry.Key, entry.Value, entry.TTL); err != nil {
			return err
		}
	}
	return nil
}

func (c *cache) DeleteMany(ctx context.Context, keys []string) (int, error) {
	count := 0
	for _, key := range keys {
		deleted, err := c.Delete(ctx, key)
		if err != nil {
			return count, err
		}
		if deleted {
			count++
		}
	}
	return count, nil
}

func (c *cache) Wrap(ctx context.Context, key string, load func(context.Context) ([]byte, error), ttl time.Duration) ([]byte, error) {
	if ttl < 0 {
		return nil, errTTL
	}
	if value, err := c.Get(ctx, key); value != nil || err != nil {
		return value, err
	}
	c.mu.Lock()
	if pending := c.pending[key]; pending != nil {
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-pending.done:
			return bytes.Clone(pending.value), pending.err
		}
	}
	pending := &cacheLoad{done: make(chan struct{})}
	if c.pending == nil {
		c.pending = make(map[string]*cacheLoad)
	}
	c.pending[key] = pending
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, key)
		close(pending.done)
		c.mu.Unlock()
	}()
	pending.value, pending.err = c.Get(ctx, key)
	if pending.err == nil && pending.value == nil {
		pending.value, pending.err = load(ctx)
		if pending.err == nil && pending.value != nil {
			pending.err = c.Set(ctx, key, pending.value, ttl)
		}
	}
	return bytes.Clone(pending.value), pending.err
}
