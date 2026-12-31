package runner

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestInPlaceDirectories(t *testing.T) {
	ctx := t.Context()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewStore(filepath.Join(base, "home"), filepath.Join(base, "work"))
	if err != nil {
		t.Fatal(err)
	}
	if err = s.ensureWork(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(base, "external folder")
	if err = os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(path, "owned")
	if err = os.WriteFile(marker, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "alias")
	if err = os.Symlink(path, alias); err != nil {
		t.Fatal(err)
	}
	app := Registration{Key: "local", RunnerID: "holder", Server: "http://127.0.0.1"}
	grant := func(paths ...string) policyRule {
		t.Helper()
		if err := writeJSON(filepath.Join(s.Home, "policy.json"), fields{"apps": fields{app.Key: fields{"directories": directoryGrant{RunnerID: app.RunnerID, Paths: paths}}}}); err != nil {
			t.Fatal(err)
		}
		p, err := s.policy(app.Key)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	cfg := Settings{Trusted: true}
	var o offer
	o.Run.ID = "one"
	o.Run.Attempt = 1
	o.Run.Lease = time.Now().Add(time.Minute)
	o.Subject.Key = "case"
	o.Workspace.Dirs = []workspaceDir{{Kind: "directory", Name: "Operators", Path: path, InitPrompt: "Initialize once"}}
	o.Prompt.System = notesPlaceholder + "\n" + initPlaceholder
	refuse := func(a Registration) {
		t.Helper()
		if w, err := s.prepare(ctx, a, Plugin{}, o); !errors.Is(err, errPolicyRefused) {
			if w != nil {
				w.close()
			}
			t.Fatal("accepted an unapproved directory", err)
		}
	}
	refuse(app)
	for _, bad := range []string{s.Work, s.Home, base, alias, filepath.Join(base, "missing"), marker, "relative", "*", filepath.Join(base, "*")} {
		p := grant(bad)
		if slices.Contains(s.runFeatures(cfg, p, app.RunnerID), "directories") {
			t.Fatal("advertised invalid grant")
		}
		o.Workspace.Dirs[0].Path = bad
		refuse(app)
	}
	o.Workspace.Dirs[0].Path = path
	p := grant(path)
	different := app
	different.RunnerID = "new"
	refuse(different)
	different = app
	different.Key = "other"
	refuse(different)
	raw, _ := json.Marshal(p.report())
	if strings.Contains(string(raw), path) || !slices.Contains(s.runFeatures(cfg, p, app.RunnerID), "directories") || slices.Contains(s.runFeatures(Settings{}, p, app.RunnerID), "directories") {
		t.Fatal("incorrect grant advertisement")
	}
	open := func() *workspace {
		t.Helper()
		w, err := s.prepare(ctx, app, Plugin{}, o)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { w.close() })
		if err = w.checkouts(ctx, cfg, p, o, apiClient{}, nil); err != nil {
			t.Fatal(err)
		}
		return w
	}
	first := open()
	original := first.path
	prompt, dirs := first.renderPrompt(o)
	if first.cwd() != path || first.git.bin != "" || len(first.repos) != 0 || !slices.Equal(dirs, []string{path}) || !strings.Contains(prompt.Turn, "(Operators): a directory used in place") || !strings.Contains(prompt.Turn, "Initialize once") {
		t.Fatal("local directory required a checkout or lost initialization")
	}
	o.Run.ID = "two"
	other := open()
	if other.cwd() != path || other.private == first.private {
		t.Fatal("concurrent users did not share just the granted directory")
	}
	if err = s.confirmPreparation(first.pending); err != nil {
		t.Fatal(err)
	}
	first.close()
	other.close()
	o.Run.ID = "three"
	o.Workspace.Clean = true
	managed := filepath.Join(original, "preserve-on-denial")
	if err = os.WriteFile(managed, nil, 0600); err != nil {
		t.Fatal(err)
	}
	grant(alias)
	refuse(app)
	if _, err = os.Stat(managed); err != nil {
		t.Fatal("denial cleaned managed workspace", err)
	}
	grant(path)
	third := open()
	if len(third.pending) != 0 {
		t.Fatal("clean reinitialized external work")
	}
	if _, err = os.Stat(managed); !os.IsNotExist(err) {
		t.Fatal("clean did not replace managed task")
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "keep" {
		t.Fatal("clean altered in-place content")
	}
	if err = os.Rename(path, path+"-old"); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(third.checkDirectories(), errPolicyRefused) {
		t.Fatal("accepted a replaced directory before plugin launch")
	}
}
