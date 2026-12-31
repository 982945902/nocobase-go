package runner

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const gitSocketEnv = "NOCOBASE_RUNNER_GIT_CREDENTIAL_SOCKET"
const gitNonceEnv = "NOCOBASE_RUNNER_GIT_CREDENTIAL_NONCE"

type helperRequest struct {
	Args            []string
	Reason, Package string
	Bin             string
	Action          string
	Protocol        string
	Host            string
	Path            string
	Password        string
}

func (b *gitBroker) answer(ctx context.Context, req helperRequest) (gitGrant, error) {
	for raw := range b.entries {
		u, _ := url.Parse(raw)
		if req.Protocol != u.Scheme || req.Host != u.Host || req.Path != strings.TrimPrefix(u.Path, "/") {
			continue
		}
		switch req.Action {
		case "get":
			return b.get(ctx, raw)
		case "erase":
			b.erase(raw, req.Password)
			return gitGrant{}, nil
		}
	}
	return gitGrant{}, errRepoDenied
}

func (w *workspace) serveGit(ctx context.Context, helper string) (string, error) {
	b := w.git.broker
	dir, err := os.MkdirTemp("", "nb-git-")
	if err != nil {
		return "", err
	}
	if len(filepath.Join(dir, "s")) > 100 {
		os.Remove(dir)
		dir, err = os.MkdirTemp("/tmp", "nb-git-")
		if err != nil {
			return "", err
		}
	}
	path := filepath.Join(dir, "s")
	l, err := net.Listen("unix", path)
	if err != nil {
		os.Remove(dir)
		return "", err
	}
	if err = os.Chmod(path, 0600); err != nil {
		l.Close()
		os.Remove(dir)
		return "", err
	}
	nonce := rand.Text()
	ctx, cancel := context.WithCancel(ctx)
	srv := &http.Server{ReadTimeout: 3 * time.Second, WriteTimeout: 35 * time.Second, IdleTimeout: time.Second, MaxHeaderBytes: 4096, BaseContext: func(net.Listener) context.Context { return ctx }, Handler: http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || subtle.ConstantTimeCompare([]byte(nonce), []byte(r.Header.Get("X-Run-Nonce"))) != 1 {
			out.WriteHeader(http.StatusForbidden)
			return
		}
		var req helperRequest
		if json.NewDecoder(http.MaxBytesReader(out, r.Body, 64<<10)).Decode(&req) != nil {
			out.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.Action == "ssh" {
			b.serveSSH(ctx, out, req.Args)
			return
		}
		if b.route == "" {
			out.WriteHeader(http.StatusForbidden)
			return
		}
		if req.Action == "npmToken" {
			token, err := b.npmToken(ctx, req.Reason, req.Package)
			if err != nil || ctx.Err() != nil {
				out.WriteHeader(http.StatusForbidden)
				return
			}
			out.Header().Set("Cache-Control", "no-store")
			_ = json.NewEncoder(out).Encode(fields{"token": token})
			return
		}
		if req.Action == "tool" {
			tool, ok := b.tools[req.Bin]
			if !ok || ctx.Err() != nil {
				out.WriteHeader(http.StatusForbidden)
				return
			}
			path, err := w.store.hostBinary(tool.Bin)
			if err != nil {
				out.WriteHeader(http.StatusNotFound)
				return
			}
			out.Header().Set("Cache-Control", "no-store")
			_ = json.NewEncoder(out).Encode(toolBinding{Tool: tool, Path: path})
			return
		}
		grant, err := b.answer(r.Context(), req)
		if err != nil || ctx.Err() != nil {
			out.WriteHeader(http.StatusForbidden)
			return
		}
		out.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(out).Encode(grant)
	})}

	w.cleanup = append(w.cleanup, func() error { cancel(); err := srv.Close(); _ = l.Close(); return errors.Join(err, os.Remove(dir)) })
	w.env = append(w.env, gitSocketEnv+"="+path, gitNonceEnv+"="+nonce)
	if len(b.ssh) > 0 {
		settings := []string{"GIT_SSH_COMMAND=" + gitQuote(helper) + " git-ssh", "GIT_SSH_VARIANT=ssh"}
		w.git.env = append(w.git.env, gitSocketEnv+"="+path, gitNonceEnv+"="+nonce)
		w.git.env = append(w.git.env, settings...)
		w.env = append(w.env, settings...)
	}
	b.secrets = append(b.secrets, w.secrets...)
	b.secrets = append(b.secrets, nonce)
	b.redact.Store(redactor(b.secrets))
	go srv.Serve(l)
	return "!" + gitQuote(helper) + " git-credential", nil
}

func queryGit(ctx context.Context, req helperRequest, value any) error {
	socket, nonce := os.Getenv(gitSocketEnv), os.Getenv(gitNonceEnv)
	if socket == "" || nonce == "" {
		return errRepoDenied
	}
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	payload, _ := json.Marshal(req)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix/", bytes.NewReader(payload))
	if err != nil {
		return errRepoDenied
	}
	request.Header.Set("X-Run-Nonce", nonce)
	transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	response, err := transport.RoundTrip(request)
	if err != nil {
		return errRepoDenied
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return errRepoDenied
	}
	return json.NewDecoder(io.LimitReader(response.Body, 128<<10)).Decode(value)
}

// GitCredentialHelper is invoked only by Git. Never consult machine-wide helpers or persist a credential.
func GitCredentialHelper(ctx context.Context, action string, in io.Reader, out io.Writer) error {
	if action != "get" && action != "erase" {
		return nil
	}
	fail := func() error {
		if action == "get" {
			_, err := io.WriteString(out, "quit=1\n")
			return err
		}
		return nil
	}

	var req helperRequest
	req.Action = action
	input := &io.LimitedReader{R: in, N: 64 << 10}
	scanner := bufio.NewScanner(input)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			break
		}
		k, v, _ := strings.Cut(line, "=")
		switch k {
		case "protocol":
			req.Protocol = v
		case "host":
			req.Host = v
		case "path":
			req.Path = v
		case "password":
			req.Password = v
		}
	}
	if scanner.Err() != nil || input.N == 0 {
		return fail()
	}
	var grant gitGrant
	if err := queryGit(ctx, req, &grant); err != nil {
		return fail()
	}
	if action == "erase" {
		return nil
	}
	if !grant.valid() {
		return fail()
	}
	_, err := fmt.Fprintf(out, "username=%s\npassword=%s\n", grant.Username, grant.Password)
	return err
}
