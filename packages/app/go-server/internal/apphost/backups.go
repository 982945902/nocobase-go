package apphost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"nocobase.local/server/internal/backup"
	"nocobase.local/server/internal/config"
)

type BackupOptions struct {
	OperationID string `json:"operationId"`
	Scope       *Scope `json:"scope,omitempty"`
	Offline     bool   `json:"offline,omitempty"`
	FilesOnly   bool   `json:"filesOnly,omitempty"`
}

type RestoreOptions struct {
	OperationID string     `json:"operationId"`
	Scope       *Scope     `json:"scope,omitempty"`
	BackupID    string     `json:"backupId"`
	SHA256      string     `json:"sha256,omitempty"`
	FilesOnly   bool       `json:"filesOnly,omitempty"`
	Deployment  Deployment `json:"deployment"`
}

type Backup struct {
	ID             string          `json:"backupId"`
	AppID          string          `json:"appId"`
	ScopeID        string          `json:"scopeId"`
	CreatedAt      time.Time       `json:"createdAt"`
	Size           int64           `json:"size"`
	SHA256         string          `json:"sha256"`
	FilesOnly      bool            `json:"filesOnly,omitempty"`
	Complete       bool            `json:"complete"`
	Manifest       backup.Manifest `json:"manifest"`
	Version        string          `json:"version"`
	Artifact       string          `json:"artifact"`
	ConfigRevision string          `json:"configRevision,omitempty"`
	ConfigSHA256   string          `json:"configSha256,omitempty"`
}

type RestoreResult struct {
	Restore backup.RestoreResult `json:"restore"`
	Status  Status               `json:"status"`
}

type restoredCheckpoint struct {
	Restore      backup.RestoreResult `json:"restore"`
	ConfigSHA256 string               `json:"configSha256"`
	ConfigExt    string               `json:"configExt"`
}

var restoreConfigExtensions = [...]string{".yml", ".yaml", ".toml", ".json"}

func (h *Host) controlBackup(ctx context.Context, method string, payload json.RawMessage) (any, error) {
	switch method {
	case "createBackup":
		var args struct {
			AppID   string        `json:"appId"`
			Options BackupOptions `json:"options"`
		}
		if err := json.Unmarshal(payload, &args); err != nil {
			return nil, err
		}
		return h.CreateBackup(ctx, args.AppID, args.Options)
	case "restoreBackup":
		var args struct {
			AppID   string         `json:"appId"`
			Options RestoreOptions `json:"options"`
		}
		if err := json.Unmarshal(payload, &args); err != nil {
			return nil, err
		}
		return h.RestoreBackup(ctx, args.AppID, args.Options)
	case "deleteBackup":
		var args struct {
			AppID    string `json:"appId"`
			BackupID string `json:"backupId"`
			Scope    *Scope `json:"scope"`
		}
		if err := json.Unmarshal(payload, &args); err != nil {
			return nil, err
		}
		deleted, err := h.DeleteBackup(ctx, args.AppID, args.BackupID, args.Scope)
		return map[string]bool{"deleted": deleted}, err
	default:
		return nil, fmt.Errorf("unknown backup method")
	}
}

func (h *Host) backupPaths(id, backupID string) (string, string, error) {
	if !appIDPattern.MatchString(id) || !validToken(backupID) {
		return "", "", fmt.Errorf("invalid backup identity")
	}
	dir := filepath.Join(h.cfg.VolumesDir, id, "backups")
	return filepath.Join(dir, backupID+".tar.gz"), filepath.Join(dir, backupID+".json"), nil
}

func (h *Host) readBackup(id, backupID string, scope *Scope) (Backup, string, error) {
	var b Backup
	file, record, err := h.backupPaths(id, backupID)
	if err != nil {
		return b, "", err
	}
	if err := readJSON(record, &b); err != nil {
		return b, "", err
	}
	if b.AppID != id || b.ID != backupID || b.ScopeID != scopeID(scope) {
		return b, "", fmt.Errorf("BACKUP_NOT_FOUND")
	}
	return b, file, nil
}

