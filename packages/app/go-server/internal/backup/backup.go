package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

func operationError(err error, code, message string) *Error {
	var typed *Error
	if errors.As(err, &typed) {
		return typed
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return failure("BACKUP_ABORTED", "The backup operation was interrupted.", err)
	}
	return failure(code, message, err)
}

func validateTarget(t Target) error {
	invalid := problem("BACKUP_INVALID_TARGET", "The backup target has invalid or duplicate application, connection, disk, or key settings.")
	if t.AppName == "" || t.AppVersion == "" {
		return invalid
	}
	names := make(map[string]bool)
	for _, c := range t.Connections {
		if !validName(c.Name) || names[c.Name] {
			return invalid
		}
		names[c.Name] = true
		if extensions[c.Dialect] == "" {
			return unsupported(c.Dialect)
		}
		if c.Dialect == "sqlite" && c.Filename == "" || c.Dialect == "postgres" && c.Database == "" {
			return invalid
		}
		if c.Dialect == "mysql" {
			if c.Database == "" || c.Username == "" || c.Schema != "" || c.Port < 0 || c.Port > 65535 || strings.ContainsAny(c.Database, "\r\n\x00") {
				return invalid
			}
			if c.TLSMode != "" && c.TLSMode != "require" && c.TLSMode != "verify-full" {
				return invalid
			}
		}
	}
	clear(names)
	for _, d := range t.Disks {
		if !validName(d.Name) || names[d.Name] {
			return invalid
		}
		names[d.Name] = true
		switch d.Driver {
		case "fs":
			if d.Root == "" {
				return invalid
			}
		case "s3", "oss":
			if d.Bucket == "" {
				return invalid
			}
		default:
			return invalid
		}
	}
	for _, path := range t.SkipPaths {
		if !filepath.IsAbs(path) {
			return invalid
		}
	}
	clear(names)
	for _, key := range t.KeyFingerprints {
		if key.Version == "" || !shaString(key.Fingerprint) || names[key.Version] {
			return invalid
		}
		names[key.Version] = true
	}
	return nil
}

func selectNames(defaults map[string]string, include, exclude []string) error {
	for _, names := range [][]string{include, exclude} {
		for _, name := range names {
			if _, ok := defaults[name]; !ok {
				return problem("BACKUP_INVALID_SELECTION", "The backup selection names an unknown entry %q.", name)
			}
		}
	}
	for _, name := range include {
		if slices.Contains(exclude, name) {
			return problem("BACKUP_INVALID_SELECTION", "The entry %q appears in both include and exclude lists.", name)
		}
	}
	for name, reason := range defaults {
		switch {
		case slices.Contains(exclude, name):
			defaults[name] = "excluded"
		case slices.Contains(include, name):
			defaults[name] = ""
		case include != nil:
			defaults[name] = "unselected"
		default:
			defaults[name] = reason
		}
	}
	return nil
}

func distinctDatabases(connections []Connection, selected func(string) bool) error {
	type endpoint struct {
		dialect, host, database, socket string
		port                            int
	}
	seen := make(map[endpoint][]Connection)
	for _, c := range connections {
		id := endpoint{dialect: c.Dialect, database: c.Database, host: c.Host, port: c.Port}
		switch c.Dialect {
		case "sqlite":
			if c.Filename == ":memory:" {
				if selected(c.Name) {
					return problem("BACKUP_INVALID_TARGET", "An in-memory SQLite database cannot be backed up.")
				}
				continue
			}
			path, err := canonical(c.Filename)
			if err != nil {
				return err
			}
			id.database = path
		case "mysql":
			if c.SocketPath != "" {
				var err error
				id.socket, err = canonical(c.SocketPath)
				if err != nil {
					return err
				}
				id.host, id.port = "", 0
			} else {
				id.host, id.port = mysqlEndpoint(c)
				id.host = strings.ToLower(id.host)
				if id.host == "localhost" {
					id.host = "127.0.0.1"
				}
			}
		case "postgres":
			id.host, _, _, _ = pgValues(c)
			if id.port == 0 {
				id.port = 5432
			}
			switch id.host {
			case "localhost", "::1":
				id.host = "127.0.0.1"
			}
		}
		for _, previous := range seen[id] {
			if (selected(c.Name) || selected(previous.Name)) && (c.Schema == "" || previous.Schema == "" || c.Schema == previous.Schema) {
				return problem("BACKUP_DATABASE_SCOPE_CONFLICT", "Database connections %q and %q overlap.", previous.Name, c.Name)
			}
		}
		seen[id] = append(seen[id], c)
	}
	return nil
}

func stopped(ctx context.Context, t Target, operation func() error) error {
	if t.WithStoppedApp == nil {
		return problem("RESTORE_STOP_GUARD_REQUIRED", "A stopped-application guard is required for this operation.")
	}
	return t.WithStoppedApp(ctx, operation)
}

