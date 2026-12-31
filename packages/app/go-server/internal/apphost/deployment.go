package apphost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"nocobase.local/server/internal/config"
)

const (
	InProcess       = "in-process"
	Process         = "process"
	ExternalService = "external-service"
)

var (
	appIDPattern    = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	tokenPattern    = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
	checksumPattern = regexp.MustCompile(`^[a-fA-F0-9]{64}$`)
	errNotFound     = errors.New("app not found")
	errStopped      = errors.New("app is stopped")
	errCapacity     = errors.New("APP_CAPACITY_EXCEEDED")
	errDraining     = errors.New("HOST_DRAINING")
)

type Scope struct {
	ID            string         `json:"id"`
	Backend       string         `json:"backend,omitempty"`
	BackendConfig map[string]any `json:"backendConfig,omitempty"`
	Secret        map[string]any `json:"secret,omitempty"`
}

type Image struct {
	Ref      string `json:"ref"`
	Digest   string `json:"digest"`
	Platform string `json:"platform"`
}

type FileConfig struct {
	Provider string  `json:"provider"`
	Path     string  `json:"path,omitempty"`
	Content  *string `json:"content,omitempty"`
	Revision string  `json:"revision,omitempty"`

	extension string
}

type Deployment struct {
	ID            string            `json:"id"`
	AppID         string            `json:"appId"`
	OperationID   string            `json:"operationId,omitempty"`
	Artifact      Artifact          `json:"artifact"`
	DesiredState  string            `json:"desiredState"`
	Backend       string            `json:"backend"`
	Scope         *Scope            `json:"scope,omitempty"`
	BackendConfig map[string]any    `json:"backendConfig,omitempty"`
	Images        []Image           `json:"images,omitempty"`
	Hostname      string            `json:"hostname,omitempty"`
	BasePath      string            `json:"basePath,omitempty"`
	Activation    string            `json:"activation,omitempty"`
	IdleStop      *int              `json:"idleStopMs,omitempty"`
	DormantAfter  int               `json:"dormantAfterMs,omitempty"`
	RetryCapacity bool              `json:"retryCapacity,omitempty"`
	Config        *FileConfig       `json:"config,omitempty"`
	Env           map[string]string `json:"env,omitempty"`
}

type DeploymentSet struct {
	Revision         int64        `json:"revision"`
	Deployments      []Deployment `json:"deployments"`
	Scope            *Scope       `json:"scope,omitempty"`
	Partial          bool         `json:"partial,omitempty"`
	RotationRecovery bool         `json:"rotationRecovery,omitempty"`
}

