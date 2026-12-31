package runner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type npmCredential struct {
	once  sync.Once
	token string
	err   error
}

func (b *gitBroker) npmToken(ctx context.Context, reason, pkg string) (string, error) {
	if reason != "declared" && reason != "notFound" && reason != "unauthorized" || len(pkg) > 214 || strings.ContainsAny(pkg, "\r\n\x00") {
		return "", errRepoDenied
	}
	if ctx.Err() != nil {
		return "", context.Cause(ctx)
	}
	b.npm.once.Do(func() {
		issue, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		body := fields{"attempt": b.attempt, "reason": reason}
		if pkg != "" {
			body["package"] = pkg
		}
		var answer struct{ Token json.RawMessage }
		if err := b.api.post(issue, b.route+"npmCredentials", body, &answer); err != nil {
			b.npm.err = errRepoUnavailable
			if lostWork(err) {
				b.npm.err = errReleased
				b.lost(errReleased)
			}
			return
		}
		if string(answer.Token) == "null" {
			return
		}
		var token string
		if json.Unmarshal(answer.Token, &token) != nil || token == "" || strings.ContainsAny(token, "\x00\r\n") {
			b.npm.err = errRepoUnavailable
			return
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		b.secrets = append(b.secrets, token)
		b.redact.Store(redactor(b.secrets))
		b.npm.token = token
	})
	if ctx.Err() != nil {
		return "", context.Cause(ctx)
	}
	return b.npm.token, b.npm.err
}

func (s Store) packageTools(ctx context.Context, w *workspace, o offer, api apiClient, lost context.CancelCauseFunc, dir, helper string) error {
	enabled := false
	for _, name := range []string{"npm", "npx", "pnpm"} {
		if o.CLI.Name == name {
			continue
		}
		real, err := s.hostBinary(name)
		if err != nil {
			continue
		}
		if w.git.broker != nil && w.git.broker.tools[name].Bin != "" {
			return errPolicyRefused
		}
		script := "#!/bin/sh\nexec " + gitQuote(helper) + " package-tool " + name + " " + gitQuote(real) + " \"$@\"\n"
		if err = os.WriteFile(filepath.Join(dir, name), []byte(script), 0700); err != nil {
			return err
		}
		enabled = true
	}
	if !enabled {
		return nil
	}
	if w.git.broker == nil {
		b, err := newGitBroker(api, o, checkoutGit{}, lost)
		if err != nil {
			return err
		}
		w.git.broker = b
		if _, err = w.serveGit(ctx, helper); err != nil {
			return err
		}
	}
	if node, err := s.hostBinary("node"); err == nil && o.CLI.Name != "node" {
		if w.git.broker.tools["node"].Bin != "" {
			return errPolicyRefused
		}
		if err = os.Symlink(node, filepath.Join(dir, "node")); err != nil {
			return err
		}
	}
	npmDir := filepath.Join(w.temp, "npm")
	if err := os.Mkdir(npmDir, 0700); err != nil {
		return err
	}
	w.env = append(w.env, npmDirEnv+"="+npmDir, "pnpm_config_pm_on_fail=ignore", "npm_config_manage_package_manager_versions=false")
	return nil
}
