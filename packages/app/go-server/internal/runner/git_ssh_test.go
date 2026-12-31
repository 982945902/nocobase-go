package runner

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"

	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
	"nocobase.local/server/internal/agents/host"
)

type localSSHRepo struct {
	host.RepoSSH
	reads, writes atomic.Int32
}

func ephemeralSSHKey(t *testing.T) (ssh.Signer, string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	return signer, string(pem.EncodeToMemory(block))
}

func serveLocalSSH(t *testing.T, origin string) *localSSHRepo {
	t.Helper()
	server, _ := ephemeralSSHKey(t)
	client, private := ephemeralSSHKey(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	fixture := &localSSHRepo{RepoSSH: host.RepoSSH{URL: "ssh://git@" + address + "/team/sample.git", PrivateKey: private, KnownHosts: knownhosts.Line([]string{address}, server.PublicKey())}}
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if c.User() != "git" || !bytes.Equal(key.Marshal(), client.PublicKey().Marshal()) {
			return nil, sshAuth
		}
		return nil, nil
	}}
	cfg.AddHostKey(server)
	var group sync.WaitGroup
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(func() { cancel(); listener.Close(); group.Wait() })
	group.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			group.Go(func() {
				defer conn.Close()
				stop := context.AfterFunc(ctx, func() { conn.Close() })
				defer stop()
				c, channels, requests, err := ssh.NewServerConn(conn, cfg)
				if err != nil {
					return
				}
				defer c.Close()
				go ssh.DiscardRequests(requests)
				for ch := range channels {
					if ch.ChannelType() != "session" {
						ch.Reject(ssh.UnknownChannelType, "session required")
						continue
					}
					channel, reqs, err := ch.Accept()
					if err != nil {
						return
					}
					defer channel.Close()
					for req := range reqs {
						var command struct{ Command string }
						if req.Type != "exec" || ssh.Unmarshal(req.Payload, &command) != nil {
							req.Reply(false, nil)
							continue
						}
						var verb string
						switch command.Command {
						case "git-upload-pack '/team/sample.git'":
							verb = "upload-pack"
							fixture.reads.Add(1)
						case "git-receive-pack '/team/sample.git'":
							verb = "receive-pack"
							fixture.writes.Add(1)
						default:
							t.Error("SSH command outside test repository")
							req.Reply(false, nil)
							return
						}
						req.Reply(true, nil)
						cmd := exec.CommandContext(ctx, "git", verb, filepath.Join(origin, ".git"))
						cmd.Env = []string{"PATH=" + trustedPath(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}
						input, err := cmd.StdinPipe()
						if err != nil {
							t.Error(err)
							return
						}
						cmd.Stdout = channel
						go func() { io.Copy(input, channel); input.Close() }()
						var status uint32
						if cmd.Run() != nil {
							status = 1
						}
						channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
						channel.Close()
						return
					}
				}
			})
		}
	})
	return fixture
}

func checkSSHPlugin(dir string) bool {
	if os.Getenv("GIT_SSH_VARIANT") != "ssh" || !strings.Contains(os.Getenv("GIT_SSH_COMMAND"), "git-ssh") || os.Getenv("SSH_AUTH_SOCK") != "" || os.Getenv("SSH_AGENT_PID") != "" {
		return false
	}
	for _, v := range os.Environ() {
		if strings.Contains(v, "PRIVATE KEY") {
			return false
		}
	}
	path := filepath.Join(dir, "secure")
	run := func(args ...string) bool {
		cmd := exec.Command("git", args...)
		cmd.Dir = path
		return cmd.Run() == nil
	}
	return run("ls-remote", "--heads", "origin") && run("push", "origin", "HEAD:refs/heads/agent/test")
}

func TestSSHCommandScope(t *testing.T) {
	const url = "ssh://git@ssh.example.test:2222/team/sample.git"
	const dst = "git@SSH.EXAMPLE.TEST"
	const fetch = "git-upload-pack '/team/sample.git'"
	const push = "git-receive-pack '/team/sample.git'"
	target, ok := sshAddress(url)
	if !ok {
		t.Fatal("valid address rejected")
	}
	key := &sshIdentity{target: target, readOnly: true}
	b := gitBroker{ssh: map[sshTarget]*sshIdentity{target: key}}
	valid := []string{"-o", "SendEnv=GIT_PROTOCOL", "-p", "2222", dst, fetch}
	if got, cmd := b.sshRequest(valid); got != key || cmd != fetch {
		t.Fatal("valid command rejected")
	}
	for _, args := range [][]string{{dst, fetch}, {"-p", "2222", dst, push}, {"-p", "2222", dst, "git-upload-archive '/team/sample.git'"}, {"-p", "2222", dst, fetch + " extra"}, {"-p", "2222", dst, "git-upload-pack '/team/else.git'"}, {"-p", "2222", "other@ssh.example.test", fetch}, {"-p", "2222", "git@else.test", fetch}, {"-o", "BatchMode=no", "-p", "2222", dst, fetch}} {
		if got, _ := b.sshRequest(args); got != nil {
			t.Errorf("out of scope: %q", args)
		}
	}
	key.readOnly = false
	if got, _ := b.sshRequest([]string{"-p", "2222", dst, push}); got != key {
		t.Fatal("valid push denied")
	}
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{url, "https://web.example.test/gitlab/team/sample", true}, {"https://web.example.test/team/sample.git", "git@git.example.test:team/sample.git", true}, {url, "https://web.example.test/other/sample.git", false}, {url, "ssh://git@other.test/team/sample.git", false}, {"https://a.test/team/sample.git", "https://b.test/team/sample.git", false},
	} {
		if gitTransportSwitch(tc.a, tc.b) != tc.want {
			t.Errorf("incorrect transport match %s %s", tc.a, tc.b)
		}
	}
}

