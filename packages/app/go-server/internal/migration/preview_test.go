package migration

import (
	"path/filepath"
	"testing"
)

func TestInstallerPreviewAndRepair(t *testing.T) {
	ctx := t.Context()
	db := openDB(t, filepath.Join(t.TempDir(), "history.sqlite"))
	task := createTask("20260101_a", "created_table")
	seed := Seed{Source: Source{Name: "20260101_seed", Checksum: "original", PackageName: "plugin"}, Run: statement("INSERT INTO created_table VALUES (1)")}
	initial := newRunner(t, db, Options{Migrations: []Migration{task}, Seeds: []Seed{seed}})
	preview, err := initial.Preview(ctx, nil)
	if err != nil || preview.Pending != 2 || len(preview.Changes) != 0 {
		t.Fatalf("preview=%+v: %v", preview, err)
	}
	if n := queryCount(t, db, "SELECT count(*) FROM sqlite_schema WHERE type='table'"); n != 0 {
		t.Fatalf("read-only preview created %d tables", n)
	}
	if _, err = initial.Latest(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = initial.Seed(ctx, SeedOptions{}); err != nil {
		t.Fatal(err)
	}
	task.Checksum = "updated migration"
	seed.Checksum = "updated seed"
	target := newRunner(t, db, Options{Migrations: []Migration{task}, Seeds: []Seed{seed}})
	preview, err = target.Preview(ctx, nil)
	if err != nil || preview.Pending != 0 || len(preview.Changes) != 2 {
		t.Fatalf("preview=%+v: %v", preview, err)
	}
	original := preview.Changes[1]
	preview.Changes[1].SourceChecksum = "stale"
	if err = target.RepairApproved(ctx, nil, preview.Changes); err == nil {
		t.Fatal("repair accepted stale approval")
	}
	check, err := target.Preview(ctx, nil)
	if err != nil || len(check.Changes) != 2 {
		t.Fatalf("stale repair wrote to history: %+v: %v", check, err)
	}
	preview.Changes[1] = original
	if err = target.RepairApproved(ctx, nil, preview.Changes); err != nil {
		t.Fatal(err)
	}
	check, err = target.Preview(ctx, nil)
	if err != nil || len(check.Changes) != 0 {
		t.Fatalf("approved checksum repair left changes: %+v: %v", check, err)
	}
	if n := queryCount(t, db, "SELECT count(*) FROM created_table"); n != 1 {
		t.Fatalf("repair executed application tasks: rows=%d", n)
	}
}
