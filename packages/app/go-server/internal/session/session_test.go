package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"nocobase.local/server/internal/config"
)

func TestFileSessionSurvivesKeyRotation(t *testing.T) {
	cfg := loadConfig(t, `{"session":{"default":"fs","lifetime":{"absolute":"90s","inactivity":"30s"}}}`)
	oldKey := config.SecretKey{Version: 1, Key: "synthetic-old-test-key-material-at-least-32-bytes"}
	newKey := config.SecretKey{Version: 2, Key: "synthetic-new-test-key-material-at-least-32-bytes"}
	cfg.SecretKeys = []config.SecretKey{oldKey}
	old := openManager(t, cfg)
	now := time.Now().Truncate(time.Second)
	request := old.NewRequest(t.Context(), "", now)
	if err := request.Set("locale", "zh-CN"); err != nil {
		t.Fatal(err)
	}
	initial := persistRequest(t, request)
	if initial.maxAge != 30 {
		t.Fatalf("initial cookie max age = %d", initial.maxAge)
	}
	cfg.SecretKeys = []config.SecretKey{newKey, oldKey}
	rotated := openManager(t, cfg)
	readOnly := rotated.NewRequest(t.Context(), initial.value, now.Add(4*time.Second))
	data, err := readOnly.Get()
	if err != nil || data["locale"] != "zh-CN" {
		t.Fatalf("read rotated cookie: %v %v", data, err)
	}
	if result := persistRequest(t, readOnly); result != nil {
		t.Fatal("a read outside the rolling window changed the cookie")
	}
	rolling := rotated.NewRequest(t.Context(), initial.value, now.Add(20*time.Second))
	if _, err := rolling.Get(); err != nil {
		t.Fatal(err)
	}
	refreshed := persistRequest(t, rolling)
	if refreshed == nil || refreshed.maxAge != 30 || readToken(old.keys, refreshed.value, now) != "" {
		t.Fatalf("expected refreshed cookie encrypted with the current key: %v", refreshed != nil)
	}
	late := rotated.NewRequest(t.Context(), refreshed.value, now.Add(51*time.Second))
	if data, err := late.Get(); data != nil || err != nil {
		t.Fatalf("read expired session: %v %v", data, err)
	}
	if result := persistRequest(t, late); result == nil || result.maxAge >= 0 {
		t.Fatal("expired stored session did not clear the cookie")
	}
}

func TestRegenerationAndDestruction(t *testing.T) {
	m := openManager(t, loadConfig(t, `{}`))
	now := time.Now()
	first := m.NewRequest(t.Context(), "", now)
	if err := first.Set("locale", "ja-JP"); err != nil {
		t.Fatal(err)
	}
	cookie := persistRequest(t, first)
	regenerated := m.NewRequest(t.Context(), cookie.value, now)
	if err := regenerated.Regenerate(); err != nil {
		t.Fatal(err)
	}
	if regenerated.ID() == first.ID() {
		t.Fatal("regeneration reused the previous ID")
	}
	fresh := persistRequest(t, regenerated)
	stale := m.NewRequest(t.Context(), cookie.value, now)
	if data, err := stale.Get(); err != nil || data != nil {
		t.Fatalf("regeneration left the previous session readable: %v %v", data, err)
	}
	destroyed := m.NewRequest(t.Context(), fresh.value, now)
	if data, err := destroyed.Get(); err != nil || data["locale"] != "ja-JP" {
		t.Fatalf("regeneration lost session data: %v %v", data, err)
	}
	if err := destroyed.Destroy(); err != nil {
		t.Fatal(err)
	}
	if result := persistRequest(t, destroyed); result == nil || result.maxAge >= 0 {
		t.Fatal("destroy did not clear the cookie")
	}
}

func TestSessionStoreGuards(t *testing.T) {
	for _, contents := range []string{
		`{"session":{"secret":" replace-with-a-unique-secret "}}`,
		`{"session":{"default":"missing"}}`,
		`{"session":{"lifetime":{"absolute":"0s"}}}`,
		`{"session":{"gcLottery":{"hits":3,"total":2}}}`,
	} {
		if m, err := New(loadConfig(t, contents)); err == nil {
			_ = m.Close()
			t.Fatalf("accepted invalid session configuration: %s", contents)
		}
	}
	m := openManager(t, loadConfig(t, `{"session":{"default":"null"}}`))
	now := time.Now()
	first := m.NewRequest(t.Context(), "", now)
	if err := first.Set("locale", "ja-JP"); err != nil {
		t.Fatal(err)
	}
	second := m.NewRequest(t.Context(), persistRequest(t, first).value, now)
	if data, err := second.Get(); err != nil || data != nil {
		t.Fatalf("null store persisted session data: %v %v", data, err)
	}
}

func TestRedisSessionPersistence(t *testing.T) {
	url := os.Getenv("NB_SESSION_TEST_REDIS_URL")
	if url == "" {
		t.Skip("NB_SESSION_TEST_REDIS_URL must point to an isolated Redis instance")
	}
	settings, err := json.Marshal(map[string]any{"session": map[string]any{
		"default": "redis", "secret": "synthetic-redis-test-key", "lifetime": map[string]any{"absolute": "2m"},
		"stores": map[string]any{"redis": map[string]any{"url": url, "keyPrefix": "session-test:", "base": "wire/test"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	cfg := loadConfig(t, string(settings))
	writer, reader := openManager(t, cfg), openManager(t, cfg)
	now := time.Now()
	request := writer.NewRequest(t.Context(), "", now)
	if err := request.Set("locale", "zh-CN"); err != nil {
		t.Fatal(err)
	}
	cookie := persistRequest(t, request)
	redis := writer.store.(*redisStore)
	key := "session-test:wire:test:" + request.ID()
	ttl, err := redis.client.TTL(t.Context(), key).Result()
	if err != nil || ttl < 119*time.Second || ttl > 120*time.Second {
		t.Fatalf("unexpected Redis time to live: %v %v", ttl, err)
	}
	resumed := reader.NewRequest(t.Context(), cookie.value, now)
	if data, err := resumed.Get(); err != nil || data["locale"] != "zh-CN" {
		t.Fatalf("could not resume Redis session: %v %v", data, err)
	}
	if err := resumed.Destroy(); err != nil {
		t.Fatal(err)
	}
	if count, err := redis.client.Exists(t.Context(), key).Result(); err != nil || count != 0 {
		t.Fatalf("destroy did not remove Redis key: %d %v", count, err)
	}
}

func loadConfig(t *testing.T, contents string) config.Config {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func openManager(t *testing.T, cfg config.Config) *Manager {
	t.Helper()
	manager, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := manager.Close(); err != nil {
			t.Error(err)
		}
	})
	return manager
}

func persistRequest(t *testing.T, request *Request) *persistResult {
	t.Helper()
	result, err := request.persist()
	if err != nil {
		t.Fatal(err)
	}
	return result
}
