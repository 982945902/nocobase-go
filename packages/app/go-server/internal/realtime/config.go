package realtime

import (
	"crypto/tls"
	"errors"
	"fmt"
	"math"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	AdapterInMemory = "inMemory"
	AdapterRedis    = "redis"
)

// Config separates service options from the selected adapter's private settings.
// The caller resolves Adapter and assigns Options.Broker before starting the service.
type Config struct {
	Options       Options
	Adapter       string
	BrokerOptions map[string]any
}

// ParseConfig accepts the merged realtime section. A nil value or an omitted
// broker selects the in-memory default. Adapter-specific options are validated
// by the adapter selected by the caller.
func ParseConfig(value any, appName string) (Config, error) {
	result := Config{Adapter: AdapterInMemory, Options: Options{Namespace: appName}}
	if appName == "" {
		result.Options.Namespace = "default"
	}
	section, ok := value.(map[string]any)
	if value != nil && (!ok || section == nil) {
		return Config{}, errors.New("realtime must be an object")
	}
	var legacy []error
	if _, exists := section["adapter"]; exists {
		legacy = append(legacy, errors.New("realtime.adapter uses the old configuration format. Move it to realtime.broker.adapter."))
	}
	if _, exists := section["redis"]; exists {
		legacy = append(legacy, errors.New("realtime.redis uses the old configuration format. Move its options to realtime.broker."))
	}
	if len(legacy) != 0 {
		return Config{}, errors.Join(legacy...)
	}
	if raw, exists := section["broker"]; exists {
		broker, ok := raw.(map[string]any)
		if !ok || broker == nil {
			return Config{}, errors.New("realtime.broker must be an object")
		}
		adapter, ok := broker["adapter"].(string)
		if !ok || strings.TrimSpace(adapter) == "" {
			return Config{}, errors.New("realtime.broker.adapter must be a non-empty string")
		}
		if _, exists := broker["namespace"]; exists {
			return Config{}, errors.New("realtime.broker.namespace is not supported. Use realtime.namespace.")
		}
		result.Adapter, result.BrokerOptions = adapter, broker
	}
	if raw, exists := section["namespace"]; exists {
		result.Options.Namespace, _ = raw.(string)
	}
	if strings.TrimSpace(result.Options.Namespace) == "" {
		return Config{}, errors.New("realtime.namespace must be a non-empty string")
	}
	if raw, exists := section["limits"]; exists {
		limits, ok := raw.(map[string]any)
		if !ok || limits == nil {
			return Config{}, errors.New("realtime.limits must be an object")
		}
		for _, target := range []struct {
			key  string
			dest *int
			max  int64
		}{
			{"maxConnections", &result.Options.MaxConnections, math.MaxInt},
			{"maxMessageBytes", &result.Options.MaxMessageBytes, MaxMessageBytes},
			{"maxSubscriptionsPerConnection", &result.Options.MaxSubscriptionsPerConnection, math.MaxInt},
			{"maxBufferedBytesPerConnection", &result.Options.MaxBufferedBytesPerConnection, math.MaxInt},
			{"maxPendingMessagesPerConnection", &result.Options.MaxPendingMessagesPerConnection, math.MaxInt},
			{"maxConcurrentAuthorizations", &result.Options.MaxConcurrentAuthorizations, math.MaxInt},
			{"maxPendingAuthorizations", &result.Options.MaxPendingAuthorizations, math.MaxInt},
			{"maxRecentEventIds", &result.Options.MaxRecentEventIDs, math.MaxInt},
		} {
			number, err := configuredInteger(limits, target.key, "realtime.limits.", 1, target.max)
			if err != nil {
				return Config{}, err
			}
			*target.dest = int(number)
		}
	}
	var err error
	result.Options.AuthorizationTimeout, err = configuredMilliseconds(section, "authorizationTimeoutMs", "realtime.")
	if err == nil {
		result.Options.SessionCheckInterval, err = configuredMilliseconds(section, "sessionCheckIntervalMs", "realtime.")
	}
	if err != nil {
		return Config{}, err
	}
	return result, nil
}

