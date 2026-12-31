package apphost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"
)

const unscoped = "_"

func scopeID(scope *Scope) string {
	if scope == nil {
		return unscoped
	}
	return scope.ID
}

func (h *Host) Rescan(ctx context.Context) (ScanResult, error) {
	if h.cfg.Mode != "standalone" {
		return ScanResult{}, fmt.Errorf("rescan requires standalone mode")
	}
	release, err := h.lock(ctx)
	if err != nil {
		return ScanResult{}, err
	}
	defer release()
	return h.rescan(ctx)
}

type ScanResult struct {
	Added   []string `json:"added"`
	Updated []string `json:"updated"`
	Removed []string `json:"removed"`
}

func (h *Host) rescan(ctx context.Context) (ScanResult, error) {
	var result ScanResult
	result.Added, result.Updated, result.Removed = []string{}, []string{}, []string{}
	entries, err := os.ReadDir(h.cfg.RevisionsDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return result, err
	}
	discovered := map[string]bool{}
	for _, entry := range entries {
		id := entry.Name()
		if !appIDPattern.MatchString(id) || !entry.IsDir() && entry.Type()&os.ModeSymlink == 0 {
			continue
		}
		root := filepath.Join(h.cfg.RevisionsDir, id)
		checksum, err := os.ReadFile(filepath.Join(root, activeRevision))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return result, err
		}
		artifact := Artifact{}
		if err == nil {
			selected := strings.TrimSpace(string(checksum))
			if !checksumPattern.MatchString(selected) {
				return result, fmt.Errorf("invalid active revision for %s", id)
			}
			var marker installedArtifact
			root = filepath.Join(root, strings.ToLower(selected))
			if err := readJSON(filepath.Join(root, artifactMarker), &marker); err != nil {
				return result, err
			}
			artifact = marker.Reference
			if artifact.AppID != id || !strings.EqualFold(artifact.Checksum, selected) {
				return result, fmt.Errorf("invalid active revision identity for %s", id)
			}
		}
		def, err := h.cfg.readDefinition(id, root)
		if errors.Is(err, errNotFound) && artifact.Checksum == "" {
			continue
		}
		if err != nil {
			return result, err
		}
		if artifact.Checksum != "" && def.Version != artifact.Version {
			return result, fmt.Errorf("active revision version mismatch for %s", id)
		}
		if def.Backend != InProcess && def.Backend != Process {
			return result, fmt.Errorf("unsupported standalone backend %q", def.Backend)
		}
		if artifact.Checksum != "" {
			def.Fingerprint = strings.ToLower(artifact.Checksum)
		} else {
			def.Fingerprint, err = localFingerprint(root)
			if err != nil {
				return result, err
			}
		}
		discovered[id] = true
		h.mu.Lock()
		previous := h.apps[id]
		active := previous != nil && previous.runtime != nil
		h.mu.Unlock()
		if previous != nil && reflect.DeepEqual(previous.def, def) {
			continue
		}
		candidate := &slot{def: def, spec: Deployment{ID: id, AppID: id, Artifact: artifact, DesiredState: "running", Backend: def.Backend}, last: time.Now()}
		if err := h.switchSlot(ctx, candidate, active && def.Enabled, nil); err != nil {
			return result, err
		}
		if previous == nil {
			result.Added = append(result.Added, id)
		} else {
			result.Updated = append(result.Updated, id)
		}
	}
	h.mu.Lock()
	var removed []string
	for id := range h.apps {
		if !discovered[id] {
			removed = append(removed, id)
		}
	}
	h.mu.Unlock()
	sort.Strings(removed)
	for _, id := range removed {
		if err := h.remove(id, false); err != nil {
			return result, err
		}
		result.Removed = append(result.Removed, id)
	}
	return result, nil
}

