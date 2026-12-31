package runner

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func localRepository(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	git, err := localGit(Settings{AllowLocalRepos: true})
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		v, err := git.run(t.Context(), dir, nil, args...)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	run("init", "--quiet", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(dir, "input.txt"), []byte("test content\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run("add", "--", "input.txt")
	run("-c", "user.name=Runner Test", "-c", "user.email=runner@example.invalid", "commit", "--quiet", "-m", "test fixture")
	return dir, run("rev-parse", "HEAD")
}

func TestRunCheckoutAndMounts(t *testing.T) {
	home := t.TempDir()
	store, err := NewStore(filepath.Join(home, "state"), filepath.Join(home, "work"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ensureWork(); err != nil {
		t.Fatal(err)
	}
	origin, sha := localRepository(t)
	fixture := func(bad bool) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/agents/runners/runs/run/mounts/material" || r.Header.Get("x-nocobase-runner-key") != "runner-test-key" {
				http.NotFound(w, r)
				return
			}
			file := "guides/example.txt"
			if bad {
				file = "../outside"
			}
			_ = json.NewEncoder(w).Encode(fields{"data": fields{"name": "material", "hash": "mount-test-hash", "files": []fields{{"path": file, "content": "mount contents"}}}})
		}))
	}
	server := fixture(false)
	defer server.Close()
	var o offer
	o.Run.ID = "run"
	o.Run.Lease = time.Now().Add(time.Minute)
	o.Subject.Key = "test:workspace"
	o.Workspace.Dirs = []workspaceDir{{Kind: "repo", Path: "source", URL: origin, DefaultBranch: "main", Branch: "agent/test", InitPrompt: "initialize"}}
	o.Mounts = []runMount{{Name: "material", Target: "docs", Hash: "mount-test-hash", Note: "sample"}}
	w, err := store.prepare(t.Context(), Registration{Key: "test", Server: server.URL}, Plugin{}, o)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if w != nil {
			_ = w.close()
		}
	}()
	cfg := Settings{AllowCheckout: true, AllowLocalRepos: true}
	if err := w.checkouts(t.Context(), cfg, policyRule{}, o, apiClient{}, nil); err != nil {
		t.Fatal(err)
	}
	current, err := w.git.run(t.Context(), filepath.Join(w.path, "source"), nil, "rev-parse", "HEAD")
	if err != nil || current != sha || len(w.repos) != 1 || len(w.pending) != 1 {
		t.Fatalf("unexpected prepared checkout: %q %v", current, err)
	}
	if err := os.WriteFile(filepath.Join(w.path, "source", "local.txt"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	api, err := newAPI(server.URL, "runner-test-key")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.installMounts(t.Context(), api, o); err != nil {
		t.Fatal(err)
	}
	installed := filepath.Join(w.private, "docs", "guides", "example.txt")
	if b, err := os.ReadFile(installed); err != nil || string(b) != "mount contents" {
		t.Fatalf("mount not materialized: %v", err)
	}
	if err := store.confirmPreparation(w.pending); err != nil {
		t.Fatal(err)
	}
	// A follow-up reuses its branch rather than resetting the agent's uncommitted files.
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	w, err = store.prepare(t.Context(), Registration{Key: "test", Server: server.URL}, Plugin{}, o)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.checkouts(t.Context(), cfg, policyRule{}, o, apiClient{}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(w.path, "source", "local.txt")); err != nil || len(w.pending) != 0 {
		t.Fatalf("follow-up did not preserve the checkout: %v", err)
	}
	if _, err := os.Stat(installed); !os.IsNotExist(err) {
		t.Fatal("previous run's mount was retained", err)
	}
	installed = filepath.Join(w.private, "docs", "guides", "example.txt")
	if err := os.MkdirAll(filepath.Dir(installed), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(installed, []byte("mount contents"), 0600); err != nil {
		t.Fatal(err)
	}
	bad := fixture(true)
	defer bad.Close()
	badAPI, err := newAPI(bad.URL, "runner-test-key")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.installMounts(t.Context(), badAPI, o); err == nil {
		t.Fatal("unsafe mount accepted")
	}
	if b, err := os.ReadFile(installed); err != nil || string(b) != "mount contents" {
		t.Fatal("an invalid replacement modified the existing mount")
	}
}

func TestNativeUpdateAndServicePlans(t *testing.T) {
	binary := os.Getenv("NOCOBASE_TEST_NATIVE_RUNNER_BINARY")
	if binary == "" {
		t.Skip("requires a native cmd/agent-runner binary built for this platform")
	}
	data, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	zipped := gzip.NewWriter(&buf)
	archive := tar.NewWriter(zipped)
	if err := archive.WriteHeader(&tar.Header{Name: "runner/bin/agent-runner", Mode: 0700, Size: int64(len(data))}); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zipped.Close(); err != nil {
		t.Fatal(err)
	}
	sum := fmt.Sprintf("%x", sha256.Sum256(buf.Bytes()))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-nocobase-runner-key") != "native-update-key" || r.URL.Path != distRoute+"/native-test-file" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.Copy(w, bytes.NewReader(buf.Bytes()))
	}))
	defer server.Close()
	parent := t.TempDir()
	store, err := NewStore(filepath.Join(parent, "state"), filepath.Join(parent, "work"))
	if err != nil {
		t.Fatal(err)
	}
	first := bytes.NewReader(data)
	if _, err := store.activate("0.1.0", first); err != nil {
		t.Fatal(err)
	}
	api, err := newAPI(server.URL, "native-update-key")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	notice := upgradeNotice{LatestVersion: "0.2.0", DownloadURL: distRoute + "/native-test-file", SHA256: strings.Repeat("f", 64)}
	if _, err := store.applyUpdate(ctx, api, notice, nil); err == nil || store.installationVersion() != "0.1.0" {
		t.Fatal("bad checksum replaced the installation")
	}
	notice.SHA256 = sum
	if version, err := store.applyUpdate(ctx, api, notice, nil); err != nil || version != "0.2.0" {
		t.Fatalf("update failed: %q %v", version, err)
	}
	if output, err := exec.CommandContext(ctx, store.CurrentBinary(), "version").Output(); err != nil || strings.TrimSpace(string(output)) != "0.2.0" {
		t.Fatalf("installed binary version %q: %v", output, err)
	}
	for _, platform := range []string{"darwin", "linux"} {
		plan, err := store.PlanService(platform, parent, "test.runner", 501)
		if err != nil || !strings.Contains(plan.Content, store.CurrentBinary()) || !strings.Contains(plan.Content, "NOCOBASE_RUNNER_MANAGED") || !within(parent, plan.File) || len(plan.Install) == 0 {
			t.Fatalf("bad %s user service definition: %v", platform, err)
		}
		if _, err := os.Stat(plan.File); !os.IsNotExist(err) {
			t.Fatal("planning installed a service")
		}
	}
}
