package runner

import (
	"context"
	"errors"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"nocobase.local/server/internal/gittool"
)

type hostTool struct {
	Bin string
	URL string
	Env fields
}

type toolBinding struct {
	Tool hostTool
	Path string
}

var hostIdentities = map[string]*regexp.Regexp{
	"gh":    regexp.MustCompile("github[.]com/cli/cli"),
	"glab":  regexp.MustCompile("(?m)^glab(?: version)? v?[0-9]"),
	"gt":    regexp.MustCompile("gitea[.]com/gitea/cli"),
	"gitee": regexp.MustCompile("(?m)^gitee version v?[0-9]"),
}

func (b *gitBroker) bindTools(tools []hostTool) error {
	if len(tools) > 8 {
		return errRepoDenied
	}
	if len(tools) == 0 {
		return nil
	}
	b.tools = make(map[string]hostTool, len(tools))
	for _, t := range tools {
		if !gittool.Valid(t.Bin, t.Env) || t.Bin == "git" || b.entries[t.URL] == nil || b.tools[t.Bin].Bin != "" {
			return errRepoDenied
		}
		for k, v := range t.Env {
			if reservedEnv(k) {
				return errRepoDenied
			}
			if s, ok := v.(string); ok && strings.ContainsRune(s, 0) {
				return errRepoDenied
			}
		}
		b.tools[t.Bin] = t
	}
	return nil
}

func (s Store) hostBinary(name string) (string, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		return "", err
	}
	return s.executablePath(path)
}

func (s Store) installHostTools(ctx context.Context, w *workspace, o offer, api apiClient, lost context.CancelCauseFunc) error {
	if os.PathSeparator != '/' {
		return nil
	}
	bins := []string{"git", "gh", "glab", "gt", "gitee"}
	var bound map[string]hostTool
	if w.git.broker != nil {
		bound = w.git.broker.tools
		for name := range bound {
			if !slices.Contains(bins, name) {
				bins = append(bins, name)
			}
		}
	}
	helper, err := os.Executable()
	if err != nil {
		return err
	}
	dir := filepath.Join(w.temp, "host-tools")
	if err = os.Mkdir(dir, 0700); err != nil {
		return err
	}
	for _, bin := range bins {
		_, credentialed := bound[bin]
		if bin == o.CLI.Name {
			if credentialed {
				return errPolicyRefused
			}
			continue
		}
		call := gitQuote(helper) + " host-tool " + gitQuote(bin) + " \"$@\""
		script := "#!/bin/sh\n"
		if credentialed {
			script += "exec " + call + "\n"
		} else {
			real, err := s.hostBinary(bin)
			if err != nil {
				continue
			}
			script += gitQuote(helper) + " host-guard " + gitQuote(bin) + " \"$@\" || exit 1\nexec " + gitQuote(real) + " \"$@\"\n"
		}
		if err = os.WriteFile(filepath.Join(dir, bin), []byte(script), 0700); err != nil {
			return err
		}
	}
	if err = s.packageTools(ctx, w, o, api, lost, dir, helper); err != nil {
		return err
	}
	for i, pair := range w.env {
		if path, ok := strings.CutPrefix(pair, "PATH="); ok {
			w.env[i] = "PATH=" + dir + string(os.PathListSeparator) + path
			break
		}
	}
	return nil
}

var errToolCommand = errors.New("refused: the requested command could change credentials or the run's host")

func HostTool(ctx context.Context, bound bool, bin string, args []string, in io.Reader, out, stderr io.Writer) error {
	if !bound {
		if !allowHostCommand(bin, args, "") {
			return errToolCommand
		}
		return nil
	}
	var spec toolBinding
	if err := queryGit(ctx, helperRequest{Action: "tool", Bin: bin}, &spec); err != nil || spec.Tool.Bin != bin || !gittool.Valid(bin, spec.Tool.Env) || !filepath.IsAbs(spec.Path) {
		return errors.New("the run's repository tool is unavailable")
	}
	base, _ := spec.Tool.Env["GITEA_INSTANCE_URL"].(string)
	if !allowHostCommand(bin, args, base) {
		return errToolCommand
	}
	if identity := hostIdentities[bin]; identity != nil {
		probe, cancel := context.WithTimeout(ctx, 5*time.Second)
		cmd := exec.CommandContext(probe, spec.Path, "--version")
		cmd.Env = []string{"PATH=" + trustedPath(), "NO_COLOR=1", "HOME=" + os.Getenv("HOME")}
		output, err := cmd.CombinedOutput()
		cancel()
		if err != nil || !identity.Match(output) {
			return errors.New("the installed binary does not identify as the required code host CLI")
		}
	}
	u, err := url.Parse(spec.Tool.URL)
	if err != nil {
		return errRepoDenied
	}
	var grant gitGrant
	if err = queryGit(ctx, helperRequest{Action: "get", Protocol: u.Scheme, Host: u.Host, Path: strings.TrimPrefix(u.Path, "/")}, &grant); err != nil || !grant.valid() {
		return errRepoDenied
	}
	env := slices.DeleteFunc(os.Environ(), func(pair string) bool {
		key, _, _ := strings.Cut(pair, "=")
		return key == gitNonceEnv || key == gitSocketEnv
	})
	for k, v := range spec.Tool.Env {
		val, literal := v.(string)
		if !literal {
			val = grant.Username
			if v.(fields)["credential"] == "password" {
				val = grant.Password
			}
		}
		env = append(env, k+"="+val)
	}
	switch bin {
	case "gitee":
		env = append(env, "GITEE_API_PREFIX=https://gitee.com/api/v5", "GITEE_GO_API_HOST=go-api.gitee.com")
		args = append([]string{"--hostname", "gitee.com"}, args...)
	case "gt":
		if !sameInstance(base, strings.TrimSuffix(base, "/")+"/repo") {
			return errToolCommand
		}
		env = slices.DeleteFunc(env, func(s string) bool {
			key, _, _ := strings.Cut(s, "=")
			switch key {
			case "GITEA_CLI_HOST", "GITEA_CLI_USER", "GITEA_CLI_REPO", "GITEA_INSTANCE_INSECURE", "GITEA_INSTANCE_SSH_HOST", "GITEA_SERVER_URL":
				return true
			}
			return false
		})
		dir, err := os.MkdirTemp("", "gt-config-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		env = append(env, "GITEA_CLI_HOST="+base, "GITEA_CLI_NO_EXTENSIONS=1", "GITEA_CLI_NO_UPDATE_NOTIFIER=1", "GITEA_CLI_CONFIG_DIR="+dir)
		args = append([]string{"--host", base}, args...)
	}
	cmd := exec.CommandContext(ctx, spec.Path, args...)
	cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = env, in, out, stderr
	return cmd.Run()
}
