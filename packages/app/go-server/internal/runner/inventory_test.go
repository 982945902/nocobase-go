package runner

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func testPGInventory(t *testing.T, s Store, c connection, db *sql.DB, dir, last string) {
	t.Helper()
	ctx := t.Context()
	api, err := newAPI(c.Server, c.RunnerKey)
	if err != nil {
		t.Fatal(err)
	}
	defer api.http.CloseIdleConnections()
	link := &link{connection: c, api: api}
	collect := func(modern bool) {
		t.Helper()
		if err := s.collectWorkspaces(ctx, link, modern); err != nil {
			t.Fatal(err)
		}
	}
	type entry struct {
		WorkDir, SubjectKey, RunID string
		Settled                    *bool
		Decision                   struct{ ReportID, Reason string }
		Cleanup                    struct{ ReportID, Reason string }
	}
	read := func() map[string]entry {
		t.Helper()
		var raw string
		if err := db.QueryRowContext(ctx, `SELECT workspace_usage FROM ag_runners WHERE id=?`, c.RunnerID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var usage struct {
			Disk       struct{ TotalBytes, FreeBytes uint64 }
			Workspaces []entry
		}
		if err := json.Unmarshal([]byte(raw), &usage); err != nil || usage.Disk.TotalBytes == 0 || usage.Disk.FreeBytes > usage.Disk.TotalBytes {
			t.Fatal("missing or invalid disk sample", err)
		}
		rows := map[string]entry{}
		for _, r := range usage.Workspaces {
			rows[r.RunID] = r
		}
		return rows
	}
	collect(false)
	rows := read()
	if len(rows) != 1 || rows[last].WorkDir != dir || rows[last].Decision.ReportID != "" {
		t.Fatal("legacy workspace report")
	}
	var o offer
	o.Subject.Key = "completed-local-subject"
	o.Run.ID = "orphaned-local-run"
	o.Run.Attempt = 1
	o.Run.Lease = time.Now().Add(time.Minute)
	if _, err := db.ExecContext(ctx, `INSERT INTO ag_runs(id,agent_id,subject_kind,subject_id,thread_scope,actor_user_id,requested_by_user_id,status,requires,created_at,updated_at) VALUES(?, 'runner-agent','conversation','no-longer-present','work','actor','actor','completed','[]',?,?)`, o.Run.ID, stamp(), stamp()); err != nil {
		t.Fatal(err)
	}
	w, err := s.prepare(ctx, c.Registration, Plugin{}, o)
	if err != nil {
		t.Fatal(err)
	}
	defer w.close()
	marker := filepath.Join(w.path, "task.txt")
	if err := os.WriteFile(marker, []byte("kept while active"), 0600); err != nil {
		t.Fatal(err)
	}
	collect(true)
	rows = read()
	live, ended := rows[last], rows[o.Run.ID]
	if len(rows) != 2 || live.WorkDir != dir || live.Decision.Reason != "active" || live.SubjectKey == "" || live.Settled == nil || *live.Settled || ended.Cleanup.Reason != "inUse" || ended.Decision.Reason != "settled" {
		t.Fatal("live workspace or locked cleanup receipt incorrect")
	}
	if _, err = os.Stat(marker); err != nil {
		t.Fatal("active directory removed", err)
	}
	if err = w.close(); err != nil {
		t.Fatal(err)
	}
	collect(true)
	ended = read()[o.Run.ID]
	if ended.Cleanup.Reason != "allowed" || ended.Cleanup.ReportID == "" || ended.Decision.ReportID == ended.Cleanup.ReportID {
		t.Fatal("confirmation did not reference the preceding decision")
	}
	if _, err = os.Stat(w.path); !os.IsNotExist(err) {
		t.Fatal("settled directory survived confirmation", err)
	}
	collect(true)
	if rows = read(); len(rows) != 1 || rows[last].WorkDir != dir {
		t.Fatal("retained a removed workspace or lost the active one")
	}
}

func TestWorkspaceInventory(t *testing.T) {
	ctx := t.Context()
	base := t.TempDir()
	s, err := NewStore(filepath.Join(base, "state"), filepath.Join(base, "work"))
	if err != nil {
		t.Fatal(err)
	}
	if err = s.ensureWork(); err != nil {
		t.Fatal(err)
	}
	app := Registration{Key: "local", Server: "http://127.0.0.1", RunnerID: "runner", App: App{ID: "one"}}
	if err = s.saveRegistration(app); err != nil {
		t.Fatal(err)
	}
	l := &link{connection: connection{Registration: app}}
	origin, _ := localRepository(t)
	var o offer
	o.Subject.Key = "ticket"
	o.Run.ID = "run"
	o.Run.Attempt = 1
	o.Run.Lease = time.Now().Add(time.Minute)
	o.Workspace.Dirs = []workspaceDir{{Kind: "repo", URL: origin, Path: "source", Branch: "agent/inventory", DefaultBranch: "main"}}
	w, err := s.prepare(ctx, app, Plugin{}, o)
	if err != nil {
		t.Fatal(err)
	}
	defer w.close()
	if err = w.checkouts(ctx, Settings{AllowCheckout: true, AllowLocalRepos: true}, policyRule{}, o, apiClient{}, nil); err != nil {
		t.Fatal(err)
	}
	check := func(active, dirty bool) inventoryEntry {
		t.Helper()
		entries, err := s.inventory(ctx, app)
		if err != nil || len(entries) != 1 || entries[0].inUse != active || entries[0].unpushed != dirty {
			t.Fatal("unexpected inventory state", len(entries), active, dirty, err)
		}
		return entries[0]
	}
	check(true, false)
	if err = w.close(); err != nil {
		t.Fatal(err)
	}
	check(false, false)
	other := app
	other.App.ID = "two"
	if entries, err := s.inventory(ctx, other); err != nil || len(entries) != 0 {
		t.Fatal("inventory crossed applications", err)
	}
	marker := filepath.Join(w.path, "source", "untracked")
	if err := os.WriteFile(marker, []byte("retain"), 0600); err != nil {
		t.Fatal(err)
	}
	check(false, true)
	repo := filepath.Dir(marker)
	for _, args := range [][]string{{"add", "untracked"}, {"-c", "user.name=Inventory", "-c", "user.email=inventory@example.test", "commit", "-qm", "local progress"}} {
		if _, err := w.git.run(ctx, repo, nil, args...); err != nil {
			t.Fatal(err)
		}
	}
	old := check(false, true)
	if err := os.WriteFile(filepath.Join(w.path, "workspace.json"), []byte(`{"RunID":"other"}`), 0600); err != nil {
		t.Fatal(err)
	}
	o.Run.ID = "new"
	current, err := s.prepare(ctx, app, Plugin{}, o)
	if err != nil {
		t.Fatal(err)
	}
	if err := current.close(); err != nil {
		t.Fatal(err)
	}
	if err = s.removeEnded(ctx, l, &old); err != nil {
		t.Fatal(err)
	}
	newer := check(false, true)
	if newer.RunID != "new" {
		t.Fatal("old decision displaced new work")
	}
	if err := os.Rename(w.path, w.path+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(w.path, 0700); err != nil {
		t.Fatal(err)
	}
	if err = s.removeEnded(ctx, l, &newer); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(w.path); err != nil {
		t.Fatal("replacement directory removed", err)
	}
	if err = s.saveRegistration(Registration{Key: app.Key, RunnerID: "changed"}); err != nil {
		t.Fatal(err)
	}
	if err = s.collectWorkspaces(ctx, l, true); !errors.Is(err, errReleased) {
		t.Fatal("changed registration accepted", err)
	}
}
