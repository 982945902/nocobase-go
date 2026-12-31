package realtime

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestParseConfigSelection(t *testing.T) {
	for _, value := range []any{nil, map[string]any{}, map[string]any{"broker": map[string]any{"adapter": "inMemory"}}} {
		parsed, err := ParseConfig(value, "app")
		if err != nil || parsed.Adapter != AdapterInMemory || parsed.Options.Broker != nil || parsed.Options.Namespace != "app" {
			t.Fatalf("unexpected local configuration: %+v, %v", parsed, err)
		}
	}
	for _, adapter := range []string{"sqlite", "postgres", "extension"} {
		parsed, err := ParseConfig(map[string]any{"broker": map[string]any{"adapter": adapter, "extensionOption": "value"}}, "")
		if err != nil || parsed.Adapter != adapter || parsed.BrokerOptions["extensionOption"] != "value" || parsed.Options.Namespace != "default" {
			t.Fatalf("unexpected extension configuration: %+v, %v", parsed, err)
		}
	}
	parsed, err := ParseConfig(map[string]any{
		"namespace": "shared", "authorizationTimeoutMs": int64(250), "sessionCheckIntervalMs": 500.0,
		"limits": map[string]any{"maxConnections": 17, "maxRecentEventIds": 30.0, "maxMessageBytes": 1024},
		"broker": map[string]any{
			"adapter": "redis", "setupTimeoutMs": 300,
			"connection": map[string]any{"path": "/tmp/redis.sock", "username": "realtime", "password": "password", "db": 2.0},
		},
	}, "app")
	if err != nil {
		t.Fatal(err)
	}
	if options := parsed.Options; options.Namespace != "shared" || options.AuthorizationTimeout != 250*time.Millisecond ||
		options.SessionCheckInterval != 500*time.Millisecond || options.MaxConnections != 17 || options.MaxRecentEventIDs != 30 || options.MaxMessageBytes != 1024 {
		t.Fatalf("unexpected service options: %+v", options)
	}
	broker, err := parsed.NewRedisBroker()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { broker.Shutdown(context.Background()) })
	actual := broker.client.Options()
	if broker.channel != "nocobase:realtime:shared" || broker.setupTimeout != 300*time.Millisecond ||
		actual.Network != "unix" || actual.Addr != "/tmp/redis.sock" || actual.Username != "realtime" || actual.Password != "password" || actual.DB != 2 {
		t.Fatal("parsed Redis options were not applied")
	}
}

func TestParseConfigErrors(t *testing.T) {
	const secret = "private-config-sentinel"
	for _, tc := range []struct {
		value any
		path  string
	}{
		{[]any{}, "realtime"},
		{map[string]any{"redis": secret, "adapter": secret, "broker": map[string]any{"adapter": "inMemory"}}, "realtime.redis"},
		{map[string]any{"broker": nil}, "realtime.broker"},
		{map[string]any{"broker": map[string]any{}}, "realtime.broker.adapter"},
		{map[string]any{"broker": map[string]any{"adapter": " "}}, "realtime.broker.adapter"},
		{map[string]any{"broker": map[string]any{"adapter": "redis", "namespace": nil}}, "realtime.broker.namespace"},
		{map[string]any{"namespace": " "}, "realtime.namespace"},
		{map[string]any{"limits": map[string]any{"maxMessageBytes": MaxMessageBytes + 1}}, "realtime.limits.maxMessageBytes"},
		{map[string]any{"limits": map[string]any{"maxConnections": 2.5}}, "realtime.limits.maxConnections"},
		{map[string]any{"sessionCheckIntervalMs": -2}, "realtime.sessionCheckIntervalMs"},
	} {
		_, err := ParseConfig(tc.value, "app")
		if err == nil || !strings.Contains(err.Error(), tc.path) || strings.Contains(err.Error(), secret) {
			t.Fatalf("expected a sanitized error for %s, got %v", tc.path, err)
		}
	}
	for _, tc := range []struct {
		options map[string]any
		path    string
	}{
		{map[string]any{"url": "https://:" + secret + "@invalid"}, "realtime.broker.url"},
		{map[string]any{"connection": nil}, "realtime.broker.connection"},
		{map[string]any{"connection": map[string]any{"port": 65536}}, "realtime.broker.connection.port"},
		{map[string]any{"setupTimeoutMs": 0}, "realtime.broker.setupTimeoutMs"},
	} {
		cfg := Config{Adapter: AdapterRedis, Options: Options{Namespace: "app"}, BrokerOptions: tc.options}
		_, err := cfg.NewRedisBroker()
		if err == nil || !strings.Contains(err.Error(), tc.path) || strings.Contains(err.Error(), secret) {
			t.Fatalf("expected a sanitized error for %s, got %v", tc.path, err)
		}
	}
}
