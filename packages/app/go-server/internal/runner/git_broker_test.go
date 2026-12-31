package runner

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nocobase.local/server/internal/agents/host"
)

func TestRunGitLeases(t *testing.T) {
	const raw = "https://offline.example.test/team/a.git"
	const other = "https://offline.example.test/team/b.git"
	var calls, forced atomic.Int32
	old, next, fixed := rand.Text(), rand.Text(), rand.Text()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Attempt int
			URL     string
			Refresh bool
		}
		if r.URL.Path != runnerRoute+"/runs/one/gitCredentials" || json.NewDecoder(r.Body).Decode(&body) != nil || body.Attempt != 2 || body.URL != raw {
			t.Error("invalid Git grant scope")
			w.WriteHeader(400)
			return
		}
		if body.Refresh {
			forced.Add(1)
		}
		g := gitGrant{Username: "offline", Password: next, ExpiresAt: time.Now().Add(time.Hour)}
		switch calls.Add(1) {
		case 1:
			g.Password = old
		case 3:
			g.ExpiresAt = time.Now().Add(-time.Second)
		case 4:
			g.ExpiresAt = time.Now().Add(time.Minute)
		case 5:
			w.WriteHeader(403)
			io.WriteString(w, `{"error":{"reason":"REPO_ACCESS_DENIED"}}`)
			return
		case 6:
			w.WriteHeader(409)
			io.WriteString(w, `{"error":{"reason":"LEASE_LOST"}}`)
			return
		}
		_ = json.NewEncoder(w).Encode(fields{"data": g})
	}))
	defer server.Close()
	api, err := newAPI(server.URL, rand.Text())
	if err != nil {
		t.Fatal(err)
	}
	var o offer
	o.Run.ID = "one"
	o.Run.Attempt = 2
	o.Workspace.Dirs = []workspaceDir{{Kind: "repo", URL: raw}, {Kind: "repo", URL: other}}
	var contract checkoutGit
	if err = json.Unmarshal([]byte(fmt.Sprintf(`{"onDemand":[%q],"credentials":[{"url":%q,"username":"fixed","password":%q},{"url":%q,"username":"fixed","password":%q}]}`, raw, raw, fixed, other, fixed)), &contract); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	b, err := newGitBroker(api, o, contract, cancel)
	if err != nil {
		t.Fatal(err)
	}
	if grant, err := b.get(ctx, other); err != nil || grant.Password != fixed || calls.Load() != 0 {
		t.Fatal("fixed credential not isolated")
	}
	if _, err = b.get(ctx, raw+"/other"); !errors.Is(err, errRepoDenied) {
		t.Fatal("unexpected grant for another path")
	}
	var group sync.WaitGroup
	for range 12 {
		group.Go(func() {
			g, err := b.get(ctx, raw)
			if err != nil || g.Password != old {
				t.Error("incorrect initial grant")
			}
		})
	}
	group.Wait()
	if calls.Load() != 1 || b.erase(raw, fixed) || !b.erase(raw, old) {
		t.Fatal("unexpected issuance or stale rejection")
	}
	if g, err := b.get(ctx, raw); err != nil || g.Password != next || forced.Load() != 1 || b.erase(raw, old) {
		t.Fatal("failed to rotate grant")
	}
	if b.redact.Load().Replace(old+" "+next+" "+fixed) != "[redacted] [redacted] [redacted]" {
		t.Fatal("refreshed credentials lost redaction")
	}
	if !b.erase(raw, next) {
		t.Fatal("active credential not removed")
	}
	if g, err := b.get(ctx, raw); !errors.Is(err, errRepoUnavailable) || g.Password != "" || forced.Load() != 1 {
		t.Fatal("expired grant or excessive force refresh")
	}
	if g, err := b.get(ctx, raw); err != nil || g.Password != next {
		t.Fatal("valid short-lived credential refused")
	}
	if g, err := b.get(ctx, raw); !errors.Is(err, errRepoDenied) || g.Password != "" {
		t.Fatal("reused credential inside refresh margin after denial")
	}
	if _, err := b.get(ctx, raw); !errors.Is(err, errReleased) {
		t.Fatal("lost lease not propagated")
	}
	if g, err := b.get(ctx, other); !errors.Is(err, errReleased) || g.Password != "" || calls.Load() != 6 {
		t.Fatal("fixed grant survived lease loss")
	}
}