func Create(ctx context.Context, target Target, options CreateOptions) (result CreateResult, err error) {
	defer func() {
		if err != nil {
			err = operationError(err, "BACKUP_CREATE_FAILED", "The backup could not be created.")
		}
	}()
	if err = ctx.Err(); err != nil {
		return
	}
	if options.Output == "" {
		return result, problem("BACKUP_INVALID_TARGET", "A backup output path is required.")
	}
	if options.FilesOnly && (len(options.IncludeConnections) > 0 || len(options.ExcludeConnections) > 0) {
		return result, problem("BACKUP_INVALID_SELECTION", "Files-only backup does not accept database selections.")
	}
	run := func() error {
		if target.Refresh != nil && !options.FilesOnly {
			if err := target.Refresh(ctx, &target); err != nil {
				return err
			}
		}
		var err error
		result, err = create(ctx, target, options)
		return err
	}
	if options.Offline {
		if options.FilesOnly && target.withStoppedFiles != nil {
			err = target.withStoppedFiles(ctx, run)
		} else {
			err = stopped(ctx, target, run)
		}
	} else if target.WithRunningApp != nil {
		err = target.WithRunningApp(ctx, run)
	} else {
		err = run()
	}
	return
}

func create(ctx context.Context, t Target, o CreateOptions) (CreateResult, error) {
	if err := validateTarget(t); err != nil {
		return CreateResult{}, err
	}
	selected := make(map[string]string)
	if !o.FilesOnly {
		for _, c := range t.Connections {
			selected[c.Name] = ""
			if c.SchemaManagement == "external" {
				selected[c.Name] = "external"
			}
		}
		if err := selectNames(selected, o.IncludeConnections, o.ExcludeConnections); err != nil {
			return CreateResult{}, err
		}
		if err := distinctDatabases(t.Connections, func(name string) bool { return selected[name] == "" }); err != nil {
			return CreateResult{}, err
		}
	}
	disks := make(map[string]string)
	for _, d := range t.Disks {
		disks[d.Name] = ""
	}
	if err := selectNames(disks, o.IncludeDisks, o.ExcludeDisks); err != nil {
		return CreateResult{}, err
	}
	file, err := filepath.Abs(o.Output)
	if err != nil {
		return CreateResult{}, err
	}
	outputDir, err := canonical(filepath.Dir(file))
	if err != nil {
		return CreateResult{}, err
	}
	file = filepath.Join(outputDir, filepath.Base(file))
	if _, err := os.Lstat(file); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			err = problem("BACKUP_OUTPUT_EXISTS", "The requested backup output already exists.")
		}
		return CreateResult{}, err
	}
	work, err := os.MkdirTemp(o.TmpDir, "nocobase-backup-")
	if err != nil {
		return CreateResult{}, err
	}
	defer os.RemoveAll(work)
	payload := filepath.Join(work, "payload")
	if err := os.MkdirAll(filepath.Join(payload, "db"), 0700); err != nil {
		return CreateResult{}, err
	}
	resolved, err := resolveDisks(t, []string{outputDir, filepath.Dir(work)})
	if err != nil {
		return CreateResult{}, err
	}
	var local []string
	for _, d := range t.Disks {
		if d.Driver == "fs" && disks[d.Name] == "" {
			local = append(local, d.Name)
		}
	}
	m := Manifest{FormatVersion: 1, App: Identity{t.AppName, t.AppVersion}, CreatedAt: time.Now().UTC(), Online: !o.Offline, Connections: []ConnectionManifest{}, Disks: []DiskManifest{}, Secrets: Secrets{append([]Fingerprint{}, t.KeyFingerprints...)}, Limitations: []struct{}{}}
	var entries []Entry
	captured := make(map[string]bool)
	capture := func() error {
		var references []FileReference
		if !o.FilesOnly {
			for _, c := range t.Connections {
				item := ConnectionManifest{Name: c.Name, Dialect: c.Dialect, Mode: "excluded", Reason: selected[c.Name]}
				if item.Reason == "" {
					path := "db/" + c.Name + "." + extensions[c.Dialect]
					snap, err := snapshotDatabase(ctx, c, filepath.Join(payload, path), t.Tools, true, !o.Offline)
					if err != nil {
						return operationError(err, "BACKUP_EXPORT_FAILED", "The database could not be exported.")
					}
					entry, err := describe(ctx, payload, path)
					if err != nil {
						return err
					}
					summary := migrationSummary(snap.migrations)
					item.Mode, item.Entry, item.Server, item.Snapshot, item.Migrations = "dump", &entry, &snap.server, &snap.snapshot, &summary
					entries = append(entries, entry)
					references = append(references, snap.references...)
				}
				m.Connections = append(m.Connections, item)
			}
		}
		for _, d := range t.Disks {
			item := DiskManifest{Name: d.Name, Driver: d.Driver, Mode: "excluded", Reason: disks[d.Name]}
			switch {
			case item.Reason != "":
			case d.Driver != "fs":
				item.Mode, item.Bucket, item.Prefix = "reference", d.Bucket, d.Prefix
			default:
				inventory, files, err := captureDisk(ctx, resolved[d.Name], payload)
				if err != nil {
					return err
				}
				item.Mode, item.FileInventory = "files", inventory
				entries = append(entries, files...)
				for _, file := range files {
					captured[file.Path] = true
				}
			}
			m.Disks = append(m.Disks, item)
		}
		missing := make(map[FileReference]bool)
		for _, r := range references {
			if slices.Contains(local, r.Disk) && !captured["files/"+r.Disk+"/"+r.Key] {
				missing[r] = true
			}
		}
		if len(missing) > 0 {
			return &Error{Code: "BACKUP_REFERENCED_FILE_MISSING", Message: "A database snapshot references files missing from the backup.", Details: map[string]any{"missing": sortedReferences(missing)}}
		}
		return nil
	}
	if !o.Offline && t.WithDeferredDeletes != nil {
		err = t.WithDeferredDeletes(ctx, local, capture, func(file string) string {
			for _, name := range local {
				if key, ok := relativeBelow(resolved[name].root, file); ok && captured["files/"+name+"/"+key] {
					return name
				}
			}
			return ""
		})
	} else if !o.Offline && len(local) > 0 {
		return CreateResult{}, problem("BACKUP_DELETE_GUARD_REQUIRED", "Online backup of a local disk requires a Drive deletion deferral guard.")
	} else {
		err = capture()
	}
	if err != nil {
		return CreateResult{}, err
	}
	partial, err := os.CreateTemp(outputDir, "."+filepath.Base(file)+".partial-")
	if err != nil {
		return CreateResult{}, err
	}
	defer os.Remove(partial.Name())
	err = archiveWrite(ctx, payload, partial, &m, entries)
	if err = errors.Join(err, partial.Close()); err != nil {
		return CreateResult{}, err
	}
	backup, err := openArchive(ctx, partial.Name(), filepath.Join(work, "verified"), "")
	if err != nil {
		return CreateResult{}, err
	}
	if err := verifyDumps(ctx, backup, t.Tools); err != nil {
		return CreateResult{}, err
	}
	info, err := os.Stat(partial.Name())
	if err != nil {
		return CreateResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return CreateResult{}, err
	}
	if err := os.Link(partial.Name(), file); err != nil {
		if errors.Is(err, os.ErrExist) {
			err = problem("BACKUP_OUTPUT_EXISTS", "The requested backup output already exists.")
		}
		return CreateResult{}, err
	}
	return CreateResult{File: file, Size: info.Size(), SHA256: backup.sha, Manifest: backup.manifest}, nil
}

