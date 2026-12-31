package cliclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

const runCredentialsEnv = "AGENT_RUN_CREDENTIALS"
const runTokenHeader = "X-Nocobase-Run-Token"
const clientHeader = "X-Nocobase-Client"

type session struct {
	server                                                                 *url.URL
	manifestPath, key, source, profile, kind, keyID, keyName, agentSession string
	cacheKey                                                               string
}

func (s *session) headers() http.Header {
	header := make(http.Header)
	header.Set(clientHeader, "cli")
	switch s.kind {
	case "run":
		header.Set(runTokenHeader, s.key)
	case "session":
		header.Set("Authorization", "Bearer "+s.key)
	default:
		header.Set("X-API-Key", s.key)
	}
	if s.agentSession != "" {
		header.Set("X-Nb-Agent-Session", s.agentSession)
	}
	return header
}

type authRecord struct {
	Kind    string `json:"kind"`
	Storage string `json:"storage"`
	Key     string `json:"key,omitempty"`
}

type profileRecord struct {
	Server  string     `json:"server"`
	Auth    authRecord `json:"auth"`
	KeyID   string     `json:"keyId,omitempty"`
	KeyName string     `json:"keyName,omitempty"`
}

type profileConfig struct {
	Current  string                   `json:"current,omitempty"`
	Profiles map[string]profileRecord `json:"profiles"`
}

func (c *client) resolveHome() {
	if c.Home == "" {
		c.Home, _ = c.LookupEnv(c.HomeEnv)
	}
	if c.Home == "" {
		if home, err := os.UserHomeDir(); err == nil {
			c.Home = filepath.Join(home, c.StateDir)
		}
	}
	if c.Home != "" {
		c.Home = c.localPath(c.Home)
	}
}

func (c *client) localPath(name string) string {
	if filepath.IsAbs(name) {
		return filepath.Clean(name)
	}
	return filepath.Join(c.Cwd, name)
}

func (c *client) env(name string) string {
	value, _ := c.LookupEnv(c.EnvPrefix + "_" + name)
	return strings.TrimSpace(value)
}

func normalizeServer(value string) (*url.URL, *failure) {
	if !strings.Contains(value, "://") {
		value = "http://" + value
	}
	server, err := url.Parse(strings.TrimRight(value, "/"))
	if err != nil || server.Hostname() == "" || (server.Scheme != "http" && server.Scheme != "https") || server.User != nil || server.RawQuery != "" || server.ForceQuery || server.Fragment != "" {
		return nil, usage("Not a valid HTTP server URL.")
	}
	return server, nil
}

func serverPath(server *url.URL, route string) string {
	return strings.TrimRight(server.EscapedPath(), "/") + "/" + strings.TrimLeft(route, "/")
}

func requestURL(server *url.URL, route string, outside bool) (*url.URL, *failure) {
	base := *server
	base.Path = strings.TrimRight(base.Path, "/") + "/"
	if base.RawPath != "" {
		base.RawPath = strings.TrimRight(base.RawPath, "/") + "/"
	}
	target, err := base.Parse(route)
	if err != nil || target.Hostname() == "" || target.User != nil || target.Fragment != "" || (target.Scheme != "http" && target.Scheme != "https") {
		return nil, fail("INVALID_REQUEST", "The server supplied an invalid request URL.", exitValidation)
	}
	if !outside && !sameOrigin(server, target) {
		return nil, fail("INVALID_REQUEST", "The server supplied a command URL on another origin.", exitValidation)
	}
	return target, nil
}

func sameOrigin(a, b *url.URL) bool {
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		if u.Scheme == "https" {
			return "443"
		}
		return "80"
	}
	return a.Scheme == b.Scheme && strings.EqualFold(a.Hostname(), b.Hostname()) && port(a) == port(b)
}

