package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/drive"
	"nocobase.local/server/internal/stockdb"
)

func writeTestFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func expectBackupError(t *testing.T, err error, code string) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Code != code {
		t.Fatalf("wanted %s, got %v", code, err)
	}
}

func TestApplicationSQLiteArchiveRoundTrip(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "dist", "package.json"), `{"name":"backup-test","version":"3.0.0"}`)
	storage := filepath.Join(root, "storage", "uploads")
	writeTestFile(t, filepath.Join(root, "config.yml"), "app:\n  name: backup-test\ndrive:\n  default: local\n  disks:\n    local:\n      driver: fs\n      location: storage/uploads\nbackup:\n  disks:\n    local:\n      excludePaths: [protected]\n"+
		"jobs:\n  backends:\n    worker:\n      adapter: memory\n      persistence:\n        path: "+filepath.Join(storage, "worker-state")+"\n"+
		"queue:\n  backends:\n    pending:\n      adapter: inMemory\n      persistence:\n        path: "+filepath.Join(storage, "queue-state")+"\n")
	cfg, err := config.Load(config.Options{Root: root, ConfigPath: "config.yml", BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(cfg.Paths.Storage, 0700); err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(sqliteConnector(cfg.Database.Filename, "rwc"))
	t.Cleanup(func() { db.Close() })
	if _, err = stockdb.Install(ctx, db); err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, `PRAGMA journal_mode=WAL; CREATE TABLE custom_asset (disk TEXT,key TEXT, payload TEXT); INSERT INTO custom_asset VALUES ('local','item.txt','saved')`); err != nil {
		t.Fatal(err)
	}
	target, err := AppTarget(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	disk := target.Disks[0].Root
	if disk == "" {
		t.Fatal("file disk root missing")
	}
	writeTestFile(t, filepath.Join(disk, "item.txt"), "original")
	writeTestFile(t, filepath.Join(disk, "protected", "keep.txt"), "original protected")
	writeTestFile(t, filepath.Join(disk, "worker-state", "saved"), "pending job")
	writeTestFile(t, filepath.Join(disk, "queue-state", "saved"), "pending queue entry")
	if err := os.Symlink(filepath.Join(root, "config.yml"), filepath.Join(disk, "skip-link")); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "app.tar.gz")
	lease, err := EnterRunningApplication(ctx, cfg.Paths.Storage)
	if err != nil {
		t.Fatal(err)
	}
	defer lease()
	_, err = Create(ctx, target, CreateOptions{Output: output, Offline: true})
	expectBackupError(t, err, "RESTORE_APP_RUNNING")
	created, err := Create(ctx, target, CreateOptions{Output: output})
	if err != nil {
		t.Fatalf("create: %v (%v)", err, errors.Unwrap(err))
	}
	if len(created.Manifest.Connections) != 1 || len(created.Manifest.Connections[0].Migrations.History) == 0 || created.Manifest.Disks[0].Count != 1 {
		t.Fatalf("incomplete archive inventory: %+v", created.Manifest)
	}
	if _, err = Create(ctx, target, CreateOptions{Output: output}); err == nil {
		t.Fatal("overwrote an existing backup")
	} else {
		expectBackupError(t, err, "BACKUP_OUTPUT_EXISTS")
	}
	verified, err := Verify(ctx, output, VerifyOptions{Target: &target, SHA256: created.SHA256})
	if err != nil || !verified.OK {
		t.Fatalf("verify: %+v, %v", verified.Problems, err)
	}
	_, err = Restore(ctx, output, target, RestoreOptions{})
	expectBackupError(t, err, "RESTORE_APP_RUNNING")
	if err = lease(); err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, `UPDATE custom_asset SET payload='new'`); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(disk, "item.txt"), "new")
	writeTestFile(t, filepath.Join(disk, "protected", "keep.txt"), "current protected")
	writeTestFile(t, filepath.Join(disk, "later.txt"), "new")
	restored, err := Restore(ctx, output, target, RestoreOptions{SHA256: created.SHA256})
	if err != nil {
		t.Fatalf("restore: %v (%v)", err, errors.Unwrap(err))
	}
	if len(restored.MissingFiles) != 0 || restored.Connections[0].Status != "restored" || restored.Disks[0].Status != "restored" {
		t.Fatalf("restore result: %+v", restored)
	}
	assertFile := func(path, want string) {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(disk, path))
		if err != nil || string(got) != want {
			t.Fatalf("%s: %q, %v", path, got, err)
		}
	}
	assertFile("item.txt", "original")
	assertFile("worker-state/saved", "pending job")
	assertFile("queue-state/saved", "pending queue entry")
	assertFile("protected/keep.txt", "current protected")
	if _, err = os.Stat(filepath.Join(disk, "later.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected restored file: %v", err)
	}
	db = sql.OpenDB(sqliteConnector(cfg.Database.Filename, "ro"))
	var value string
	if err = db.QueryRowContext(ctx, `SELECT payload FROM custom_asset`).Scan(&value); err != nil || value != "saved" {
		t.Fatalf("unexpected restored data: %q, %v", value, err)
	}
}