func TestMain(m *testing.M) {
	if len(os.Args) >= 2 && os.Args[1] == "git-ssh" {
		if err := GitSSH(context.Background(), os.Args[2:], os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if len(os.Args) >= 4 && os.Args[1] == "package-tool" {
		if err := PackageCommand(context.Background(), os.Args[2], os.Args[3], os.Args[4:], os.Stdin, os.Stdout, os.Stderr); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	if len(os.Args) >= 3 && (os.Args[1] == "host-guard" || os.Args[1] == "host-tool") {
		if HostTool(context.Background(), os.Args[1] == "host-tool", os.Args[2], os.Args[3:], os.Stdin, os.Stdout, os.Stderr) != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	if len(os.Args) == 3 && os.Args[1] == "git-credential" {
		if GitCredentialHelper(context.Background(), os.Args[2], os.Stdin, os.Stdout) != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func localGrantRepo(t *testing.T, origin string, workspace fields) (*host.AccessProviders, func(string)) {
	t.Helper()
	git, err := localGit(Settings{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = git.run(t.Context(), origin, nil, "update-server-info"); err != nil {
		t.Fatal(err)
	}
	first, next := rand.Text(), rand.Text()
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	program := `#!/bin/sh
if [ "$1" = --version ]; then
 [ -z "$GH_TOKEN" ] || exit 9
 echo 'https://github.com/cli/cli/releases'
 exit 0
fi
[ "$GH_LOGIN" = offline ] && [ "$GH_HOST" = offline.test ] && [ -n "$GH_TOKEN" ] && [ "$1" = pr ] && [ "$2" = create ] && [ "$3" = --title ] && [ "$4" = 'auth login' ] || exit 3
printf '%s' "$GH_TOKEN"
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(program), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "glab"), []byte("#!/bin/sh\necho not-a-code-host\n"), 0700); err != nil {
		t.Fatal(err)
	}
	var calls, refreshes atomic.Int32
	var fetched atomic.Bool
	files := http.StripPrefix("/project.git", http.FileServer(http.Dir(filepath.Join(origin, ".git"))))
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, ok := r.BasicAuth()
		if r.Header.Get("x-nocobase-runner-key") != "" {
			t.Error("runner key sent to repository")
		}
		if !ok || user != "offline" || password != next && (password != first || fetched.Load() && strings.HasSuffix(r.URL.Path, "/info/refs")) {
			w.Header().Set("WWW-Authenticate", `Basic realm="local"`)
			w.WriteHeader(401)
			return
		}
		if strings.Contains(r.URL.Path, "/objects/") {
			fetched.Store(true)
		}
		files.ServeHTTP(w, r)
	}))
	t.Cleanup(remote.Close)
	raw := remote.URL + "/project.git"
	workspace["repos"] = append(workspace["repos"].([]fields), fields{"url": raw, "path": "private", "branch": "agent/test", "defaultBranch": "main"})
	secure := serveLocalSSH(t, origin)
	workspace["repos"] = append(workspace["repos"].([]fields), fields{"url": secure.URL, "path": "secure", "branch": "agent/test", "defaultBranch": "main"})
	access := &host.AccessProviders{}
	checkNPM := localPackageProvider(t, bin, access)
	err = access.RegisterRepo(host.RepoProvider{Key: "local", ForRun: func(_ context.Context, _ host.SubjectConnection, r host.RepoRequest, _ any) (*host.RunGit, error) {
		if !r.OnDemand || !r.Tools {
			return nil, errors.New("runner omitted repository capabilities")
		}
		return &host.RunGit{OnDemand: []string{raw}, SSH: []host.RepoSSH{secure.RepoSSH}, Tools: []host.GitTool{
			{Bin: "gh", URL: raw, Env: fields{"GH_TOKEN": fields{"credential": "password"}, "GH_LOGIN": fields{"credential": "username"}, "GH_HOST": "offline.test"}},
			{Bin: "glab", URL: raw, Env: fields{"GLAB_TOKEN": fields{"credential": "password"}}},
		}}, nil
	}, Issue: func(_ context.Context, r host.GitRequest) (*host.GitGrant, error) {
		if r.URL != raw || r.Attempt < 1 || r.RunnerID == "" {
			return nil, errors.New("wrong repository or attempt")
		}
		password := next
		if calls.Add(1) == 1 {
			password = first
		}
		if r.Refresh {
			refreshes.Add(1)
		}
		return &host.GitGrant{Username: "offline", Password: password, ExpiresAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339)}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	return access, func(dir string) {
		checkNPM()
		if secure.reads.Load() < 3 || secure.writes.Load() != 1 {
			t.Fatalf("SSH operations: %d reads, %d writes", secure.reads.Load(), secure.writes.Load())
		}
		t.Helper()
		if calls.Load() != 2 || refreshes.Load() != 1 || !fetched.Load() {
			t.Fatalf("expected checkout and a single forced refresh, got %d issues and %d refreshes", calls.Load(), refreshes.Load())
		}
		for _, file := range []string{".git/config", "input.txt"} {
			data, err := os.ReadFile(filepath.Join(dir, "private", file))
			if err != nil || strings.Contains(string(data), first) || strings.Contains(string(data), next) {
				t.Fatal("missing private checkout or persisted credential", err)
			}
		}
		socket, err := os.ReadFile(filepath.Join(dir, "closed-helper"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = os.Stat(string(socket)); !os.IsNotExist(err) {
			t.Fatal("helper socket remained open")
		}
	}
}

func checkPluginGit(dir string) bool {
	if !checkPluginPackage(dir) || !checkSSHPlugin(dir) {
		return false
	}
	for _, name := range []string{"gh", "glab", "git"} {
		file, err := exec.LookPath(name)
		if err != nil || filepath.Base(filepath.Dir(file)) != "host-tools" {
			return false
		}
	}
	if os.Getenv("GH_TOKEN") != "" || os.Getenv("GH_LOGIN") != "" || os.Getenv("GH_HOST") != "" {
		return false
	}
	for _, argv := range [][]string{{"git", "config", "--global", "credential.helper", "store"}, {"gh", "auth", "token"}, {"glab", "pr", "list"}} {
		if exec.Command(argv[0], argv[1:]...).Run() == nil {
			return false
		}
	}
	socket := os.Getenv(gitSocketEnv)
	if socket == "" {
		return false
	}
	for _, v := range os.Environ() {
		if strings.Contains(v, "Authorization: Basic ") {
			return false
		}
	}
	probe := func() error {
		cmd := exec.Command("git", "ls-remote", "--heads", "origin")
		cmd.Dir = filepath.Join(dir, "private")
		return cmd.Run()
	}
	before, err := exec.Command("gh", "pr", "create", "--title", "auth login").Output()
	if err != nil || len(before) == 0 {
		return false
	}
	if probe() == nil || probe() != nil {
		return false
	}
	after, err := exec.Command("gh", "pr", "create", "--title", "auth login").Output()
	if err != nil || len(after) == 0 || string(after) == string(before) {
		return false
	}
	return os.WriteFile(filepath.Join(dir, "closed-helper"), []byte(socket), 0600) == nil
}
