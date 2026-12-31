package installer

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Exit    int    `json:"-"`
	Details any    `json:"details,omitempty"`
}

func (e *Error) Error() string { return e.Message }
func failure(code string, exit int, format string, args ...any) error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...), Exit: exit}
}

type layout struct{ root string }

func (l layout) path(parts ...string) string { return filepath.Join(l.root, filepath.Join(parts...)) }
func (l layout) release(id string) string    { return l.path("releases", id, "app") }
func releaseLink(id string) string           { return filepath.Join("releases", id, "app") }

type Source struct {
	Kind    string `json:"kind"`
	Package string `json:"package,omitempty"`
}
type Release struct {
	ID            string      `json:"id"`
	Version       string      `json:"version"`
	BuiltAt       time.Time   `json:"builtAt"`
	InstalledAt   time.Time   `json:"installedAt"`
	Target        BuildTarget `json:"buildTarget"`
	Relocatable   bool        `json:"relocatable,omitempty"`
	BasePath      string      `json:"basePath,omitempty"`
	ArchiveDigest string      `json:"archiveDigest,omitempty"`
}
type History struct {
	Action           string    `json:"action"`
	From             string    `json:"from,omitempty"`
	To               string    `json:"to"`
	At               time.Time `json:"at"`
	Outcome          string    `json:"outcome,omitempty"`
	Migrations       int       `json:"migrations,omitempty"`
	ChecksumRepairs  int       `json:"checksumRepairs,omitempty"`
	Backup           string    `json:"backup,omitempty"`
	DatabaseRestored bool      `json:"databaseRestored,omitempty"`
}
type Pending struct {
	Action      string    `json:"action"`
	From        string    `json:"from"`
	To          string    `json:"to"`
	StartedAt   time.Time `json:"startedAt"`
	Backup      string    `json:"backup,omitempty"`
	RestoreFrom string    `json:"restoreFrom,omitempty"`
	Switched    bool      `json:"switched,omitempty"`
	Restart     bool      `json:"restart"`
}
type State struct {
	SchemaVersion  int       `json:"schemaVersion"`
	AppName        string    `json:"appName"`
	BasePath       string    `json:"basePath"`
	Source         Source    `json:"source"`
	Name           string    `json:"name"`
	Registry       string    `json:"registry,omitempty"`
	Dialect        string    `json:"dialect"`
	Current        string    `json:"current"`
	Managed        bool      `json:"managed"`
	ServiceManager string    `json:"serviceManager"`
	Releases       []Release `json:"releases"`
	History        []History `json:"history"`
	Pending        *Pending  `json:"pending,omitempty"`
}

func readState(l layout) (State, error) {
	var s State
	b, err := os.ReadFile(l.path("installer.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return s, failure("NOT_INSTALLED", 2, "%s has no installer.json", l.root)
	}
	if err != nil {
		return s, err
	}
	if err = json.Unmarshal(b, &s); err != nil {
		return s, failure("STATE_INVALID", 2, "invalid installer.json: %v", err)
	}
	if s.SchemaVersion != 1 && s.SchemaVersion != 2 {
		return s, failure("STATE_UNSUPPORTED", 2, "installer.json schema version %d is unsupported", s.SchemaVersion)
	}
	ids := make(map[string]bool, len(s.Releases))
	for _, r := range s.Releases {
		expected := r.Version + "_" + r.BuiltAt.UTC().Format("20060102T150405Z")
		if !versionPattern.MatchString(r.Version) || r.BuiltAt.IsZero() || r.ID != expected || ids[r.ID] {
			return s, failure("STATE_INVALID", 2, "invalid or duplicate release %q", r.ID)
		}
		ids[r.ID] = true
	}
	if !ids[s.Current] || !serviceName.MatchString(s.Name) || isDigits(s.Name) || s.Name == "all" || s.AppName == "" {
		return s, failure("STATE_INVALID", 2, "installer.json has invalid installation identity")
	}
	if s.Pending != nil && (!ids[s.Pending.From] || !ids[s.Pending.To] || (s.Pending.Action != "upgrade" && s.Pending.Action != "rollback")) {
		return s, failure("STATE_INVALID", 2, "installer.json has an invalid pending operation")
	}
	if s.ServiceManager == "" {
		// Older installations configured PM2 by writing the ecosystem file.
		s.ServiceManager = NativeManager
		if _, err := os.Stat(l.path("ecosystem.config.cjs")); err == nil {
			s.ServiceManager = PM2Manager
		} else if !errors.Is(err, fs.ErrNotExist) {
			return s, err
		}
	}
	if s.ServiceManager != NativeManager && s.ServiceManager != PM2Manager {
		return s, failure("STATE_INVALID", 2, "installer.json has invalid service manager %q", s.ServiceManager)
	}
	return s, nil
}
func saveState(l layout, s State) error { return writeJSON(l.path("installer.json"), s) }
func writeJSON(path string, value any) error {
	b, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(path, append(b, '\n'), 0600)
}
func writeAtomic(path string, b []byte, mode fs.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".installer-write-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
func switchCurrent(l layout, id string) error {
	dir, err := os.MkdirTemp(l.root, ".current-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	next := filepath.Join(dir, "link")
	if err = os.Symlink(releaseLink(id), next); err != nil {
		return err
	}
	return os.Rename(next, l.path("current"))
}
func verifyCurrent(l layout, id string) error {
	actual, err := os.Readlink(l.path("current"))
	if err != nil || actual != releaseLink(id) {
		return failure("CURRENT_LINK_INVALID", 2, "current must point to %s", releaseLink(id))
	}
	return nil
}
func acquire(l layout) (func(), error) {
	f, err := os.OpenFile(l.path(".installer.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, failure("INSTALLER_BUSY", 2, "another installer operation is active in %s", l.root)
		}
		return nil, err
	}
	// The inode stays in place so a second writer cannot lock a replacement inode.
	return func() { f.Close() }, nil
}
func (s State) find(id string) (Release, bool) {
	for _, r := range s.Releases {
		if r.ID == id {
			return r, true
		}
	}
	return Release{}, false
}
func (s State) resolve(ref string) (Release, bool) {
	if r, ok := s.find(ref); ok {
		return r, true
	}
	var best Release
	for _, r := range s.Releases {
		if r.ID != s.Current && r.Version == ref && r.BuiltAt.After(best.BuiltAt) {
			best = r
		}
	}
	return best, best.ID != ""
}
func backupPath(l layout, ref string) (string, error) {
	dir, name := filepath.Split(ref)
	if dir != "backups"+string(filepath.Separator) || name == "" || name == "." || name == ".." || strings.HasPrefix(name, ".") {
		return "", fmt.Errorf("invalid backup reference %q", ref)
	}
	return l.path(ref), nil
}
