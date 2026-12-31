package approvals

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestApprovalCheckOffline(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "purchase")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	put := func(file, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	put("approval.json", `{"name":"Purchase"}`)
	put("model.json", `{"fields":[{"name":"id","type":"integer"}]}`)
	put("permissions.json", `{"fields":{"id":{"manager":"read"}}}`)
	flow := `{"nodes":[{"type":"branch","key":"decision","name":"Decision","branches":[{"key":"large","name":"Large","when":"values.id > 0","nodes":[]},{"key":"other","else":true,"nodes":[]}]},{"type":"approve","key":"manager","name":"Manager","assignee":{"type":"env"}}]}`
	put("flow.json", flow)

	run := func(exit int, args ...string) checkResult {
		t.Helper()
		var stdout, stderr bytes.Buffer
		status, err := RunCheckCommand(t.Context(), root, append(args, "--json"), &stdout, &stderr)
		if status != exit || err != nil || stderr.Len() != 0 {
			t.Fatalf("status=%d err=%v stderr=%s stdout=%s", status, err, &stderr, &stdout)
		}
		var result struct {
			Result checkResult
			Error  struct {
				Details checkResult
			}
		}
		if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if exit == 0 {
			return result.Result
		}
		return result.Error.Details
	}

	warn := run(0, dir, "--offline", "--env", "prod")
	if warn.Warnings != 1 || warn.Errors != 0 || len(warn.Approvals) != 1 {
		t.Fatalf("unexpected warning envelope: %#v", warn)
	}
	warning := warn.Approvals[0].Problems[0]
	if warning["code"] != "ENV_MISSING" || warning["file"] != "env.prod.json" || warning["check"] != float64(23) {
		t.Fatalf("unexpected warning: %#v", warning)
	}
	put("env.json", `{"nodes":{"manager":{"users":["alice"]}}}`)
	if clean := run(0, dir, "--offline"); clean.Errors != 0 || clean.Warnings != 0 {
		t.Fatalf("unexpected valid-package diagnostics: %#v", clean)
	}
	put("approval.json", `{`)
	invalid := run(1, dir, "--offline")
	want := object{"level": "error", "code": "JSON_SYNTAX", "file": "approval.json", "line": float64(1), "column": float64(2), "message": "approval.json is not valid JSON: Expected a property name in double quotes"}
	if invalid.Errors != 1 || !reflect.DeepEqual(invalid.Approvals[0].Problems, []object{want}) {
		t.Fatalf("unexpected syntax diagnostics: %#v", invalid)
	}
}
