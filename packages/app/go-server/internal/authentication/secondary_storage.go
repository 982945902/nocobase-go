package authentication

import (
	"context"
	"time"

	"nocobase.local/server/internal/caching"
)

const (
	authStorageNamespace          = "nocobase-auth"
	passwordResetCounterNamespace = "password-reset-rate-limit"
)

// SecondaryStorage returns the auth cache only when the application's default
// backend shares its data between instances.
func (s *Service) SecondaryStorage() *SecondaryStorage { return s.secondary }

// Caching exposes the app cache to auth plugins for their independent counters.
func (s *Service) Caching() *caching.Service { return s.options.Caching }

// SecondaryStorage keeps shared auth data and rate counts in separate namespaces.
type SecondaryStorage struct {
	cache     caching.Cache
	rateLimit caching.Counter
}

func newSecondaryStorage(service *caching.Service) (*SecondaryStorage, error) {
	if service.Describe().Sharing != caching.Shared {
		return nil, nil
	}
	cache, err := service.GetCache(authStorageNamespace, "", 0)
	if err != nil {
		return nil, err
	}
	counter, err := service.GetCounter(authStorageNamespace+":rate-limit", "")
	if err != nil {
		return nil, err
	}
	return &SecondaryStorage{cache: cache, rateLimit: counter}, nil
}

func (s *SecondaryStorage) Get(ctx context.Context, key string) ([]byte, error) {
	return s.cache.Get(ctx, key)
}

func (s *SecondaryStorage) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	return s.cache.Set(ctx, key, value, ttl)
}

func (s *SecondaryStorage) Delete(ctx context.Context, key string) error {
	_, err := s.cache.Delete(ctx, key)
	return err
}

func (s *SecondaryStorage) Take(ctx context.Context, key string) ([]byte, error) {
	return s.cache.Take(ctx, key)
}

func (s *SecondaryStorage) Increment(ctx context.Context, key string, ttl time.Duration) (caching.CounterValue, error) {
	return s.rateLimit.Increment(ctx, key, 1, ttl)
}
