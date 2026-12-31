package runner

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

var gitSHA = regexp.MustCompile(`^[0-9a-f]{7,64}$`)
var gitRef = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._/-]{0,254}$`)
var scpGit = regexp.MustCompile(`^([A-Za-z0-9_.-]+@)?([A-Za-z0-9][A-Za-z0-9.-]*|\[[a-fA-F0-9:.]+\]):([A-Za-z0-9_./-]+)$`)

type repoAuth struct {
	Username string `json:"username"`
	Token    string `json:"token"`
}
type repoSSH struct {
	PrivateKey string `json:"privateKey"`
	KnownHosts string `json:"knownHosts"`
}
type repository struct {
	URL  string    `json:"url"`
	Ref  string    `json:"ref"`
	SHA  string    `json:"sha"`
	Auth *repoAuth `json:"auth"`
	SSH  *repoSSH  `json:"ssh"`
}

type gitClient struct {
	bin    string
	env    []string
	local  bool
	broker *gitBroker
}

func localGit(settings Settings) (gitClient, error) {
	path, err := exec.LookPath("git")
	if err != nil {
		return gitClient{}, errors.New("Git is unavailable")
	}
	return gitClient{bin: path, local: settings.AllowLocalRepos, env: []string{"PATH=" + trustedPath(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_TERMINAL_PROMPT=0", "GIT_ALLOW_PROTOCOL=https:http:ssh:file", "LC_ALL=C"}}, nil
}

func trustedPath() string {
	if os.PathSeparator == '\\' {
		return os.Getenv("SystemRoot") + `\System32`
	}
	return "/usr/local/bin:/opt/homebrew/bin:/usr/bin:/bin"
}

func cleanRef(ref string) bool {
	return gitRef.MatchString(ref) && !strings.Contains(ref, "..") && !strings.Contains(ref, "//") && !strings.HasSuffix(ref, "/") && !strings.HasSuffix(ref, ".")
}

func (g gitClient) run(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	base := []string{"--no-optional-locks", "-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false", "-c", "core.sshCommand=false", "-c", "credential.helper=", "-c", "http.followRedirects=false", "-c", "submodule.recurse=false", "-c", "init.templateDir=", "-c", "gc.auto=0", "-c", "maintenance.auto=false"}
	cmd := exec.CommandContext(ctx, g.bin, append(base, args...)...)
	cmd.Dir = dir
	cmd.Env = append(append(make([]string, 0, len(g.env)+len(env)), g.env...), env...)
	configureProcess(cmd)
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s failed: %w", args[0], err)
	}
	return strings.TrimSpace(string(output)), nil
}

func (g gitClient) remote(raw string) (string, string, error) {
	if len(raw) > 2000 || strings.ContainsAny(raw, "\x00\r\n\\") {
		return "", "", errors.New("invalid repository URL")
	}
	if filepath.IsAbs(raw) {
		if !g.local {
			return "", "", errors.New("local repositories are disabled")
		}
		path, err := filepath.EvalSymlinks(raw)
		return path, path, err
	}
	if m := scpGit.FindStringSubmatch(raw); m != nil && !strings.Contains(raw, "://") {
		return raw, strings.Trim(strings.ToLower(m[2]), "[]") + "/" + strings.TrimSuffix(m[3], ".git"), nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Fragment != "" || u.RawQuery != "" {
		return "", "", errors.New("invalid repository URL")
	}
	if u.Scheme == "file" && u.Host == "" {
		return g.remote(u.Path)
	}
	if u.Hostname() == "" || (u.Scheme != "ssh" && u.User != nil) {
		return "", "", errors.New("invalid repository host or credentials")
	}
	if u.User != nil {
		if _, password := u.User.Password(); password {
			return "", "", errors.New("embedded Git credentials are forbidden")
		}
	}
	switch u.Scheme {
	case "https", "ssh":
	case "http":
		ip := net.ParseIP(u.Hostname())
		if !strings.EqualFold(u.Hostname(), "localhost") && (ip == nil || !ip.IsLoopback()) {
			return "", "", errors.New("Git HTTP transport requires loopback")
		}
	default:
		return "", "", errors.New("unsupported Git transport")
	}
	return raw, strings.ToLower(u.Hostname()) + "/" + strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), ".git"), nil
}

func gitQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func (g gitClient) network(ctx context.Context, dir string, r repository, args ...string) (string, error) {
	if target, ok := sshAddress(r.URL); ok {
		if r.Auth != nil || g.broker == nil || g.broker.ssh[target] == nil {
			return "", sshAuth
		}
		text, err := g.run(ctx, dir, nil, args...)
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			for _, code := range []sshFailure{sshPin, sshConnect, sshPush, sshAuth} {
				if strings.Contains(string(exit.Stderr), code.Error()) {
					return "", code
				}
			}
		}
		return text, err
	}
	if r.SSH != nil || strings.HasPrefix(r.URL, "ssh://") || scpGit.MatchString(r.URL) && !strings.Contains(r.URL, "://") {
		return "", sshAuth
	}
	if g.broker == nil || g.broker.entries[r.URL] == nil {
		var env []string
		if r.Auth != nil {
			if !(strings.HasPrefix(r.URL, "https://") || strings.HasPrefix(r.URL, "http://")) || r.Auth.Token == "" {
				return "", errors.New("invalid HTTPS repository authentication")
			}
			username := r.Auth.Username
			if username == "" {
				username = "x-access-token"
			}
			token := base64.StdEncoding.EncodeToString([]byte(username + ":" + r.Auth.Token))
			env = []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Basic " + token}
		}
		return g.run(ctx, dir, env, args...)
	}
	for attempt := 0; ; attempt++ {
		grant, err := g.broker.get(ctx, r.URL)
		if err != nil {
			return "", err
		}
		env := []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http." + r.URL + ".extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Basic " + grant.basic()}
		out, err := g.run(ctx, dir, env, args...)
		var exit *exec.ExitError
		if !errors.As(err, &exit) || !strings.Contains(string(exit.Stderr), "Authentication failed") || !g.broker.erase(r.URL, grant.Password) || attempt != 0 {
			return out, err
		}
	}
}

func (g gitClient) fetch(ctx context.Context, dir string, r repository, ref string) error {
	_, err := g.network(ctx, dir, r, "fetch", "--no-tags", "--no-recurse-submodules", "--", r.URL, ref)
	return err
}

func (g gitClient) jobCheckout(ctx context.Context, dir string, r repository, policy policyRule) (string, error) {
	source, key, err := g.remote(r.URL)
	if err != nil {
		return "", err
	}
	if !matches(policy.Repos, key) {
		return "", errPolicyRefused
	}
	r.URL = source
	if r.SSH != nil {
		g.broker = &gitBroker{}
		if err := g.broker.addSSH(source, *r.SSH, true); err != nil {
			return "", err
		}
		w := workspace{git: g}
		defer w.close()
		helper, err := os.Executable()
		if err != nil {
			return "", err
		}
		if _, err = w.serveGit(ctx, helper); err != nil {
			return "", err
		}
		g = w.git
	}
	if r.Ref != "" && !cleanRef(r.Ref) || r.SHA != "" && !gitSHA.MatchString(r.SHA) || r.Ref == "" && r.SHA == "" {
		return "", errors.New("invalid job checkout revision")
	}
	if _, err = g.run(ctx, dir, nil, "init", "--quiet"); err != nil {
		return "", err
	}
	ref := r.Ref
	if ref == "" {
		ref = r.SHA
	}
	if err = g.fetch(ctx, dir, r, ref); err != nil {
		return "", err
	}
	rev := "FETCH_HEAD"
	if r.SHA != "" {
		rev = r.SHA
	}
	sha, err := g.run(ctx, dir, nil, "rev-parse", "--verify", rev+"^{commit}")
	if err != nil && r.SHA != "" && r.Ref != "" {
		if err = g.fetch(ctx, dir, r, r.SHA); err == nil {
			sha, err = g.run(ctx, dir, nil, "rev-parse", "--verify", "FETCH_HEAD^{commit}")
		}
	}
	if err != nil || !gitSHA.MatchString(sha) || r.SHA != "" && !strings.HasPrefix(sha, r.SHA) {
		return "", errors.New("Git commit is unavailable")
	}
	if _, err = g.run(ctx, dir, nil, "checkout", "--quiet", "--detach", sha); err != nil {
		return "", err
	}
	return sha, nil
}
