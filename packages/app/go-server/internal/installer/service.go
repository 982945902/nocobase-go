package installer

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var serviceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
var serviceNameSeparator = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)
var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z_0-9]*$`)
var mountName = regexp.MustCompile(`^/(?:[A-Za-z0-9_~.-]+(?:/[A-Za-z0-9_~.-]+)*)?$`)

type Endpoints struct {
	URL       string `json:"url"`
	Origin    string `json:"origin"`
	Host      string `json:"host"`
	Port      int    `json:"port"`
	BasePath  string `json:"basePath"`
	HealthURL string `json:"healthUrl"`
}

func endpoints(env map[string]string) (Endpoints, error) {
	port, err := strconv.Atoi(env["APP_SERVER_PORT"])
	host, base, origin := env["APP_SERVER_HOST"], env["APP_BASE_PATH"], env["APP_PUBLIC_ORIGIN"]
	if base == "" {
		base = "/main"
	}
	if base != "/" {
		base = strings.TrimSuffix(base, "/")
	}
	if host == "" || strings.ContainsAny(host, "/[ ]\t\r\n") || err != nil || port < 1 || port > 65535 {
		return Endpoints{}, failure("INVALID_ENDPOINT", 2, "invalid APP_SERVER_HOST or APP_SERVER_PORT")
	}
	if !mountName.MatchString(base) {
		return Endpoints{}, failure("INVALID_BASE_PATH", 2, "invalid application mount path %q", base)
	}
	for _, part := range strings.Split(base, "/") {
		if part == "." || part == ".." {
			return Endpoints{}, failure("INVALID_BASE_PATH", 2, "invalid application mount path %q", base)
		}
	}
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return Endpoints{}, failure("INVALID_ORIGIN", 2, "public origin must be an HTTP(S) origin without a path")
	}
	origin = strings.TrimSuffix(origin, "/")
	probeHost := host
	switch host {
	case "0.0.0.0":
		probeHost = "127.0.0.1"
	case "::":
		probeHost = "::1"
	}
	prefix := strings.TrimSuffix(base, "/")
	return Endpoints{URL: origin + base, Origin: origin, Host: host, Port: port, BasePath: base, HealthURL: "http://" + net.JoinHostPort(probeHost, strconv.Itoa(port)) + prefix + "/api/healthz"}, nil
}
func readEnv(l layout) (map[string]string, error) {
	f, err := os.Open(l.path("app.env"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	env := make(map[string]string)
	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 4096), 1024*1024)
	for line := 1; s.Scan(); line++ {
		text := strings.TrimSpace(s.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		key, raw, ok := strings.Cut(strings.TrimPrefix(text, "export "), "=")
		key = strings.TrimSpace(key)
		raw = strings.TrimSpace(raw)
		if !ok || !envName.MatchString(key) {
			return nil, fmt.Errorf("invalid app.env assignment on line %d", line)
		}
		value := raw
		if strings.HasPrefix(raw, `"`) {
			stop := len(raw)
			for i := 1; i < len(raw); i++ {
				if raw[i] == '\\' {
					i++
					continue
				}
				if raw[i] == '"' {
					stop = i + 1
					break
				}
			}
			value, err = strconv.Unquote(raw[:stop])
			if err != nil {
				return nil, fmt.Errorf("invalid app.env string on line %d", line)
			}
			if tail := strings.TrimSpace(raw[stop:]); tail != "" && !strings.HasPrefix(tail, "#") {
				return nil, fmt.Errorf("invalid app.env suffix on line %d", line)
			}
		} else if strings.HasPrefix(raw, "'") || strings.HasPrefix(raw, "`") {
			end := strings.IndexByte(raw[1:], raw[0])
			if end < 0 {
				return nil, fmt.Errorf("invalid app.env string on line %d", line)
			}
			value = raw[1 : end+1]
			if tail := strings.TrimSpace(raw[end+2:]); tail != "" && !strings.HasPrefix(tail, "#") {
				return nil, fmt.Errorf("invalid app.env suffix on line %d", line)
			}
		} else if raw, _, ok := strings.Cut(raw, "#"); ok {
			value = strings.TrimSpace(raw)
		}
		if strings.ContainsRune(value, 0) {
			return nil, fmt.Errorf("invalid app.env value on line %d", line)
		}
		env[key] = value
	}
	return env, s.Err()
}
func processEnv(overrides map[string]string) []string {
	base := os.Environ()
	env := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		key, _, _ := strings.Cut(entry, "=")
		if _, replaced := overrides[key]; !replaced {
			env = append(env, entry)
		}
	}
	for key, value := range overrides {
		env = append(env, key+"="+value)
	}
	return env
}
func releaseCommand(ctx context.Context, l layout, id string, env map[string]string, action string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	root := l.release(id)
	_, err := execute(ctx, root, processEnv(env), nil, filepath.Join(root, binary), "--root", root, action)
	return err
}

