package application

import (
	"os/exec"
	"path/filepath"
	"testing"

	"nocobase.local/server/internal/backup"
)

func TestPostgresPluginBackupCompatibility(t *testing.T) {
	var tools backup.Tools
	for name, path := range map[string]*string{"pg_dump": &tools.PgDump, "pg_restore": &tools.PgRestore, "psql": &tools.Psql} {
		var err error
		if *path, err = exec.LookPath(name); err != nil {
			t.Skipf("requires %s", name)
		}
	}
	cfg, _ := stagePostgresPlugins(t, `{}`, "app-plugin-mail-example", "app-plugin-database-example")
	target, err := backup.AppTarget(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	target.Tools = tools
	file := filepath.Join(t.TempDir(), "plugins.tar.gz")
	created, err := backup.Create(t.Context(), target, backup.CreateOptions{Output: file, Offline: true})
	if err != nil {
		t.Fatal(err)
	}
	installed := map[string]bool{}
	for _, entry := range created.Manifest.Connections[0].Migrations.History {
		installed[entry.PackageName] = true
	}
	if !installed["@nocobase/app-plugin-mail"] || !installed["@nocobase/app-plugin-database-example"] {
		t.Fatal("missing native or packaged migration in the persisted history")
	}
	result, err := backup.Verify(t.Context(), file, backup.VerifyOptions{Target: &target})
	if err != nil || !result.OK {
		t.Fatalf("same deployment rejected its own backup: %v %v", result.Problems, err)
	}
	cfg.Paths.Code = t.TempDir()
	withoutBundle, err := backup.AppTarget(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	withoutBundle.Tools = tools
	result, err = backup.Verify(t.Context(), file, backup.VerifyOptions{Target: &withoutBundle})
	if err != nil || result.OK || len(result.Problems) != 1 || result.Problems[0].Code != "RESTORE_MIGRATION_MISMATCH" {
		t.Fatalf("missing plugin sources were not rejected: %v %v", result.Problems, err)
	}
}
