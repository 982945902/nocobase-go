package drive

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/testpg"
)

func TestUsageBindingPostgres(t *testing.T) {
	db := testpg.Open(t)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "config.yml"), []byte(`drive:
  default: local
  disks:
    local: {driver: fs, location: storage}
    archive: {driver: fs, location: archive}
knowledge:
  disk: archive
  unavailableDisk: private-config-value
  unrelated: archive
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	s := New(cfg, db)
	for _, usage := range []Usage{
		{ID: "attachments.default", Title: "Attachments", Collection: "attachments", Table: "usage_binding_files", Download: "authenticated"},
		{ID: "attachments.reporting", Title: TranslatedTitle{Key: "fileUsage", Namespace: "reporting", DefaultValue: "Reporting attachments"}, Plugin: "reporting", Collection: "attachments", Table: "usage_binding_reporting", Connection: "reporting", Database: db, DiskConfigPath: "knowledge.disk", Download: "authenticated"},
		{ID: "photos.public", Title: "Photos", Collection: "photos", Table: "usage_binding_files", DiskName: "local", Download: "public"},
		{ID: "fallback.files", Title: "Fallback", Collection: "fallbackFiles", Table: "usage_binding_files", DiskConfigPath: "knowledge.fallbackDisk", ConfiguredDisk: func() string { return " \t " }, Download: "authenticated"},
		{ID: "unavailable.files", Title: "Unavailable", Collection: "unavailableFiles", Table: "usage_binding_files", DiskConfigPath: "knowledge.unavailableDisk", Download: "authenticated"},
	} {
		if err := s.RegisterUsage(usage); err != nil {
			t.Fatal(err)
		}
	}

	definitions, selected := s.ScriptUsages()
	wire, err := json.Marshal(definitions)
	if err != nil {
		t.Fatal(err)
	}
	var actualDefinitions, expectedDefinitions []map[string]any
	if err := json.Unmarshal(wire, &actualDefinitions); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`[
		{"id":"attachments.default","title":"Attachments","collection":"attachments","disk":{"default":true},"download":"authenticated"},
		{"id":"attachments.reporting","title":{"key":"fileUsage","ns":"reporting","defaultValue":"Reporting attachments"},"plugin":"reporting","collection":"attachments","connection":"reporting","disk":{"config":"knowledge.disk"},"download":"authenticated"},
		{"id":"photos.public","title":"Photos","collection":"photos","disk":{"name":"local"},"download":"public"},
		{"id":"fallback.files","title":"Fallback","collection":"fallbackFiles","disk":{"config":"knowledge.fallbackDisk"},"download":"authenticated"},
		{"id":"unavailable.files","title":"Unavailable","collection":"unavailableFiles","disk":{"config":"knowledge.unavailableDisk"},"download":"authenticated"}
	]`), &expectedDefinitions); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(actualDefinitions, expectedDefinitions) {
		t.Fatalf("unexpected usage declarations: %s", wire)
	}
	if !reflect.DeepEqual(selected, map[string]string{"knowledge.disk": "archive"}) {
		t.Fatalf("unexpected config disk selections: %v", selected)
	}

	execute(t, db, `CREATE TABLE usage_binding_files (disk TEXT, size BIGINT)`)
	execute(t, db, `CREATE TABLE usage_binding_reporting (disk TEXT, size BIGINT)`)
	execute(t, db, `INSERT INTO usage_binding_files VALUES ('local', 3), ('archive', 25), ('local', 7), (NULL, NULL)`)

	groups, err := s.UsageGroups(t.Context(), "attachments", "")
	if err != nil {
		t.Fatal(err)
	}
	wire, err = json.Marshal(groups)
	if err != nil {
		t.Fatal(err)
	}
	if want := `[{"disk":"archive","files":1,"bytes":25},{"disk":"local","files":2,"bytes":10},{"disk":"null","files":1,"bytes":0}]`; string(wire) != want {
		t.Fatalf("grouped attachment statistics %s, want %s", wire, want)
	}

	groups, err = s.UsageGroups(t.Context(), "attachments", "reporting")
	if err != nil {
		t.Fatal(err)
	}
	if groups == nil || len(groups) != 0 {
		t.Fatalf("empty reporting collection should yield a non-nil empty slice, got %#v", groups)
	}

	for _, pair := range [][2]string{{"usage_binding_files", ""}, {"attachments", "unknown"}, {"photos", "reporting"}} {
		if _, err := s.UsageGroups(t.Context(), pair[0], pair[1]); err == nil || !strings.Contains(err.Error(), "not registered") {
			t.Errorf("UsageGroups(%q, %q) should reject the unregistered pair, got %v", pair[0], pair[1], err)
		}
	}
}