// Launch replaces the installer with the active release, preserving the PID and signals PM2 manages.
func Launch(root string) error {
	l, err := operationLayout(root)
	if err != nil {
		return err
	}
	dir, env, err := launchRelease(l)
	if err != nil {
		return err
	}
	if err = os.Chdir(dir); err != nil {
		return err
	}
	file := filepath.Join(dir, binary)
	return syscall.Exec(file, []string{file, "--root", dir}, env)
}

func launchRelease(l layout) (string, []string, error) {
	target, err := os.Readlink(l.path("current"))
	if err != nil {
		return "", nil, err
	}
	if target != releaseLink(filepath.Base(filepath.Dir(target))) {
		return "", nil, fmt.Errorf("unexpected current target %s", target)
	}
	dir := l.path(target)
	_, id, err := readManifest(dir)
	if err != nil {
		return "", nil, err
	}
	if target != releaseLink(id) {
		return "", nil, fmt.Errorf("unexpected current target %s", target)
	}
	env, err := readEnv(l)
	if err != nil {
		return "", nil, err
	}
	return dir, processEnv(env), nil
}

func execute(ctx context.Context, dir string, env []string, input io.Reader, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir, cmd.Env, cmd.Stdin = dir, env, input
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 10 * time.Second
	output, err := cmd.CombinedOutput()
	if ctx.Err() != nil && cmd.Process != nil {
		if stopErr := confirmStopped(cmd.Process.Pid); stopErr != nil {
			return nil, &stopUnconfirmed{command: filepath.Base(name), cause: stopErr}
		}
		if err == nil {
			err = ctx.Err()
		}
	}
	if err != nil {
		if len(output) > 4096 {
			output = output[len(output)-4096:]
		}
		return nil, fmt.Errorf("%s: %w: %s", filepath.Base(name), err, strings.TrimSpace(string(output)))
	}
	return output, nil
}

type stopUnconfirmed struct {
	command string
	cause   error
}

func (e *stopUnconfirmed) Error() string {
	return fmt.Sprintf("stop of %s could not be confirmed: %v", e.command, e.cause)
}