func (c *client) profileConfig() (profileConfig, *failure) {
	stored := profileConfig{Profiles: make(map[string]profileRecord)}
	if c.Home == "" {
		return stored, nil
	}
	file := filepath.Join(c.Home, "config.json")
	raw, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return stored, nil
	}
	if err != nil {
		return stored, fail("INVALID_USAGE", "Could not read CLI profiles: "+err.Error(), exitAuth)
	}
	if err := json.Unmarshal(raw, &stored); err != nil {
		return stored, fail("INVALID_USAGE", "The CLI profile configuration is invalid.", exitAuth)
	}
	if len(stored.Profiles) == 0 {
		var legacy profileRecord
		if json.Unmarshal(raw, &legacy) == nil && legacy.Server != "" && legacy.Auth.Storage != "" {
			stored.Current = "default"
			stored.Profiles = map[string]profileRecord{"default": legacy}
		}
	}
	if stored.Profiles == nil {
		stored.Profiles = make(map[string]profileRecord)
	}
	return stored, nil
}

func (c *client) selectedProfile(stored profileConfig) string {
	for _, name := range []string{c.flags.profile, c.env("PROFILE"), stored.Current} {
		if name != "" {
			return name
		}
	}
	return "default"
}

var profileName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func (c *client) currentSession() (*session, *failure) {
	if id, active := c.LookupEnv(c.EnvPrefix + "_AGENT_SESSION"); active {
		profile, _ := c.LookupEnv(c.EnvPrefix + "_PROFILE")
		if id == "" || profile == "" || (c.flags.profile != "" && profile != c.flags.profile) {
			return nil, fail("INVALID_USAGE", "A session agent must use the bridge-selected profile and session.", exitAuth)
		}
		s, err := c.userSession(profile, true)
		if err != nil {
			return nil, err
		}
		if s == nil {
			return nil, fail("INVALID_USAGE", "The session profile is no longer signed in. Sign in again before continuing.", exitAuth)
		}
		s.agentSession = id
		return s, nil
	}
	if file, named := c.runCredentials(); file != "" {
		var record struct {
			Server, Token, RunID, ManifestURL string
			ExpiresAt                         *string
		}
		data, err := os.ReadFile(file)
		if err != nil || json.Unmarshal(data, &record) != nil || record.Token == "" || record.Server == "" || record.RunID == "" || record.ExpiresAt == nil {
			return nil, fail("INVALID_USAGE", "The run credentials file is unreadable or invalid.", exitAuth)
		}
		server, invalid := normalizeServer(record.Server)
		if invalid != nil {
			return nil, invalid
		}
		route := record.ManifestURL
		if route == "" {
			route = serverPath(server, c.ManifestPath)
		}
		return &session{server: server, key: record.Token, kind: "run", source: "run", manifestPath: route, cacheKey: "run-" + record.RunID}, nil
	} else if named {
		return nil, fail("INVALID_USAGE", "The agent run credentials file is gone: the run has ended.", exitAuth)
	}
	return c.userSession("", false)
}

func (c *client) runCredentials() (file string, named bool) {
	if path, _ := c.LookupEnv(runCredentialsEnv); path != "" {
		named = true
		if _, err := os.Stat(c.localPath(path)); !errors.Is(err, os.ErrNotExist) {
			return c.localPath(path), true
		}
	}
	for here := c.Cwd; here != ""; here = filepath.Dir(here) {
		candidate := filepath.Join(here, c.RunCredentialsFile)
		if _, err := os.Stat(candidate); !errors.Is(err, os.ErrNotExist) {
			return candidate, named
		}
		if filepath.Dir(here) == here {
			break
		}
	}
	return "", named
}

