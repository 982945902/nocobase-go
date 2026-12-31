package session

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	randv2 "math/rand/v2"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/secrets"
)

// Data is the JSON object stored for an application session.
type Data map[string]any

type Manager struct {
	settings             settings
	keys                 [][sha256.Size]byte
	store                store
	absolute, inactivity time.Duration

	mu               sync.Mutex
	closed, cleaning bool
	cleanup          sync.WaitGroup
}

func New(cfg config.Config) (*Manager, error) {
	settings, selected, err := readSettings(cfg)
	if err != nil {
		return nil, err
	}
	absolute, err := parseDuration(settings.Lifetime.Absolute, "Absolute")
	if err != nil {
		return nil, err
	}
	var inactivity time.Duration
	if raw := settings.Lifetime.Inactivity; len(raw) != 0 && string(raw) != "null" && string(raw) != "0" && string(raw) != `""` {
		inactivity, err = parseDuration(raw, "Inactivity")
		if err != nil {
			return nil, err
		}
	}
	keys, err := cookieSecrets(cfg.SecretKeys, settings.Secret, settings.PreviousSecrets)
	if err != nil {
		return nil, err
	}
	hashes := make([][sha256.Size]byte, len(keys))
	for i, key := range keys {
		hashes[i] = sha256.Sum256([]byte(key))
	}
	store, err := openStore(selected)
	if err != nil {
		return nil, err
	}
	return &Manager{settings: settings, keys: hashes, store: store, absolute: absolute, inactivity: inactivity}, nil
}

func cookieSecrets(entries []config.SecretKey, secret string, previous []string) ([]string, error) {
	if secret != "" {
		if strings.TrimSpace(secret) == "" {
			return nil, fmt.Errorf("session secret is not configured")
		}
		return append([]string{secret}, previous...), nil
	}
	if len(entries) == 0 {
		var ephemeral [32]byte
		if _, err := rand.Read(ephemeral[:]); err != nil {
			return nil, err
		}
		return append([]string{base64.RawURLEncoding.EncodeToString(ephemeral[:])}, previous...), nil
	}
	keys := make([]string, 0, len(entries)+len(previous))
	for _, entry := range entries {
		value, err := secrets.DeriveValue(entry, CookiePurpose)
		if err != nil {
			return nil, err
		}
		keys = append(keys, value)
	}
	return append(keys, previous...), nil
}

// NewRequest creates a lazy session using the cookie value and request start time.
func (m *Manager) NewRequest(ctx context.Context, cookieValue string, now time.Time) *Request {
	return &Request{manager: m, ctx: ctx, cookie: cookieValue, now: now}
}

type sweeper interface {
	sweep(context.Context, int64, int) (int, error)
}

func (m *Manager) SweepExpiredSessions(ctx context.Context, now time.Time) (int, error) {
	if store, ok := m.store.(sweeper); ok {
		return store.sweep(ctx, now.UnixMilli(), -1)
	}
	return 0, nil
}

func (m *Manager) scheduleCleanup() {
	store, ok := m.store.(sweeper)
	lottery := m.settings.GCLottery
	if !ok || lottery.Hits <= 0 || lottery.Total <= 0 || randv2.IntN(lottery.Total) >= lottery.Hits {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.cleaning {
		return
	}
	m.cleaning = true
	m.cleanup.Go(func() {
		_, _ = store.sweep(context.Background(), time.Now().UnixMilli(), 100)
		m.mu.Lock()
		m.cleaning = false
		m.mu.Unlock()
	})
}

func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	m.mu.Unlock()
	m.cleanup.Wait()
	if store, ok := m.store.(io.Closer); ok {
		return store.Close()
	}
	return nil
}

// Request owns the lazily loaded session for one HTTP request.
type Request struct {
	manager              *Manager
	ctx                  context.Context
	now                  time.Time
	cookie, id           string
	data                 Data
	stored               *storedSession
	loaded, dirty, clear bool
}

func (s *Request) ID() string { return s.id }

func (s *Request) Get() (Data, error) {
	if err := s.load(); err != nil {
		return nil, err
	}
	return s.data, nil
}