func confirmStopped(group int) error {
	if err := syscall.Kill(-group, syscall.SIGKILL); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		alive, err := commandGroupAlive(group)
		if err != nil {
			return err
		}
		if !alive {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

type Process struct {
	Name     string `json:"name"`
	PID      int    `json:"pid"`
	Status   string `json:"status"`
	Restarts int    `json:"restarts"`
	CWD      string `json:"cwd"`
}
type pm2 struct{ bin string }

func (p pm2) run(ctx context.Context, l layout, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	bin := p.bin
	if bin == "" {
		bin = "pm2"
	}
	return execute(ctx, l.root, nil, nil, bin, args...)
}
func (p pm2) check(ctx context.Context, l layout) error {
	out, err := p.run(ctx, l, "--version")
	if err != nil {
		return failure("PM2_REQUIRED", 2, "PM2 4.3 or later is required: %v", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if versionPattern.MatchString(line) && compareVersion(line, "4.3.0") >= 0 {
			return nil
		}
	}
	return failure("PM2_VERSION_UNSUPPORTED", 2, "PM2 4.3 or later is required")
}
func daemonRunning() bool {
	dir := os.Getenv("PM2_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return false
		}
		dir = filepath.Join(home, ".pm2")
	}
	b, err := os.ReadFile(filepath.Join(dir, "pm2.pid"))
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid < 1 {
		return false
	}
	err = syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
func (p pm2) describe(ctx context.Context, l layout, name string) (*Process, error) {
	if !daemonRunning() {
		return nil, nil
	}
	out, err := p.run(ctx, l, "jlist")
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "[") {
			continue
		}
		var raw []struct {
			Name string `json:"name"`
			PID  int    `json:"pid"`
			Env  struct {
				Status   string `json:"status"`
				CWD      string `json:"pm_cwd"`
				Restarts int    `json:"restart_time"`
			} `json:"pm2_env"`
		}
		if json.Unmarshal([]byte(line), &raw) != nil {
			continue
		}
		for _, v := range raw {
			if v.Name == name {
				return &Process{Name: v.Name, PID: v.PID, Status: v.Env.Status, CWD: v.Env.CWD, Restarts: v.Env.Restarts}, nil
			}
		}
		return nil, nil
	}
	return nil, fmt.Errorf("PM2 returned an invalid process list")
}
func (p pm2) owned(ctx context.Context, l layout, name string) (*Process, error) {
	proc, err := p.describe(ctx, l, name)
	if err != nil || proc == nil {
		return proc, err
	}
	a, e1 := os.Stat(proc.CWD)
	b, e2 := os.Stat(l.root)
	if e1 != nil || e2 != nil || !os.SameFile(a, b) {
		return nil, failure("PM2_NAME_TAKEN", 2, "PM2 process %q belongs to another installation", name)
	}
	return proc, nil
}
func (p pm2) stop(ctx context.Context, l layout, name string) error {
	proc, err := p.owned(ctx, l, name)
	if err != nil || proc == nil || proc.Status == "stopped" {
		return err
	}
	_, err = p.run(ctx, l, "stop", name)
	return err
}
func (p pm2) remove(ctx context.Context, l layout, name string) error {
	proc, err := p.owned(ctx, l, name)
	if err != nil || proc == nil {
		return err
	}
	_, err = p.run(ctx, l, "delete", name)
	return err
}
func portFree(ep Endpoints) error {
	address := net.JoinHostPort(ep.Host, strconv.Itoa(ep.Port))
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return failure("PORT_UNAVAILABLE", 2, "cannot listen on %s: %v", address, err)
	}
	return listener.Close()
}

var healthClient = &http.Client{Timeout: time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Transport: &http.Transport{}}

func healthy(ctx context.Context, ep Endpoints) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.HealthURL, nil)
	if err != nil {
		return false
	}
	res, err := healthClient.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
	return res.StatusCode >= 200 && res.StatusCode < 300
}
func (p pm2) start(ctx context.Context, l layout, name string, ep Endpoints, timeout time.Duration) error {
	if err := portFree(ep); err != nil {
		return err
	}
	if err := p.remove(ctx, l, name); err != nil {
		return err
	}
	if _, err := p.run(ctx, l, "start", l.path("ecosystem.config.cjs")); err != nil {
		return err
	}
	if timeout <= 0 {
		timeout = 180 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		proc, err := p.owned(ctx, l, name)
		if err != nil {
			return err
		}
		if proc != nil && (proc.Status == "errored" || proc.Status == "stopped" || proc.Restarts >= 3) {
			return fmt.Errorf("PM2 process %q failed to start; see %s", name, l.path("logs", "app.err.log"))
		}
		if proc != nil && proc.Status == "online" && healthy(ctx, ep) {
			_, err = p.run(ctx, l, "save")
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for %s: %w", ep.HealthURL, ctx.Err())
		case <-ticker.C:
		}
	}
}
func writeService(l layout, name, executable, manager string) error {
	if executable == "" {
		var err error
		executable, err = os.Executable()
		if err != nil {
			return err
		}
	}
	if err := copyFile(executable, l.path("launcher"), 0755); err != nil {
		return err
	}
	if manager == NativeManager {
		return initNative(l)
	}
	cfg := map[string]any{"apps": []map[string]any{{"name": name, "cwd": l.root, "script": l.path("launcher"), "args": []string{"launch", "--dir", l.root}, "interpreter": "none", "out_file": l.path("logs", "app.out.log"), "error_file": l.path("logs", "app.err.log"), "kill_timeout": 17000, "max_restarts": 3}}}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(l.path("ecosystem.config.cjs"), append(append([]byte("module.exports = "), b...), ';', '\n'), 0644)
}
