package concurrency

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"time"
)

const builtinMemoryName = "built-in-memory"

var backendName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*$`)

type BackendConfig struct {
	Key        string
	Adapter    string
	Namespace  string
	TTL        time.Duration
	Connection map[string]any
	Report     Reporter
}

type configuration struct {
	selected string
	entries  map[string]BackendConfig
	keys     []string
}

// ValidateConfig validates the section structure. Boot also validates every
// configuration whose adapter has been registered.
func ValidateConfig(value any, appName string) error {
	_, err := resolveConfig(value, appName)
	return err
}

func resolveConfig(value any, appName string) (configuration, error) {
	if appName == "" {
		return configuration{}, fmt.Errorf("%w: appName must be a non-empty string", ErrConfiguration)
	}
	section, ok := value.(map[string]any)
	if !ok && value != nil {
		return configuration{}, fmt.Errorf("%w: concurrency must be an object", ErrConfiguration)
	}
	for field := range section {
		if field != "default" && field != "backends" {
			return configuration{}, fmt.Errorf("%w: unknown concurrency field %q; declare entries in concurrency.backends", ErrConfiguration, field)
		}
	}
	var backends map[string]any
	if raw, present := section["backends"]; present {
		if backends, ok = raw.(map[string]any); !ok {
			return configuration{}, fmt.Errorf("%w: concurrency.backends must be an object", ErrConfiguration)
		}
	}
	resolved := configuration{entries: make(map[string]BackendConfig, len(backends)+1)}
	for key, raw := range backends {
		if !backendName.MatchString(key) {
			return configuration{}, fmt.Errorf("%w: invalid concurrency backend name %q", ErrConfiguration, key)
		}
		entry, err := resolveBackend(key, raw, appName)
		if err != nil {
			return configuration{}, err
		}
		resolved.entries[key] = entry
		resolved.keys = append(resolved.keys, key)
	}
	slices.Sort(resolved.keys)
	if raw, present := section["default"]; present {
		key, ok := raw.(string)
		if _, exists := resolved.entries[key]; !ok || !exists || key == "default" {
			return configuration{}, fmt.Errorf("%w: concurrency.default must name a backend", ErrConfiguration)
		}
		resolved.selected = key
	} else {
		resolved.entries[""] = BackendConfig{Key: builtinMemoryName, Adapter: "mutex", Namespace: appName}
		resolved.keys = append(resolved.keys, "")
	}
	return resolved, nil
}

func resolveBackend(key string, raw any, appName string) (BackendConfig, error) {
	entry, ok := raw.(map[string]any)
	if !ok {
		return BackendConfig{}, fmt.Errorf("%w: concurrency.backends.%s must be an object", ErrConfiguration, key)
	}
	cfg := BackendConfig{Key: key, Namespace: appName}
	cfg.Adapter, _ = entry["adapter"].(string)
	if cfg.Adapter == "" {
		return BackendConfig{}, fmt.Errorf("%w: concurrency.backends.%s.adapter must be a non-empty string", ErrConfiguration, key)
	}
	for field, value := range entry {
		switch field {
		case "adapter":
		case "namespace":
			cfg.Namespace, _ = value.(string)
			if cfg.Namespace == "" {
				return BackendConfig{}, fmt.Errorf("%w: concurrency.backends.%s.namespace must be a non-empty string", ErrConfiguration, key)
			}
		case "ttl":
			ms, ok := milliseconds(value)
			if !ok {
				return BackendConfig{}, fmt.Errorf("%w: concurrency.backends.%s.ttl must be an integer in 1..2147483647", ErrConfiguration, key)
			}
			cfg.TTL = time.Duration(ms) * time.Millisecond
		case "connection":
			if cfg.Adapter == "mutex" || cfg.Adapter == "sqlite" || cfg.Adapter == "postgres" || cfg.Adapter == "mysql" || cfg.Adapter == "mariadb" {
				return BackendConfig{}, fmt.Errorf("%w: %s uses the application connection and does not accept concurrency.backends.%s.connection", ErrConfiguration, cfg.Adapter, key)
			}
			connection, ok := value.(map[string]any)
			if !ok || connection == nil {
				return BackendConfig{}, fmt.Errorf("%w: concurrency.backends.%s.connection must be an object", ErrConfiguration, key)
			}
			copy, err := copyConnection(connection)
			if err != nil {
				return BackendConfig{}, fmt.Errorf("%w: invalid concurrency.backends.%s.connection: %w", ErrConfiguration, key, err)
			}
			cfg.Connection = copy
		default:
			return BackendConfig{}, fmt.Errorf("%w: unknown concurrency.backends.%s field %q", ErrConfiguration, key, field)
		}
	}
	return cfg, nil
}

func milliseconds(value any) (int64, bool) {
	var number int64
	switch value := value.(type) {
	case int:
		number = int64(value)
	case int64:
		number = value
	case uint64:
		if value > 2147483647 {
			return 0, false
		}
		number = int64(value)
	case float64:
		if value < 1 || value > 2147483647 || float64(int64(value)) != value {
			return 0, false
		}
		number = int64(value)
	case json.Number:
		if parsed, err := value.Float64(); err == nil {
			return milliseconds(parsed)
		}
	default:
		return 0, false
	}
	return number, number >= 1 && number <= 2147483647
}

func copyConnection(connection map[string]any) (map[string]any, error) {
	if connection == nil {
		return nil, nil
	}
	data, err := json.Marshal(connection)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, err
	}
	return result, nil
}

func (entry BackendConfig) clone() BackendConfig {
	// Connection was already checked and normalized to JSON at boot.
	entry.Connection, _ = copyConnection(entry.Connection)
	return entry
}
