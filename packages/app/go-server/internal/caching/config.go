package caching

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

var durationFormat = regexp.MustCompile(`(?i)^(\d+(?:\.\d+)?)\s*(ms|s|m|h|d)$`)

func cacheDurations(opts map[string]any) (time.Duration, time.Duration, error) {
	ttl, err := configuredDuration(opts, "defaultTtl")
	if err != nil {
		return 0, 0, err
	}
	maximum, err := configuredDuration(opts, "maxTtl")
	return ttl, maximum, err
}

func configuredDuration(opts map[string]any, key string) (time.Duration, error) {
	raw, exists := opts[key]
	if !exists {
		return 0, nil
	}
	var nanos float64
	if value, ok := raw.(string); ok {
		parts := durationFormat.FindStringSubmatch(strings.TrimSpace(value))
		if parts != nil {
			scale := map[string]time.Duration{"ms": time.Millisecond, "s": time.Second, "m": time.Minute, "h": time.Hour, "d": 24 * time.Hour}
			amount, _ := strconv.ParseFloat(parts[1], 64)
			nanos = amount * float64(scale[strings.ToLower(parts[2])])
		}
	} else {
		nanos = asNumber(raw) * float64(time.Millisecond)
	}
	if math.IsNaN(nanos) || nanos < 1 || nanos >= float64(math.MaxInt64) {
		return 0, fmt.Errorf("%s must be a positive duration", key)
	}
	return time.Duration(nanos), nil
}

func asNumber(value any) float64 {
	switch v := value.(type) {
	case float64:
		return v
	case float32:
		return float64(v)
	case int:
		return float64(v)
	case int64:
		return float64(v)
	case json.Number:
		if n, err := v.Float64(); err == nil {
			return n
		}
	}
	return math.NaN()
}

func configuredInt(opts map[string]any, key string, fallback, minValue, maxValue int) (int, error) {
	raw, exists := opts[key]
	if !exists {
		return fallback, nil
	}
	number := asNumber(raw)
	if math.Trunc(number) != number || number < float64(minValue) || number > float64(maxValue) {
		return 0, fmt.Errorf("%s must be an integer between %d and %d", key, minValue, maxValue)
	}
	return int(number), nil
}

func redisConnection(opts map[string]any) (*redis.Options, error) {
	fields := []string{"url", "host", "port", "path", "username", "password", "db", "tls", "connectTimeout"}
	var values map[string]any
	if raw, exists := opts["connection"]; exists {
		var ok bool
		values, ok = raw.(map[string]any)
		if !ok || values == nil {
			return nil, errors.New("Redis connection must be an object")
		}
		for _, field := range fields {
			if _, exists := opts[field]; exists {
				return nil, errors.New("Redis connection options must use a single configuration level")
			}
		}
	} else {
		values = make(map[string]any)
		for _, field := range fields {
			if raw, exists := opts[field]; exists {
				values[field] = raw
			}
		}
	}
	if raw, exists := values["url"]; exists {
		if len(values) != 1 {
			return nil, errors.New("Redis URL cannot be combined with other connection options")
		}
		value, ok := raw.(string)
		if !ok {
			return nil, errors.New("invalid Redis URL")
		}
		parsed, err := redis.ParseURL(value)
		if err != nil {
			return nil, errors.New("invalid Redis URL")
		}
		return parsed, nil
	}
	result := &redis.Options{}
	host, path := "127.0.0.1", ""
	for _, field := range []struct {
		key  string
		dest *string
	}{{"host", &host}, {"path", &path}, {"username", &result.Username}, {"password", &result.Password}} {
		if raw, exists := values[field.key]; exists {
			value, ok := raw.(string)
			if !ok || (field.key == "host" || field.key == "path") && strings.TrimSpace(value) == "" {
				return nil, fmt.Errorf("invalid Redis connection %s", field.key)
			}
			*field.dest = value
		}
	}
	port, err := configuredInt(values, "port", 6379, 1, 65535)
	if err != nil {
		return nil, err
	}
	result.DB, err = configuredInt(values, "db", 0, 0, math.MaxInt32)
	if err != nil {
		return nil, err
	}
	result.DialTimeout, err = configuredDuration(values, "connectTimeout")
	if err != nil {
		return nil, err
	}
	result.Addr = net.JoinHostPort(host, strconv.Itoa(port))
	if path != "" {
		_, hasHost := values["host"]
		_, hasPort := values["port"]
		if hasHost || hasPort {
			return nil, errors.New("Redis socket path cannot be combined with host or port")
		}
		result.Network, result.Addr = "unix", path
	}
	if raw, exists := values["tls"]; exists {
		serverName := host
		switch value := raw.(type) {
		case bool:
			if !value {
				return result, nil
			}
		case map[string]any:
			if len(value) != 0 {
				serverName, _ = value["servername"].(string)
			}
			if value == nil || len(value) > 1 || strings.TrimSpace(serverName) == "" {
				return nil, errors.New("invalid Redis TLS options")
			}
		default:
			return nil, errors.New("invalid Redis TLS options")
		}
		if path != "" {
			return nil, errors.New("Redis TLS requires a TCP endpoint")
		}
		result.TLSConfig = &tls.Config{ServerName: serverName, MinVersion: tls.VersionTLS12}
	}
	return result, nil
}
