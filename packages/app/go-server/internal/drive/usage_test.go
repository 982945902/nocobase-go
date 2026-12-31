package drive

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/testpg"
)

func TestExtensionStorageUsage(t *testing.T) {
	root := t.TempDir()
	code := filepath.Join(root, "dist")
	if err := os.Mkdir(code, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(code, "foundation-plugins.json"), []byte(`{"plugins":[
		{"packageName":"@nocobase/app-plugin-approvals","server":true},
		{"packageName":"@nocobase/app-plugin-knowledge","server":true},
		{"packageName":"@nocobase/app-plugin-mail","server":true}
	]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "config.yml"), []byte("knowledge:\n  disk: archive\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	db := testpg.Open(t)
	db.SetMaxOpenConns(1)
	execute(t, db, `SET search_path = pg_temp`)
	execute(t, db, `CREATE TEMP TABLE approval_flow_attachments (disk TEXT NOT NULL, size BIGINT NOT NULL)`)
	execute(t, db, `CREATE TEMP TABLE kb_files (disk TEXT NOT NULL, size BIGINT NOT NULL)`)
	execute(t, db, `INSERT INTO approval_flow_attachments VALUES ('local', 3), ('local', 7), ('archive', 25)`)
	execute(t, db, `INSERT INTO kb_files VALUES ('archive', 12), ('local', 31)`)

	s := New(cfg, db)
	if err := s.RegisterAgentsUsage(); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterExtensionUsages(); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterUsage(Usage{
		ID: "knowledge.files", Title: "Knowledge base files", Collection: "kbFiles", Table: "kb_files",
		DiskConfigPath: "knowledge.disk", Download: "authenticated",
	}); err != nil {
		t.Fatal(err)
	}
	items := s.storage(t.Context(), false).Usages
	if len(items) != 3 || items[0].ID != "agents.chatAttachments" || items[0].Stats != nil {
		t.Fatalf("unexpected usage inventory or failed-count result: %+v", items)
	}
	approvals, knowledge := items[1], items[2]
	if approvals.ID != "approvalFlows.attachments" || approvals.Disk != "local" || approvals.DiskSource != "default" || !approvals.FollowsDefault || approvals.Download != "authenticated" {
		t.Fatalf("unexpected approval storage: %+v", approvals)
	}
	if knowledge.ID != "knowledge.files" || knowledge.Disk != "archive" || knowledge.DiskSource != "config" || knowledge.FollowsDefault || knowledge.ConfigPath == nil || *knowledge.ConfigPath != "knowledge.disk" || knowledge.Download != "authenticated" {
		t.Fatalf("unexpected knowledge storage: %+v", knowledge)
	}
	wantApprovals := &UsageStats{Files: 2, Bytes: 10, Disks: []DiskStats{{Disk: "archive", Files: 1, Bytes: 25}, {Disk: "local", Files: 2, Bytes: 10}}}
	wantKnowledge := &UsageStats{Files: 1, Bytes: 12, Disks: []DiskStats{{Disk: "archive", Files: 1, Bytes: 12}, {Disk: "local", Files: 1, Bytes: 31}}}
	if !reflect.DeepEqual(approvals.Stats, wantApprovals) || !reflect.DeepEqual(knowledge.Stats, wantKnowledge) {
		t.Fatalf("approval statistics %+v, knowledge statistics %+v", approvals.Stats, knowledge.Stats)
	}
}