func verifyDumps(ctx context.Context, a openedArchive, tools Tools) error {
	for _, c := range a.manifest.Connections {
		if c.Mode == "dump" {
			if err := verifyDump(ctx, filepath.Join(a.root, c.Path), *c.Server, tools); err != nil {
				return operationError(err, "BACKUP_DATABASE_INTEGRITY", "A database dump failed verification.")
			}
		}
	}
	return nil
}

func Inspect(ctx context.Context, file string, options VerifyOptions) (Manifest, error) {
	work, err := os.MkdirTemp(options.TmpDir, "nocobase-inspect-")
	if err != nil {
		return Manifest{}, operationError(err, "BACKUP_INSPECT_FAILED", "The backup could not be inspected.")
	}
	defer os.RemoveAll(work)
	archive, err := openArchive(ctx, file, filepath.Join(work, "archive"), options.SHA256)
	if err != nil {
		return Manifest{}, operationError(err, "BACKUP_INSPECT_FAILED", "The backup could not be inspected.")
	}
	return archive.manifest, nil
}

func Verify(ctx context.Context, file string, options VerifyOptions) (VerifyResult, error) {
	result, err := verify(ctx, file, options)
	if err != nil {
		return VerifyResult{Problems: []*Error{operationError(err, "BACKUP_VERIFY_FAILED", "The backup could not be verified.")}}, nil
	}
	return result, nil
}

func verify(ctx context.Context, file string, options VerifyOptions) (VerifyResult, error) {
	work, err := os.MkdirTemp(options.TmpDir, "nocobase-verify-")
	if err != nil {
		return VerifyResult{}, err
	}
	defer os.RemoveAll(work)
	archive, err := openArchive(ctx, file, filepath.Join(work, "archive"), options.SHA256)
	if err != nil {
		return VerifyResult{}, err
	}
	tools := options.Tools
	if options.Target != nil {
		tools = options.Target.Tools
	}
	if err = verifyDumps(ctx, archive, tools); err != nil {
		return VerifyResult{}, err
	}
	if options.Target != nil {
		if err = verifyTarget(ctx, archive.manifest, *options.Target); err != nil {
			return VerifyResult{}, err
		}
	}
	return VerifyResult{OK: true, Problems: []*Error{}, Manifest: &archive.manifest, SHA256: archive.sha}, nil
}

func sortedReferences(refs map[FileReference]bool) []FileReference {
	result := make([]FileReference, 0, len(refs))
	for r := range refs {
		result = append(result, r)
	}
	slices.SortFunc(result, func(a, b FileReference) int {
		if cmp := strings.Compare(a.Disk, b.Disk); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.Key, b.Key)
	})
	return result
}
