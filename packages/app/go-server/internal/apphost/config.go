package apphost

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"go.yaml.in/yaml/v3"
)

type Config struct {
	Mode   string `yaml:"mode"`
	Server struct {
		Host string `yaml:"host"`
		Port int    `yaml:"port"`
	} `yaml:"server"`
	RevisionsDir        string `yaml:"appRevisionsDir"`
	VolumesDir          string `yaml:"appVolumesDir"`
	ControlDir          string `yaml:"controlDir"`
	ControlSocket       string `yaml:"controlSocket"`
	MaxActiveApps       int    `yaml:"maxActiveApps"`
	EvictIdleOnCapacity bool   `yaml:"evictIdleOnCapacity"`
	IdleTTL             int    `yaml:"idleTtlMs"`
	EvictionInterval    int    `yaml:"evictionIntervalMs"`
	ActivationHold      int    `yaml:"activationHoldMs"`
	ActivationWait      int    `yaml:"activationWaitMs"`
	MemoryBudget        struct {
		StartupTimeout   int `yaml:"startupTimeoutMs"`
		MaxPendingStarts int `yaml:"maxPendingStarts"`
	} `yaml:"memoryBudget"`
	Artifact struct {
		Driver   string `yaml:"driver"`
		Location string `yaml:"location"`
	} `yaml:"artifact"`
	ArtifactWorker struct {
		Timeout int `yaml:"timeoutMs"`
	} `yaml:"artifactWorker"`
	ArtifactRead struct {
		Timeout     int `yaml:"timeoutMs"`
		IdleTimeout int `yaml:"idleTimeoutMs"`
	} `yaml:"artifactRead"`
}

func LoadConfig(root, explicit string) (Config, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return Config{}, err
	}
	var c Config
	c.Mode, c.Server.Host, c.Server.Port = "standalone", "127.0.0.1", 3000
	c.RevisionsDir, c.VolumesDir = "storage/apps/revisions", "storage/apps/volumes"
	c.Artifact.Driver, c.Artifact.Location = "fs", "storage/apps/artifacts"
	c.IdleTTL, c.EvictionInterval = 300000, 60000
	c.ActivationHold, c.ActivationWait = 1500, 60000
	c.EvictIdleOnCapacity = true
	c.MemoryBudget.StartupTimeout, c.MemoryBudget.MaxPendingStarts = 120000, 32
	c.ArtifactWorker.Timeout, c.ArtifactRead.Timeout, c.ArtifactRead.IdleTimeout = 120000, 600000, 60000
	if explicit == "" {
		explicit = os.Getenv("APP_HOST_CONFIG_PATH")
	}
	base := explicit
	if base == "" {
		base = "config"
	}
	base = absolute(root, base)
	file, err := findConfig(base)
	if err != nil {
		return c, err
	}
	if file == "" && explicit != "" {
		return c, fmt.Errorf("host configuration %s does not exist", base)
	}
	if file != "" {
		contents, err := os.ReadFile(file)
		if err != nil {
			return c, err
		}
		envelope := struct {
			Host *Config `yaml:"host"`
		}{Host: &c}
		if err := yaml.Unmarshal(contents, &envelope); err != nil {
			return c, fmt.Errorf("host configuration %s: %w", file, err)
		}
	}
	for _, item := range []struct {
		name   string
		target *string
	}{
		{"APP_HOST_MODE", &c.Mode}, {"APP_HOST_BIND", &c.Server.Host}, {"APP_REVISIONS_DIR", &c.RevisionsDir},
		{"APP_VOLUMES_DIR", &c.VolumesDir}, {"APP_HOST_CONTROL_DIR", &c.ControlDir}, {"APP_HOST_CONTROL_SOCKET", &c.ControlSocket},
		{"APP_HOST_ARTIFACT_DRIVER", &c.Artifact.Driver}, {"APP_HOST_ARTIFACT_LOCATION", &c.Artifact.Location},
	} {
		if v, ok := os.LookupEnv(item.name); ok {
			*item.target = v
		}
	}
	for _, item := range []struct {
		name   string
		target *int
	}{
		{"APP_HOST_PORT", &c.Server.Port}, {"PORT", &c.Server.Port}, {"MAX_ACTIVE_APPS", &c.MaxActiveApps},
		{"APP_IDLE_TTL_MS", &c.IdleTTL}, {"APP_EVICTION_INTERVAL_MS", &c.EvictionInterval},
	} {
		if v, ok := os.LookupEnv(item.name); ok {
			n, err := strconv.Atoi(v)
			if err != nil {
				return c, fmt.Errorf("%s requires an integer", item.name)
			}
			*item.target = n
		}
	}
	if v, ok := os.LookupEnv("APP_EVICT_IDLE_ON_CAPACITY"); ok {
		c.EvictIdleOnCapacity, err = strconv.ParseBool(v)
		if err != nil {
			return c, fmt.Errorf("APP_EVICT_IDLE_ON_CAPACITY requires a boolean")
		}
	}
	c.RevisionsDir, c.VolumesDir = absolute(root, c.RevisionsDir), absolute(root, c.VolumesDir)
	c.Artifact.Location = absolute(root, c.Artifact.Location)
	if c.ControlDir == "" {
		c.ControlDir = filepath.Join(filepath.Dir(c.RevisionsDir), "control")
	}
	c.ControlDir = absolute(root, c.ControlDir)
	if c.ControlSocket == "" {
		c.ControlSocket = filepath.Join(c.ControlDir, "host.sock")
	}
	c.ControlSocket = absolute(root, c.ControlSocket)
	return c, c.validate()
}

func (c Config) validate() error {
	if c.Mode != "standalone" && c.Mode != "managed" {
		return fmt.Errorf("unknown host mode %q", c.Mode)
	}
	if c.Server.Port < 0 || c.Server.Port > 65535 || c.Server.Host == "" {
		return fmt.Errorf("invalid host listener")
	}
	for name, v := range map[string]int{"maxActiveApps": c.MaxActiveApps, "idleTtlMs": c.IdleTTL, "evictionIntervalMs": c.EvictionInterval, "activationHoldMs": c.ActivationHold, "activationWaitMs": c.ActivationWait} {
		if v < 0 || v > 2147483647 {
			return fmt.Errorf("invalid host.%s", name)
		}
	}
	for name, v := range map[string]int{"memoryBudget.startupTimeoutMs": c.MemoryBudget.StartupTimeout, "memoryBudget.maxPendingStarts": c.MemoryBudget.MaxPendingStarts, "artifactWorker.timeoutMs": c.ArtifactWorker.Timeout, "artifactRead.timeoutMs": c.ArtifactRead.Timeout, "artifactRead.idleTimeoutMs": c.ArtifactRead.IdleTimeout} {
		if v < 1 || v > 2147483647 {
			return fmt.Errorf("invalid host.%s", name)
		}
	}
	return nil
}

func (c Config) Address() string       { return net.JoinHostPort(c.Server.Host, strconv.Itoa(c.Server.Port)) }
func milliseconds(n int) time.Duration { return time.Duration(n) * time.Millisecond }
func absolute(root, value string) string {
	if filepath.IsAbs(value) {
		return filepath.Clean(value)
	}
	return filepath.Join(root, value)
}

func findConfig(base string) (string, error) {
	paths := []string{base}
	if filepath.Ext(base) == "" {
		paths = []string{base + ".yml", base + ".yaml", base + ".json"}
	}
	for _, name := range paths {
		info, err := os.Stat(name)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("%s is not a configuration file", name)
		}
		return name, nil
	}
	return "", nil
}
