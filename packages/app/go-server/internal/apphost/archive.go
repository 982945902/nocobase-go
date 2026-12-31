package apphost

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

const artifactMarker = ".nocobase-artifact.json"
const activeRevision = ".active-revision"

type Artifact struct {
	Key      string `json:"key"`
	AppID    string `json:"appId"`
	Version  string `json:"version"`
	Checksum string `json:"checksum"`
}

type ArtifactStore interface {
	Open(context.Context, string) (io.ReadCloser, error)
}

type fileArtifacts string

func (s fileArtifacts) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	file, err := s.open(ctx, key)
	if err != nil {
		return nil, err
	}
	return file, nil
}

func (s fileArtifacts) open(ctx context.Context, key string) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(string(s))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	file, err := root.OpenFile(key, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("artifact is not a regular file")
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func (a Artifact) validate() error {
	if !appIDPattern.MatchString(a.AppID) || a.Version == "" || !checksumPattern.MatchString(a.Checksum) {
		return fmt.Errorf("invalid artifact identity")
	}
	_, err := archivePath(a.Key)
	return err
}

func archivePath(value string) (string, error) {
	if value == "" || strings.HasPrefix(value, "/") || strings.ContainsAny(value, "\\:\x00") {
		return "", fmt.Errorf("invalid archive path %q", value)
	}
	for part := range strings.SplitSeq(value, "/") {
		if part == ".." {
			return "", fmt.Errorf("invalid archive path %q", value)
		}
	}
	name := path.Clean(value)
	if name == artifactMarker || strings.HasPrefix(name, artifactMarker+"/") {
		return "", fmt.Errorf("reserved archive path %q", value)
	}
	return name, nil
}

type installedArtifact struct {
	FormatVersion int       `json:"formatVersion"`
	Reference     Artifact  `json:"reference"`
	InstalledAt   time.Time `json:"installedAt"`
	LastUsedAt    time.Time `json:"lastUsedAt"`
}

func (h *Host) installed(a Artifact) (Definition, installedArtifact, error) {
	root := filepath.Join(h.cfg.RevisionsDir, a.AppID, strings.ToLower(a.Checksum))
	var marker installedArtifact
	if err := readJSON(filepath.Join(root, artifactMarker), &marker); err != nil {
		return Definition{}, marker, err
	}
	ref := marker.Reference
	if marker.FormatVersion != 1 || ref.AppID != a.AppID || ref.Version != a.Version || !strings.EqualFold(ref.Checksum, a.Checksum) {
		return Definition{}, marker, fmt.Errorf("installed artifact identity mismatch")
	}
	def, err := h.cfg.readDefinition(a.AppID, root)
	def.Fingerprint = strings.ToLower(a.Checksum)
	if err == nil && def.Version != a.Version {
		err = fmt.Errorf("installed release version %q does not match %q", def.Version, a.Version)
	}
	return def, marker, err
}

// The operation gate serializes materialization and pruning. A revision is visible
// only after its archive, native distribution and installed marker have been checked.
func (h *Host) materialize(ctx context.Context, a Artifact, restoreOnly bool) (Definition, bool, error) {
	if err := a.validate(); err != nil {
		return Definition{}, false, err
	}
	a.Checksum = strings.ToLower(a.Checksum)
	if def, _, err := h.installed(a); err == nil {
		return def, true, nil
	}
	if restoreOnly {
		return Definition{}, false, fmt.Errorf("installed revision for app %q is missing or invalid; deploy the release again", a.AppID)
	}
	if h.artifacts == nil {
		return Definition{}, false, fmt.Errorf("artifact store unavailable")
	}
	appDir := filepath.Join(h.cfg.RevisionsDir, a.AppID)
	target := filepath.Join(appDir, a.Checksum)
	if err := os.MkdirAll(appDir, 0700); err != nil {
		return Definition{}, false, err
	}
	if _, err := os.Lstat(target); !errors.Is(err, fs.ErrNotExist) {
		if err != nil {
			return Definition{}, false, err
		}
		return Definition{}, false, fmt.Errorf("invalid revision already occupies %s", target)
	}
	staged, err := os.MkdirTemp(appDir, ".expand-")
	if err != nil {
		return Definition{}, false, err
	}
	defer os.RemoveAll(staged)
	var file *os.File
	if local, ok := h.artifacts.(fileArtifacts); ok {
		file, err = local.open(ctx, a.Key)
	} else {
		file, err = os.CreateTemp(appDir, ".archive-")
		if err == nil {
			defer os.Remove(file.Name())
			err = h.readArtifact(ctx, a.Key, file)
		}
	}
	if file != nil {
		defer file.Close()
	}
	if err != nil {
		return Definition{}, false, fmt.Errorf("read artifact: %w", err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return Definition{}, false, err
	}
	work, cancel := context.WithTimeout(ctx, milliseconds(h.cfg.ArtifactWorker.Timeout))
	hash := sha256.New()
	_, err = io.Copy(hash, contextReader{work, file})
	cancel()
	if err != nil {
		return Definition{}, false, fmt.Errorf("hash artifact: %w", err)
	}
	if hex.EncodeToString(hash.Sum(nil)) != a.Checksum {
		return Definition{}, false, fmt.Errorf("artifact checksum mismatch")
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return Definition{}, false, err
	}
	work, cancel = context.WithTimeout(ctx, milliseconds(h.cfg.ArtifactWorker.Timeout))
	defer cancel()
	if err := extractArtifact(work, file, staged); err != nil {
		return Definition{}, false, fmt.Errorf("extract artifact: %w", err)
	}
	def, err := h.cfg.readDefinition(a.AppID, staged)
	if err != nil {
		return Definition{}, false, err
	}
	if def.Version != a.Version {
		return Definition{}, false, fmt.Errorf("release version %q does not match %q", def.Version, a.Version)
	}
	now := time.Now().UTC()
	data, err := json.Marshal(installedArtifact{1, a, now, now})
	if err != nil {
		return Definition{}, false, err
	}
	if err := atomicWrite(filepath.Join(staged, artifactMarker), data); err != nil {
		return Definition{}, false, err
	}
	if err := work.Err(); err != nil {
		return Definition{}, false, err
	}
	if err := os.Rename(staged, target); err != nil {
		return Definition{}, false, err
	}
	def, _, err = h.installed(a)
	return def, false, err
}

type contextReader struct {
	context.Context
	io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func (h *Host) readArtifact(ctx context.Context, key string, dest *os.File) error {
	for attempt := range 2 {
		readCtx, cancel := context.WithTimeout(ctx, milliseconds(h.cfg.ArtifactRead.Timeout))
		err := copyArtifact(readCtx, h.artifacts, key, dest, milliseconds(h.cfg.ArtifactRead.IdleTimeout))
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil || attempt == 1 {
			return err
		}
		if err := dest.Truncate(0); err != nil {
			return err
		}
		if _, err := dest.Seek(0, io.SeekStart); err != nil {
			return err
		}
	}
	return nil
}

func copyArtifact(parent context.Context, store ArtifactStore, key string, dest io.Writer, idle time.Duration) error {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	timer := time.AfterFunc(idle, func() { cancel(context.DeadlineExceeded) })
	defer timer.Stop()
	source, err := store.Open(ctx, key)
	if err != nil {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		return err
	}
	closeSource := syncClose(source)
	stop := context.AfterFunc(ctx, closeSource)
	defer stop()
	defer closeSource()
	timer.Reset(idle)
	_, err = io.Copy(dest, idleReader{source, timer, idle})
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return err
}

type idleReader struct {
	io.Reader
	timer *time.Timer
	idle  time.Duration
}

func (r idleReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 {
		r.timer.Reset(r.idle)
	}
	return n, err
}

func extractArtifact(ctx context.Context, compressed io.Reader, dest string) error {
	stream, err := gzip.NewReader(contextReader{ctx, compressed})
	if err != nil {
		return err
	}
	defer stream.Close()
	root, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer root.Close()
	reader := tar.NewReader(stream)
	type link struct{ name, target string }
	var links []link
	files := map[string]bool{}
	names := map[string]bool{}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name, err := archivePath(header.Name)
		if err != nil {
			return err
		}
		if name == "." && header.Typeflag == tar.TypeDir {
			continue
		}
		if name == "." || names[name] {
			return fmt.Errorf("duplicate or invalid archive entry %q", header.Name)
		}
		names[name] = true
		if err := root.MkdirAll(path.Dir(name), 0755); err != nil {
			return err
		}
		switch header.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, 0755); err != nil {
				return err
			}
		case tar.TypeReg:
			mode := fs.FileMode(0644) | fs.FileMode(header.Mode)&0111
			out, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
			if err != nil {
				return err
			}
			_, err = io.Copy(out, contextReader{ctx, reader})
			if err = errors.Join(err, out.Close()); err != nil {
				return err
			}
			files[name] = true
		case tar.TypeLink:
			target, err := archivePath(header.Linkname)
			if err != nil {
				return err
			}
			links = append(links, link{name, target})
		default:
			return fmt.Errorf("unsupported archive entry type for %q", name)
		}
	}
	for len(links) > 0 {
		unresolved := links[:0]
		for _, link := range links {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !files[link.target] {
				unresolved = append(unresolved, link)
				continue
			}
			if err := root.Link(link.target, link.name); err != nil {
				return err
			}
			files[link.name] = true
		}
		if len(unresolved) == len(links) {
			return fmt.Errorf("archive contains unresolved hard links")
		}
		links = unresolved
	}
	_, err = io.Copy(io.Discard, stream) // Read through the gzip trailer to verify it.
	return err
}