func (h *Host) CreateBackup(ctx context.Context, id string, options BackupOptions) (result Backup, err error) {
	if h.cfg.Mode != "managed" {
		return result, fmt.Errorf("host backups require managed mode")
	}
	release, err := h.lock(ctx)
	if err != nil {
		return result, err
	}
	defer release()
	archive, record, err := h.backupPaths(id, options.OperationID)
	if err != nil {
		return result, err
	}
	digest := jsonDigest(struct {
		ID, Scope          string
		Offline, FilesOnly bool
	}{id, scopeID(options.Scope), options.Offline, options.FilesOnly})
	op, err := h.backupOperation(id, options.OperationID, scopeID(options.Scope), "backup", digest)
	if err != nil {
		return result, err
	}
	if op.State == "succeeded" {
		err = json.Unmarshal(op.Result, &result)
		return result, err
	}
	defer func() {
		if err == nil {
			op.Result, err = json.Marshal(result)
		}
		op.finish(err)
		err = errors.Join(err, h.putOperation(op))
	}()
	if err := h.putOperation(op); err != nil {
		return result, err
	}
	if saved, _, readErr := h.readBackup(id, options.OperationID, options.Scope); readErr == nil {
		return saved, nil
	} else if !errors.Is(readErr, fs.ErrNotExist) {
		return result, readErr
	}
	s := h.lookup(id)
	if s == nil || scopeID(s.spec.Scope) != scopeID(options.Scope) {
		return result, errNotFound
	}
	if s.def.Backend == ExternalService {
		return result, fmt.Errorf("BACKUP_UNSUPPORTED")
	}
	if options.Offline && s.runtime != nil {
		return result, fmt.Errorf("offline backup requires a stopped app")
	}
	if err := h.prepareSlot(ctx, s); err != nil {
		return result, err
	}
	cfg, err := prepareNative(s.def, s.spec)
	if err != nil {
		return result, err
	}
	loaded, err := config.Load(cfg)
	if err != nil {
		return result, err
	}
	loaded.App.Name = id
	target, err := backup.AppTarget(loaded, true)
	if err != nil {
		return result, err
	}
	if err := os.MkdirAll(filepath.Dir(archive), 0700); err != nil {
		return result, err
	}
	if err := os.Remove(archive); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return result, err
	}
	created, err := backup.Create(ctx, target, backup.CreateOptions{Output: archive, Offline: options.Offline, FilesOnly: options.FilesOnly})
	if err != nil {
		return result, err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(archive)
		}
	}()
	verified, err := backup.Verify(ctx, archive, backup.VerifyOptions{Target: &target, SHA256: created.SHA256})
	if err != nil {
		return result, err
	}
	if !verified.OK {
		return result, fmt.Errorf("created backup did not verify")
	}
	content, err := os.ReadFile(cfg.ConfigPath)
	if err != nil {
		return result, err
	}
	result = Backup{ID: options.OperationID, AppID: id, ScopeID: scopeID(options.Scope), CreatedAt: created.Manifest.CreatedAt, Size: created.Size, SHA256: created.SHA256, FilesOnly: options.FilesOnly, Complete: completeArchive(created.Manifest, options.FilesOnly), Manifest: created.Manifest, Version: s.def.Version, Artifact: s.spec.Artifact.Checksum, ConfigSHA256: contentHash(content)}
	if s.spec.Config != nil {
		result.ConfigRevision = s.spec.Config.Revision
	}
	if published, err := h.published(id); err == nil && published.SHA256 == result.ConfigSHA256 {
		result.ConfigRevision = published.Revision
	}
	data, err := json.Marshal(result)
	if err != nil {
		return result, err
	}
	return result, atomicWrite(record, data)
}

func completeArchive(manifest backup.Manifest, filesOnly bool) bool {
	if len(manifest.Limitations) > 0 {
		return false
	}
	mode := "dump"
	if filesOnly {
		mode = "excluded"
	}
	for _, connection := range manifest.Connections {
		if connection.Mode != mode {
			return false
		}
	}
	for _, disk := range manifest.Disks {
		if disk.Mode != "files" && !(filesOnly && disk.Mode == "reference" && (disk.Driver == "s3" || disk.Driver == "oss")) {
			return false
		}
	}
	return true
}

