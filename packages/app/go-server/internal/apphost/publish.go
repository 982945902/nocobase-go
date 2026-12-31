package apphost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"

	"nocobase.local/server/internal/config"
)

type PublishOptions struct {
	Revision string `json:"revision,omitempty"`
	Mode     string `json:"mode,omitempty"`
}

type PublishResult struct {
	OK                bool     `json:"ok"`
	Reason            string   `json:"reason,omitempty"`
	Revision          string   `json:"revision,omitempty"`
	Applied           []string `json:"applied"`
	PendingRestart    []string `json:"pendingRestart"`
	PendingRestartAll []string `json:"pendingRestartAll"`
	Shadowed          []string `json:"shadowed"`
	ChangedNamespaces []string `json:"changedNamespaces"`
	Restarted         bool     `json:"restarted,omitempty"`
}

type publishedConfig struct {
	Revision         string    `json:"revision"`
	SHA256           string    `json:"sha256"`
	Path             string    `json:"path"`
	PublishedAt      time.Time `json:"publishedAt"`
	BaseSpecRevision string    `json:"baseSpecRevision"`
}

type AppConfigStatus struct {
	AppID                   string           `json:"appId"`
	Backend                 string           `json:"backend"`
	LiveReload              bool             `json:"liveReload"`
	Published               *publishedConfig `json:"published,omitempty"`
	FileSHA256              string           `json:"deploymentRevision,omitempty"`
	PendingRestart          []string         `json:"pendingRestart"`
	PendingRestartAll       []string         `json:"pendingRestartAll"`
	ShadowedDeploymentPaths []string         `json:"shadowedDeploymentPaths"`
	Orphans                 []string         `json:"orphans"`
	Errors                  []string         `json:"errors"`
}

func (h *Host) ConfigStatus(id string) (*AppConfigStatus, error) {
	h.mu.Lock()
	s := h.apps[id]
	if s == nil || s.runtime == nil {
		h.mu.Unlock()
		return nil, nil
	}
	def := s.def
	h.mu.Unlock()
	status := &AppConfigStatus{AppID: id, Backend: def.Backend, PendingRestart: []string{}, PendingRestartAll: []string{}, ShadowedDeploymentPaths: []string{}, Orphans: []string{}, Errors: []string{}}
	if def.Backend == ExternalService {
		return status, nil
	}
	file := def.ConfigPath
	if file == filepath.Join(filepath.Dir(def.Storage), "config") {
		resolved, err := findConfig(file)
		if err != nil {
			return nil, err
		}
		file = resolved
	}
	if file == "" {
		return status, nil
	}
	content, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return status, nil
	}
	if err != nil {
		return nil, err
	}
	status.FileSHA256 = contentHash(content)
	published, err := h.published(id)
	if errors.Is(err, fs.ErrNotExist) {
		return status, nil
	}
	if err != nil {
		return nil, err
	}
	if published.Path == file && published.SHA256 == status.FileSHA256 {
		status.Published = &published
	}
	return status, nil
}

