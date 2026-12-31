package queue

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	InMemoryAdapter = "inMemory"
	builtInKey      = "\x00built-in-memory"
	maxSafeInteger  = 1<<53 - 1
	maxPriority     = 1<<21 - 1
)

// Defaults are supplied by the host. StoragePath is the application's queue directory.
type Defaults struct {
	AppName, StoragePath, NodeEnv string
	Logger                        *slog.Logger
	OnFallback                    func()
}

// RateLimit specifies starts in a fixed window, with Duration in milliseconds.
type RateLimit struct {
	Max      int64 `json:"max"`
	Duration int64 `json:"duration"`
}

// JobIDProducer derives an ID from the logical queue, channel and original message.
type JobIDProducer func(queue, channel string, message any) string

// JobOptions overrides the configured defaults. Backoff accepts milliseconds or
// {type, delay, jitter}; retention accepts a boolean, count or {count, age}.
type JobOptions struct {
	Attempts                                int64
	Backoff, RemoveOnComplete, RemoveOnFail any
	JobIDProducer                           JobIDProducer
}

type PublishOptions struct {
	JobOptions
	Priority int64
	Delay    float64 // milliseconds
}

type RuntimeOptions struct {
	JobOptions
	Concurrency    int64
	RateLimit      *RateLimit
	ClearRateLimit bool
}

// ResolvedConfig is the configuration supplied to an implementation when it opens.
type ResolvedConfig struct {
	Key, Adapter, QueueBackend, Namespace, PersistencePath string
	BuiltIn                                                bool
	Connection                                             json.RawMessage
	Concurrency                                            int64
	RateLimit                                              *RateLimit
	RateLimitSet                                           bool
	JobDefaults                                            JobOptions
	SetupTimeout, ShutdownTimeout, CancellationGrace       time.Duration
}

type configuration struct {
	defaultKey string
	entries    map[string]ResolvedConfig
	fallback   ResolvedConfig
	keys       []string
}

type configEntry struct {
	Adapter           string          `json:"adapter"`
	QueueBackend      json.RawMessage `json:"queueBackend"`
	Connection        json.RawMessage `json:"connection"`
	Persistence       json.RawMessage `json:"persistence"`
	Namespace         json.RawMessage `json:"namespace"`
	Concurrency       json.RawMessage `json:"concurrency"`
	RateLimit         json.RawMessage `json:"rateLimit"`
	Attempts          json.RawMessage `json:"attempts"`
	Backoff           json.RawMessage `json:"backoff"`
	RemoveOnComplete  json.RawMessage `json:"removeOnComplete"`
	RemoveOnFail      json.RawMessage `json:"removeOnFail"`
	JobIDProducer     json.RawMessage `json:"jobIdProducer"`
	SetupTimeout      json.RawMessage `json:"setupTimeoutMs"`
	ShutdownTimeout   json.RawMessage `json:"shutdownTimeoutMs"`
	CancellationGrace json.RawMessage `json:"cancellationGraceMs"`
}