func (c *client) userSession(name string, only bool) (*session, *failure) {
	stored, err := c.profileConfig()
	if err != nil {
		return nil, err
	}
	if name == "" {
		name = c.selectedProfile(stored)
	}
	entry, known := stored.Profiles[name]
	address, key := entry.Server, entry.Auth.Key
	s := &session{profile: name, source: "profile", kind: entry.Auth.Kind, keyID: entry.KeyID, keyName: entry.KeyName, cacheKey: "user:" + name}
	if !only {
		if override := c.env("SERVER"); override != "" {
			address = override
		}
		if envKey := c.env("API_KEY"); envKey != "" {
			if address == "" {
				return nil, fail("INVALID_USAGE", c.EnvPrefix+"_API_KEY is set without a server: set "+c.EnvPrefix+"_SERVER too.", exitAuth)
			}
			key = envKey
			s = &session{source: "env", kind: "apiKey", cacheKey: "user:env"}
		}
	}
	if !known && s.source == "profile" {
		if !only && c.flags.profile != "" && len(stored.Profiles) > 0 {
			return nil, fail("INVALID_USAGE", fmt.Sprintf("There is no profile %s. `%s profile list` shows them.", name, c.Bin), exitAuth)
		}
		return nil, nil
	}
	if s.source == "profile" {
		if s.kind != "session" && s.kind != "apiKey" {
			return nil, fail("INVALID_USAGE", "The profile contains an invalid credential kind.", exitAuth)
		}
		if entry.Auth.Storage != "file" {
			key = c.secret(entry.Auth.Storage, name, "", false)
		}
		if key == "" {
			return nil, fail("INVALID_USAGE", "The credential for profile "+name+" could not be read. Sign in again.", exitAuth)
		}
	}
	server, invalid := normalizeServer(address)
	if invalid != nil {
		return nil, invalid
	}
	s.server, s.key, s.manifestPath = server, key, serverPath(server, c.ManifestPath)
	return s, nil
}

func writeAtomic(file string, value any) error {
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), ".cli-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	encoder := json.NewEncoder(tmp)
	encoder.SetIndent("", "  ")
	err = encoder.Encode(value)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), file)
}

func (c *client) storeKind() string {
	off, _ := c.LookupEnv(c.KeychainEnv)
	switch strings.ToLower(off) {
	case "off", "0", "false", "no":
		return ""
	}
	switch runtime.GOOS {
	case "darwin":
		return "keychain"
	case "linux":
		if socket, _ := c.LookupEnv("DBUS_SESSION_BUS_ADDRESS"); socket != "" {
			if _, err := exec.LookPath("secret-tool"); err == nil {
				return "secret-service"
			}
		}
	case "windows":
		return "credential-manager"
	}
	return ""
}

// The platform helpers use the same service/account pair as the branded CLI and keep keys out of process arguments.
func (c *client) secret(kind, profile, value string, remove bool) string {
	if kind == "" || kind != c.storeKind() {
		return ""
	}
	account := c.Home
	if profile != "default" {
		account += "#" + profile
	}
	ctx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
	defer cancel()
	if kind == "credential-manager" {
		return windowsSecret(c.KeychainService, account, value, remove)
	}
	var cmd *exec.Cmd
	switch kind {
	case "keychain":
		file := "/usr/bin/security"
		args := []string{"-s", c.KeychainService, "-a", account}
		switch {
		case remove:
			cmd = exec.CommandContext(ctx, file, append([]string{"delete-generic-password"}, args...)...)
		case value == "":
			cmd = exec.CommandContext(ctx, file, append([]string{"find-generic-password", "-w"}, args...)...)
		default:
			for _, part := range []string{c.KeychainService, account, value} {
				if strings.ContainsAny(part, "\"\\\r\n") {
					return ""
				}
			}
			cmd = exec.CommandContext(ctx, file, "-i")
			cmd.Stdin = strings.NewReader(fmt.Sprintf("add-generic-password -U -s \"%s\" -a \"%s\" -w \"%s\"\n", c.KeychainService, account, value))
		}
	case "secret-service":
		args := []string{"service", c.KeychainService, "account", account}
		switch {
		case remove:
			cmd = exec.CommandContext(ctx, "secret-tool", append([]string{"clear"}, args...)...)
		case value == "":
			cmd = exec.CommandContext(ctx, "secret-tool", append([]string{"lookup"}, args...)...)
		default:
			cmd = exec.CommandContext(ctx, "secret-tool", append([]string{"store", "--label=" + c.DisplayName + " CLI sign-in"}, args...)...)
			cmd.Stdin = strings.NewReader(value)
		}
	}
	output, err := cmd.Output()
	if err != nil || remove {
		return ""
	}
	if value != "" {
		return c.secret(kind, profile, "", false)
	}
	return strings.TrimSuffix(strings.TrimSuffix(string(output), "\n"), "\r")
}
