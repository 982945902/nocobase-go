package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

type workspaceReporting struct {
	IntervalMS int  `json:"intervalMs"`
	Decisions  bool `json:"decisions"`
}

type workspaceRecord struct {
	AppID      string
	SubjectKey string
	RunID      string
	LastUsedAt string
	Identity   string
	Repos      []string
}

func (s Store) inventoryDir(app Registration) string {
	return filepath.Join(s.Home, "inventory", workspaceName(app.Key, app.Server))
}

// The setup lock serializes records even when multiple runs share a checkout.
func (s Store) recordWorkspace(app Registration, key, rel string, o offer) error {
	identity, err := directoryIdentity(filepath.Join(s.Work, rel))
	if err != nil {
		return err
	}
	path := filepath.Join(s.inventoryDir(app), filepath.Base(rel)+".json")
	meta := workspaceRecord{AppID: app.App.ID, SubjectKey: key, RunID: o.Run.ID, LastUsedAt: time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z"), Identity: identity}
	var previous workspaceRecord
	if !o.Workspace.Clean && readJSON(path, &previous) == nil && previous.Identity == identity && previous.AppID == app.App.ID {
		meta.Repos = previous.Repos
	}
	for _, repo := range o.Workspace.Dirs {
		if repo.Kind == "repo" && (repo.Path == "." || validRelative(repo.Path)) && !slices.Contains(meta.Repos, repo.Path) {
			meta.Repos = append(meta.Repos, repo.Path)
		}
	}
	return writeJSON(path, meta)
}

type inventoryEntry struct {
	workspaceRecord
	rel, file       string
	inUse, unpushed bool
	cleanup         fields
}

func (s Store) inventory(ctx context.Context, app Registration) ([]inventoryEntry, error) {
	dir := s.inventoryDir(app)
	files, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	entries := make([]inventoryEntry, 0, min(1000, len(files)))
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !file.Type().IsRegular() || !strings.HasSuffix(file.Name(), ".task.json") {
			continue
		}
		entry := inventoryEntry{file: filepath.Join(dir, file.Name())}
		if err := readJSON(entry.file, &entry.workspaceRecord); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		if entry.AppID != app.App.ID || entry.RunID == "" || entry.SubjectKey == "" || file.Name() != workspaceName(entry.SubjectKey, entry.SubjectKey)+".task.json" {
			continue
		}
		entry.rel = filepath.Join(filepath.Base(dir), strings.TrimSuffix(file.Name(), ".json"))
		if !s.sameDirectory(&entry) {
			continue
		}
		entries = append(entries, entry)
	}
	slices.SortStableFunc(entries, func(a, b inventoryEntry) int { return strings.Compare(b.LastUsedAt, a.LastUsedAt) })
	entries = entries[:min(1000, len(entries))]
	var git gitClient
	for i := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		e := &entries[i]
		lock, err := takeLock(s.workspaceLock(e.rel))
		if errors.Is(err, errLocked) {
			e.inUse = true
			continue
		}
		if err != nil {
			return nil, err
		}
		if len(e.Repos) > 0 {
			if git.bin == "" {
				git, _ = localGit(Settings{})
			}
			e.unpushed = git.bin == "" || !s.unchanged(e) || git.unpushed(ctx, filepath.Join(s.Work, e.rel), e.Repos)
		}
		lock.Close()
	}
	return entries, nil
}

func (s Store) sameDirectory(e *inventoryEntry) bool {
	app, err := os.Lstat(filepath.Join(s.Work, filepath.Dir(e.rel)))
	if err != nil || !app.IsDir() {
		return false
	}
	identity, err := directoryIdentity(filepath.Join(s.Work, e.rel))
	return err == nil && identity == e.Identity
}
func (s Store) unchanged(e *inventoryEntry) bool {
	var cur workspaceRecord
	return readJSON(e.file, &cur) == nil && cur.RunID == e.RunID && cur.AppID == e.AppID && cur.LastUsedAt == e.LastUsedAt && cur.Identity == e.Identity && cur.SubjectKey == e.SubjectKey && s.sameDirectory(e)
}

// Only local refs are consulted here. Collection never renews repository access.
func (g gitClient) unpushed(ctx context.Context, root string, repos []string) bool {
	for _, path := range repos {
		if path != "." && !validRelative(path) {
			return true
		}
		dir := filepath.Join(root, path)
		for p := dir; p != root; p = filepath.Dir(p) {
			if info, err := os.Lstat(p); err != nil || !info.IsDir() {
				return true
			}
		}
		if g.checkMetadata(ctx, dir) != nil {
			return true
		}
		status, err := g.run(ctx, dir, nil, "status", "--porcelain", "--untracked-files=normal", "--ignore-submodules=none")
		if err != nil || status != "" {
			return true
		}
		refs, err := g.run(ctx, dir, nil, "for-each-ref", "--contains", "HEAD", "--count=1", "--format=%(refname)", "refs/remotes/origin/")
		if err != nil || refs == "" {
			return true
		}
	}
	return false
}

type workspaceDecision struct {
	ReportID, WorkDir, RunID, LastUsedAt, Reason string
	Settled                                      *bool
}
type workspaceAnswer struct {
	Remove, Keep []string
	Decisions    []workspaceDecision
}

