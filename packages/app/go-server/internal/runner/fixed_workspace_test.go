package runner

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFixedWorkspaceRuns(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewStore(filepath.Join(base, "home"), filepath.Join(base, "work"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ensureWork(); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(base, "example cli")
	if err := os.WriteFile(binary, []byte(`#!/bin/sh
[ "$1" = 'literal value' ] && [ -f "$AGENT_RUN_CREDENTIALS" ] || exit 3
printf '%s' "$AGENT_RUN_CREDENTIALS"
`), 0700); err != nil {
		t.Fatal(err)
	}
	app := Registration{Key: "local", Server: "http://127.0.0.1", CLI: map[string]string{"example": binary}}
	origin, _ := localRepository(t)
	claim := func(id string, reader, clean bool) offer {
		var o offer
		o.Run.ID = id
		o.Run.Attempt = 1
		o.Run.Lease = time.Now().Add(time.Minute)
		o.Subject.Key = "thread-" + id
		o.Workspace.Key = "shared"
		o.Workspace.SessionScope = id
		o.Workspace.ReadOnly = reader
		o.Workspace.Clean = clean
		o.Workspace.Dirs = []workspaceDir{{Kind: "repo", URL: origin, Path: "repo", DefaultBranch: "main", Branch: "agent/shared", InitPrompt: "INITIALIZE_FIXED_WORKSPACE"}}
		o.CLI.Name = "example"
		o.CLI.Credential.File = ".example/run.json"
		o.CLI.Credential.Content = fields{"token": rand.Text(), "runId": id}
		o.Prompt.System = initPlaceholder + "\n" + notesPlaceholder
		return o
	}
	start := func(o offer) *workspace {
		t.Helper()
		w, err := s.prepare(ctx, app, Plugin{}, o)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { w.close() })
		if err = w.checkouts(ctx, Settings{AllowCheckout: true, AllowLocalRepos: true}, policyRule{}, o, apiClient{}, nil); err != nil {
			t.Fatal(err)
		}
		return w
	}
	check := func(w *workspace, id string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", `[ -z "$AGENT_RUN_CREDENTIALS" ] && example 'literal value'`)
		cmd.Dir = w.cwd()
		cmd.Env = w.env
		result, err := cmd.Output()
		if err != nil || string(result) != w.credential || within(w.path, w.credential) {
			t.Fatal("run CLI not bound to its own private file", err)
		}
		var v struct{ RunID string }
		if err := readJSON(w.credential, &v); err != nil || v.RunID != id {
			t.Fatal("run credential crossed attempt boundary", err)
		}
		if info, err := os.Stat(w.credential); err != nil || info.Mode().Perm() != 0600 {
			t.Fatal("unexpected credential permissions", err)
		}
	}
	a := start(claim("a", false, false))
	check(a, "a")
	if err := os.WriteFile(filepath.Join(a.cwd(), "a.txt"), []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	b := start(claim("b", false, false))
	check(b, "b")
	if err := os.WriteFile(filepath.Join(b.cwd(), "b.txt"), []byte("second"), 0600); err != nil {
		t.Fatal(err)
	}
	read := claim("reader", true, false)
	reader := start(read)
	check(reader, "reader")
	if reader.cwd() != a.cwd() || reader.cwd() != b.cwd() || a.private == b.private || reader.private == a.private || reader.private == b.private {
		t.Fatal("task or attempt scope mismatch")
	}
	for _, name := range []string{"a.txt", "b.txt"} {
		if _, err := os.Stat(filepath.Join(reader.cwd(), name)); err != nil {
			t.Fatal(err)
		}
	}
	prompt, dirs := reader.renderPrompt(read)
	if len(dirs) != 1 || !strings.Contains(prompt.Turn, "INITIALIZE_FIXED_WORKSPACE") || !strings.Contains(prompt.Turn, "This step only reads") {
		t.Fatal("missing read-only initialization")
	}
	if err := s.confirmPreparation(reader.pending); err != nil {
		t.Fatal(err)
	}
	if err := reader.close(); err != nil {
		t.Fatal(err)
	}
	if err := a.close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(a.private); !os.IsNotExist(err) {
		t.Fatal("finished run's files retained", err)
	}
	check(b, "b")
	if other, err := s.prepare(ctx, app, Plugin{}, claim("reset", false, true)); !errors.Is(err, errLocked) {
		if other != nil {
			other.close()
		}
		t.Fatal("reset accepted while a writer held this checkout", err)
	}
	if err := b.close(); err != nil {
		t.Fatal(err)
	}
	resume := claim("resume", false, false)
	resume.Prompt.Session = "resume"
	resume.Prompt.ResumeSessionID = "existing"
	resumed := start(resume)
	p, dirs := resumed.renderPrompt(resume)
	if len(dirs) != 0 || strings.Contains(p.Turn, "INITIALIZE_FIXED_WORKSPACE") || resumed.path != a.path || p.ResumeSessionID != "existing" {
		t.Fatal("completed initialization or worktree was lost on resume")
	}
	if err := resumed.close(); err != nil {
		t.Fatal(err)
	}
	cleaned := start(claim("reset", false, true))
	if cleaned.path != a.path || len(cleaned.pending) != 1 {
		t.Fatal("reset did not invalidate workspace preparation")
	}
	if _, err := os.Stat(filepath.Join(cleaned.cwd(), "b.txt")); !os.IsNotExist(err) {
		t.Fatal("dirty work survived explicit reset", err)
	}
}
