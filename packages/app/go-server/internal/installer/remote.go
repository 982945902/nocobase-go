package installer

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

func Bundle(ctx context.Context, output, executable string) error {
	if executable == "" {
		var err error
		executable, err = os.Executable()
		if err != nil {
			return err
		}
	}
	if _, err := detectBinary(executable); err != nil {
		return err
	}
	return createTar(output, func(w *tar.Writer) error { return tarFile(ctx, w, executable, "installer/app-installer", nil) })
}

type SSHOptions struct {
	Host, Identity, Config, Executable string
	Port                               int
	Timeout                            time.Duration
}
type RemoteRequest struct {
	Args          []string          `json:"args"`
	Env           map[string]string `json:"env,omitempty"`
	ArchiveDigest string            `json:"archiveDigest,omitempty"`
}

var sshHost = regexp.MustCompile(`^(?:[A-Za-z0-9_.-]+@)?[A-Za-z0-9.:[\]_-]+$`)
var remoteTemp = regexp.MustCompile(`^/tmp/nocobase-deploy\.[A-Za-z0-9]+$`)

func shell(value string) string { return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'" }

// Remote sends a self-contained native installer and optional archive using standard SSH.
// The request is sent on stdin so config secrets never become command arguments.
func Remote(ctx context.Context, o SSHOptions, request RemoteRequest, root, archive string) ([]byte, int, error) {
	if !sshHost.MatchString(o.Host) || strings.HasPrefix(o.Host, "-") || !path.IsAbs(root) {
		return nil, 2, failure("INVALID_USAGE", 2, "SSH requires a host or alias and an absolute --dir")
	}
	if o.Port < 0 || o.Port > 65535 {
		return nil, 2, failure("INVALID_USAGE", 2, "invalid SSH port")
	}
	args := []string{"-T", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=15"}
	if o.Port > 0 {
		args = append(args, "-p", strconv.Itoa(o.Port))
	}
	if o.Identity != "" {
		args = append(args, "-i", o.Identity)
	}
	if o.Config != "" {
		args = append(args, "-F", o.Config)
	}
	args = append(args, "--", o.Host)
	timeout := o.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	invoke := func(parent context.Context, command string, input io.Reader) ([]byte, []byte, error) {
		c, cancel := context.WithTimeout(parent, timeout)
		defer cancel()
		cmd := exec.CommandContext(c, "ssh", append(args, command)...)
		cmd.Stdin = input
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if c.Err() != nil {
			err = errors.Join(err, c.Err())
		}
		return out, stderr.Bytes(), err
	}
	exe := o.Executable
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return nil, 1, err
		}
	}
	target, err := detectBinary(exe)
	if err != nil {
		return nil, 2, err
	}
	arch := map[string]string{"x64": "x86_64", "ia32": "i686", "arm64": "aarch64", "riscv64": "riscv64", "ppc64le": "ppc64le", "ppc64": "ppc64", "s390x": "s390x", "arm": "armv7l"}[target.Arch]
	if target.Platform == "darwin" && target.Arch == "arm64" {
		arch = "arm64"
	}
	probe, stderr, err := invoke(ctx, `uname -s && uname -m`, nil)
	if err != nil {
		return nil, 1, failure("SSH_PREFLIGHT_FAILED", 1, "SSH preflight failed: %v %s", err, strings.TrimSpace(string(stderr)))
	}
	fields := strings.Fields(string(probe))
	if len(fields) != 2 || strings.ToLower(fields[0]) != target.Platform || fields[1] != arch {
		return nil, 2, failure("BUILD_TARGET_MISMATCH", 2, "remote platform %q does not match installer %s/%s; supply a matching --ssh-installer binary", strings.TrimSpace(string(probe)), target.Platform, target.Arch)
	}
	out, stderr, err := invoke(ctx, `umask 077; mktemp -d /tmp/nocobase-deploy.XXXXXXXXXX`, nil)
	if err != nil {
		return nil, 1, failure("SSH_PREFLIGHT_FAILED", 1, "cannot create remote staging directory: %v %s", err, strings.TrimSpace(string(stderr)))
	}
	staging := strings.TrimSpace(string(out))
	if !remoteTemp.MatchString(staging) {
		return nil, 1, failure("SSH_PREFLIGHT_FAILED", 1, "invalid SSH staging directory response")
	}
	cleanup := true
	defer func() {
		if cleanup {
			c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer cancel()
			_, _, _ = invoke(c, "rm -rf -- "+shell(staging), nil)
		}
	}()
	transfer := func(local, name string) (string, error) {
		f, err := os.Open(local)
		if err != nil {
			return "", err
		}
		defer f.Close()
		sum := sha256.New()
		_, stderr, err := invoke(ctx, "umask 077; cat > "+shell(staging+"/"+name), io.TeeReader(f, sum))
		if err != nil {
			return "", fmt.Errorf("upload %s: %w: %s", name, err, strings.TrimSpace(string(stderr)))
		}
		return hex.EncodeToString(sum.Sum(nil)), nil
	}
	executableDigest, err := transfer(exe, "installer")
	if err != nil {
		return nil, 1, fail("SSH_TRANSFER_FAILED", 1, err)
	}
	if archive != "" {
		request.ArchiveDigest, err = transfer(archive, "app.tar.gz")
		if err != nil {
			return nil, 1, fail("SSH_TRANSFER_FAILED", 1, err)
		}
	}
	data, err := json.Marshal(request)
	if err != nil {
		return nil, 1, err
	}
	program := shell(staging + "/installer")
	command := fmt.Sprintf(`cd %s && if command -v sha256sum >/dev/null 2>&1; then sum=$(sha256sum installer); else sum=$(shasum -a 256 installer); fi && test "${sum%%%% *}" = %s && chmod 700 %s && exec %s remote-entry`, shell(staging), shell(executableDigest), program, program)
	cleanup = false
	out, stderr, err = invoke(ctx, command, bytes.NewReader(data))
	var result struct {
		OK *bool `json:"ok"`
	}
	if json.Unmarshal(out, &result) == nil && result.OK != nil {
		if err == nil {
			cleanup = true
			return out, 0, nil
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() >= 1 && exit.ExitCode() <= 4 {
			return out, exit.ExitCode(), nil
		}
	}
	return nil, 1, failure("REMOTE_STATE_UNKNOWN", 1, "remote installer completion is unknown; query status before retrying; staging %s: %v %s", staging, err, strings.TrimSpace(string(stderr)))
}

func ReadRemoteRequest(ctx context.Context, in io.Reader) (RemoteRequest, error) {
	var r RemoteRequest
	root, err := os.Getwd()
	if err != nil {
		return r, err
	}
	staging := filepath.ToSlash(root)
	if runtime.GOOS == "darwin" {
		staging = strings.TrimPrefix(staging, "/private")
	}
	if !remoteTemp.MatchString(staging) {
		return r, fmt.Errorf("remote-entry requires the installer staging directory")
	}
	if err = json.NewDecoder(io.LimitReader(in, 1<<20)).Decode(&r); err != nil {
		return r, err
	}
	if len(r.Args) == 0 {
		return r, fmt.Errorf("missing remote command")
	}
	switch r.Args[0] {
	case "install", "upgrade", "rollback", "status", "deploy", "start", "stop", "restart":
	default:
		return r, fmt.Errorf("invalid remote command")
	}
	for _, key := range r.Args[1:] {
		if !strings.HasPrefix(key, "-") {
			continue
		}
		name, _, _ := strings.Cut(strings.TrimLeft(key, "-"), "=")
		if name == "ssh" || name == "archive" {
			return r, fmt.Errorf("invalid remote option")
		}
	}
	if r.ArchiveDigest != "" {
		file := filepath.Join(root, "app.tar.gz")
		in, e := os.Open(file)
		if e != nil {
			return r, e
		}
		defer in.Close()
		sum := sha256.New()
		if _, err = io.Copy(sum, contextReader{ctx, in}); err != nil {
			return r, err
		}
		if hex.EncodeToString(sum.Sum(nil)) != r.ArchiveDigest {
			return r, fmt.Errorf("uploaded deployment archive failed digest verification")
		}
		r.Args = append(r.Args, "--archive", file)
	}
	for key, value := range r.Env {
		if !strings.HasPrefix(key, "NOCOBASE_INSTALLER_SECRET_") || !envName.MatchString(key) {
			return r, fmt.Errorf("invalid forwarded variable name")
		}
		if err = os.Setenv(key, value); err != nil {
			return r, err
		}
	}
	return r, nil
}
