package session

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

type storedSession struct {
	Data          Data  `json:"data"`
	CreatedAt     int64 `json:"createdAt"`
	UpdatedAt     int64 `json:"updatedAt"`
	ExpiresAt     int64 `json:"expiresAt"`
	IdleExpiresAt int64 `json:"idleExpiresAt,omitempty"`
}

func (s *storedSession) expired(now int64) bool {
	return s.ExpiresAt <= now || s.IdleExpiresAt != 0 && s.IdleExpiresAt <= now
}

func (s *storedSession) deadline() int64 {
	if s.IdleExpiresAt != 0 {
		return min(s.ExpiresAt, s.IdleExpiresAt)
	}
	return s.ExpiresAt
}

type store interface {
	get(context.Context, string) ([]byte, error)
	set(context.Context, string, []byte, time.Duration) error
	delete(context.Context, string) error
}

func openStore(config storeSettings) (store, error) {
	switch config.Driver {
	case "memory":
		return &memoryStore{values: make(map[string][]byte)}, nil
	case "fs":
		if config.Base == "" {
			return nil, errors.New("session filesystem store requires a base directory")
		}
		return &fileStore{base: config.Base}, nil
	case "redis":
		return openRedis(config)
	case "null":
		return nullStore{}, nil
	default:
		return nil, fmt.Errorf("unknown session store driver %q", config.Driver)
	}
}

type memoryStore struct {
	mu     sync.Mutex
	values map[string][]byte
}

func (s *memoryStore) get(_ context.Context, id string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.values[id], nil
}

func (s *memoryStore) set(_ context.Context, id string, value []byte, _ time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values[id] = value
	return nil
}

func (s *memoryStore) delete(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.values, id)
	return nil
}

func (s *memoryStore) sweep(_ context.Context, now int64, limit int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := 0
	for id, raw := range s.values {
		var value storedSession
		if err := json.Unmarshal(raw, &value); err != nil {
			return removed, err
		}
		if value.expired(now) {
			delete(s.values, id)
			removed++
		}
		limit--
		if limit == 0 {
			break
		}
	}
	return removed, nil
}

type fileStore struct {
	base   string
	mu     sync.Mutex
	cursor *os.File
}

func (s *fileStore) get(_ context.Context, id string) ([]byte, error) {
	data, err := os.ReadFile(filepath.Join(s.base, id))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

func (s *fileStore) set(_ context.Context, id string, value []byte, _ time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(s.base, 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(s.base, ".session-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(value)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), filepath.Join(s.base, id))
}

func (s *fileStore) delete(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.remove(id)
}

func (s *fileStore) remove(id string) error {
	err := os.Remove(filepath.Join(s.base, id))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s *fileStore) sweep(ctx context.Context, now int64, limit int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cursor := s.cursor
	if cursor == nil || limit < 0 {
		var err error
		cursor, err = os.Open(s.base)
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		if limit < 0 {
			defer cursor.Close()
		} else {
			s.cursor = cursor
		}
	}
	entries, readErr := cursor.ReadDir(limit)
	if limit > 0 && (len(entries) < limit || readErr != nil) {
		_ = cursor.Close()
		s.cursor = nil
	}
	if errors.Is(readErr, io.EOF) {
		readErr = nil
	}
	removed := 0
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !validID(entry.Name()) {
			continue
		}
		value, err := readStored(ctx, s, entry.Name())
		if err != nil {
			return removed, err
		}
		if value != nil && value.expired(now) {
			if err := s.remove(entry.Name()); err != nil {
				return removed, err
			}
			removed++
		}
	}
	return removed, readErr
}

func (s *fileStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cursor == nil {
		return nil
	}
	err := s.cursor.Close()
	s.cursor = nil
	return err
}

type redisStore struct {
	client *redis.Client
	prefix string
}

func openRedis(config storeSettings) (*redisStore, error) {
	host, port := config.Host, config.Port
	if host == "" {
		host = "127.0.0.1"
	}
	if port == 0 {
		port = 6379
	}
	options := &redis.Options{Addr: net.JoinHostPort(host, strconv.Itoa(port)), Username: config.Username, Password: config.Password, DB: config.DB}
	if config.URL != "" {
		var err error
		options, err = redis.ParseURL(config.URL)
		if err != nil {
			return nil, errors.New("invalid session Redis URL")
		}
		if options.Username == "" {
			options.Username = config.Username
		}
		if options.Password == "" {
			options.Password = config.Password
		}
	}
	if config.TLS && options.TLSConfig == nil {
		options.TLSConfig = &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	}
	base := strings.TrimSpace(config.Base)
	base = strings.Trim(strings.ReplaceAll(base, "/", ":"), ":")
	if base != "" {
		base += ":"
	}
	return &redisStore{client: redis.NewClient(options), prefix: config.KeyPrefix + base}, nil
}

func (s *redisStore) get(ctx context.Context, id string) ([]byte, error) {
	value, err := s.client.Get(ctx, s.prefix+id).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	return value, err
}

func (s *redisStore) set(ctx context.Context, id string, value []byte, ttl time.Duration) error {
	return s.client.Set(ctx, s.prefix+id, value, ttl).Err()
}

func (s *redisStore) delete(ctx context.Context, id string) error {
	return s.client.Del(ctx, s.prefix+id).Err()
}

func (s *redisStore) Close() error { return s.client.Close() }

type nullStore struct{}

func (nullStore) get(context.Context, string) ([]byte, error)              { return nil, nil }
func (nullStore) set(context.Context, string, []byte, time.Duration) error { return nil }
func (nullStore) delete(context.Context, string) error                     { return nil }

func readStored(ctx context.Context, store store, id string) (*storedSession, error) {
	raw, err := store.get(ctx, id)
	if err != nil || raw == nil {
		return nil, err
	}
	var value storedSession
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, err
	}
	return &value, nil
}
