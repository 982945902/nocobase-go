package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadDatabaseSeedAutoRun(t *testing.T) {
	for _, tt := range []struct {
		name, settings string
		configured     bool
		autoRun        bool
	}{
		{"default", `{}`, false, false},
		{"connection", `{"connections":{"main":{"seeds":{"autoRun":false}}}}`, true, false},
		{"legacy precedence", `{"seeds":{"autoRun":true},"connections":{"main":{"seeds":{"autoRun":false}}}}`, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			writeFixture(t, root, "config.json", `{"database":`+tt.settings+`}`)
			cfg, err := Load(Options{Root: root, BaseEnv: map[string]string{}})
			if err != nil {
				t.Fatal(err)
			}
			got := cfg.Database.SeedsAutoRun
			if (got != nil) != tt.configured || got != nil && *got != tt.autoRun {
				t.Fatalf("unexpected default connection seed setting: %v", got)
			}
		})
	}
}

func TestLoadPreservesStructuredDatabaseSSL(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(`{
		"database": {"connections": {"main": {
			"dialect": "postgres", "ssl": {"serverName": "database.internal", "rejectUnauthorized": true}
		}}}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(Options{Root: root, BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	ssl, ok := cfg.Database.Connections["main"]["ssl"].(map[string]any)
	if !cfg.Database.SSL || !ok || ssl["serverName"] != "database.internal" || ssl["rejectUnauthorized"] != true {
		t.Fatal("structured TLS settings were not preserved")
	}
	cfg, err = Load(Options{Root: root, BaseEnv: map[string]string{"DB_SSL": "false"}})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Database.SSL || cfg.Database.Connections["main"]["ssl"] != false {
		t.Fatal("DB_SSL should override the configured TLS settings")
	}
}
