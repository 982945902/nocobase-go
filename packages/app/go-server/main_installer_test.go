package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"nocobase.local/server/internal/migration"
)

func TestInstallerMaintenance(t *testing.T) {
	ctx := context.Background()
	root, storage := t.TempDir(), t.TempDir()
	t.Setenv("APP_STORAGE_DIR", storage)
	t.Setenv("INITIAL_ADMIN_PASSWORD", "Installer-test-only-123!")
	file := filepath.Join(storage, "database.sqlite")
	if err := run(ctx, root, "check", nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err := run(ctx, root, "preview", nil, &output); err != nil {
		t.Fatal(err)
	}
	var before migration.Preview
	if err := json.Unmarshal(output.Bytes(), &before); err != nil || before.Pending == 0 || before.Connection != "main" {
		t.Fatalf("preview = %s, decode: %v", output.String(), err)
	}
	if _, err := os.Stat(file); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("check or preview created database: %v", err)
	}
	if err := run(ctx, root, "provision", nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatal(err)
	}
	output.Reset()
	if err := run(ctx, root, "preview", nil, &output); err != nil {
		t.Fatal(err)
	}
	var after migration.Preview
	if err := json.Unmarshal(output.Bytes(), &after); err != nil || after.Pending != 0 || len(after.Changes) != 0 {
		t.Fatalf("preview after provision = %s, decode: %v", output.String(), err)
	}
}