func (h *Host) selectRevision(a Artifact) error {
	_, marker, err := h.installed(a)
	if err != nil {
		return err
	}
	checksum := strings.ToLower(a.Checksum)
	dir := filepath.Join(h.cfg.RevisionsDir, a.AppID)
	marker.LastUsedAt = time.Now().UTC()
	data, err := json.Marshal(marker)
	if err != nil {
		return err
	}
	if err := atomicWrite(filepath.Join(dir, checksum, artifactMarker), data); err != nil {
		return err
	}
	return atomicWrite(filepath.Join(dir, activeRevision), []byte(checksum))
}

func (h *Host) pruneRevisions(a Artifact) error {
	dir := filepath.Join(h.cfg.RevisionsDir, a.AppID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	type revision struct {
		name string
		at   time.Time
	}
	var revisions []revision
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || !checksumPattern.MatchString(name) || strings.EqualFold(name, a.Checksum) {
			continue
		}
		var marker installedArtifact
		if err := readJSON(filepath.Join(dir, name, artifactMarker), &marker); err == nil && marker.FormatVersion == 1 {
			revisions = append(revisions, revision{name, marker.LastUsedAt})
		}
	}
	sort.Slice(revisions, func(i, j int) bool { return revisions[i].at.After(revisions[j].at) })
	for i := 2; i < len(revisions); i++ {
		err = errors.Join(err, os.RemoveAll(filepath.Join(dir, revisions[i].name)))
	}
	return err
}
