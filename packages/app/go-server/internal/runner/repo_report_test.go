package runner

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRepositoryReport(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	origin, base := localRepository(t)
	git, err := localGit(Settings{AllowLocalRepos: true})
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	home := t.TempDir()
	root, err := filepath.EvalSymlinks(work)
	if err != nil {
		t.Fatal(err)
	}
	var o offer
	o.Run.Lease = time.Now().Add(time.Minute)
	o.Workspace.Dirs = []workspaceDir{{Kind: "repo", Path: "task", URL: origin, DefaultBranch: "main", Branch: "agent/initial"}}
	o.Workspace.Git, err = json.Marshal(fields{"author": fields{"name": "Local Author", "email": "local@example.test"}, "trailers": []string{"Reviewed-by: Local\r\nAgent", "Reviewed-by: Local Agent"}})
	if err != nil {
		t.Fatal(err)
	}
	prepare := func() *workspace {
		t.Helper()
		w := &workspace{path: root, temp: t.TempDir(), store: Store{Home: home}}
		t.Cleanup(func() { w.close() })
		if err := w.checkouts(ctx, Settings{AllowCheckout: true, AllowLocalRepos: true}, policyRule{}, o, apiClient{}, nil); err != nil {
			t.Fatal(err)
		}
		return w
	}
	w := prepare()
	dir := filepath.Join(root, "task")
	run := func(where string, args ...string) string {
		t.Helper()
		out, err := git.run(ctx, where, nil, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	plugin := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, git.bin, args...)
		cmd.Dir = dir
		cmd.Env = append([]string{"PATH=" + trustedPath(), "HOME=" + work}, w.env...)
		data, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %s: %v", args[0], err)
		}
		return strings.TrimSpace(string(data))
	}
	report := func(branch, head string, pushed bool) {
		t.Helper()
		entry := w.reportRepos(ctx)[0]
		if entry["url"] != origin || entry["targetBranch"] != "agent/initial" || entry["branch"] != branch || entry["localBranch"] != branch || entry["headSha"] != head || entry["pushed"] != pushed || entry["failure"] != nil {
			t.Fatalf("unexpected report: %v", entry)
		}
	}
	report("agent/initial", base, true)
	if run(origin, "for-each-ref", "--format=%(refname)", "refs/heads/agent/initial") != "" {
		t.Fatal("report pushed a branch")
	}
	plugin("checkout", "-q", "-b", "fix/current")
	dirty := filepath.Join(dir, "local.txt")
	if err = os.WriteFile(dirty, []byte("uncommitted"), 0600); err != nil {
		t.Fatal(err)
	}
	w = prepare()
	report("fix/current", base, false)
	if data, err := os.ReadFile(dirty); err != nil || string(data) != "uncommitted" {
		t.Fatal("local changes lost")
	}
	plugin("add", "local.txt")
	plugin("commit", "-qm", "work")
	if message := plugin("log", "-1", "--format=%an%n%B"); !strings.HasPrefix(message, "Local Author\n") || strings.Count(message, "Reviewed-by: Local Agent") != 1 {
		t.Fatalf("unexpected author or trailer: %q", message)
	}
	head := plugin("rev-parse", "HEAD")
	report("fix/current", head, false)
	plugin("push", "-q", "origin", "HEAD:refs/heads/fix/current")
	report("fix/current", head, true)
	plugin("commit", "-q", "--allow-empty", "-m", "another commit")
	plugin("push", "-q", "origin", "HEAD:refs/heads/fix/current")
	plugin("checkout", "--detach", "-q", head)
	w = prepare()
	report("detached HEAD", head, true)
	run(origin, "branch", "-D", "fix/current")
	report("detached HEAD", head, false)
	if err = os.WriteFile(filepath.Join(dir, ".git", "commondir"), []byte("../..\n"), 0600); err != nil {
		t.Fatal(err)
	}
	failure := w.reportRepos(ctx)[0]
	if failure["headSha"] != "" || failure["pushed"] != false || failure["branch"] != "agent/initial" || failure["failure"].(fields)["reason"] != "error" {
		t.Fatal("unexpected redirected metadata report", failure)
	}
	if err = os.Remove(filepath.Join(dir, ".git", "commondir")); err != nil {
		t.Fatal(err)
	}
	run(dir, "config", "core.worktree", origin)
	if _, _, err = w.checkout(ctx, git, dir, o.Workspace.Dirs[0], repository{URL: origin}); err != errGitMetadata {
		t.Fatal("redirected working directory accepted", err)
	}
}