func (h *Host) PublishConfig(ctx context.Context, id, content string, options PublishOptions) (PublishResult, error) {
	release, err := h.lock(ctx)
	if err != nil {
		return PublishResult{}, err
	}
	defer release()
	if options.Mode != "" && options.Mode != "any" && options.Mode != "live-only" || options.Revision != "" && !validToken(options.Revision) {
		return PublishResult{}, fmt.Errorf("invalid publish options")
	}
	refused := func(code string) (PublishResult, error) { return PublishResult{Reason: code}, nil }
	accepted := func(revision string, restarted bool) PublishResult {
		applied := []string{}
		if restarted {
			applied = []string{"*"}
		}
		return PublishResult{OK: true, Revision: revision, Applied: applied, ChangedNamespaces: applied, Restarted: restarted, PendingRestart: []string{}, PendingRestartAll: []string{}, Shadowed: []string{}}
	}
	s := h.lookup(id)
	if s == nil || s.runtime == nil {
		return refused("APP_NOT_RUNNING")
	}
	if s.def.Backend == ExternalService || s.spec.Config == nil || s.spec.Config.Content == nil {
		return refused("CONFIG_NOT_HOST_MANAGED")
	}
	current, err := os.ReadFile(s.def.ConfigPath)
	if err != nil {
		return PublishResult{}, err
	}
	revision := s.spec.Config.Revision
	currentHash := contentHash(current)
	record, err := h.published(id)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return PublishResult{}, err
	}
	if err == nil && record.Path == s.def.ConfigPath && record.SHA256 == currentHash && record.BaseSpecRevision == revision {
		revision = record.Revision
	}
	newHash := contentHash([]byte(content))
	if options.Revision != "" {
		order := compareRevisions(options.Revision, revision)
		if order < 0 || order == 0 && newHash != currentHash {
			return refused("REVISION_NOT_NEWER")
		}
		revision = options.Revision
	}
	next := publishedConfig{Revision: revision, SHA256: newHash, Path: s.def.ConfigPath, PublishedAt: time.Now().UTC(), BaseSpecRevision: s.spec.Config.Revision}
	if newHash == currentHash {
		if options.Revision != "" && revision != record.Revision {
			if err := h.writePublished(id, next); err != nil {
				return PublishResult{}, err
			}
		}
		return accepted(revision, false), nil
	}
	if options.Mode == "live-only" {
		return refused("CONFIG_REQUIRES_RESTART")
	}
	dir := filepath.Join(filepath.Dir(s.def.Storage), "preflight")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return PublishResult{}, err
	}
	staged, err := os.CreateTemp(dir, "config-*.yml")
	if err != nil {
		return PublishResult{}, err
	}
	defer os.Remove(staged.Name())
	_, err = staged.WriteString(content)
	if err = errors.Join(err, staged.Close()); err != nil {
		return PublishResult{}, err
	}
	opts, err := prepareNative(s.def, s.spec)
	if err != nil {
		return PublishResult{}, err
	}
	opts.ConfigPath = staged.Name()
	if _, err := config.Load(opts); err != nil {
		return refused("CONFIG_INVALID")
	}
	if err := retainConfigBackup(s.def.ConfigPath, current); err != nil {
		return PublishResult{}, err
	}
	// The Go application reads its configuration during Startup. Restart using
	// the same release and storage, and recreate the old runtime on any failure.
	if err := h.stop(s, false); err != nil {
		return PublishResult{}, errors.Join(err, h.activate(h.ctx, s))
	}
	restore := func(cause error) (PublishResult, error) {
		err := errors.Join(h.stop(s, false), atomicWrite(s.def.ConfigPath, current), h.activate(h.ctx, s))
		if err != nil {
			h.activationFailed(s, errors.Join(cause, err))
			return refused("CONFIG_ROLLBACK_FAILED")
		}
		return refused("CONFIG_PUBLISH_FAILED")
	}
	if err := atomicWrite(s.def.ConfigPath, []byte(content)); err != nil {
		return restore(err)
	}
	if err := h.activate(ctx, s); err != nil {
		return restore(err)
	}
	if err := h.writePublished(id, next); err != nil {
		return restore(err)
	}
	return accepted(revision, true), nil
}

func (h *Host) ReloadConfig(ctx context.Context, id string) (any, error) {
	release, err := h.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	s := h.lookup(id)
	if s == nil || s.runtime == nil {
		return nil, nil
	}
	if s.def.Backend == ExternalService {
		return nil, fmt.Errorf("external service configuration must be applied through its deployment")
	}
	if err := h.stop(s, false); err != nil {
		return nil, err
	}
	if err := h.activate(ctx, s); err != nil {
		return nil, err
	}
	return map[string]any{"changedNamespaces": []string{"*"}, "restarted": true}, nil
}

func (h *Host) published(id string) (publishedConfig, error) {
	var record publishedConfig
	err := readJSON(filepath.Join(h.cfg.RevisionsDir, id, "config-published.json"), &record)
	return record, err
}

func (h *Host) writePublished(id string, value publishedConfig) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return atomicWrite(filepath.Join(h.cfg.RevisionsDir, id, "config-published.json"), data)
}

func (h *Host) retainedContents(s *slot) bool {
	record, err := h.published(s.def.ID)
	if err != nil || record.Path != s.def.ConfigPath || record.BaseSpecRevision != s.spec.Config.Revision {
		return false
	}
	content, err := os.ReadFile(record.Path)
	return err == nil && record.SHA256 == contentHash(content)
}

func retainConfigBackup(file string, content []byte) error {
	target := file + ".bak." + time.Now().UTC().Format("20060102T150405.000000000")
	if err := atomicWrite(target, content); err != nil {
		return err
	}
	matches, err := filepath.Glob(file + ".bak.*")
	if err != nil {
		return err
	}
	for len(matches) > 3 {
		if err := os.Remove(matches[0]); err != nil {
			return err
		}
		matches = matches[1:]
	}
	return nil
}

func compareRevisions(a, b string) int {
	left, aInt := new(big.Int).SetString(a, 10)
	right, bInt := new(big.Int).SetString(b, 10)
	if aInt && bInt {
		return left.Cmp(right)
	}
	return strings.Compare(a, b)
}

func contentHash(data []byte) string { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }
