package backupcli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nocobase.local/server/internal/backup"
)

func TestBackupCLIRoundTrip(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	storage := filepath.Join(root, "storage")
	asset := filepath.Join(storage, "asset.txt")
	protected := filepath.Join(storage, "protected.sqlite")
	writeFixture(t, filepath.Join(root, "dist", "package.json"), `{"name":"backup-test","version":"3.0.0"}`)
	writeFixture(t, filepath.Join(root, "config.yml"), `database:
  connections:
    default:
      dialect: sqlite
      database: protected.sqlite
drive:
  default: local
  disks:
    local:
      driver: fs
      location: storage
`)
	writeFixture(t, asset, "saved")
	writeFixture(t, protected, "database contents")
	file := filepath.Join(root, "backup.tar.gz")

	created := appCall(t, root, 0, "create", "--output", file, "--files-only", "--include-disk", "local", "--json")
	if !created.OK || created.Status != "success" || created.Command != "backup create" {
		t.Fatalf("unexpected create response: %+v", created)
	}
	var result backup.CreateResult
	decodeResult(t, created.Result, &result)
	if result.File != file || result.Size == 0 || len(result.Manifest.Connections) != 0 || len(result.Manifest.Disks) != 1 || result.Manifest.Disks[0].Count != 1 {
		t.Fatalf("unexpected files-only backup: %+v", result)
	}
	if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("expected a private archive, got %v, %v", info, err)
	}

	var out, stderr bytes.Buffer
	if code := RunStandalone(t.Context(), []string{"inspect", file, "--sha256", result.SHA256, "--json"}, &out, &stderr); code != 0 || stderr.Len() != 0 {
		t.Fatalf("standalone inspect failed (%d): %s", code, stderr.String())
	}
	var manifest backup.Manifest
	if err := json.Unmarshal(out.Bytes(), &manifest); err != nil || manifest.IndexSHA256 != result.Manifest.IndexSHA256 {
		t.Fatalf("standalone inspect returned different manifest: %v", err)
	}
	inspected := appCall(t, root, 0, "inspect", file, "--json")
	decodeResult(t, inspected.Result, &manifest)
	if manifest.IndexSHA256 != result.Manifest.IndexSHA256 {
		t.Fatal("application inspect returned different manifest")
	}
	verified := appCall(t, root, 0, "verify", "--sha256", result.SHA256, file, "--files-only", "--json")
	var checked backup.VerifyResult
	decodeResult(t, verified.Result, &checked)
	if !checked.OK || checked.SHA256 != result.SHA256 || len(checked.Problems) != 0 {
		t.Fatalf("unexpected verification: %+v", checked)
	}

	writeFixture(t, asset, "changed")
	release, err := backup.EnterRunningApplication(t.Context(), storage)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if release != nil {
			_ = release()
		}
	})
	blocked := appCall(t, root, 1, "restore", file, "--files-only", "--json")
	if blocked.Error == nil || blocked.Error.Code != "RESTORE_APP_RUNNING" {
		t.Fatalf("expected running application guard: %+v", blocked)
	}
	assertFile(t, asset, "changed")
	if err := release(); err != nil {
		t.Fatal(err)
	}
	release = nil
	restored := appCall(t, root, 0, "restore", file, "--files-only", "--json")
	var applied backup.RestoreResult
	decodeResult(t, restored.Result, &applied)
	if len(applied.Disks) != 1 || applied.Disks[0].Status != "restored" {
		t.Fatalf("unexpected restore: %+v", applied)
	}
	assertFile(t, asset, "saved")
	assertFile(t, protected, "database contents")
}

func TestApplicationBackupUsageAndErrors(t *testing.T) {
	root := t.TempDir()
	t.Setenv("NOCOBASE_CONTENT_TYPE", "json")
	response := appCall(t, root, 0, "capabilities")
	var supported capabilities
	decodeResult(t, response.Result, &supported)
	if !supported.Postgres.SchemaBackup || !supported.Postgres.SchemaRestore {
		t.Fatalf("missing PostgreSQL capabilities: %+v", supported)
	}
	response = appCall(t, root, 2, "create", "--files-only", "--include-connection", "example")
	if response.Error == nil || response.Error.Code != "INVALID_USAGE" || len(response.Error.Suggestions) != 1 || response.Error.Message != "--files-only cannot be combined with --include-connection. Missing required flag --output." {
		t.Fatalf("unexpected flag validation: %+v", response.Error)
	}
	response = appCall(t, root, 2, "inspect", "--sha256=private-value")
	if response.Error == nil || response.Error.Message != "Unknown flag --sha256." {
		t.Fatalf("unexpected inspect flag validation: %+v", response.Error)
	}
	response = appCall(t, root, 2, "verify", "--sha256", "--archive-only")
	if response.Error == nil || response.Error.Code != "COMMAND_FAILED" || response.Error.Message != "Flag --sha256 expects a value" {
		t.Fatalf("unexpected missing flag value response: %+v", response.Error)
	}
	response = appCall(t, root, 1, "verify", "--archive-only", "--archive-only", filepath.Join(root, "missing"))
	if response.Error == nil || response.Error.Code != "BACKUP_FILE_MISSING" || response.Error.Details["problems"] == nil || response.Status != "failure" {
		t.Fatalf("unexpected verification failure: %+v", response)
	}
	var out, stderr bytes.Buffer
	code, err := Run(t.Context(), root, []string{"backup", "restore", "--help"}, &out, &stderr)
	if code != 0 || err != nil || stderr.Len() != 0 || !strings.Contains(out.String(), "Full archives still require") {
		t.Fatalf("restore help failed (%d): %v, %s", code, err, stderr.String())
	}
}

func appCall(t *testing.T, root string, wantCode int, args ...string) envelope {
	t.Helper()
	var out, stderr bytes.Buffer
	code, err := Run(t.Context(), root, append([]string{"backup"}, args...), &out, &stderr)
	if code != wantCode || err != nil || stderr.Len() != 0 {
		t.Fatalf("%s exited %d, wanted %d: %v, stdout %s, stderr %s", args[0], code, wantCode, err, out.String(), stderr.String())
	}
	var result envelope
	if err := json.Unmarshal(out.Bytes(), &result); err != nil || result.SchemaVersion != 1 || result.Warnings == nil {
		t.Fatalf("invalid response: %v, %s", err, out.String())
	}
	return result
}

func decodeResult(t *testing.T, input, dest any) {
	t.Helper()
	data, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, dest); err != nil {
		t.Fatal(err)
	}
}

func writeFixture(t *testing.T, name, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
}

func assertFile(t *testing.T, name, wanted string) {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil || string(data) != wanted {
		t.Fatalf("unexpected file %s: %q, %v", filepath.Base(name), data, err)
	}
}