func parseConfig(raw any, defaults Defaults) (configuration, error) {
	var root map[string]json.RawMessage
	if raw != nil {
		data, err := json.Marshal(raw)
		if err != nil {
			return configuration{}, fmt.Errorf("queue: %w", err)
		}
		if err := decodeObject(data, &root); err != nil {
			return configuration{}, fmt.Errorf("queue: %w", err)
		}
		for key := range root {
			if key != "default" && key != "backends" {
				return configuration{}, fmt.Errorf("queue.%s is an old configuration entry or an unknown field; backend entries belong under queue.backends", key)
			}
		}
	}
	var entries map[string]json.RawMessage
	if backends := root["backends"]; backends != nil {
		if err := decodeObject(backends, &entries); err != nil {
			return configuration{}, fmt.Errorf("queue.backends: %w", err)
		}
	}
	config := configuration{defaultKey: builtInKey, entries: make(map[string]ResolvedConfig, len(entries))}
	if selected := root["default"]; selected != nil {
		var key string
		if err := json.Unmarshal(selected, &key); err != nil || strings.TrimSpace(key) == "" || key == "default" || entries[key] == nil {
			return configuration{}, errors.New("queue.default must name an existing configuration in queue.backends")
		}
		config.defaultKey = key
	} else {
		fallback, err := resolveConfig(builtInKey, configEntry{Adapter: InMemoryAdapter}, defaults)
		if err != nil {
			return configuration{}, err
		}
		config.fallback = fallback
	}
	for key := range entries {
		config.keys = append(config.keys, key)
	}
	slices.Sort(config.keys)
	for _, key := range config.keys {
		if key == builtInKey {
			return configuration{}, errors.New("queue backend name is reserved")
		}
		var entry configEntry
		if err := decodeObject(entries[key], &entry); err != nil {
			return configuration{}, fmt.Errorf("queue.backends[%q]: %w", key, err)
		}
		resolved, err := resolveConfig(key, entry, defaults)
		if err != nil {
			return configuration{}, fmt.Errorf("queue.backends[%q]: %w", key, err)
		}
		config.entries[key] = resolved
	}
	return config, nil
}

func (c configuration) selectBackend(key string) ResolvedConfig {
	if entry, ok := c.entries[key]; ok && key != "default" {
		return entry
	}
	if c.defaultKey == builtInKey {
		return c.fallback
	}
	return c.entries[c.defaultKey]
}

// PersistencePaths returns the directories of configured memory backends. The
// host includes the built-in storage directory separately when backing up.
func PersistencePaths(raw any, defaults Defaults) ([]string, error) {
	config, err := parseConfig(raw, defaults)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, key := range config.keys {
		if path := config.entries[key].PersistencePath; path != "" {
			paths = append(paths, path)
		}
	}
	return paths, nil
}

