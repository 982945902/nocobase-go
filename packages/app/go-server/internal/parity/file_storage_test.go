package parity

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPostgresFileStorageParity(t *testing.T) {
	requirePairedPlugin(t, os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST"), "@nocobase/app-plugin-file")
	root := t.TempDir()
	original, goApp, password, _ := postgresMutationPairWithConfig(t, record{"drive": record{"default": "probe", "disks": record{"probe": record{"driver": "fs", "location": root, "visibility": "private", "maxFileSizeMb": 3}}}}, "")
	exercise := func(t *testing.T, admin testApp) record {
		t.Helper()
		anon := newTestApp(t, admin.url)
		request := func(client testApp, method, path, key string, status int) record {
			t.Helper()
			req, err := http.NewRequestWithContext(t.Context(), method, client.url+"/main/api/file/"+path, nil)
			if err != nil {
				t.Fatal("storage request")
			}
			req.Header.Set("Origin", client.url)
			req.Header.Set("X-Request-Id", mutationRequestID)
			if key != "" {
				req.Header.Set("X-API-Key", key)
			}
			res, err := client.client.Do(req)
			if err != nil {
				t.Fatal("storage request failed")
			}
			defer res.Body.Close()
			if res.StatusCode != status {
				t.Fatalf("%s %s status %d want %d", method, path, res.StatusCode, status)
			}
			if res.Header.Get("Cache-Control") != "private, no-store" {
				t.Errorf("%s status %d: missing private, no-store", path, status)
			}
			var reply record
			if json.NewDecoder(res.Body).Decode(&reply) != nil {
				t.Fatal("storage response was not JSON")
			}
			return reply
		}
		results := record{"anonymous": request(anon, "GET", "storage", "", 401)}
		mutationRequest(t, admin, "storage sign in", "POST", "auth/sign-in/username", record{"username": "parityroot", "password": password}, "", "", 200)
		key := func(action string) string {
			issued := mutationObject(t, mutationRequest(t, admin, "storage key", "POST", "apiKeys", record{"name": "Storage " + action, "expiresInDays": 10, "permissions": record{"grants": []any{record{"resource": record{"type": "resource", "id": "fileStorage"}, "actions": []any{record{"action": action}}}}}}, "", "", 201), "data")
			return mutationString(t, issued, "secret")
		}
		read, check := key("read"), key("check")
		const probe = "disks/probe/check"
		before := mutationObject(t, request(anon, "GET", "storage", read, 200), "data")
		if before["canCheck"] != false || before["defaultDisk"] != "probe" {
			t.Fatal("read scope or disk differs")
		}
		results["reader"] = before
		results["readOnly"] = request(admin, "POST", probe, read, 403)
		results["checkOnly"] = request(admin, "GET", "storage", check, 403)
		results["unknown"] = request(anon, "POST", "disks/missing/check", check, 404)
		result := mutationObject(t, request(anon, "POST", probe, check, 200), "data")
		steps, ok := result["steps"].([]any)
		if !ok || len(steps) != 4 || result["ok"] != true || result["disk"] != "probe" {
			t.Fatal("local disk check failed")
		}
		for i, name := range []string{"write", "read", "url", "delete"} {
			step := steps[i].(record)
			if step["step"] != name || step["status"] != "passed" {
				t.Fatalf("disk check failed at %s", name)
			}
		}
		if _, err := time.Parse(time.RFC3339Nano, mutationString(t, result, "checkedAt")); err != nil {
			t.Fatal("invalid check timestamp")
		}
		first := steps[0].(record)
		keyPath := mutationString(t, first, "detail")
		id, err := uuid.Parse(strings.TrimSuffix(strings.TrimPrefix(keyPath, "nocobase-check/"), ".txt"))
		if err != nil || keyPath != "nocobase-check/"+id.String()+".txt" {
			t.Fatal("unexpected temporary object")
		}
		if _, err := os.Stat(filepath.Join(root, keyPath)); !os.IsNotExist(err) {
			t.Fatal("temporary file not removed")
		}
		after := mutationObject(t, request(admin, "GET", "storage", "", 200), "data")
		if after["canCheck"] != true {
			t.Fatal("admin cannot check")
		}
		var seen bool
		for _, entry := range after["disks"].([]any) {
			disk := entry.(record)
			if disk["name"] != "probe" {
				continue
			}
			seen = true
			if !reflect.DeepEqual(disk["lastCheck"], result) {
				t.Fatal("check history not shared between routes")
			}
			delete(result, "checkedAt")
			delete(first, "detail")
			disk["lastCheck"] = result
		}
		if !seen {
			t.Fatal("missing configured disk")
		}
		results["after"] = after
		return results
	}
	var want, got record
	if t.Run("original", func(t *testing.T) { want = exercise(t, original) }) && t.Run("moe", func(t *testing.T) { got = exercise(t, goApp) }) {
		explorerDiff(t, "storage", want, got)
	}
}