func localFingerprint(root string) (string, error) {
	hash := sha256.New()
	for _, name := range []string{"package.json", "dist/package.json", "dist/config-manifest.json", "dist/nocobase", "dist/client/index.html"} {
		file, err := os.Stat(filepath.Join(root, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		fmt.Fprintf(hash, "%s\x00%d\x00%d\x00", name, file.Size(), file.ModTime().UnixNano())
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (h *Host) Deploy(ctx context.Context, artifact Artifact) (AppStatus, error) {
	if h.cfg.Mode != "standalone" {
		return AppStatus{}, fmt.Errorf("standalone deployment requires standalone mode")
	}
	release, err := h.lock(ctx)
	if err != nil {
		return AppStatus{}, err
	}
	defer release()
	def, hit, err := h.materialize(ctx, artifact, false)
	if err != nil {
		return AppStatus{}, err
	}
	if def.Backend != InProcess && def.Backend != Process {
		return AppStatus{}, fmt.Errorf("unsupported standalone backend %q", def.Backend)
	}
	h.mu.Lock()
	previous := h.apps[def.ID]
	h.mu.Unlock()
	if previous != nil {
		def.BasePath, def.Storage, def.ConfigPath = previous.def.BasePath, previous.def.Storage, previous.def.ConfigPath
	}
	next := &slot{def: def, spec: Deployment{ID: def.ID, AppID: def.ID, DesiredState: "running", Backend: def.Backend, Artifact: artifact}, last: time.Now(), cacheHit: &hit}
	if err := h.switchSlot(ctx, next, true, func() error { return h.selectRevision(artifact) }); err != nil {
		return AppStatus{}, err
	}
	if err := h.pruneRevisions(artifact); err != nil {
		return h.appStatus(def.ID), err
	}
	return h.appStatus(def.ID), nil
}

// Configuration and runtime ownership change under the operation gate. Keep the
// previous slot available for rollback through startup and revision selection.
func (h *Host) switchSlot(ctx context.Context, next *slot, active bool, commit func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	id := next.def.ID
	h.mu.Lock()
	previous := h.apps[id]
	wasRunning := previous != nil && previous.runtime != nil
	h.mu.Unlock()
	if previous != nil {
		if err := h.stop(previous, false); err != nil {
			if wasRunning {
				return errors.Join(err, h.activate(h.ctx, previous))
			}
			return err
		}
	}
	undo, err := h.writeDeploymentConfig(next)
	if err == nil && active {
		err = h.activate(ctx, next)
	}
	if err == nil {
		err = ctx.Err()
	}
	if err == nil && commit != nil {
		err = commit()
	}
	if err != nil {
		failure := err
		err = errors.Join(err, h.stop(next, false))
		if undo != nil {
			err = errors.Join(err, undo())
		}
		if wasRunning {
			err = errors.Join(err, h.activate(h.ctx, previous))
		}
		if previous != nil {
			h.activationFailed(previous, failure)
		}
		return err
	}
	h.mu.Lock()
	h.apps[id] = next
	h.mu.Unlock()
	return nil
}

func (h *Host) writeDeploymentConfig(s *slot) (func() error, error) {
	spec := s.spec.Config
	if spec == nil || spec.Content == nil || !s.pinConfig && h.retainedContents(s) {
		return nil, nil
	}
	file := s.def.ConfigPath
	previous, err := os.ReadFile(file)
	missing := errors.Is(err, fs.ErrNotExist)
	if err != nil && !missing {
		return nil, err
	}
	if err := atomicWrite(file, []byte(*spec.Content)); err != nil {
		return nil, err
	}
	return func() error {
		if missing {
			return os.Remove(file)
		}
		return atomicWrite(file, previous)
	}, nil
}

func (h *Host) deploymentSlot(ctx context.Context, spec Deployment, revision int64, restore bool) (*slot, error) {
	current := &slot{spec: spec, last: time.Now(), revision: revision}
	if spec.Backend == ExternalService {
		current.def = h.cfg.definition(spec.AppID, "")
		current.def.ClientDir = ""
	} else {
		var state lifecycleDisk
		if restore {
			_ = readJSON(h.lifecycleFile(spec.AppID), &state)
		}
		if state.FormatVersion == 1 && state.Dormant && strings.EqualFold(state.Checksum, spec.Artifact.Checksum) {
			current.def = h.cfg.definition(spec.AppID, filepath.Join(h.cfg.RevisionsDir, spec.AppID, strings.ToLower(spec.Artifact.Checksum)))
			current.def.Fingerprint = strings.ToLower(spec.Artifact.Checksum)
			current.dormant = true
		} else {
			def, hit, err := h.materialize(ctx, spec.Artifact, restore)
			if err != nil {
				return nil, err
			}
			current.def = def
			current.cacheHit = &hit
		}
		if state.FormatVersion == 1 && strings.EqualFold(state.Checksum, spec.Artifact.Checksum) && state.LastAccessedAt > 0 {
			current.last = time.UnixMilli(state.LastAccessedAt)
		}
	}
	current.def = configureDefinition(current.def, spec)
	return current, nil
}

func configureDefinition(def Definition, spec Deployment) Definition {
	if spec.Artifact.Version != "" {
		def.Version = spec.Artifact.Version
	}
	def.Backend = spec.Backend
	def.Hostname = spec.Hostname
	if spec.Hostname != "" {
		def.BasePath = ""
	} else if spec.BasePath != "" {
		def.BasePath = spec.BasePath
	}
	if spec.IdleStop != nil {
		def.idle = spec.IdleStop
	}
	def.dormant = spec.DormantAfter
	if cfg := spec.Config; cfg != nil {
		if cfg.Path != "" {
			def.ConfigPath = cfg.Path
		}
		if cfg.Content != nil {
			revision := cfg.Revision
			if revision == "" {
				sum := sha256.Sum256([]byte(*cfg.Content))
				revision = hex.EncodeToString(sum[:])
			}
			extension := cfg.extension
			if extension == "" {
				extension = ".yml"
			}
			def.ConfigPath = filepath.Join(filepath.Dir(def.Storage), "configs", "config."+revision+extension)
		}
	}
	return def
}

type lifecycleDisk struct {
	FormatVersion  int    `json:"formatVersion"`
	LastAccessedAt int64  `json:"lastAccessedAt"`
	Dormant        bool   `json:"dormant"`
	Checksum       string `json:"checksum"`
}

func (h *Host) lifecycleFile(id string) string {
	return filepath.Join(h.cfg.RevisionsDir, id, ".lifecycle.json")
}

func (h *Host) recordLifecycle(s *slot) error {
	h.mu.Lock()
	state := lifecycleDisk{1, s.last.UnixMilli(), s.dormant, s.spec.Artifact.Checksum}
	h.mu.Unlock()
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return atomicWrite(h.lifecycleFile(s.def.ID), data)
}

func (h *Host) hibernate(s *slot) error {
	dir := filepath.Join(h.cfg.RevisionsDir, s.def.ID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	h.mu.Lock()
	s.dormant = true
	h.mu.Unlock()
	if err := h.recordLifecycle(s); err != nil {
		h.mu.Lock()
		s.dormant = false
		h.mu.Unlock()
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() && checksumPattern.MatchString(entry.Name()) {
			if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func (h *Host) prepareSlot(ctx context.Context, s *slot) error {
	h.mu.Lock()
	dormant := s.dormant
	h.mu.Unlock()
	if !dormant {
		return nil
	}
	def, hit, err := h.materialize(ctx, s.spec.Artifact, false)
	if err != nil {
		return err
	}
	def = configureDefinition(def, s.spec)
	h.mu.Lock()
	s.def = def
	s.dormant = false
	s.cacheHit = &hit
	h.mu.Unlock()
	if err := h.recordLifecycle(s); err != nil {
		return err
	}
	return nil
}

func (h *Host) remove(id string, purge bool) error {
	if !appIDPattern.MatchString(id) {
		return errNotFound
	}
	h.mu.Lock()
	s := h.apps[id]
	h.mu.Unlock()
	if s == nil {
		return errNotFound
	}
	if err := h.stop(s, false); err != nil {
		return err
	}
	if purge {
		if err := os.RemoveAll(filepath.Join(h.cfg.VolumesDir, id)); err != nil {
			return err
		}
	}
	if h.cfg.Mode == "managed" {
		if err := os.RemoveAll(filepath.Join(h.cfg.RevisionsDir, id)); err != nil {
			return err
		}
	}
	h.mu.Lock()
	delete(h.apps, id)
	h.mu.Unlock()
	return nil
}

func (h *Host) lookup(id string) *slot { h.mu.Lock(); defer h.mu.Unlock(); return h.apps[id] }

func (h *Host) Restart(ctx context.Context, id string) (AppStatus, error) {
	release, err := h.lock(ctx)
	if err != nil {
		return AppStatus{}, err
	}
	defer release()
	s := h.lookup(id)
	if s == nil {
		return AppStatus{}, errNotFound
	}
	if err := h.stop(s, false); err != nil {
		return AppStatus{}, err
	}
	if err := h.activate(ctx, s); err != nil {
		return AppStatus{}, err
	}
	return h.appStatus(id), nil
}
