package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

func registryCommand(bin string, args []string) bool {
	if bin == "npx" {
		return true
	}
	for _, arg := range args {
		switch arg {
		case "install", "i", "add", "update", "up", "create", "install-test", "it":
			return true
		case "upgrade", "dlx", "fetch":
			if bin == "pnpm" {
				return true
			}
		case "ci", "exec", "x", "init", "pack":
			if bin == "npm" {
				return true
			}
		}
	}
	return false
}

type npmTail struct {
	mu   sync.Mutex
	data []byte
}

func (t *npmTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := len(p)
	if n >= npmTailSize {
		t.data = append(t.data[:0], p[n-npmTailSize:]...)
	} else {
		if drop := len(t.data) + n - npmTailSize; drop > 0 {
			t.data = slices.Delete(t.data, 0, drop)
		}
		t.data = append(t.data, p...)
	}
	return n, nil
}

func markNPM(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return f.Close()
}

func PackageCommand(ctx context.Context, bin, binary string, args []string, in io.Reader, out, stderr io.Writer) error {
	if !filepath.IsAbs(binary) || (bin != "npm" && bin != "pnpm" && bin != "npx") {
		return errPolicyRefused
	}
	return runPackage(ctx, bin, binary, args, in, out, stderr, npmRegistry)
}

func runPackage(ctx context.Context, bin, binary string, args []string, in io.Reader, out, stderr io.Writer, registry string) error {
	command := func() *exec.Cmd {
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Stdin = in
		cmd.Stdout = out
		cmd.Stderr = stderr
		return cmd
	}
	dir := os.Getenv(npmDirEnv)
	if dir == "" || !registryCommand(bin, args) {
		return command().Run()
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	work, err := os.MkdirTemp(dir, "command-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	handled := filepath.Join(work, "handled")
	parent := os.Getenv(npmHandledEnv)
	if filepath.Base(parent) == "handled" && filepath.Dir(filepath.Dir(parent)) == dir && strings.HasPrefix(filepath.Base(filepath.Dir(parent)), "command-") {
		defer func() {
			if _, err := os.Lstat(handled); err == nil {
				if info, err := os.Lstat(filepath.Dir(parent)); err == nil && info.IsDir() {
					_ = markNPM(parent)
				}
			}
		}()
	}
	root, project := npmRepository(ctx, cwd, registry)
	marker := filepath.Join(dir, workspaceName("nocobase-scope", root))
	_, err = os.Lstat(marker)
	scoped := err == nil
	ask := func(reason, pkg string) string {
		if markNPM(handled) != nil {
			return ""
		}
		var result struct{ Token string }
		if err := queryGit(ctx, helperRequest{Action: "npmToken", Reason: reason, Package: pkg}, &result); err != nil {
			fmt.Fprintln(stderr, "The application could not provide the NocoBase private registry token.")
			return ""
		}
		if result.Token == "" {
			fmt.Fprintln(stderr, "No NocoBase private registry token is configured. Check Settings › License.")
		}
		return result.Token
	}
	type outcome struct {
		err     error
		refused bool
		missing string
	}
	attempt := func(token string, scope bool) outcome {
		scratch, err := os.MkdirTemp(work, "attempt-")
		if err != nil {
			return outcome{err: err}
		}
		defer os.RemoveAll(scratch)
		env, err := npmConfig(scratch, bin, binary, registry, token, scope)
		if err != nil {
			return outcome{err: err}
		}
		var tail npmTail
		cmd := command()
		cmd.Env = append(env, npmHandledEnv+"="+handled)
		cmd.Stdout = io.MultiWriter(out, &tail)
		cmd.Stderr = io.MultiWriter(stderr, &tail)
		err = cmd.Run()
		if err == nil || ctx.Err() != nil {
			return outcome{err: err}
		}
		text := string(tail.data)
		refused := npmDenied(text, registry, npmRefused) || bin != "pnpm" && npmAuthCode.MatchString(text) && npmLogRefused(filepath.Join(scratch, "logs"), registry)
		if refused && token != "" {
			fmt.Fprintln(stderr, "The NocoBase private registry refused the token. Check Settings › License.")
		}
		var missing string
		if !project.elsewhere && token == "" {
			missing = npmMissing(text, registry)
		}
		return outcome{err, refused, missing}
	}
	if project.declared {
		return attempt(ask("declared", ""), false).err
	}
	if scoped {
		return attempt(ask("notFound", ""), true).err
	}
	first := attempt("", false)
	if first.err == nil || !first.refused && first.missing == "" {
		return first.err
	}
	if _, err = os.Lstat(handled); !errors.Is(err, os.ErrNotExist) {
		return first.err
	}
	reason := "notFound"
	if first.refused {
		reason = "unauthorized"
	}
	token := ask(reason, first.missing)
	if token == "" || ctx.Err() != nil {
		return first.err
	}
	if err = markNPM(marker); err != nil {
		return err
	}
	fmt.Fprintln(stderr, "Retrying once with the NocoBase private registry.")
	return attempt(token, true).err
}