func (h *Host) RestoreBackup(ctx context.Context, id string, options RestoreOptions) (result RestoreResult, err error) {
	if h.cfg.Mode != "managed" {
		return result, fmt.Errorf("host backups require managed mode")
	}
	release, err := h.lock(ctx)
	if err != nil {
		return result, err
	}
	defer release()
	spec := options.Deployment
	if spec.AppID != id || spec.Scope != nil && scopeID(spec.Scope) != scopeID(options.Scope) {
		return result, fmt.Errorf("backup deployment must match its app and scope")
	}
	spec.Scope = options.Scope
	if err := spec.validate(h.backends); err != nil {
		return result, err
	}
	if spec.Backend == ExternalService {
		return result, fmt.Errorf("BACKUP_UNSUPPORTED")
	}
	digest := jsonDigest(struct {
		ID, Scope, BackupID, Checksum, Deployment string
		FilesOnly                                 bool
	}{id, scopeID(options.Scope), options.BackupID, options.SHA256, deploymentDigest(spec), options.FilesOnly})
	op, err := h.backupOperation(id, options.OperationID, scopeID(options.Scope), "restore", digest)
	if err != nil {
		return result, err
	}
	copyBase := filepath.Join(h.cfg.VolumesDir, id, "restores", op.ScopeID, op.ID)
	removeCopy := func() error {
		var err error
		for _, ext := range restoreConfigExtensions {
			if removeErr := os.Remove(copyBase + ext); !errors.Is(removeErr, fs.ErrNotExist) {
				err = errors.Join(err, removeErr)
			}
		}
		return err
	}
	if op.State == "succeeded" {
		err = json.Unmarshal(op.Result, &result)
		return result, errors.Join(err, removeCopy())
	}
	previous := h.lookup(id)
	if previous != nil && scopeID(previous.spec.Scope) != scopeID(options.Scope) {
		return result, fmt.Errorf("APP_OWNED_BY_OTHER_SCOPE")
	}
	var b Backup
	var archive string
	if op.Checkpoint != "restored" {
		b, archive, err = h.readBackup(id, options.BackupID, options.Scope)
		if err != nil {
			return result, err
		}
		if !b.Complete {
			return result, fmt.Errorf("BACKUP_INCOMPLETE")
		}
		if b.FilesOnly && !options.FilesOnly {
			return result, fmt.Errorf("BACKUP_INCOMPLETE: restore requires filesOnly")
		}
		if !strings.EqualFold(b.Artifact, spec.Artifact.Checksum) || b.Version != spec.Artifact.Version {
			return result, fmt.Errorf("BACKUP_ARTIFACT_MISMATCH")
		}
		if options.SHA256 != "" && !strings.EqualFold(options.SHA256, b.SHA256) {
			return result, fmt.Errorf("backup checksum does not match")
		}
	}
	candidate, err := h.deploymentSlot(ctx, spec, 0, false)
	if err != nil {
		return result, err
	}
	if err := h.availableRoute(candidate.def); err != nil {
		return result, err
	}
	var content []byte
	var checkpoint restoredCheckpoint
	var input config.Options
	if op.Checkpoint == "restored" {
		content, checkpoint, err = readRestoredCheckpoint(op.Result, copyBase, spec.Config)
		if err != nil {
			return result, err
		}
		result.Restore = checkpoint.Restore
	} else {
		input, err = prepareNative(candidate.def, spec)
		if err != nil {
			return result, err
		}
		content, checkpoint.ConfigExt, err = restoreConfigContent(input.ConfigPath, spec.Config)
		if err != nil {
			return result, err
		}
		checkpoint.ConfigSHA256 = contentHash(content)
		if b.ConfigSHA256 != "" && b.ConfigSHA256 != checkpoint.ConfigSHA256 {
			return result, errors.New("BACKUP_CONFIG_MISMATCH")
		}
	}
	if err := h.putOperation(op); err != nil {
		return result, err
	}
	defer func() {
		if err == nil {
			op.Result, err = json.Marshal(result)
		}
		op.finish(err)
		saveErr := h.putOperation(op)
		if op.Checkpoint != "restored" || err == nil && saveErr == nil {
			saveErr = errors.Join(saveErr, removeCopy())
		}
		err = errors.Join(err, saveErr)
	}()
	if op.Checkpoint != "restored" {
		input.ConfigPath = copyBase + checkpoint.ConfigExt
		if err := atomicWrite(input.ConfigPath, content); err != nil {
			return result, err
		}
		cfg, err := config.Load(input)
		if err != nil {
			return result, err
		}
		cfg.App.Name = id
		target, err := backup.AppTarget(cfg, true)
		if err != nil {
			return result, err
		}
		verified, err := backup.Verify(ctx, archive, backup.VerifyOptions{Target: &target, SHA256: b.SHA256})
		if err != nil {
			return result, err
		}
		if !verified.OK {
			return result, fmt.Errorf("backup does not verify against the restore deployment")
		}
		wasRunning := previous != nil && previous.runtime != nil
		if previous != nil {
			if err := h.stop(previous, false); err != nil {
				return result, err
			}
		}
		result.Restore, err = backup.Restore(ctx, archive, target, backup.RestoreOptions{SHA256: b.SHA256, FilesOnly: options.FilesOnly})
		if err != nil {
			if wasRunning {
				err = errors.Join(err, h.activate(h.ctx, previous))
			}
			return result, err
		}
		if previous != nil {
			h.mu.Lock()
			previous.spec.DesiredState = "stopped"
			h.mu.Unlock()
		}
		checkpoint.Restore = result.Restore
		op.Checkpoint = "restored"
		op.Result, err = json.Marshal(checkpoint)
		if err != nil {
			return result, err
		}
		if err := h.putOperation(op); err != nil {
			return result, err
		}
	}
	pinned := string(content)
	candidate.spec.Config = &FileConfig{Provider: "file", Content: &pinned, extension: checkpoint.ConfigExt}
	if spec.Config != nil {
		candidate.spec.Config.Revision = spec.Config.Revision
	}
	candidate.def = configureDefinition(candidate.def, candidate.spec)
	candidate.pinConfig = true
	if err := h.applyCandidate(ctx, candidate, false); err != nil {
		return result, err
	}
	result.Status = h.Status(StatusQuery{})
	return result, nil
}

