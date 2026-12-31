package backup

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
)

func assertServer(entry ConnectionManifest, actual Server) error {
	expected := entry.Server
	if expected.Type != actual.Type || expected.MajorVersion != actual.MajorVersion || expected.Charset != actual.Charset || expected.Schema != actual.Schema || !reflect.DeepEqual(expected.LowerCaseTableNames, actual.LowerCaseTableNames) {
		return &Error{Code: "RESTORE_SERVER_MISMATCH", Message: "The database server type, major version, character set, schema, or table-name casing differs from the backup.", Details: map[string]any{"connection": entry.Name, "expected": expected, "actual": actual}}
	}
	return nil
}

func verifyTarget(ctx context.Context, m Manifest, t Target) error {
	if err := validateTarget(t); err != nil {
		return err
	}
	if m.App != (Identity{t.AppName, t.AppVersion}) {
		return problem("RESTORE_APP_VERSION_MISMATCH", "The application name or version differs from the backup.")
	}
	configs := make(map[string]Connection, len(t.Connections))
	for _, c := range t.Connections {
		configs[c.Name] = c
	}
	for _, entry := range m.Connections {
		c := configs[entry.Name]
		if entry.Mode == "dump" && entry.Dialect == "postgres" && c.Dialect == entry.Dialect && c.Schema != entry.Server.Schema {
			return problem("RESTORE_SERVER_MISMATCH", "The PostgreSQL backup schema differs from the target.")
		}
	}
	keys := make(map[string]string, len(t.KeyFingerprints))
	for _, k := range t.KeyFingerprints {
		keys[k.Version] = k.Fingerprint
	}
	for _, k := range m.Secrets.Fingerprints {
		if keys[k.Version] != k.Fingerprint {
			return &Error{Code: "RESTORE_KEY_FINGERPRINT_MISMATCH", Message: "A secrets key version is missing or its fingerprint differs from the backup.", Details: map[string]any{"version": k.Version}}
		}
	}
	included := make(map[string]bool)
	for _, entry := range m.Connections {
		if entry.Mode == "dump" {
			included[entry.Name] = true
		}
	}
	if err := distinctDatabases(t.Connections, func(name string) bool { return included[name] }); err != nil {
		return err
	}
	for _, entry := range m.Connections {
		if entry.Mode != "dump" {
			continue
		}
		c, ok := configs[entry.Name]
		if !ok {
			return problem("RESTORE_CONNECTION_MISSING", "The database connection %q is missing from the target.", entry.Name)
		}
		if c.Dialect != entry.Dialect {
			return problem("RESTORE_SERVER_MISMATCH", "The database dialect for %q differs from the backup.", entry.Name)
		}
		server, err := probe(ctx, c)
		if err != nil {
			return operationError(err, "RESTORE_PREFLIGHT_FAILED", "The target database could not be inspected.")
		}
		if err := assertServer(entry, server); err != nil {
			return err
		}
		if len(entry.Migrations.History) == 0 {
			continue
		}
		catalog := make(map[Migration]bool)
		if c.MigrationCatalog != nil {
			migrations, err := c.MigrationCatalog(ctx)
			if err != nil {
				return operationError(err, "RESTORE_PREFLIGHT_FAILED", "The target migration catalog could not be read.")
			}
			for _, migration := range migrations {
				catalog[migration] = true
			}
		}
		for _, migration := range entry.Migrations.History {
			if !catalog[migration] {
				return &Error{Code: "RESTORE_MIGRATION_MISMATCH", Message: "An applied migration is missing or its checksum differs from the backup.", Details: map[string]any{"packageName": migration.PackageName, "migration": migration.Name}}
			}
		}
	}
	return nil
}

