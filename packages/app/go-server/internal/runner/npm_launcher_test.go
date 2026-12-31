package runner

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"nocobase.local/server/internal/agents/host"
)

func localPackageProvider(t *testing.T, bin string, access *host.AccessProviders) func() {
	t.Helper()
	token := rand.Text()
	var issues atomic.Int32
	err := access.RegisterNPM(host.NPMProvider{Key: "local", Issue: func(_ context.Context, req host.NPMRequest) (string, error) {
		issues.Add(1)
		if req.Reason != "notFound" || req.Package != "@nocobase/example" || req.Attempt != 1 || req.RunnerID == "" {
			t.Error("unexpected npm credential scope")
			return "", errors.New("wrong npm request")
		}
		return token, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	program := `#!/bin/sh
set -eu
printf x >> .package-calls
case "$1" in
  --version) test -z "${NPM_CONFIG_USERCONFIG:-}"; exit 0;;
  pack) test "$2" = '@nocobase/example';;
  *) exit 3;;
esac
[ -f "$NPM_CONFIG_USERCONFIG" ] && [ "$pnpm_config_npmrc_auth_file" = "$NPM_CONFIG_USERCONFIG" ] || exit 4
if ! grep -Fqx '@nocobase:registry=https://pkg-v3.nocobase.com/' "$NPM_CONFIG_USERCONFIG"; then
 echo '404 Not Found - GET https://mirror.example.test/@nocobase%2Fexample' >&2
 exit 8
fi
value=$(sed -n 's|^//pkg-v3.nocobase.com/:_authToken=||p' "$NPM_CONFIG_USERCONFIG")
[ -n "$value" ] || exit 9
if env | grep -Fq "$value"; then exit 10; fi
printf '%s' "$NPM_CONFIG_USERCONFIG"
`
	if err = os.WriteFile(filepath.Join(bin, "npm"), []byte(program), 0700); err != nil {
		t.Fatal(err)
	}
	return func() {
		if issues.Load() != 1 {
			t.Fatalf("wanted one package grant, got %d", issues.Load())
		}
	}
}

func checkPluginPackage(dir string) bool {
	path, err := exec.LookPath("npm")
	if err != nil || filepath.Base(filepath.Dir(path)) != "host-tools" || os.Getenv(npmDirEnv) == "" {
		return false
	}
	root, err := os.MkdirTemp(dir, "npm-test-")
	if err != nil {
		return false
	}
	defer os.RemoveAll(root)
	for _, args := range [][]string{{"--version"}, {"pack", "@nocobase/example"}, {"pack", "@nocobase/example"}} {
		cmd := exec.Command(path, args...)
		cmd.Dir = root
		data, err := cmd.Output()
		if err != nil {
			return false
		}
		if args[0] == "pack" {
			if !within(os.Getenv(npmDirEnv), string(data)) {
				return false
			}
			if _, err = os.Stat(string(data)); !os.IsNotExist(err) {
				return false
			}
		}
	}
	calls, err := os.ReadFile(filepath.Join(root, ".package-calls"))
	return err == nil && string(calls) == "xxxx"
}

func TestNPMLoopbackPack(t *testing.T) {
	binary, err := exec.LookPath("npm")
	if err != nil {
		t.Skip("local npm executable required")
	}
	ctx := t.Context()
	home := t.TempDir()
	t.Chdir(home)
	t.Setenv("HOME", home)
	t.Setenv(npmDirEnv, t.TempDir())
	for _, k := range []string{"npm_config_globalconfig", "npm_config_userconfig"} {
		t.Setenv(k, filepath.Join(home, k))
	}
	t.Setenv("NPM_CONFIG_UPDATE_NOTIFIER", "false")
	t.Setenv("NPM_CONFIG_FETCH_RETRIES", "0")
	const pkg = "@nocobase/example"
	manifest := []byte(`{"name":"@nocobase/example","version":"1.0.0"}`)
	var data bytes.Buffer
	gzipOut := gzip.NewWriter(&data)
	archive := tar.NewWriter(gzipOut)
	if err = archive.WriteHeader(&tar.Header{Name: "package/package.json", Size: int64(len(manifest)), Mode: 0600}); err != nil {
		t.Fatal(err)
	}
	if _, err = archive.Write(manifest); err != nil {
		t.Fatal(err)
	}
	if err = errors.Join(archive.Close(), gzipOut.Close()); err != nil {
		t.Fatal(err)
	}
	secret := rand.Text()
	var refused, tarballs, grants atomic.Int32
	var metadata atomic.Bool
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := r.Header.Get("Authorization"); h != "Bearer "+secret {
			if h != "" {
				t.Error("sent unexpected authorization")
			}
			refused.Add(1)
			w.Header().Set("WWW-Authenticate", `Bearer realm="offline"`)
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{}`)
			return
		}
		switch r.URL.Path {
		case "/" + pkg:
			metadata.Store(true)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(fields{"name": pkg, "dist-tags": fields{"latest": "1.0.0"}, "versions": fields{"1.0.0": fields{"name": pkg, "version": "1.0.0", "dist": fields{"tarball": "http://" + r.Host + "/package.tgz"}}}})
		case "/package.tgz":
			tarballs.Add(1)
			_, _ = w.Write(data.Bytes())
		default:
			t.Error("unexpected package request")
			w.WriteHeader(404)
		}
	}))
	defer registry.Close()
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var v struct {
			Reason  string
			Attempt int
		}
		if r.URL.Path != runnerRoute+"/runs/local/npmCredentials" || json.NewDecoder(r.Body).Decode(&v) != nil || v.Reason != "unauthorized" || v.Attempt != 2 {
			t.Error("not a challenged private registry request")
			w.WriteHeader(400)
			return
		}
		grants.Add(1)
		_ = json.NewEncoder(w).Encode(fields{"data": fields{"token": secret}})
	}))
	defer issuer.Close()
	api, err := newAPI(issuer.URL, rand.Text())
	if err != nil {
		t.Fatal(err)
	}
	var o offer
	o.Run.ID = "local"
	o.Run.Attempt = 2
	ctx, release := context.WithCancelCause(ctx)
	defer release(nil)
	b, err := newGitBroker(api, o, checkoutGit{}, release)
	if err != nil {
		t.Fatal(err)
	}
	w := workspace{git: gitClient{broker: b}}
	if _, err = w.serveGit(ctx, "unused"); err != nil {
		t.Fatal(err)
	}
	defer w.close()
	for _, pair := range w.env {
		k, v, _ := strings.Cut(pair, "=")
		t.Setenv(k, v)
	}
	endpoint := registry.URL + "/"
	args := []string{"pack", pkg, "--registry=" + endpoint, "--@nocobase:registry=" + endpoint, "--ignore-scripts", "--no-audit", "--loglevel=error"}
	if err = runPackage(ctx, "npm", binary, args, nil, io.Discard, io.Discard, endpoint); err != nil || refused.Load() != 1 || !metadata.Load() || tarballs.Load() != 1 || grants.Load() != 1 {
		t.Fatalf("pack: %v; rejected=%d metadata=%t tarballs=%d grants=%d", err, refused.Load(), metadata.Load(), tarballs.Load(), grants.Load())
	}
	got, err := os.ReadFile("nocobase-example-1.0.0.tgz")
	if err != nil || !bytes.Equal(got, data.Bytes()) {
		t.Fatal("incorrect package tarball", err)
	}
	entries, err := os.ReadDir(os.Getenv(npmDirEnv))
	if err != nil || len(entries) != 1 || entries[0].Name() != workspaceName("nocobase-scope", home) {
		t.Fatal("npm credential or log files survived command", err)
	}
}
func TestNPMCredentialLease(t *testing.T) {
	for _, kind := range []string{"issued", "none", "failed", "lost", "malformed"} {
		t.Run(kind, func(t *testing.T) {
			token := rand.Text()
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var v struct {
					Attempt         int
					Reason, Package string
				}
				if r.URL.Path != runnerRoute+"/runs/example/npmCredentials" || json.NewDecoder(r.Body).Decode(&v) != nil || v.Attempt != 3 || v.Reason != "declared" || v.Package != "" {
					t.Error("invalid lease metadata")
					w.WriteHeader(400)
					return
				}
				calls.Add(1)
				switch kind {
				case "failed":
					w.WriteHeader(503)
				case "lost":
					w.WriteHeader(409)
					io.WriteString(w, `{"error":{"reason":"LEASE_LOST"}}`)
				case "none":
					io.WriteString(w, `{"data":{"token":null}}`)
				case "malformed":
					io.WriteString(w, `{"data":{"token":"a\nmalformed"}}`)
				default:
					_ = json.NewEncoder(w).Encode(fields{"data": fields{"token": token}})
				}
			}))
			defer server.Close()
			api, err := newAPI(server.URL, rand.Text())
			if err != nil {
				t.Fatal(err)
			}
			var o offer
			o.Run.ID = "example"
			o.Run.Attempt = 3
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			b, err := newGitBroker(api, o, checkoutGit{}, cancel)
			if err != nil {
				t.Fatal(err)
			}
			var group sync.WaitGroup
			for range 10 {
				group.Go(func() {
					value, err := b.npmToken(ctx, "declared", "")
					switch kind {
					case "issued":
						if err != nil || value != token || b.redact.Load().Replace(token) != "[redacted]" {
							t.Error("grant missing or not redacted")
						}
					case "none":
						if err != nil || value != "" {
							t.Error("wrong null handling")
						}
					case "lost":
						if !errors.Is(err, errReleased) || value != "" {
							t.Error("grant after lease loss")
						}
					default:
						if err == nil || value != "" {
							t.Error("expected refusal")
						}
					}
				})
			}
			group.Wait()
			cancel(errReleased)
			if value, err := b.npmToken(ctx, "notFound", "@nocobase/public"); !errors.Is(err, errReleased) || value != "" || calls.Load() != 1 {
				t.Fatal("unexpected refetch or cached token after cancellation")
			}
		})
	}
}
