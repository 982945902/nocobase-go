package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nocobase.local/server/internal/installer"
)

func TestInstallerRemoteDeployChoosesLocalOperation(t *testing.T) {
	root := t.TempDir()
	var out bytes.Buffer
	if err := os.WriteFile(filepath.Join(root, "installer.json"), []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	code := run(t.Context(), []string{"deploy", "--dir", root, "--origin", "https://example.test", "--json"}, strings.NewReader(""), &out, io.Discard, true)
	var result struct {
		Command string
		Error   installer.Error
	}
	if err := json.Unmarshal(out.Bytes(), &result); err != nil || code != 2 || result.Command != "deploy" || !strings.Contains(result.Error.Message, "only to a new installation") {
		t.Fatalf("exit=%d result=%s error=%v", code, out.String(), err)
	}
}

func TestInstallerStatusResultUsesReleaseID(t *testing.T) {
	r := installer.Result{Action: "status", Current: installer.Release{ID: "release-id", Version: "1.2.3"}, Endpoints: installer.Endpoints{HealthURL: "http://localhost/main/api/healthz"}}
	result := operationResult(r)
	if result["current"] != "release-id" || result["version"] != "1.2.3" || result["health"].(map[string]any)["ok"] != false {
		t.Fatalf("status = %+v", result)
	}
}