func TestSSHLeaseTermination(t *testing.T) {
	origin, _ := localRepository(t)
	remote := serveLocalSSH(t, origin)
	broker := &gitBroker{}
	if err := broker.addSSH(remote.URL, repoSSH{PrivateKey: remote.PrivateKey, KnownHosts: remote.KnownHosts}, true); err != nil {
		t.Fatal(err)
	}
	w := workspace{git: gitClient{broker: broker}}
	lease, revoke := context.WithCancel(t.Context())
	defer revoke()
	if _, err := w.serveGit(lease, "unused"); err != nil {
		t.Fatal(err)
	}
	defer w.close()
	for _, pair := range w.env {
		name, value, _ := strings.Cut(pair, "=")
		t.Setenv(name, value)
	}
	target, _ := sshAddress(remote.URL)
	args := []string{"-p", target.port, "git@" + target.host, "git-receive-pack '/team/sample.git'"}
	if err := GitSSH(t.Context(), args, nil, io.Discard); !errors.Is(err, sshAuth) || remote.writes.Load() != 0 {
		t.Fatal("read-only SSH worker accepted push")
	}
	if err := queryGit(t.Context(), helperRequest{Action: "npmToken", Reason: "declared"}, &fields{}); err == nil {
		t.Fatal("build checkout granted application registry access")
	}
	args[3] = "git-upload-pack '/team/sample.git'"
	stdin, send := io.Pipe()
	defer send.Close()
	defer stdin.Close()
	stdout, receive := io.Pipe()
	defer stdout.Close()
	defer receive.Close()
	done := make(chan error, 1)
	go func() {
		err := GitSSH(t.Context(), args, stdin, receive)
		receive.CloseWithError(err)
		done <- err
	}()
	var header [4]byte
	if _, err := io.ReadFull(stdout, header[:]); err != nil {
		t.Fatal(err)
	}
	revoke()
	if _, err := io.Copy(io.Discard, stdout); err == nil {
		t.Fatal("in-flight SSH transfer outlived its lease")
	}
	if err := <-done; err == nil || remote.reads.Load() != 1 {
		t.Fatal("invalid lease termination", err)
	}
	if err := GitSSH(t.Context(), args, nil, io.Discard); err == nil || remote.reads.Load() != 1 {
		t.Fatal("SSH access available after revocation")
	}
}

func TestSSHJobAndWorkspace(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	origin, sha := localRepository(t)
	remote := serveLocalSSH(t, origin)
	auth := repoSSH{PrivateKey: remote.PrivateKey, KnownHosts: remote.KnownHosts}
	repo := repository{URL: remote.URL, Ref: "main", SHA: sha, SSH: &auth}
	g, err := localGit(Settings{})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := g.jobCheckout(ctx, t.TempDir(), repo, policyRule{}); err != nil || got != sha {
		t.Fatalf("local SSH job checkout: %v", err)
	}
	bad, _ := ephemeralSSHKey(t)
	target, _ := sshAddress(repo.URL)
	pins := auth.KnownHosts
	auth.KnownHosts = knownhosts.Line([]string{net.JoinHostPort(target.host, target.port)}, bad.PublicKey())
	if _, err = g.jobCheckout(ctx, t.TempDir(), repo, policyRule{}); !errors.Is(err, sshPin) {
		t.Fatalf("wrong host pin: %v", err)
	}
	auth.KnownHosts = "@revoked " + pins
	if _, err = g.jobCheckout(ctx, t.TempDir(), repo, policyRule{}); !errors.Is(err, sshPin) {
		t.Fatalf("host marker: %v", err)
	}
	auth.KnownHosts = pins
	_, auth.PrivateKey = ephemeralSSHKey(t)
	if _, err = g.jobCheckout(ctx, t.TempDir(), repo, policyRule{}); !errors.Is(err, sshAuth) {
		t.Fatalf("wrong identity: %v", err)
	}
	if remote.reads.Load() != 1 || remote.writes.Load() != 0 {
		t.Fatal("unexpected Git transfer")
	}
	dir := t.TempDir()
	before := "https://web.example.test/prefix/team/sample.git"
	for _, args := range [][]string{{"init", "--quiet", "-b", "agent/test"}, {"remote", "add", "origin", before}} {
		if _, err := g.run(ctx, dir, nil, args...); err != nil {
			t.Fatal(err)
		}
	}
	dirty := filepath.Join(dir, "progress")
	if err = os.WriteFile(dirty, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	var w workspace
	branch, fresh, err := w.checkout(ctx, g, dir, workspaceDir{Branch: "agent/test"}, repo)
	if err != nil || fresh || branch != "agent/test" {
		t.Fatal("switch refused", err)
	}
	if u, err := g.run(ctx, dir, nil, "remote", "get-url", "origin"); err != nil || u != remote.URL {
		t.Fatal("stale origin", err)
	}
	if content, err := os.ReadFile(dirty); err != nil || string(content) != "keep" {
		t.Fatal("dirty checkout lost")
	}
}
