package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

var Version = "0.1.0"

const Product = "nocobase-runner"
const protocolVersion = "18"

var namePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)
var envPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
var safeChars = regexp.MustCompile(`[^A-Za-z0-9._-]`)
var leadingDots = regexp.MustCompile(`^\.+`)
var toolKinds = strings.Fields("claude codex opencode pi antigravity dsh copilot cursor qwen kimi codebuddy qoder goose auggie droid kilo cline amp vibe command-code gemini trae")

// Plugin is an operator-installed executable implementing the runner's JSON-lines protocol.
// Its path, arguments, supported models and inherited environment are chosen locally.
type Plugin struct {
	Path    string   `json:"path"`
	Args    []string `json:"args,omitempty"`
	Version string   `json:"version,omitempty"`
	Models  []string `json:"models,omitempty"`
	PassEnv []string `json:"passEnv,omitempty"`
}

type Settings struct {
	Name            string            `json:"name,omitempty"`
	Slots           int               `json:"slots,omitempty"`
	Trusted         bool              `json:"trusted,omitempty"`
	AllowSkills     bool              `json:"allowSkills,omitempty"`
	AllowBuildJobs  bool              `json:"allowBuildJobs,omitempty"`
	AllowCheckout   bool              `json:"allowCheckout,omitempty"`
	AllowLocalRepos bool              `json:"allowLocalRepos,omitempty"`
	AllowMounts     bool              `json:"allowMounts,omitempty"`
	UpdateApp       string            `json:"updateApp,omitempty"`
	Plugins         map[string]Plugin `json:"plugins,omitempty"`
}

type App struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type Registration struct {
	Key          string            `json:"key"`
	App          App               `json:"app"`
	Server       string            `json:"server"`
	RunnerID     string            `json:"runnerId"`
	EnabledTools []string          `json:"enabledTools"`
	HeartbeatMS  int               `json:"heartbeatIntervalMs"`
	PollMS       int               `json:"pollTimeoutMs"`
	LeaseMS      int               `json:"leaseRenewMs"`
	Slots        int               `json:"slots"`
	ToolSlots    map[string]int    `json:"toolSlots,omitempty"`
	CLI          map[string]string `json:"cli"`
	Variables    map[string]string `json:"variables"`
	RegisteredAt string            `json:"registeredAt"`
	Revoked      *Revocation       `json:"revoked,omitempty"`
}

type Revocation struct {
	At     string `json:"at"`
	Reason string `json:"reason"`
}
type credential struct {
	RunnerKey string `json:"runnerKey"`
}
type connection struct {
	Registration
	credential
}

type Store struct{ Home, Work string }

func DefaultStore() (Store, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Store{}, err
	}
	state := os.Getenv("NOCOBASE_RUNNER_HOME")
	work := os.Getenv("NOCOBASE_RUNNER_WORK_ROOT")
	if work == "" {
		work = filepath.Join(home, ".nocobase-runner-work")
		if state != "" {
			work = filepath.Clean(state) + "-work"
		}
	}
	if state == "" {
		state = filepath.Join(home, ".nocobase-runner")
	}
	return NewStore(state, work)
}

func NewStore(home, work string) (Store, error) {
	home, err := filepath.Abs(home)
	if err != nil {
		return Store{}, err
	}
	work, err = filepath.Abs(work)
	if err != nil {
		return Store{}, err
	}
	if within(home, work) || within(work, home) {
		return Store{}, errors.New("runner state and work directories must be separate")
	}
	return Store{Home: home, Work: work}, nil
}

func within(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func (s Store) Settings() (Settings, error) {
	var settings Settings
	err := readJSON(filepath.Join(s.Home, "settings.json"), &settings)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return settings, err
	}
	if settings.Name == "" {
		name, _ := os.Hostname()
		settings.Name = strings.TrimSuffix(name, ".local")
	}
	if settings.Slots == 0 {
		settings.Slots = 3
	}
	return settings, settings.validate()
}

func (s Store) SaveSettings(settings Settings) error {
	if err := settings.validate(); err != nil {
		return err
	}
	return writeJSON(filepath.Join(s.Home, "settings.json"), settings)
}

func (s Settings) validate() error {
	if s.Slots < 1 || s.Slots > 100 || len(s.Name) > 200 {
		return errors.New("runner name must be at most 200 characters and slots must be between 1 and 100")
	}
	for kind, plugin := range s.Plugins {
		if !slices.Contains(toolKinds, kind) || !filepath.IsAbs(plugin.Path) {
			return fmt.Errorf("plugin %q needs a supported tool kind and an absolute executable path", kind)
		}
		for _, name := range plugin.PassEnv {
			if !envPattern.MatchString(name) || reservedEnv(name) {
				return fmt.Errorf("plugin %q requests a reserved or invalid environment name", kind)
			}
		}
	}
	return nil
}

