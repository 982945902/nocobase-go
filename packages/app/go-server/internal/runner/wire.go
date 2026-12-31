package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"time"
)

const runnerRoute = "/api/agents/runners"

var coreFeatures = []string{"strictSession", "input", "workspaceKey", "secrets", "outputBlocks"}

type fields = map[string]any

type apiClient struct {
	server *url.URL
	key    string
	http   *http.Client
}

type apiError struct {
	Status int
	Reason string
	Inputs []Input
}

func (e *apiError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("runner API HTTP %d (%s)", e.Status, e.Reason)
	}
	return fmt.Sprintf("runner API HTTP %d", e.Status)
}

func hasReason(err error, reasons ...string) bool {
	var response *apiError
	return errors.As(err, &response) && slices.Contains(reasons, response.Reason)
}

func transient(err error) bool {
	var response *apiError
	return err != nil && !errors.Is(err, context.Canceled) && (!errors.As(err, &response) || response.Status == 408 || response.Status == 429 || response.Status >= 500)
}

func newAPI(server, key string) (apiClient, error) {
	u, err := parseServer(server)
	if err != nil {
		return apiClient{}, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if u.Scheme == "http" {
		transport.Proxy = nil
	}
	httpClient := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return apiClient{server: u, key: key, http: httpClient}, nil
}

func (c apiClient) call(ctx context.Context, method, route string, value, out any) error {
	var buf bytes.Buffer
	if value != nil {
		if err := json.NewEncoder(&buf).Encode(value); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, c.server.String()+runnerRoute+route, &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-nocobase-protocol", protocolVersion)
	if c.key != "" {
		req.Header.Set("x-nocobase-runner-key", c.key)
	}
	result, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer result.Body.Close()
	const maxBody = 16 << 20
	decoder := json.NewDecoder(io.LimitReader(result.Body, maxBody+1))
	var envelope struct {
		Data  json.RawMessage `json:"data"`
		Error struct {
			Reason   string `json:"reason"`
			Metadata struct {
				Inputs []Input `json:"inputs"`
			} `json:"metadata"`
		} `json:"error"`
	}
	err = decoder.Decode(&envelope)
	if result.StatusCode < 200 || result.StatusCode >= 300 {
		return &apiError{Status: result.StatusCode, Reason: envelope.Error.Reason, Inputs: envelope.Error.Metadata.Inputs}
	}
	if err != nil || len(envelope.Data) == 0 || decoder.Decode(new(any)) != io.EOF {
		return errors.New("invalid runner API response")
	}
	if out != nil && json.Unmarshal(envelope.Data, out) != nil {
		return errors.New("invalid runner API data")
	}
	return nil
}

func (c apiClient) post(ctx context.Context, route string, body, out any) error {
	return c.call(ctx, http.MethodPost, route, body, out)
}

type toolReport struct {
	Kind          string        `json:"kind"`
	Version       string        `json:"version,omitempty"`
	Status        string        `json:"status"`
	Authenticated bool          `json:"authenticated"`
	Models        []modelReport `json:"models,omitempty"`
}

type modelReport struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (s Settings) report() []toolReport {
	tools := []toolReport{}
	if !s.Trusted {
		return tools
	}
	for _, kind := range toolKinds {
		plugin, ok := s.Plugins[kind]
		if !ok {
			continue
		}
		reported := toolReport{Kind: kind, Version: plugin.Version, Status: "notInstalled"}
		if info, err := os.Stat(plugin.Path); err == nil && info.Mode().IsRegular() && (runtime.GOOS == "windows" || info.Mode().Perm()&0111 != 0) {
			reported.Authenticated = true
			reported.Status = "ready"
			for _, id := range plugin.Models {
				reported.Models = append(reported.Models, modelReport{ID: id, Name: id})
			}
		}
		tools = append(tools, reported)
	}
	return tools
}

func (s Settings) advertisedFeatures() []string {
	if !s.Trusted {
		return []string{}
	}
	result := slices.Clone(coreFeatures)
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		result = append(result, "npmCredentials")
	}
	if s.AllowSkills {
		result = append(result, "skills")
	}
	if s.AllowMounts {
		result = append(result, "mounts")
	}
	if s.AllowCheckout {
		result = append(result, "checkout")
		if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
			result = append(result, "gitCredentials", "gitTools")
		}
	}
	if s.AllowBuildJobs {
		result = append(result, "jobs.build")
	}
	if (s.AllowCheckout || s.AllowBuildJobs) && (runtime.GOOS == "darwin" || runtime.GOOS == "linux") {
		result = append(result, "gitSsh")
	}
	return result
}

type RegisterOptions struct {
	Server, Token, Name string
	Force               bool
	CLI                 map[string]string
}