func TestDriveRestorePreservesWorkerReservation(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "dist", "package.json"), `{"name":"backup-test","version":"3.0.0"}`)
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	target, err := AppFilesTarget(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	target.Disks = []Disk{{Name: "local", Driver: "fs", Root: cfg.Paths.Storage}}
	reservation := filepath.Join(cfg.Paths.Storage, "snowflake", "0")
	asset := filepath.Join(cfg.Paths.Storage, "uploads", "snowflake", "0")
	writeTestFile(t, reservation, "63")
	writeTestFile(t, asset, "saved")
	archive := filepath.Join(root, "files.tar.gz")
	created, err := Create(t.Context(), target, CreateOptions{Output: archive, Offline: true, FilesOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if created.Manifest.Disks[0].Count != 1 {
		t.Fatalf("expected only the Drive asset in the archive, got %+v", created.Manifest.Disks)
	}
	writeTestFile(t, reservation, "127")
	writeTestFile(t, asset, "later")
	if _, err := Restore(t.Context(), archive, target, RestoreOptions{FilesOnly: true}); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{reservation: "127", asset: "saved"} {
		if data, err := os.ReadFile(path); err != nil || string(data) != want {
			t.Fatalf("%s after restore = %q, %v", path, data, err)
		}
	}
}

func TestOnlineCaptureDefersDriveDeletion(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	root := t.TempDir()
	disk := drive.New(testDriveConfig(t, root), nil)
	entry, err := disk.Use("local")
	if err != nil {
		t.Fatal(err)
	}
	views, err := disk.BackupDisks()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(views[0].Root, "file")
	writeTestFile(t, path, "value")
	deleted := make(chan error, 1)
	err = deferDriveDeletes([]Disk{{Name: "local", Driver: "fs", Root: views[0].Root}})(ctx, []string{"local"}, func() error {
		go func() { deleted <- entry.Delete("file") }()
		select {
		case err := <-deleted:
			return errors.Join(errors.New("Drive deletion ran during backup"), err)
		case <-time.After(75 * time.Millisecond):
			_, err := os.Stat(path)
			return err
		}
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-deleted:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestOnlineCaptureDefersReplacementButAllowsNewUploads(t *testing.T) {
	ctx := t.Context()
	service := drive.New(testDriveConfig(t, t.TempDir()), nil)
	disk, err := service.Use("local")
	if err != nil {
		t.Fatal(err)
	}
	if err := disk.Put(ctx, "file.txt", strings.NewReader("original")); err != nil {
		t.Fatal(err)
	}
	views, err := service.BackupDisks()
	if err != nil {
		t.Fatal(err)
	}
	guard := deferDriveDeletes([]Disk{{Name: "local", Driver: "fs", Root: views[0].Root}})
	err = guard(ctx, []string{"local"}, func() error {
		putCtx, cancel := context.WithTimeout(ctx, 80*time.Millisecond)
		defer cancel()
		if err := disk.Put(putCtx, "file.txt", strings.NewReader("replacement")); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("replacement should wait for backup lease, got %v", err)
		}
		path := filepath.Join(views[0].Root, "file.txt")
		if got, err := os.ReadFile(path); err != nil || string(got) != "original" {
			t.Fatalf("captured file changed: %q, %v", got, err)
		}
		uploadCtx, cancelUpload := context.WithTimeout(ctx, time.Second)
		defer cancelUpload()
		_, err := service.Upload(uploadCtx, drive.UploadOptions{Disk: "local"}, drive.UploadInput{Filename: "new.txt", Body: strings.NewReader("new object")})
		return err
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := disk.Put(ctx, "file.txt", strings.NewReader("replacement")); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(views[0].Root, "file.txt")); err != nil || string(got) != "replacement" {
		t.Fatalf("replacement was not published after release: %q, %v", got, err)
	}
}
func testDriveConfig(t *testing.T, root string) config.Config {
	t.Helper()
	writeTestFile(t, filepath.Join(root, "config.yml"), "drive:\n  default: local\n  disks:\n    local:\n      driver: fs\n      location: files\n")
	cfg, err := config.Load(config.Options{Root: root, ConfigPath: "config.yml", BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestInspectBSDTarRecordPadding(t *testing.T) {
	ctx := t.Context()
	archive := filepath.Join(t.TempDir(), "padded.tar.gz")
	if _, err := Create(ctx, Target{AppName: "padding-test", AppVersion: "1"}, CreateOptions{Output: archive}); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	// BSD tar fills its final 20-block record after writing the gzip footer.
	const record = 20 * 512
	body = append(body, make([]byte, record-len(body)%record)...)
	if err := os.WriteFile(archive, body, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(ctx, archive, VerifyOptions{}); err != nil {
		t.Fatal(err)
	}
	body[len(body)-1] = 1
	if err := os.WriteFile(archive, body, 0600); err != nil {
		t.Fatal(err)
	}
	_, err = Inspect(ctx, archive, VerifyOptions{})
	expectBackupError(t, err, "BACKUP_INVALID_ARCHIVE")
}

func TestInspectRejectsUnsafeTarMembers(t *testing.T) {
	for _, header := range []tar.Header{
		{Name: "files/local/../../escape", Typeflag: tar.TypeReg},
		{Name: "files/local/object", Typeflag: tar.TypeSymlink, Linkname: "../../../escape"},
		{Name: "files/local/object", Typeflag: tar.TypeLink, Linkname: "manifest.json"},
	} {
		t.Run(header.Name+string(header.Typeflag), func(t *testing.T) {
			root := t.TempDir()
			file := filepath.Join(root, "archive.tar.gz")
			out, err := os.Create(file)
			if err != nil {
				t.Fatal(err)
			}
			gz := gzip.NewWriter(out)
			tw := tar.NewWriter(gz)
			if err = errors.Join(tw.WriteHeader(&header), tw.Close(), gz.Close(), out.Close()); err != nil {
				t.Fatal(err)
			}
			_, err = Inspect(t.Context(), file, VerifyOptions{TmpDir: root})
			expectBackupError(t, err, "BACKUP_UNSAFE_PATH")
			items, err := os.ReadDir(root)
			if err != nil || len(items) != 1 {
				t.Fatalf("unexpected filesystem changes: %v, %v", items, err)
			}
		})
	}
}
