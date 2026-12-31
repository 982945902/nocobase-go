package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkspacePreparation(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := Store{Home: t.TempDir()}
	put := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	put("bun.lockb", []byte{0, 255, 10})
	put("go.sum", nil)
	const prompt = " 例 <>&\n\u2028\" "
	begin := func(prompt string, fresh bool) []preparation {
		t.Helper()
		w := workspace{store: s}
		if err := w.trackPreparation(dir, prompt); err != nil {
			t.Fatal(err)
		}
		if (len(w.pending) > 0) != fresh {
			t.Fatalf("unexpected freshness for %q; wanted %t", prompt, fresh)
		}
		return w.pending
	}
	confirm := func(p []preparation) {
		t.Helper()
		if err := s.confirmPreparation(p); err != nil {
			t.Fatal(err)
		}
	}
	if got := begin(prompt, true)[0].hash; got != "46dbe7284e31e27e9e6464eb1a6b5233063a11b948ddd909a668726efd1b0e17" {
		t.Fatalf("preparation hash %s differs from JS", got)
	}
	retry := begin(prompt, true)
	put("bun.lockb", []byte{0, 255, 11})
	confirm(retry)
	if _, err := os.Stat(s.preparationPath(dir)); !os.IsNotExist(err) {
		t.Fatal("confirmed after a lockfile changed", err)
	}
	confirm(begin(prompt, true))
	begin(prompt, false)
	put("README.md", []byte("not a dependency"))
	begin(prompt, false)
	begin(prompt+"x", true)
	if err := os.Remove(filepath.Join(dir, "go.sum")); err != nil {
		t.Fatal(err)
	}
	confirm(begin(prompt, true))
	begin(prompt, false)
	put("yarn.lock", nil)
	begin(prompt, true)
	if err := os.Symlink(filepath.Join(s.Home, "outside"), filepath.Join(dir, "Cargo.lock")); err != nil {
		t.Fatal(err)
	}
	if _, err := preparationHash(dir, prompt); err == nil {
		t.Fatal("lockfile escaped managed checkout")
	}
}

func TestWorkspacePrompt(t *testing.T) {
	w := workspace{path: "/task", temp: "/tmp/private", skills: "/task/skills", repos: []checkedRepo{{path: "/task/app", branch: "main", localBranch: "fix/local", rawURL: "local/project.git"}}, pending: []preparation{{dir: "/task/app", prompt: "  install first  "}, {dir: "/task/extra", prompt: "then build"}, {dir: "/task/skipped"}}, notes: []string{"/task/materials: guides"}}
	var o offer
	o.CLI.Name = "app"
	o.Tool.Kind = "claude"
	o.Workspace.Dirs = []workspaceDir{{Name: "Repo", DefaultBranch: "main"}}
	o.Prompt = Prompt{System: "one\n" + initPlaceholder + "\n\n" + notesPlaceholder + "two\n" + initPlaceholder + " ", Turn: "do the task", Session: "resume", ResumeSessionID: "previous", RecoveryContext: "only for recovery"}
	prompt, dirs := w.renderPrompt(o)
	if prompt.System != "one\n\ntwo" || prompt.ResumeSessionID != "previous" || prompt.RecoveryContext != "only for recovery" || strings.Join(dirs, ",") != "/task/app,/task/extra" {
		t.Fatalf("unexpected prompt or dirs: %q %v", prompt.System, dirs)
	}
	for _, part := range []string{"You start in /task/app.", "local branch fix/local", "requested initial target: main", "nocobase-runner:<skill name>", "/task/materials: guides", "the exact PID you recorded", "in /task/app:\n\ninstall first\n\nThis working directory", "in /task/extra:\n\nthen build\n\ndo the task"} {
		if strings.Count(prompt.Turn, part) != 1 {
			t.Fatalf("missing or duplicated %q", part)
		}
	}
	if strings.Contains(prompt.Turn, "has no refs") {
		t.Fatal("remote incorrectly described as empty")
	}
	w.repos[0].initializing = true
	o.Tool.Kind = "codex"
	prompt, _ = w.renderPrompt(o)
	if !strings.Contains(prompt.Turn, "first delivery needs no pull request") || strings.Contains(prompt.Turn, "nocobase-runner:") {
		t.Fatal("initial repository or skill notes incorrect")
	}
	o.Prompt.System = "no placeholders"
	prompt, dirs = w.renderPrompt(o)
	if len(dirs) != 0 || prompt != o.Prompt {
		t.Fatal("unrequested instructions inserted")
	}
}
