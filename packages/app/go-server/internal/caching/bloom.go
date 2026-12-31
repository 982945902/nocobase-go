package caching

import (
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"math"
	"sync"
)

type memoryBloom struct {
	mu      sync.RWMutex
	entries map[string]*bloomEntry
	closed  bool
}

type bloomEntry struct {
	capacity      int
	errorRate     float64
	size, hashes  uint64
	first, second maphash.Seed
	bits          []uint64
}

func (b *memoryBloom) Reserve(_ context.Context, key string, capacity int, errorRate float64) error {
	if capacity < 1 || !(errorRate > 0 && errorRate < 1) {
		return errors.New("Bloom filter requires positive capacity and an error rate between zero and one")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return errClosed
	}
	if current := b.entries[key]; current != nil {
		if current.capacity != capacity || current.errorRate != errorRate {
			return fmt.Errorf("Bloom filter %q is already reserved with different options", key)
		}
		return nil
	}
	size := math.Ceil(-float64(capacity) * math.Log(errorRate) / (math.Ln2 * math.Ln2))
	if size > math.MaxInt32 {
		return errors.New("Bloom filter capacity exceeds the maximum supported size")
	}
	hashes := math.Round(size / float64(capacity) * math.Ln2)
	b.entries[key] = &bloomEntry{capacity: capacity, errorRate: errorRate, size: uint64(size), hashes: uint64(max(1, hashes)),
		first: maphash.MakeSeed(), second: maphash.MakeSeed(), bits: make([]uint64, (uint64(size)+63)/64)}
	return nil
}

func (b *memoryBloom) Add(ctx context.Context, key, value string) error {
	return b.AddMany(ctx, key, []string{value})
}

func (b *memoryBloom) AddMany(_ context.Context, key string, values []string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	entry, err := b.lookup(key)
	if err != nil {
		return err
	}
	for _, value := range values {
		entry.visit(value, func(position uint64) bool {
			entry.bits[position/64] |= 1 << (position % 64)
			return true
		})
	}
	return nil
}

func (b *memoryBloom) Has(_ context.Context, key, value string) (bool, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	entry, err := b.lookup(key)
	if err != nil {
		return false, err
	}
	return entry.visit(value, func(position uint64) bool {
		return entry.bits[position/64]&(1<<(position%64)) != 0
	}), nil
}

func (b *memoryBloom) Delete(_ context.Context, key string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return errClosed
	}
	delete(b.entries, key)
	return nil
}

func (b *memoryBloom) lookup(key string) (*bloomEntry, error) {
	if b.closed {
		return nil, errClosed
	}
	entry := b.entries[key]
	if entry == nil {
		return nil, fmt.Errorf("Bloom filter %q has not been reserved", key)
	}
	return entry, nil
}

func (b *memoryBloom) close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	clear(b.entries)
}

func (e *bloomEntry) visit(value string, visit func(uint64) bool) bool {
	position := maphash.String(e.first, value) % e.size
	step := maphash.String(e.second, value) % e.size
	for i := uint64(0); i < e.hashes; i++ {
		if !visit(position) {
			return false
		}
		position = (position + step + i) % e.size
	}
	return true
}
