package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeploymentInspection(t *testing.T) {
	root := t.TempDir()
	put := func(name, data string) {
		t.Helper()
		file := filepath.Join(root, "dist", name)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	put("package.json", `{"name":"@local/store","version":"3.2.0","private":true}`)
	put("client/locales/index.ts", "")
	put("client/locales/en-US.ts", "")
	put("client/locales/fr-FR.ts", "")
	put("runtime/management.json", `{"serverLocales":["en-US","ja-JP"],"owned":{}}`)
	put("agents-cli.json", `{"commands":[]}`)
	put("openapi.json", `{"openapi":"3.1.0","info":{"title":"Store"},"paths":{},"components":{"securitySchemes":{"cookieAuth":{"name":"old"}},"schemas":{"Item":{"$ref":"#/components/schemas/Absent"}}}}`)
	t.Setenv("APP_BASE_PATH", "/t/orders")
	t.Setenv("APP_SERVER_PORT", "8312")
	t.Setenv("NOCOBASE_CONTENT_TYPE", "JSON")
	t.Setenv("PATH", t.TempDir())
	call := func(exit int, args ...string) string {
		t.Helper()
		var out, log bytes.Buffer
		got, err := applicationCommand(t.Context(), root, args, &out, &log)
		if got != exit || err != nil || !json.Valid(out.Bytes()) || log.Len() != 0 {
			t.Fatalf("%v: exit=%d err=%v out=%s stderr=%s", args, got, err, &out, &log)
		}
		return out.String()
	}
	if info := call(0, "info"); !strings.Contains(info, `"name":"@local/store"`) || strings.Contains(info, "private") {
		t.Fatal(info)
	}
	if result := call(1, "locales", "check"); !strings.Contains(result, `"clientOnly":["fr-FR"]`) || !strings.Contains(result, `"serverOnly":["ja-JP"]`) {
		t.Fatal(result)
	}
	if result := call(2, "openapi", "export", "--all"); !strings.Contains(result, "INVALID_USAGE") {
		t.Fatal(result)
	}
	if result := call(0, "openapi", "check"); !strings.Contains(result, `"problems":[]`) {
		t.Fatal(result)
	}
	if result := call(1, "openapi", "check", "--all"); !strings.Contains(result, "OPENAPI_CHECK_FAILED") || !strings.Contains(result, "Absent") {
		t.Fatal(result)
	}
	output := filepath.Join(root, "export.json")
	call(0, "openapi", "export", "--output", output)
	data, err := os.ReadFile(output)
	if err != nil || !json.Valid(data) || !bytes.Contains(data, []byte(`"url": "/t/orders"`)) || !bytes.Contains(data, []byte(`orders-8312__%2Ft%2Forders.session_token`)) {
		t.Fatalf("wrong deployment in export: %s %v", data, err)
	}
}