// NewRedisBroker validates the selected Redis settings and returns a lazy broker.
// It propagates the service namespace and logger to the Redis adapter.
func (c Config) NewRedisBroker() (*RedisBroker, error) {
	if c.Adapter != AdapterRedis {
		return nil, errors.New("realtime.broker.adapter must select redis")
	}
	const prefix = "realtime.broker."
	setupTimeout, err := configuredMilliseconds(c.BrokerOptions, "setupTimeoutMs", prefix)
	if err != nil {
		return nil, err
	}
	var connection redis.Options
	if raw, exists := c.BrokerOptions["url"]; exists {
		if _, exists := c.BrokerOptions["connection"]; exists {
			return nil, errors.New("realtime.broker.url and realtime.broker.connection are mutually exclusive")
		}
		url, ok := raw.(string)
		if !ok || url == "" {
			return nil, errors.New("realtime.broker.url must be a Redis URL")
		}
		parsed, err := redis.ParseURL(url)
		if err != nil {
			return nil, errors.New("realtime.broker.url must be a Redis URL")
		}
		connection = *parsed
	} else if raw, exists := c.BrokerOptions["connection"]; exists {
		values, ok := raw.(map[string]any)
		if !ok || values == nil {
			return nil, errors.New("realtime.broker.connection must be an object")
		}
		connection, err = redisConnectionOptions(values)
		if err != nil {
			return nil, err
		}
	}
	return NewRedisBroker(RedisBrokerOptions{
		Namespace: c.Options.Namespace, Logger: c.Options.Logger,
		SetupTimeout: setupTimeout, Connection: connection,
	})
}

func redisConnectionOptions(values map[string]any) (redis.Options, error) {
	const prefix = "realtime.broker.connection."
	var result redis.Options
	host, path := "127.0.0.1", ""
	for _, field := range []struct {
		key  string
		dest *string
	}{{"host", &host}, {"path", &path}, {"username", &result.Username}, {"password", &result.Password}} {
		if raw, exists := values[field.key]; exists {
			value, ok := raw.(string)
			if !ok || (field.key == "host" || field.key == "path") && strings.TrimSpace(value) == "" {
				return redis.Options{}, fmt.Errorf("%s%s must be a valid string", prefix, field.key)
			}
			*field.dest = value
		}
	}
	port, err := configuredInteger(values, "port", prefix, 1, 65535)
	if err != nil {
		return redis.Options{}, err
	}
	db, err := configuredInteger(values, "db", prefix, 0, math.MaxInt)
	if err != nil {
		return redis.Options{}, err
	}
	result.DB = int(db)
	if port == 0 {
		port = 6379
	}
	result.Addr = net.JoinHostPort(host, strconv.FormatInt(port, 10))
	if path != "" {
		_, hasHost := values["host"]
		_, hasPort := values["port"]
		if hasHost || hasPort {
			return redis.Options{}, errors.New("realtime.broker.connection.path cannot be combined with host or port")
		}
		result.Addr, result.Network = path, "unix"
	}
	if raw, exists := values["tls"]; exists {
		switch tlsOptions := raw.(type) {
		case bool:
			if tlsOptions {
				result.TLSConfig = &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
			}
		case map[string]any:
			serverName := host
			if len(tlsOptions) != 0 {
				serverName, _ = tlsOptions["servername"].(string)
			}
			if tlsOptions == nil || len(tlsOptions) > 1 || strings.TrimSpace(serverName) == "" {
				return redis.Options{}, errors.New("realtime.broker.connection.tls only supports a non-empty servername")
			}
			result.TLSConfig = &tls.Config{ServerName: serverName, MinVersion: tls.VersionTLS12}
		default:
			return redis.Options{}, errors.New("realtime.broker.connection.tls must be a boolean or an object")
		}
		if path != "" && result.TLSConfig != nil {
			return redis.Options{}, errors.New("realtime.broker.connection.tls requires a TCP endpoint")
		}
	}
	if result.DialTimeout, err = configuredMilliseconds(values, "connectTimeout", prefix); err != nil {
		return redis.Options{}, err
	}
	if result.ReadTimeout, err = configuredMilliseconds(values, "commandTimeout", prefix); err != nil {
		return redis.Options{}, err
	}
	result.WriteTimeout = result.ReadTimeout
	return result, nil
}

func configuredMilliseconds(values map[string]any, key, prefix string) (time.Duration, error) {
	number, err := configuredInteger(values, key, prefix, 1, math.MaxInt64/int64(time.Millisecond))
	return time.Duration(number) * time.Millisecond, err
}

func configuredInteger(values map[string]any, key, prefix string, min, max int64) (int64, error) {
	value, exists := values[key]
	if !exists {
		return 0, nil
	}
	var number int64
	switch value := value.(type) {
	case int:
		number = int64(value)
	case int64:
		number = value
	case uint64:
		if value <= math.MaxInt64 {
			number = int64(value)
		} else {
			number = -1
		}
	case float64:
		if value >= 0 && value < float64(math.MaxInt64) && value == math.Trunc(value) {
			number = int64(value)
		} else {
			number = -1
		}
	default:
		number = -1
	}
	if number < min || number > max {
		return 0, fmt.Errorf("%s%s must be an integer between %d and %d", prefix, key, min, max)
	}
	return number, nil
}
