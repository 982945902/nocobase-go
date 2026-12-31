package installer

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"nocobase.local/server/internal/migration"
)

func TestInstallerArchiveRoundTrip(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "dist"), 0755); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err = copyFile(exe, filepath.Join(root, binary), 0755); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "dist", "package.json"), []byte(`{"name":"@local/test","version":"1.2.3","private":true}`), 0644); err != nil {
		t.Fatal(err)
	}
	location := layout{t.TempDir()}
	if err = os.Mkdir(location.path("releases"), 0755); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(root, "storage", "exports", "release.tar.gz")
	stamp := time.Date(2026, 10, 24, 23, 23, 59, 0, time.FixedZone("offset", -3600))
	if err = Pack(t.Context(), root, archive, "", stamp); err != nil {
		t.Fatal(err)
	}
	r, name, created, err := prepare(t.Context(), location, archive, "", "")
	if err != nil || !created || r.ID != "1.2.3_20261025T002359Z" || name != "@local/test" {
		t.Fatalf("release=%+v name=%q created=%v err=%v", r, name, created, err)
	}
	same, _, created, err := prepare(t.Context(), location, archive, "", "")
	if err != nil || created || r.ArchiveDigest != same.ArchiveDigest {
		t.Fatalf("reuse=%+v created=%v err=%v", same, created, err)
	}
	if err = switchCurrent(location, r.ID); err != nil {
		t.Fatal(err)
	}
	if err = verifyCurrent(location, r.ID); err != nil {
		t.Fatal(err)
	}
}

func TestInstallerRejectsArchiveTraversal(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"../outside", "/absolute", "dist/../../outside"} {
		var b bytes.Buffer
		w := tar.NewWriter(&b)
		if err := w.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: 1, Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if err := extract(t.Context(), bytes.NewReader(b.Bytes()), root, false); err == nil {
			t.Fatalf("accepted unsafe entry %q", name)
		}
	}
}

func TestInstallerBackupRestoresJournalAndMissingFiles(t *testing.T) {
	l := layout{t.TempDir()}
	if err := os.Mkdir(l.path("backups"), 0755); err != nil {
		t.Fatal(err)
	}
	db := l.path("main.sqlite")
	later := l.path("created-by-upgrade.sqlite")
	for path, data := range map[string]string{l.path("config.yml"): "config", l.path("app.env"): "env", db: "original", db + "-wal": "journal"} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ref, err := snapshot(t.Context(), l, "first", "second", databaseInventory{SQLite: []string{db, later}})
	if err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string]string{db: "upgraded", db + "-wal": "new journal", db + "-shm": "new shared memory", later: "new database"} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	restored, err := restore(t.Context(), l, ref)
	if err != nil || !restored {
		t.Fatalf("restored=%v: %v", restored, err)
	}
	for path, data := range map[string]string{db: "original", db + "-wal": "journal"} {
		if got, err := os.ReadFile(path); err != nil || string(got) != data {
			t.Fatalf("%s = %q: %v", path, got, err)
		}
	}
	for _, path := range []string{later, db + "-shm"} {
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("unexpected %s: %v", path, err)
		}
	}
}

func TestInstallerCancelsReleaseCommand(t *testing.T) {
	t.Setenv("PATH", "")
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err := execute(ctx, t.TempDir(), nil, nil, "/bin/sh", "-c", "/bin/sleep 30 & wait")
	if err == nil || ctx.Err() != context.DeadlineExceeded {
		t.Fatalf("command did not time out: %v", err)
	}
	var running *stopUnconfirmed
	if errors.As(err, &running) {
		t.Fatal(err)
	}
}

func TestCommandGroupAliveDetectsRunningCommand(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	if alive, err := commandGroupAlive(cmd.Process.Pid); err != nil || !alive {
		t.Fatalf("live command group: alive=%v err=%v", alive, err)
	}
}

func TestInstallerApprovalFollowsPlanAcrossSameVersionBuilds(t *testing.T) {
	l := layout{t.TempDir()}
	s := State{Current: "a", AppName: "test"}
	r := Release{Version: "2.0.0", ID: "b"}
	p := migration.Preview{Connection: "main", Changes: []migration.Change{{Kind: "seed", Package: "app", Name: "example", RecordedChecksum: "old", SourceChecksum: "new"}}}
	var e *Error
	err := checkApproval(l, s, r, p, "")
	if !errors.As(err, &e) || e.Code != "CHECKSUM_REPAIR_REQUIRED" {
		t.Fatalf("unexpected error %v", err)
	}
	token := e.Details.(struct {
		ChecksumRepair ChecksumRepair `json:"checksumRepair"`
	}).ChecksumRepair.Token
	r.ID = "rebuild"
	if err = checkApproval(l, s, r, p, token); err != nil {
		t.Fatal(err)
	}
	p.Changes[0].RecordedChecksum = "changed during review"
	if err = checkApproval(l, s, r, p, token); err == nil {
		t.Fatal("accepted stale token")
	}
}