func (s *Request) Update(data Data) error {
	if err := s.load(); err != nil {
		return err
	}
	return s.update(data)
}

func (s *Request) update(data Data) error {
	if s.id == "" {
		id, err := uuid.NewRandom()
		if err != nil {
			return err
		}
		s.id = id.String()
	}
	s.data, s.dirty, s.clear = data, true, false
	return nil
}

func (s *Request) Set(key string, value any) error {
	data, err := s.Get()
	if err != nil {
		return err
	}
	if data == nil {
		data = make(Data, 1)
	}
	data[key] = value
	return s.update(data)
}

func (s *Request) Forget(key string) error {
	data, err := s.Get()
	if err != nil {
		return err
	}
	if data == nil {
		data = Data{}
	}
	delete(data, key)
	return s.update(data)
}

func (s *Request) Regenerate() error {
	if err := s.load(); err != nil {
		return err
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return err
	}
	if s.id != "" {
		if err := s.manager.store.delete(s.ctx, s.id); err != nil {
			return err
		}
	}
	s.id, s.stored, s.dirty = id.String(), nil, true
	return nil
}

func (s *Request) Destroy() error {
	if err := s.load(); err != nil {
		return err
	}
	if s.id != "" {
		if err := s.manager.store.delete(s.ctx, s.id); err != nil {
			return err
		}
	}
	s.id, s.data, s.stored, s.dirty, s.clear = "", nil, nil, false, true
	return nil
}

func (s *Request) load() error {
	if err := context.Cause(s.ctx); err != nil {
		return err
	}
	if s.loaded {
		return nil
	}
	s.loaded = true
	if s.cookie == "" {
		return nil
	}
	id := readToken(s.manager.keys, s.cookie, s.now)
	if id == "" {
		s.clear = true
		return nil
	}
	saved, err := readStored(s.ctx, s.manager.store, id)
	if err != nil {
		return err
	}
	if err := context.Cause(s.ctx); err != nil {
		return err
	}
	now := s.now.UnixMilli()
	if saved == nil || saved.expired(now) {
		if err := s.manager.store.delete(s.ctx, id); err != nil {
			return err
		}
		s.clear = true
		return nil
	}
	s.id, s.data, s.stored = id, saved.Data, saved
	s.dirty = s.manager.settings.Lifetime.Rolling && s.manager.inactivity > 0 && saved.IdleExpiresAt > 0 &&
		time.Duration(saved.IdleExpiresAt-now)*time.Millisecond < s.manager.inactivity/2
	return nil
}

type persistResult struct {
	value  string
	maxAge int
}

func (s *Request) persist() (*persistResult, error) {
	// A deadline response can reach the outer session writer while the
	// canceled handler still owns the mutable session data.
	if s.ctx.Err() != nil {
		return nil, nil
	}
	if s.clear {
		return &persistResult{maxAge: -1}, nil
	}
	if !s.dirty || s.id == "" || s.data == nil {
		return nil, nil
	}
	now := s.now.UnixMilli()
	saved := &storedSession{Data: s.data, CreatedAt: now, UpdatedAt: now, ExpiresAt: s.now.Add(s.manager.absolute).UnixMilli()}
	if s.stored != nil {
		saved.CreatedAt, saved.ExpiresAt = s.stored.CreatedAt, s.stored.ExpiresAt
	}
	if s.manager.inactivity > 0 {
		saved.IdleExpiresAt = s.now.Add(s.manager.inactivity).UnixMilli()
	}
	seconds := max(1, (saved.deadline()-now+999)/1000)
	raw, err := json.Marshal(saved)
	if err != nil {
		return nil, err
	}
	value, err := newToken(s.manager.keys, s.id, s.now, saved.ExpiresAt)
	if err != nil {
		return nil, err
	}
	if err := s.manager.store.set(s.ctx, s.id, raw, time.Duration(seconds)*time.Second); err != nil {
		return nil, err
	}
	s.stored, s.dirty = saved, false
	result := &persistResult{value: value}
	if !s.manager.settings.Cookie.ExpireOnClose {
		result.maxAge = int(seconds)
	}
	return result, nil
}
