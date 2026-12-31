package runner

import (
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"os/user"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

type sshTarget struct{ user, host, port, path string }

type sshIdentity struct {
	target   sshTarget
	config   ssh.ClientConfig
	readOnly bool
}

type sshFailure string

const (
	sshAuth    sshFailure = "authFailed"
	sshPin     sshFailure = "hostKeyMismatch"
	sshPush    sshFailure = "pushRejected"
	sshConnect sshFailure = "unreachable"
)

func (e sshFailure) Error() string {
	switch e {
	case sshPin:
		return "SSH host key verification failed. Recheck the Git server fingerprint."
	case sshPush:
		return "SSH push was rejected. Check write access for the deployment key and branch permissions."
	case sshConnect:
		return "The SSH connection failed. Check that the Git server is reachable."
	default:
		return "SSH authentication failed. Check the deployment key and repository access."
	}
}

func sshAddress(raw string) (sshTarget, bool) {
	var t sshTarget
	t.port = "22"
	if strings.HasPrefix(raw, "ssh://") {
		u, err := url.Parse(raw)
		if err != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery || len(u.Path) < 2 {
			return t, false
		}
		if _, ok := u.User.Password(); ok {
			return t, false
		}
		t.user, t.host, t.path = u.User.Username(), strings.ToLower(u.Hostname()), u.Path
		if p := u.Port(); p != "" {
			n, err := strconv.ParseUint(p, 10, 16)
			if err != nil || n == 0 {
				return t, false
			}
			t.port = strconv.Itoa(int(n))
		}
	} else if m := scpGit.FindStringSubmatch(raw); m != nil && !strings.Contains(raw, "://") {
		t.user, t.host, t.path = strings.TrimSuffix(m[1], "@"), strings.Trim(strings.ToLower(m[2]), "[]"), m[3]
	} else {
		return t, false
	}
	return t, t.host != "" && !strings.HasPrefix(t.host, "-") && !strings.HasPrefix(t.user, "-") && !strings.ContainsAny(t.user+t.host, "@ /\\\t\r\n\x00") && !strings.ContainsAny(t.path, "\x00\r\n")
}

func gitTransportSwitch(old, raw string) bool {
	t, ok := sshAddress(old)
	if !ok {
		t, ok = sshAddress(raw)
		raw = old
	}
	if !ok {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Scheme != "https" && u.Scheme != "http" {
		return false
	}
	normalize := func(s string) string { return strings.TrimSuffix(strings.Trim(s, "/"), ".git") }
	web, path := normalize(u.Path), normalize(t.path)
	return path != "" && (web == path || strings.HasSuffix(web, "/"+path))
}

var markedHost = regexp.MustCompile(`(?m)^\s*@`)

func (b *gitBroker) addSSH(raw string, auth repoSSH, readOnly bool) error {
	t, ok := sshAddress(raw)
	if !ok || len(auth.PrivateKey) > 32768 {
		return sshAuth
	}
	if len(auth.KnownHosts) == 0 || len(auth.KnownHosts) > 65536 || markedHost.MatchString(auth.KnownHosts) {
		return sshPin
	}
	if b.ssh == nil {
		b.ssh = make(map[sshTarget]*sshIdentity)
	}
	if b.ssh[t] != nil {
		return sshAuth
	}
	signer, err := ssh.ParsePrivateKey([]byte(strings.TrimSpace(auth.PrivateKey) + "\n"))
	if err != nil {
		return sshAuth
	}
	// Only public host pins go through the file-based knownhosts parser.
	f, err := os.CreateTemp("", "nb-hosts-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(auth.KnownHosts + "\n")
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	check, err := knownhosts.New(f.Name())
	if err != nil {
		return sshPin
	}
	login := t.user
	if login == "" {
		current, err := user.Current()
		if err != nil {
			return sshAuth
		}
		login = current.Username
	}
	b.ssh[t] = &sshIdentity{target: t, readOnly: readOnly, config: ssh.ClientConfig{User: login, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: func(name string, addr net.Addr, key ssh.PublicKey) error {
		if check(name, addr, key) != nil {
			return sshPin
		}
		return nil
	}}}
	b.secrets = append(b.secrets, auth.PrivateKey)
	return nil
}

func (b *gitBroker) sshRequest(args []string) (*sshIdentity, string) {
	if len(args) < 2 || len(args)%2 != 0 {
		return nil, ""
	}
	target, command := args[len(args)-2], args[len(args)-1]
	port := "22"
	for i := 0; i < len(args)-2; i += 2 {
		if args[i] == "-o" && args[i+1] == "SendEnv=GIT_PROTOCOL" {
			continue
		}
		if args[i] != "-p" {
			return nil, ""
		}
		n, err := strconv.ParseUint(args[i+1], 10, 16)
		if err != nil || n == 0 {
			return nil, ""
		}
		port = strconv.Itoa(int(n))
	}
	login, host, found := strings.Cut(target, "@")
	if !found {
		login, host = "", target
	}
	host = strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"))
	for t, key := range b.ssh {
		if t.host != host || t.user != login || t.port != port {
			continue
		}
		path := strings.ReplaceAll(gitQuote(t.path), "!", "'\\!'")
		if command == "git-upload-pack "+path || !key.readOnly && (command == "git-receive-pack "+path || command == "git-upload-archive "+path) {
			return key, command
		}
	}
	return nil, ""
}

func (k *sshIdentity) connect(ctx context.Context) (*ssh.Client, error) {
	address := net.JoinHostPort(k.target.host, k.target.port)
	dialer := net.Dialer{Timeout: 15 * time.Second}
	raw, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, sshConnect
	}
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer stop()
	raw.SetDeadline(time.Now().Add(15 * time.Second))
	c, ch, reqs, err := ssh.NewClientConn(raw, address, &k.config)
	if err != nil {
		raw.Close()
		if errors.Is(err, sshPin) || strings.Contains(err.Error(), "no common algorithm for host key") {
			return nil, sshPin
		}
		var netErr net.Error
		if errors.As(err, &netErr) {
			return nil, sshConnect
		}
		return nil, sshAuth
	}
	raw.SetDeadline(time.Time{})
	return ssh.NewClient(c, ch, reqs), nil
}