func Restore(ctx context.Context, file string, target Target, options RestoreOptions) (result RestoreResult, err error) {
	defer func() {
		if err != nil {
			err = operationError(err, "RESTORE_FAILED", "The backup could not be restored.")
		}
	}()
	if err = ctx.Err(); err != nil {
		return
	}
	guard := target.WithStoppedApp
	fileGuard := options.FilesOnly && target.withStoppedFiles != nil
	if fileGuard {
		guard = target.withStoppedFiles
	}
	if guard == nil {
		return result, problem("RESTORE_STOP_GUARD_REQUIRED", "A stopped-application guard is required for this operation.")
	}
	err = guard(ctx, func() error {
		work, err := os.MkdirTemp(options.TmpDir, "nocobase-restore-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(work)
		archive, err := openArchive(ctx, file, filepath.Join(work, "archive"), options.SHA256)
		if err != nil {
			return err
		}
		hasDumps := slices.ContainsFunc(archive.manifest.Connections, func(c ConnectionManifest) bool { return c.Mode == "dump" })
		if fileGuard && hasDumps {
			if err := assertDatabasesIdle(ctx, target.Connections); err != nil {
				return err
			}
		}
		if target.Refresh != nil && (!options.FilesOnly || hasDumps) {
			if err := target.Refresh(ctx, &target); err != nil {
				return err
			}
		}
		result, err = restore(ctx, file, archive, target, options, work)
		return err
	})
	return
}

type restoreDB struct {
	cfg      Connection
	dump     ConnectionManifest
	previous string
	status   *RestoreItem
}
type restoreDisk struct {
	stage    *diskStage
	status   *RestoreItem
	preserve bool
}

func restore(ctx context.Context, file string, a openedArchive, t Target, o RestoreOptions, work string) (result RestoreResult, err error) {
	if err := verifyDumps(ctx, a, t.Tools); err != nil {
		return result, err
	}
	if err := verifyTarget(ctx, a.manifest, t); err != nil {
		return result, err
	}
	partial := len(o.Connections) > 0
	if partial != o.AllowPartial || partial && o.FilesOnly {
		return result, problem("RESTORE_PARTIAL_NOT_ALLOWED", "Partial restore requires named connections and allowPartial. Files-only restore does not accept connection selections.")
	}
	for _, name := range o.Connections {
		if !slices.ContainsFunc(a.manifest.Connections, func(c ConnectionManifest) bool { return c.Name == name && c.Mode == "dump" }) {
			return result, problem("RESTORE_CONNECTION_NOT_IN_BACKUP", "The selected connection %q has no dump in the backup.", name)
		}
	}
	disks, err := resolveDisks(t, []string{file, filepath.Dir(work)})
	if err != nil {
		return result, err
	}
	result.Connections = make([]RestoreItem, len(a.manifest.Connections))
	result.Disks = make([]RestoreItem, len(a.manifest.Disks))
	result.MissingFiles = []FileReference{}
	for i, c := range a.manifest.Connections {
		status := "skipped"
		if c.Mode == "dump" && !o.FilesOnly && (!partial || slices.Contains(o.Connections, c.Name)) {
			status = "pending"
		}
		result.Connections[i] = RestoreItem{Name: c.Name, Status: status}
	}
	for i, d := range a.manifest.Disks {
		status := "skipped"
		if d.Mode == "files" && !partial {
			status = "pending"
		}
		result.Disks[i] = RestoreItem{Name: d.Name, Status: status}
	}
	var stages []restoreDisk
	var prepared []restoreDB
	var active *RestoreItem
	var recovery string
	attempted := 0
	success := false
	defer func() {
		preserveDB := false
		if err != nil {
			primary := operationError(err, "RESTORE_FAILED", "The restore could not be completed.")
			if active != nil {
				active.Status, active.Problem = "failed", primary
			}
			var preserved []string
			for i := len(stages) - 1; i >= 0; i-- {
				item := &stages[i]
				if item.stage.applied == 0 && item.status.Status != "restored" {
					continue
				}
				if undoErr := item.stage.undo(); undoErr != nil {
					item.status.Status = "rollback-failed"
					item.status.Problem = operationError(undoErr, "RESTORE_DISK_ROLLBACK_FAILED", "The previous contents of the disk could not be put back.")
					item.preserve = true
					preserved = append(preserved, item.stage.dir)
				} else {
					item.status.Status = "rolled-back"
				}
			}
			for i := attempted - 1; i >= 0; i-- {
				item := prepared[i]
				if undoErr := restoreDatabase(context.WithoutCancel(ctx), item.cfg, item.previous, t.Tools); undoErr != nil {
					item.status.Status = "rollback-failed"
					item.status.Problem = operationError(undoErr, "RESTORE_DATABASE_ROLLBACK_FAILED", "The previous database contents could not be imported.")
					preserveDB = true
				} else {
					item.status.Status = "rolled-back"
				}
			}
			details := map[string]any{"connections": result.Connections, "disks": result.Disks, "cause": primary}
			if preserveDB {
				details["recoveryDirectory"] = recovery
			}
			if len(preserved) > 0 {
				details["diskRecoveryDirectories"] = preserved
			}
			code, message := primary.Code, primary.Message
			if preserveDB || len(preserved) > 0 {
				code, message = "RESTORE_ROLLBACK_FAILED", "Restore failed and some previous data could not be put back."
			}
			err = &Error{Code: code, Message: message, Details: details, cause: primary}
		}
		for i := len(stages) - 1; i >= 0; i-- {
			if !stages[i].preserve {
				stages[i].stage.discard(success)
			}
		}
		if recovery != "" && !preserveDB {
			_ = os.RemoveAll(recovery)
		}
	}()
	for i, d := range a.manifest.Disks {
		if result.Disks[i].Status != "pending" {
			continue
		}
		active = &result.Disks[i]
		disk, ok := disks[d.Name]
		if !ok {
			return result, problem("RESTORE_DISK_MISSING", "The local disk %q is missing from the target.", d.Name)
		}
		stage, err := stageDisk(ctx, disk, d, filepath.Join(a.root, "files", d.Name))
		if err != nil {
			return result, err
		}
		stages = append(stages, restoreDisk{stage: stage, status: active})
	}
	configs := make(map[string]Connection, len(t.Connections))
	for _, c := range t.Connections {
		configs[c.Name] = c
	}
	for i, entry := range a.manifest.Connections {
		if result.Connections[i].Status != "pending" {
			continue
		}
		active = &result.Connections[i]
		if recovery == "" {
			recovery, err = os.MkdirTemp(o.TmpDir, "nocobase-pre-restore-")
			if err != nil {
				return result, err
			}
		}
		cfg := configs[entry.Name]
		previous := filepath.Join(recovery, filepath.Base(entry.Path))
		snap, err := snapshotDatabase(ctx, cfg, previous, t.Tools, false, false)
		if err != nil {
			return result, operationError(err, "RESTORE_PRE_EXPORT_FAILED", "The previous database could not be exported.")
		}
		if err := assertServer(entry, snap.server); err != nil {
			return result, err
		}
		if err := verifyDump(ctx, previous, snap.server, t.Tools); err != nil {
			return result, err
		}
		prepared = append(prepared, restoreDB{cfg, entry, previous, active})
	}
	for _, p := range prepared {
		active = p.status
		attempted++
		if err := restoreDatabase(ctx, p.cfg, filepath.Join(a.root, p.dump.Path), t.Tools); err != nil {
			return result, operationError(err, "RESTORE_DATABASE_FAILED", "The database could not be restored.")
		}
		active.Status = "restored"
	}
	for _, d := range stages {
		active = d.status
		if err := d.stage.apply(ctx); err != nil {
			return result, err
		}
		active.Status = "restored"
	}
	active = nil
	missing := make(map[FileReference]bool)
	for _, archive := range a.manifest.Connections {
		if archive.Mode != "dump" {
			continue
		}
		refs, err := liveReferences(ctx, configs[archive.Name])
		if err != nil {
			return result, operationError(err, "RESTORE_REFERENCE_CHECK_FAILED", "Restored file references could not be checked.")
		}
		for _, ref := range refs {
			exists := true
			if disk, ok := disks[ref.Disk]; ok {
				exists, err = localFileExists(disk, ref.Key)
			} else if t.RemoteFileExists != nil {
				exists, err = t.RemoteFileExists(ctx, ref)
			}
			if err != nil {
				return result, operationError(err, "RESTORE_REFERENCE_CHECK_FAILED", "Restored file references could not be checked.")
			}
			if !exists {
				missing[ref] = true
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	result.MissingFiles = sortedReferences(missing)
	success = true
	return result, nil
}