func (s Store) Registrations() ([]Registration, error) {
	path := filepath.Join(s.Home, "apps")
	files, err := os.ReadDir(path)
	if errors.Is(err, os.ErrNotExist) {
		return []Registration{}, nil
	}
	if err != nil {
		return nil, err
	}
	result := make([]Registration, 0, len(files))
	for _, file := range files {
		if file.IsDir() || !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		var registration Registration
		if err := readJSON(filepath.Join(path, file.Name()), &registration); err != nil {
			return nil, err
		}
		if registration.Key+".json" != file.Name() || registration.Key != safeName(registration.Key) || registration.RunnerID == "" {
			return nil, fmt.Errorf("invalid runner registration in %s", file.Name())
		}
		result = append(result, registration)
	}
	return result, nil
}

func (s Store) SelectRegistrations(key, server string) ([]Registration, error) {
	if key != "" && server != "" {
		return nil, errors.New("choose either --app or --server")
	}
	if server != "" {
		address, err := parseServer(server)
		if err != nil {
			return nil, err
		}
		server = address.String()
	}
	registrations, err := s.Registrations()
	if err != nil {
		return nil, err
	}
	registrations = slices.DeleteFunc(registrations, func(r Registration) bool {
		return (key != "" && r.Key != key) || (server != "" && r.Server != server)
	})
	if len(registrations) == 0 {
		return nil, errors.New("no matching application registrations")
	}
	return registrations, nil
}

func (s Store) currentRegistration(key, runnerID string) (Registration, error) {
	var r Registration
	err := readJSON(filepath.Join(s.Home, "apps", key+".json"), &r)
	if err == nil && (r.Key != key || r.RunnerID != runnerID || r.Revoked != nil) {
		err = errReleased
	}
	return r, err
}

func (s Store) saveRegistration(r Registration) error {
	return writeJSON(filepath.Join(s.Home, "apps", r.Key+".json"), r)
}

func (s Store) connect(r Registration) (connection, error) {
	var c credential
	path := filepath.Join(s.Home, "credentials", r.Key+".json")
	info, err := os.Lstat(path)
	if err != nil {
		return connection{}, err
	}
	if !info.Mode().IsRegular() || (os.PathSeparator == '/' && info.Mode().Perm()&0077 != 0) {
		return connection{}, fmt.Errorf("runner credential file must be private: %s", path)
	}
	if err := readJSON(path, &c); err != nil {
		return connection{}, err
	}
	if c.RunnerKey == "" {
		return connection{}, fmt.Errorf("registration %q has no runner key", r.Key)
	}
	return connection{Registration: r, credential: c}, nil
}

func (s Store) Remove(key string) error {
	if key == "" || key != safeName(key) {
		return errors.New("invalid app key")
	}
	if err := os.Remove(filepath.Join(s.Home, "apps", key+".json")); err != nil {
		return err
	}
	err := os.Remove(filepath.Join(s.Home, "credentials", key+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s Store) SetVariable(key, name string, value *string) error {
	if !envPattern.MatchString(name) || reservedEnv(name) || (value != nil && strings.ContainsRune(*value, 0)) {
		return errors.New("invalid or reserved environment variable")
	}
	registrations, err := s.Registrations()
	if err != nil {
		return err
	}
	for _, app := range registrations {
		if app.Key != key {
			continue
		}
		if app.Variables == nil {
			app.Variables = map[string]string{}
		}
		if value == nil {
			delete(app.Variables, name)
		} else {
			app.Variables[name] = *value
		}
		return s.saveRegistration(app)
	}
	return fmt.Errorf("unknown registration %q", key)
}

func safeName(value string) string {
	value = leadingDots.ReplaceAllString(safeChars.ReplaceAllString(value, "_"), "_")
	if value == "" {
		return "_"
	}
	return value[:min(len(value), 120)]
}

func parseServer(value string) (*url.URL, error) {
	value = strings.TrimSpace(value)
	if !strings.Contains(value, "://") {
		value = "http://" + value
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, errors.New("invalid application server URL")
	}
	ip := net.ParseIP(parsed.Hostname())
	if parsed.Scheme == "http" && !strings.EqualFold(parsed.Hostname(), "localhost") && (ip == nil || !ip.IsLoopback()) {
		return nil, errors.New("application server requires HTTPS outside loopback")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	parsed.RawPath = strings.TrimRight(parsed.RawPath, "/")
	return parsed, nil
}

func readJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err = json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("invalid JSON in %s", path)
	}
	return nil
}

func privateDir(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", path)
	}
	if os.PathSeparator == '/' && info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("runner directory must be private: %s", path)
	}
	return nil
}

func writeJSON(path string, v any) error {
	parent := filepath.Dir(path)
	if err := privateDir(parent); err != nil {
		return err
	}
	f, err := os.CreateTemp(parent, ".runner-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(v)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func stamp() string { return time.Now().UTC().Format(time.RFC3339Nano) }