func readRestoredCheckpoint(data json.RawMessage, copyBase string, spec *FileConfig) ([]byte, restoredCheckpoint, error) {
	var checkpoint restoredCheckpoint
	if err := json.Unmarshal(data, &checkpoint); err != nil {
		return nil, checkpoint, err
	}
	if checkpoint.ConfigSHA256 == "" {
		// Older checkpoints can only recover configuration from an inline request.
		if spec == nil || spec.Content == nil {
			return nil, checkpoint, errors.New("RESTORE_CONFIG_MISSING")
		}
		err := json.Unmarshal(data, &checkpoint.Restore)
		return []byte(*spec.Content), checkpoint, err
	}
	if !slices.Contains(restoreConfigExtensions[:], checkpoint.ConfigExt) {
		return nil, checkpoint, errors.New("RESTORE_CONFIG_MISSING")
	}
	content, err := os.ReadFile(copyBase + checkpoint.ConfigExt)
	if err != nil {
		return nil, checkpoint, fmt.Errorf("RESTORE_CONFIG_MISSING: %w", err)
	}
	if contentHash(content) != checkpoint.ConfigSHA256 {
		return nil, checkpoint, errors.New("BACKUP_CONFIG_MISMATCH")
	}
	return content, checkpoint, nil
}

func restoreConfigContent(file string, spec *FileConfig) ([]byte, string, error) {
	if spec != nil && spec.Content != nil {
		return []byte(*spec.Content), ".yml", nil
	}
	if ext := strings.ToLower(filepath.Ext(file)); ext != "" {
		if !slices.Contains(restoreConfigExtensions[:], ext) {
			return nil, "", fmt.Errorf("unsupported application config extension %q", ext)
		}
		content, err := os.ReadFile(file)
		return content, ext, err
	}
	for _, ext := range restoreConfigExtensions {
		content, err := os.ReadFile(file + ext)
		if !errors.Is(err, fs.ErrNotExist) {
			return content, ext, err
		}
	}
	return nil, "", fmt.Errorf("application config file %s: %w", file, fs.ErrNotExist)
}

func (h *Host) backupOperation(app, id, scope, kind, digest string) (Operation, error) {
	if !appIDPattern.MatchString(app) {
		return Operation{}, fmt.Errorf("invalid application ID")
	}
	op, err := h.readOperation(scope, id)
	if errors.Is(err, fs.ErrNotExist) {
		return Operation{ID: id, ScopeID: scope, AppID: app, Kind: kind, Digest: digest, State: "running", StartedAt: time.Now().UTC()}, nil
	}
	if err != nil {
		return op, err
	}
	if op.Digest != digest || op.AppID != app || op.Kind != kind {
		return op, fmt.Errorf("OPERATION_CONFLICT")
	}
	if op.State == "failed" && op.Checkpoint != "restored" {
		return op, errors.New(op.Error)
	}
	if op.State != "succeeded" {
		op.State = "running"
		op.Error = ""
		op.FinishedAt = nil
	}
	return op, nil
}

func (h *Host) DeleteBackup(ctx context.Context, id, backupID string, scope *Scope) (bool, error) {
	release, err := h.lock(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	_, archive, err := h.readBackup(id, backupID, scope)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := os.Remove(archive); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	_, record, err := h.backupPaths(id, backupID)
	if err != nil {
		return false, err
	}
	return true, os.Remove(record)
}

func (h *Host) removeKeepingBackups(ctx context.Context, id string, scope *Scope) (Status, error) {
	release, err := h.lock(ctx)
	if err != nil {
		return Status{}, err
	}
	defer release()
	s := h.lookup(id)
	if s == nil || scopeID(s.spec.Scope) != scopeID(scope) {
		return Status{}, errNotFound
	}
	if s.def.Backend == ExternalService {
		return Status{}, fmt.Errorf("BACKUP_RETENTION_UNSUPPORTED")
	}
	if err := h.stop(s, false); err != nil {
		return Status{}, err
	}
	volume := filepath.Join(h.cfg.VolumesDir, id)
	entries, err := os.ReadDir(volume)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Status{}, err
	}
	for _, entry := range entries {
		if entry.Name() != "backups" {
			if err := os.RemoveAll(filepath.Join(volume, entry.Name())); err != nil {
				return Status{}, err
			}
		}
	}
	err = h.remove(id, false)
	return h.Status(StatusQuery{}), err
}