func (s Store) sendInventory(ctx context.Context, l *link, entries []inventoryEntry, modern bool) (map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	current, err := s.currentRegistration(l.Key, l.RunnerID)
	if err != nil {
		return nil, err
	}
	if current.App.ID != l.App.ID || current.Server != l.Server {
		return nil, errReleased
	}
	reports := make([]fields, 0, len(entries))
	body := fields{}
	var dirs []fields
	var id string
	if modern {
		dirs = make([]fields, 0, len(entries))
		id = uuid.NewString()
		body["reportId"] = id
	}
	for i := range entries {
		e := &entries[i]
		dir := filepath.Join(s.Work, e.rel)
		reports = append(reports, fields{"workDir": dir, "runId": e.RunID, "lastUsedAt": e.LastUsedAt, "unpushed": e.unpushed})
		if modern {
			row := fields{"workDir": dir, "runId": e.RunID, "lastUsedAt": e.LastUsedAt, "unpushed": e.unpushed, "subjectKey": e.SubjectKey}
			if e.cleanup != nil {
				row["cleanup"] = e.cleanup
			}
			dirs = append(dirs, row)
		}
	}
	body["workspaces"] = reports
	if modern {
		body["directories"] = dirs
	}
	if disk := diskUsage(s.Work); disk != nil {
		body["disk"] = disk
	}
	var answer workspaceAnswer
	if err = shortCall(ctx, func(c context.Context) error { return l.api.post(c, "/workspaces", body, &answer) }); err != nil {
		return nil, err
	}
	ended := map[string]string{}
	if !modern {
		for _, run := range answer.Remove {
			ended[run] = "legacy"
		}
		for _, run := range answer.Keep {
			delete(ended, run)
		}
		return ended, nil
	}
	kept := make(map[string]bool, len(answer.Keep))
	for _, run := range answer.Keep {
		kept[run] = true
	}
	decisions := make(map[string]*workspaceDecision, len(answer.Decisions))
	for i := range answer.Decisions {
		d := &answer.Decisions[i]
		if d.ReportID != id {
			continue
		}
		if _, dup := decisions[d.WorkDir]; dup {
			decisions[d.WorkDir] = nil
		} else {
			decisions[d.WorkDir] = d
		}
	}
	for i := range entries {
		e := &entries[i]
		d := decisions[filepath.Join(s.Work, e.rel)]
		if d != nil && d.Reason == "settled" && !kept[e.RunID] && d.Settled != nil && *d.Settled && d.RunID == e.RunID && d.LastUsedAt == e.LastUsedAt {
			ended[e.rel] = id
		}
	}
	return ended, nil
}

func (s Store) collectWorkspaces(ctx context.Context, l *link, modern bool) error {
	entries, err := s.inventory(ctx, l.Registration)
	if err != nil {
		return err
	}
	ended, err := s.sendInventory(ctx, l, entries, modern)
	if err != nil {
		return err
	}
	if modern {
		for i := range entries {
			e := &entries[i]
			if ended[e.rel] == "" {
				continue
			}
			reason := "allowed"
			if !s.unchanged(e) {
				reason = "changed"
				e.unpushed = true
			} else if e.inUse {
				reason = "inUse"
			} else if lock, err := takeLock(s.workspaceLock(e.rel)); errors.Is(err, errLocked) {
				reason = "inUse"
			} else if err != nil {
				return err
			} else {
				lock.Close()
			}
			e.cleanup = fields{"reportId": ended[e.rel], "reason": reason, "discardsUntracked": reason == "allowed" && e.unpushed}
		}
		confirmed, err := s.sendInventory(ctx, l, entries, true)
		if err != nil {
			return err
		}
		for i := range entries {
			e := &entries[i]
			if e.cleanup == nil || e.cleanup["reason"] != "allowed" || confirmed[e.rel] == "" {
				delete(ended, e.rel)
			}
		}
	}
	for i := len(entries) - 1; i >= 0; i-- {
		e := &entries[i]
		if e.inUse || modern && ended[e.rel] == "" || !modern && ended[e.RunID] == "" {
			continue
		}
		if err := s.removeEnded(ctx, l, e); err != nil {
			return err
		}
	}
	return nil
}

func (s Store) removeEnded(ctx context.Context, l *link, e *inventoryEntry) error {
	path := s.workspaceLock(e.rel)
	gate, err := takeLock(path + ".setup")
	if errors.Is(err, errLocked) {
		return nil
	}
	if err != nil {
		return err
	}
	defer gate.Close()
	held, err := takeLock(path)
	if errors.Is(err, errLocked) {
		return nil
	}
	if err != nil {
		return err
	}
	defer held.Close()
	if err := ctx.Err(); err != nil {
		return err
	}
	current, err := s.currentRegistration(l.Key, l.RunnerID)
	if err != nil {
		return err
	}
	if current.App.ID != e.AppID || current.Server != l.Server || !s.unchanged(e) {
		return nil
	}
	root, err := os.OpenRoot(s.Work)
	if err != nil {
		return err
	}
	defer root.Close()
	if err = root.RemoveAll(e.rel); err != nil {
		return err
	}
	for _, repo := range e.Repos {
		if repo == "." || validRelative(repo) {
			if err = os.Remove(s.preparationPath(filepath.Join(s.Work, e.rel, repo))); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return os.Remove(e.file)
}