func (s Store) Register(ctx context.Context, settings Settings, opts RegisterOptions) (Registration, error) {
	if err := settings.validate(); err != nil {
		return Registration{}, err
	}
	if opts.Token == "" {
		return Registration{}, errors.New("registration token is required")
	}
	if opts.Name != "" {
		settings.Name = opts.Name
	}
	if settings.Name == "" || len(settings.Name) > 200 {
		return Registration{}, errors.New("runner name must contain 1 to 200 characters")
	}
	for name, path := range opts.CLI {
		if !namePattern.MatchString(name) || !filepath.IsAbs(path) {
			return Registration{}, errors.New("CLI overrides must use a valid command name and absolute path")
		}
	}
	api, err := newAPI(opts.Server, "")
	if err != nil {
		return Registration{}, err
	}
	defer api.http.CloseIdleConnections()
	existing, err := s.Registrations()
	if err != nil {
		return Registration{}, err
	}
	var prior *Registration
	for _, item := range existing {
		if item.Server == api.server.String() {
			if !opts.Force && item.Revoked == nil {
				return Registration{}, fmt.Errorf("already registered as %q; use --force to replace it", item.Key)
			}
			prior = &item
			break
		}
	}
	// Check local directories and policy before spending the one-time token.
	for _, dir := range []string{s.Home, filepath.Join(s.Home, "apps"), filepath.Join(s.Home, "credentials")} {
		if err := privateDir(dir); err != nil {
			return Registration{}, err
		}
	}
	policy, err := s.policy(safeName(api.server.Host + api.server.Path))
	if err != nil {
		return Registration{}, err
	}
	hostname, _ := os.Hostname()
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	body := fields{"registrationToken": opts.Token, "name": settings.Name, "hostname": hostname, "os": runtime.GOOS, "arch": arch, "version": Version, "product": Product, "protocolVersion": 18, "features": settings.advertisedFeatures(), "tools": settings.report(), "policy": policy.report()}
	if prior != nil {
		body["variables"] = variableNames(*prior)
	}
	var result struct {
		Registration
		credential
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := api.post(ctx, "/register", body, &result); err != nil {
		return Registration{}, err
	}
	if result.RunnerID == "" || result.RunnerKey == "" {
		return Registration{}, errors.New("registration response lacked runner credentials")
	}
	r := result.Registration
	r.Server = api.server.String()
	r.Key = safeName(r.App.ID)
	if r.App.ID == "" {
		r.Key = safeName(api.server.Host + api.server.Path)
		r.App = App{ID: r.Key, Name: api.server.Host}
	}
	if prior != nil {
		r.Key = prior.Key
		r.Variables = prior.Variables
		r.CLI = prior.CLI
	}
	for _, item := range existing {
		if item.Key == r.Key && item.Server != r.Server {
			r.Key = workspaceName(r.Key, r.Server)
			break
		}
	}
	if r.Variables == nil {
		r.Variables = map[string]string{}
	}
	if r.CLI == nil {
		r.CLI = map[string]string{}
	}
	for name, path := range opts.CLI {
		r.CLI[name] = path
	}
	r.RegisteredAt = stamp()
	if err := writeJSON(filepath.Join(s.Home, "credentials", r.Key+".json"), result.credential); err != nil {
		return Registration{}, err
	}
	if err := s.saveRegistration(r); err != nil {
		return Registration{}, err
	}
	if opts.Name != "" {
		if err := s.SaveSettings(settings); err != nil {
			return r, err
		}
	}
	return r, nil
}

func variableNames(r Registration) []string {
	names := make([]string, 0, len(r.Variables))
	for name := range r.Variables {
		if envPattern.MatchString(name) && !reservedEnv(name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

type Input struct {
	ID      string          `json:"id"`
	Type    string          `json:"type"`
	At      string          `json:"at"`
	Actor   json.RawMessage `json:"actor,omitempty"`
	Text    string          `json:"text"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

type Prompt struct {
	System          string `json:"system"`
	Turn            string `json:"turn"`
	Session         string `json:"session"`
	ResumeSessionID string `json:"resumeSessionId,omitempty"`
	RecoveryContext string `json:"recoveryContext,omitempty"`
}

type offer struct {
	OutputBlocks bool `json:"outputBlocks"`
	Run          struct {
		ID       string    `json:"id"`
		Attempt  int       `json:"attempt"`
		FirstSeq int       `json:"firstSeq"`
		Requires []string  `json:"requires"`
		Lease    time.Time `json:"leaseExpiresAt"`
	} `json:"run"`
	App     App `json:"app"`
	Subject struct {
		Key string `json:"key"`
	} `json:"subject"`
	Agent struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"agent"`
	Session struct {
		Strict bool `json:"strict"`
	} `json:"session"`
	Tool struct {
		Kind   string          `json:"kind"`
		Model  string          `json:"model"`
		Effort string          `json:"effort"`
		Policy json.RawMessage `json:"policy"`
	} `json:"tool"`
	Prompt    Prompt           `json:"prompt"`
	Inputs    []Input          `json:"inputs"`
	Workspace workspaceRequest `json:"workspace"`
	CLI       struct {
		Name    string `json:"name"`
		Package struct {
			Kind string `json:"kind"`
		} `json:"package"`
		Credential struct {
			File    string         `json:"file"`
			Content map[string]any `json:"content"`
		} `json:"credential"`
	} `json:"cli"`
	Skills []runSkill `json:"skills"`
	Mounts []runMount `json:"mounts"`
}

func (o offer) route() string { return "/runs/" + url.PathEscape(o.Run.ID) + "/" }

type runState struct {
	Status     string    `json:"status"`
	Lease      time.Time `json:"leaseExpiresAt"`
	Cancel     bool      `json:"cancelRequested"`
	Inputs     []Input   `json:"inputs"`
	Accepted   int       `json:"accepted"`
	Duplicates int       `json:"duplicates"`
}

type capacity struct {
	Slots     int            `json:"slots"`
	ToolSlots map[string]int `json:"toolSlots"`
}

type heartbeatResponse struct {
	Workspaces   *workspaceReporting `json:"workspaces"`
	Capacity     *capacity           `json:"capacity"`
	EnabledTools []string            `json:"enabledTools"`
	Upgrade      *upgradeNotice      `json:"upgrade"`
	Cancel       []string            `json:"cancelRequested"`
	Release      []string            `json:"release"`
	Jobs         struct {
		Cancel  []string `json:"cancelRequested"`
		Release []string `json:"release"`
	} `json:"jobs"`
	Compatibility *struct {
		Status string `json:"status"`
	} `json:"compatibility"`
}
