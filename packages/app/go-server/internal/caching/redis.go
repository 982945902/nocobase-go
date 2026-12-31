package caching

import (
	"context"
	"errors"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

type redisProvider struct {
	client             *redis.Client
	prefix             string
	defaultTTL, maxTTL time.Duration
	mu                 sync.Mutex
	caches             map[string]*cache
	counters           map[string]*redisCounter
}

func openRedis(prefix string, opts map[string]any) (Provider, error) {
	ttl, maxTTL, err := cacheDurations(opts)
	if err != nil {
		return nil, err
	}
	connection, err := redisConnection(opts)
	if err != nil {
		return nil, err
	}
	// Retrying a timed out Take or Increment could consume twice or count twice.
	connection.MaxRetries = -1
	connection.ContextTimeoutEnabled = true
	return &redisProvider{client: redis.NewClient(connection), prefix: prefix, defaultTTL: ttl, maxTTL: maxTTL,
		caches: make(map[string]*cache), counters: make(map[string]*redisCounter)}, nil
}

func keyPart(value string) string { return strconv.Itoa(len(value)) + ":" + value + ":" }

func (p *redisProvider) Cache(namespace string, defaultTTL time.Duration) (Cache, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return selectCache(p.caches, namespace, defaultTTL, p.defaultTTL, p.maxTTL, func() cacheOperations {
		return &redisCache{client: p.client, prefix: p.prefix + "cache:" + keyPart(namespace)}
	})
}

func (p *redisProvider) Counter(namespace string) (Counter, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c := p.counters[namespace]
	if c == nil {
		c = &redisCounter{client: p.client, prefix: p.prefix + "counter:" + keyPart(namespace)}
		p.counters[namespace] = c
	}
	return c, nil
}

func (p *redisProvider) BloomFilter(string) (BloomFilter, error) {
	return nil, errors.New("Redis cache provider does not implement Bloom filters")
}

func (p *redisProvider) Close() error { return p.client.Close() }

type redisCache struct {
	client *redis.Client
	prefix string
}

var takeScript = redis.NewScript(`
local value = redis.call('GET', KEYS[1])
if value then redis.call('DEL', KEYS[1]) end
return value
`)

func (c *redisCache) read(ctx context.Context, key string, take bool) ([]byte, error) {
	var value []byte
	var err error
	if take {
		var raw string
		raw, err = takeScript.Run(ctx, c.client, []string{c.prefix + key}).Text()
		if err == nil {
			value = []byte(raw)
		}
	} else {
		value, err = c.client.Get(ctx, c.prefix+key).Bytes()
		if err == nil && value == nil {
			value = []byte{}
		}
	}
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	return value, err
}

func (c *redisCache) write(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if ttl > 0 && ttl < time.Millisecond {
		ttl = time.Millisecond
	}
	return c.client.Set(ctx, c.prefix+key, value, ttl).Err()
}

func (c *redisCache) delete(ctx context.Context, key string) (bool, error) {
	count, err := c.client.Del(ctx, c.prefix+key).Result()
	return count != 0, err
}

func (c *redisCache) has(ctx context.Context, key string) (bool, error) {
	count, err := c.client.Exists(ctx, c.prefix+key).Result()
	return count != 0, err
}

type redisCounter struct {
	client *redis.Client
	prefix string
}

var incrementScript = redis.NewScript(`
local initial = redis.call('EXISTS', KEYS[1]) == 0
redis.call('INCRBY', KEYS[1], ARGV[1])
if initial and ARGV[2] ~= '0' then redis.call('PEXPIRE', KEYS[1], ARGV[2]) end
return {redis.call('GET', KEYS[1]), redis.call('PTTL', KEYS[1])}
`)

func (c *redisCounter) Get(ctx context.Context, key string) (int64, error) {
	count, err := c.client.Get(ctx, c.prefix+key).Int64()
	if errors.Is(err, redis.Nil) {
		return 0, nil
	}
	return count, err
}

func (c *redisCounter) Increment(ctx context.Context, key string, amount int64, ttl time.Duration) (CounterValue, error) {
	if ttl < 0 {
		return CounterValue{}, errTTL
	}
	millis := ttl.Milliseconds()
	if ttl%time.Millisecond != 0 && millis < math.MaxInt64/int64(time.Millisecond) {
		millis++
	}
	result, err := incrementScript.Run(ctx, c.client, []string{c.prefix + key}, amount, millis).Slice()
	if err != nil {
		return CounterValue{}, err
	}
	if len(result) != 2 {
		return CounterValue{}, errors.New("invalid Redis counter response")
	}
	value, ok := result[0].(string)
	remaining, ttlOK := result[1].(int64)
	if !ok || !ttlOK {
		return CounterValue{}, errors.New("invalid Redis counter response")
	}
	count, err := strconv.ParseInt(value, 10, 64)
	return CounterValue{count, time.Duration(max(0, remaining)) * time.Millisecond}, err
}

func (c *redisCounter) Reset(ctx context.Context, key string) error {
	return c.client.Del(ctx, c.prefix+key).Err()
}