type Definition struct {
	ID          string `json:"id"`
	Name        string `json:"appName"`
	BasePath    string `json:"basePath"`
	Hostname    string `json:"hostname,omitempty"`
	Backend     string `json:"backend"`
	Enabled     bool   `json:"enabled"`
	Version     string `json:"desiredVersion"`
	Root        string `json:"rootDir"`
	Storage     string `json:"dataDir"`
	ConfigPath  string `json:"configPath"`
	ClientDir   string `json:"clientDir,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
	ConfigCode  string `json:"configVersion,omitempty"`
	Tier        string `json:"tier"`
	codeDir     string
	idle        *int
	dormant     int
}

func validToken(s string) bool { return tokenPattern.MatchString(s) && s != "." && s != ".." }

func (d *Deployment) validate(backends map[string]ServiceBackend) error {
	if !appIDPattern.MatchString(d.AppID) || d.ID == "" {
		return fmt.Errorf("invalid deployment identity")
	}
	if d.DesiredState != "running" && d.DesiredState != "stopped" {
		return fmt.Errorf("invalid desiredState for %s", d.AppID)
	}
	if d.Activation != "" && d.Activation != "lazy" && d.Activation != "eager" {
		return fmt.Errorf("invalid activation for %s", d.AppID)
	}
	if d.IdleStop != nil && *d.IdleStop < 0 || d.DormantAfter < 0 {
		return fmt.Errorf("invalid idle policy for %s", d.AppID)
	}
	if d.OperationID != "" && !validToken(d.OperationID) {
		return fmt.Errorf("invalid operationId")
	}
	if d.Hostname != "" {
		if strings.ContainsAny(d.Hostname, "/:?#@ \\%") || strings.TrimSpace(d.Hostname) != d.Hostname {
			return fmt.Errorf("invalid hostname")
		}
		if u, err := url.Parse("http://" + d.Hostname); err != nil || u.Hostname() != d.Hostname {
			return fmt.Errorf("invalid hostname")
		}
		d.Hostname = strings.ToLower(d.Hostname)
	}
	if d.BasePath != "" {
		d.BasePath = strings.TrimRight(d.BasePath, "/")
		if !strings.HasPrefix(d.BasePath, "/") || path.Clean(d.BasePath) != d.BasePath || strings.ContainsAny(d.BasePath, "?#%\\") || strings.HasPrefix(d.BasePath, "/__") {
			return fmt.Errorf("invalid basePath")
		}
	}
	if d.Hostname != "" && d.BasePath != "" {
		return fmt.Errorf("hostname and basePath are mutually exclusive")
	}
	if d.Config != nil {
		cfg := d.Config
		if cfg.Provider != "file" || cfg.Path != "" && (!filepath.IsAbs(cfg.Path) || cfg.Content != nil) || cfg.Revision != "" && !validToken(cfg.Revision) {
			return fmt.Errorf("invalid file configuration")
		}
	}
	if d.Scope != nil && (!validToken(d.Scope.ID) || d.Scope.ID == unscoped) {
		return fmt.Errorf("invalid scope ID")
	}
	if d.Backend == "" {
		d.Backend = InProcess
	}
	switch d.Backend {
	case InProcess, Process:
		if d.Scope != nil && (d.Scope.Backend != "" && d.Scope.Backend != d.Backend || len(d.Scope.Secret) > 0 || len(d.Scope.BackendConfig) > 0) || len(d.BackendConfig) > 0 {
			return fmt.Errorf("invalid native backend scope for %s", d.AppID)
		}
		if d.Artifact.AppID != d.AppID {
			return fmt.Errorf("ARTIFACT_APP_MISMATCH")
		}
		return d.Artifact.validate()
	case ExternalService:
		if d.Scope == nil || backends[d.Scope.Backend] == nil {
			return fmt.Errorf("unknown external-service backend")
		}
		return nil
	default:
		return fmt.Errorf("unsupported backend %q", d.Backend)
	}
}

func (c Config) readDefinition(id, root string) (Definition, error) {
	var manifest struct {
		Version string `json:"version"`
		App     struct {
			Version        string `json:"version"`
			Enabled        *bool  `json:"enabled"`
			Backend        string `json:"backend"`
			Isolation      string `json:"isolation"`
			ConfigVersion  string `json:"configVersion"`
			Tier           string `json:"tier"`
			ResourcePolicy struct {
				IdleTTL *int `json:"idleTtlMs"`
			} `json:"resourcePolicy"`
		} `json:"app"`
	}
	var found bool
	for _, file := range []string{"package.json", "dist/package.json"} {
		data, err := os.ReadFile(filepath.Join(root, file))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return Definition{}, err
		}
		if err := json.Unmarshal(data, &manifest); err != nil {
			return Definition{}, fmt.Errorf("invalid manifest in %s: %w", root, err)
		}
		found = true
		break
	}
	if !found {
		return Definition{}, fmt.Errorf("%w: no package manifest in %s", errNotFound, root)
	}
	def := c.definition(id, root)
	// Native releases carry the stock application's distribution metadata. Its executable
	// is never invoked from an artifact; the host provides the Go runtime itself.
	if !regular(filepath.Join(def.codeDir, "config-manifest.json")) && !regular(filepath.Join(def.codeDir, "nocobase")) {
		return Definition{}, fmt.Errorf("%w: no native application distribution in %s", errNotFound, root)
	}
	def.Version = manifest.App.Version
	if def.Version == "" {
		def.Version = manifest.Version
	}
	if def.Version == "" {
		def.Version = "local"
	}
	def.Enabled = manifest.App.Enabled == nil || *manifest.App.Enabled
	def.Backend = manifest.App.Backend
	if def.Backend == "" {
		def.Backend = manifest.App.Isolation
	}
	if def.Backend == "" {
		def.Backend = InProcess
	}
	def.Tier = manifest.App.Tier
	if def.Tier == "" {
		def.Tier = "warm"
	}
	def.ConfigCode = manifest.App.ConfigVersion
	if def.ConfigCode == "" {
		def.ConfigCode = "v1"
	}
	def.idle = manifest.App.ResourcePolicy.IdleTTL
	return def, nil
}

func (c Config) definition(id, root string) Definition {
	volume := filepath.Join(c.VolumesDir, id)
	code := filepath.Join(root, "dist")
	return Definition{ID: id, Name: id, BasePath: "/" + id, Root: root, Storage: filepath.Join(volume, "storage"), ConfigPath: filepath.Join(volume, "config"), ClientDir: filepath.Join(code, "client"), codeDir: code, Enabled: true, Tier: "warm"}
}

func regular(file string) bool {
	info, err := os.Stat(file)
	return err == nil && info.Mode().IsRegular()
}

func prepareNative(d Definition, spec Deployment) (config.Options, error) {
	if err := os.MkdirAll(d.Storage, 0700); err != nil {
		return config.Options{}, err
	}
	file := d.ConfigPath
	if d.ConfigPath == filepath.Join(filepath.Dir(d.Storage), "config") {
		resolved, err := findConfig(file)
		if err != nil {
			return config.Options{}, err
		}
		file = resolved
	}
	if file == "" {
		// Hosted apps ignore a release-root config by default. Use an isolated empty file
		// to preserve config.Load's required-file semantics for explicit paths.
		file = filepath.Join(filepath.Dir(d.Storage), ".host-default.yml")
		if !regular(file) {
			if err := atomicWrite(file, []byte("{}\n")); err != nil {
				return config.Options{}, err
			}
		}
	}
	baseEnv := map[string]string{}
	if v, ok := os.LookupEnv("NODE_ENV"); ok {
		baseEnv["NODE_ENV"] = v
	}
	return config.Options{Root: d.Root, CodeDir: d.codeDir, ClientDir: d.ClientDir, StorageDir: d.Storage, ConfigPath: file, BasePath: &d.BasePath, BaseEnv: baseEnv, Env: spec.Env}, nil
}

func hostName(header string) string {
	if host, _, err := net.SplitHostPort(header); err == nil {
		header = host
	}
	return strings.ToLower(header)
}

func readJSON(file string, target any) error {
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, target)
}

func atomicWrite(file string, data []byte) error {
	dir := filepath.Dir(file)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	staged, err := os.CreateTemp(dir, ".host-write-")
	if err != nil {
		return err
	}
	defer os.Remove(staged.Name())
	_, writeErr := staged.Write(data)
	if err := errors.Join(writeErr, staged.Sync(), staged.Close()); err != nil {
		return err
	}
	return os.Rename(staged.Name(), file)
}

func requestContext(parent, runtime context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(runtime, cancel)
	return ctx, func() { stop(); cancel() }
}