func resolveConfig(key string, entry configEntry, defaults Defaults) (ResolvedConfig, error) {
	c := ResolvedConfig{Key: key, BuiltIn: key == builtInKey, Adapter: entry.Adapter, Connection: entry.Connection,
		Namespace: defaults.AppName, Concurrency: 1, SetupTimeout: 10 * time.Second, ShutdownTimeout: 30 * time.Second, CancellationGrace: 5 * time.Second,
		JobDefaults: JobOptions{Attempts: 1, RemoveOnComplete: map[string]any{"count": int64(1000)}, RemoveOnFail: map[string]any{"age": int64(604800)}}}
	if strings.TrimSpace(c.Adapter) == "" {
		return c, errors.New("adapter must be a non-empty string")
	}
	if entry.QueueBackend != nil {
		if err := json.Unmarshal(entry.QueueBackend, &c.QueueBackend); err != nil || c.QueueBackend == "" {
			return c, errors.New("queueBackend must name a backend factory")
		}
	}
	if c.Adapter == InMemoryAdapter {
		if entry.Connection != nil || entry.QueueBackend != nil {
			return c, errors.New("inMemory takes no connection or queueBackend")
		}
		c.PersistencePath = defaults.StoragePath
		if entry.Persistence != nil {
			var p struct {
				Path json.RawMessage `json:"path"`
			}
			if err := decodeObject(entry.Persistence, &p); err != nil {
				return c, fmt.Errorf("persistence: %w", err)
			}
			if p.Path != nil {
				var path string
				if err := json.Unmarshal(p.Path, &path); err != nil || bytes.Equal(p.Path, []byte("null")) {
					return c, errors.New("persistence.path must be a string")
				}
				if path != "" {
					absolute, err := filepath.Abs(path)
					if err != nil {
						return c, err
					}
					c.PersistencePath = absolute
				}
			}
		}
	} else if entry.Persistence != nil {
		return c, errors.New("only inMemory configurations accept persistence")
	}
	if entry.Namespace != nil && !bytes.Equal(entry.Namespace, []byte("null")) {
		if err := json.Unmarshal(entry.Namespace, &c.Namespace); err != nil {
			return c, errors.New("queue namespace must be a string")
		}
	}
	if err := validateName("namespace", c.Namespace); err != nil {
		return c, err
	}
	for _, field := range []struct {
		label  string
		raw    json.RawMessage
		target *int64
	}{
		{"attempts", entry.Attempts, &c.JobDefaults.Attempts}, {"concurrency", entry.Concurrency, &c.Concurrency},
	} {
		if field.raw == nil {
			continue
		}
		n, err := readInteger(field.raw, field.label, true)
		if err != nil {
			return c, err
		}
		*field.target = n
	}
	for _, field := range []struct {
		label  string
		raw    json.RawMessage
		target *time.Duration
	}{
		{"setupTimeoutMs", entry.SetupTimeout, &c.SetupTimeout}, {"shutdownTimeoutMs", entry.ShutdownTimeout, &c.ShutdownTimeout}, {"cancellationGraceMs", entry.CancellationGrace, &c.CancellationGrace},
	} {
		if field.raw == nil {
			continue
		}
		n, err := readInteger(field.raw, field.label, true)
		if err != nil {
			return c, err
		}
		*field.target = milliseconds(float64(n))
	}
	if entry.RateLimit != nil {
		c.RateLimitSet = true
		if !bytes.Equal(entry.RateLimit, []byte("null")) {
			var fields struct{ Max, Duration json.RawMessage }
			if err := decodeObject(entry.RateLimit, &fields); err != nil {
				return c, fmt.Errorf("rateLimit: %w", err)
			}
			max, err := readInteger(fields.Max, "rateLimit.max", true)
			if err != nil {
				return c, err
			}
			duration, err := readInteger(fields.Duration, "rateLimit.duration", true)
			if err != nil {
				return c, err
			}
			c.RateLimit = &RateLimit{Max: max, Duration: duration}
		}
	}
	if entry.JobIDProducer != nil {
		return c, errors.New("jobIdProducer must be configured in code")
	}
	for _, field := range []struct {
		label  string
		raw    json.RawMessage
		target *any
	}{
		{"backoff", entry.Backoff, &c.JobDefaults.Backoff}, {"removeOnComplete", entry.RemoveOnComplete, &c.JobDefaults.RemoveOnComplete}, {"removeOnFail", entry.RemoveOnFail, &c.JobDefaults.RemoveOnFail},
	} {
		if field.raw == nil {
			continue
		}
		if bytes.Equal(field.raw, []byte("null")) {
			return c, fmt.Errorf("queue %s cannot be null", field.label)
		}
		*field.target = field.raw
	}
	checked, err := mergeJobOptions(JobOptions{}, c.JobDefaults)
	c.JobDefaults = checked
	return c, err
}

func decodeObject(data []byte, target any) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' || !json.Valid(data) {
		return errors.New("expected an object")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(target)
}

func validateName(label, name string) error {
	if strings.TrimSpace(name) == "" || !utf8.ValidString(name) || len(name) > 256 || strings.ContainsFunc(name, func(r rune) bool { return r < 32 || r >= 127 && r <= 159 }) {
		return fmt.Errorf("invalid queue %s %q: use a non-blank string without control characters, at most 256 UTF-8 bytes", label, name)
	}
	return nil
}

func readInteger(data []byte, label string, positive bool) (int64, error) {
	var n float64
	err := json.Unmarshal(data, &n)
	if err != nil || bytes.Equal(data, []byte("null")) || n < 0 || n > maxSafeInteger || math.Trunc(n) != n || positive && n == 0 {
		kind := "non-negative"
		if positive {
			kind = "positive"
		}
		return 0, fmt.Errorf("queue %s must be a %s integer", label, kind)
	}
	return int64(n), nil
}

func milliseconds(value float64) time.Duration {
	ns := math.Ceil(value) * float64(time.Millisecond)
	if ns >= math.MaxInt64 {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(ns)
}
