package config

import "testing"

func TestJobBackendNamesExcludeDeploymentOptions(t *testing.T) {
	raw := map[string]any{"jobs": map[string]any{
		"default": "local",
		"backends": map[string]any{
			"local":   map[string]any{"adapter": "sqlite"},
			"named":   map[string]any{"redis": map[string]any{"password": "private-option"}},
			"invalid": "not a backend",
		},
	}}
	cfg := Config{settings: newSettingLayers(raw, raw, raw, nil, appManifest{})}
	if cfg.Setting("jobs.default").Value != "local" {
		t.Fatal("the default backend was lost")
	}
	if value, exists := cfg.Setting("jobs.backends.named").Value.(map[string]any); !exists || len(value) != 0 {
		t.Fatalf("named backend metadata was not projected correctly: %v", value)
	}
	if cfg.Setting("jobs.backends.named.redis.password").Value != nil || cfg.Setting("jobs.backends.invalid").Value != nil {
		t.Fatal("the projection contains a backend configuration or invalid backend")
	}
}
