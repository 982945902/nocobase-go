package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"nocobase.local/server/internal/agents/distribution"
	"nocobase.local/server/internal/installer"
)

func TestNativeManifest(t *testing.T) {
	file := filepath.Join(t.TempDir(), "package.json")
	putReleaseFixture(t, file, `{
		"name":"@local/default", "version":"1.2.3-beta.1", "private":true,
		"main":"server.js", "type":"module", "exports":{".":"./server.js"},
		"scripts":{"start":"node server.js"}, "engines":{"node":">=24"},
		"dependencies":{"server":"1.0.0"}, "devDependencies":{"tsx":"1.0.0"},
		"nocobase":{"runtime":"node", "buildTarget":{"platform":"old","arch":"old","libc":"glibc","nodeMajor":24},
			"relocatable":true,"builtAt":"2026-01-02T03:04:05Z","cli":{"bin":"nocobase-app"}}
	}`)
	if err := nativeManifest(file, buildTarget{runtime.GOOS, runtime.GOARCH}); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	readReleaseJSON(t, file, &got)
	want := map[string]any{
		"name": "@local/default", "version": "1.2.3-beta.1", "private": true,
		"nocobase": map[string]any{
			"runtime": "go", "buildTarget": map[string]any{"platform": runtime.GOOS, "arch": runtime.GOARCH},
			"relocatable": true, "builtAt": "2026-01-02T03:04:05Z", "cli": map[string]any{"bin": "nocobase-app"},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("native package manifest = %#v, want %#v", got, want)
	}
}

func TestNativeManifestRejectsInvalidMetadata(t *testing.T) {
	for _, source := range []string{`{`, `{}`, `{"nocobase":null}`, `{"nocobase":"node"}`} {
		file := filepath.Join(t.TempDir(), "package.json")
		putReleaseFixture(t, file, source)
		if err := nativeManifest(file, buildTarget{runtime.GOOS, runtime.GOARCH}); err == nil {
			t.Errorf("accepted invalid deployment manifest %s", source)
		}
		if got := releaseFile(t, file); string(got) != source {
			t.Errorf("rewrote rejected manifest to %s", got)
		}
	}
}

func TestCompileReleaseProductsMatchInstaller(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" || runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		t.Skip("the installer targets macOS and Linux on x64 and arm64")
	}
	if _, err := exec.LookPath("tar"); err != nil {
		t.Fatal("tar is required by the product installer")
	}
	workspace := t.TempDir()
	template := filepath.Join(workspace, "packages/templates/app-template-default")
	putReleaseFixture(t, filepath.Join(template, "package.json"), `{"nocobase":{"cli":{"skills":["ai/skills/guide"]}}}`)
	const cliVersion, runnerVersion = "1.2.3-beta.2+build.1", "4.5.6"
	putReleaseFixture(t, filepath.Join(workspace, "packages/app/agent-runner/package.json"), `{"version":"`+runnerVersion+`"}`)
	longName := strings.Repeat("nested-", 15) + ".md"
	skills := map[string]string{
		"guide/SKILL.md":                     "# The packaged guide\n",
		"guide/references/" + longName:       "A reference under the packaged guide.\n",
		"guide/references/.keep":             "",
		"guide/references/notes with spaces": "A reference with a space in its name.\n",
	}
	for rel, content := range skills {
		putReleaseFixture(t, filepath.Join(template, "ai/skills", filepath.FromSlash(rel)), content)
	}
	putReleaseFixture(t, filepath.Join(template, "ai/skills/unlisted/SKILL.md"), "not declared in package.json")
	dist := filepath.Join(workspace, "dist with spaces")
	putReleaseFixture(t, filepath.Join(dist, "package.json"), `{"name":"@local/default","version":"`+cliVersion+`","nocobase":{"cli":{"bin":"nocobase-app"}}}`)

	// Build minimal, real Go executables to exercise the packaging and linker flags without building the server.
	module := filepath.Join(workspace, "go-release-fixture")
	putReleaseFixture(t, filepath.Join(module, "go.mod"), "module nocobase.local/server\n\ngo 1.20\n")
	for _, pkg := range []string{".", "cmd/app-host", "cmd/backup", "cmd/installer"} {
		putReleaseFixture(t, filepath.Join(module, pkg, "main.go"), "package main\n\nfunc main() {}\n")
	}
	putReleaseFixture(t, filepath.Join(module, "cmd/nocobase/main.go"), `package main
import "fmt"
var version = "dev"
func main() { fmt.Println(version) }
`)
	putReleaseFixture(t, filepath.Join(module, "internal/runner/version.go"), "package runner\n\nvar Version = \"dev\"\n")
	putReleaseFixture(t, filepath.Join(module, "cmd/agent-runner/main.go"), `package main
import (
	"fmt"
	"nocobase.local/server/internal/runner"
)
func main() { fmt.Println(runner.Version) }
`)
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOPROXY", "off")
	t.Chdir(module)
	if err := compileRelease(dist, workspace, buildTarget{runtime.GOOS, runtime.GOARCH}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dist, "skills", "unlisted")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("undeclared skill in staging directory: %v", err)
	}
	for rel, want := range skills {
		if got := releaseFile(t, filepath.Join(dist, "skills", filepath.FromSlash(rel))); string(got) != want {
			t.Errorf("staged skill file %s = %q, want %q", rel, got, want)
		}
	}

	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	target := runtime.GOOS + "-" + arch
	t.Run("build-cli", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Symlink(dist, filepath.Join(root, "dist")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("NOCOBASE_SKIP_CLI_BUILD", "1")
		result, err := distribution.BuildCLI(root, "out")
		if err != nil || result.Built || result.SkippedReason != "env" || result.RunnerNPMVersion != runnerVersion {
			t.Fatalf("skipped build: %+v, %v", result, err)
		}
		var pin struct{ Package, Version string }
		readReleaseJSON(t, filepath.Join(root, "out", "runner-npm.json"), &pin)
		if pin.Package != "@nocobase/agent-runner" || pin.Version != runnerVersion {
			t.Fatalf("unexpected runner version pin: %+v", pin)
		}
		t.Setenv("NOCOBASE_SKIP_CLI_BUILD", "")
		out := filepath.Join(root, "runners")
		result, err = distribution.BuildCLI(root, out)
		if err != nil || !result.Built || result.Out != out {
			t.Fatalf("build: %+v, %v", result, err)
		}
		if err := os.Symlink(filepath.Join(dist, "nocobase-app"), filepath.Join(root, "nocobase-app")); err != nil {
			t.Fatal(err)
		}
		checkProductArchive(t, root, "nocobase-app", cliVersion, target, skills)
	})
	for _, product := range []struct {
		name, version string
		skills        map[string]string
	}{
		{"nocobase-app", cliVersion, skills},
		{"nocobase-runner", runnerVersion, nil},
	} {
		t.Run(product.name, func(t *testing.T) {
			checkProductArchive(t, dist, product.name, product.version, target, product.skills)
		})
	}
}

func checkProductArchive(t *testing.T, dist, product, version, target string, skills map[string]string) {
	t.Helper()
	var manifest struct {
		Schema   int    `json:"schema"`
		Product  string `json:"product"`
		Bin      string `json:"bin"`
		Versions map[string]struct {
			Targets map[string]struct {
				File   string `json:"file"`
				SHA256 string `json:"sha256"`
				Size   int64  `json:"size"`
			} `json:"targets"`
		} `json:"versions"`
	}
	productDir := filepath.Join(dist, "runners", "stable", product)
	readReleaseJSON(t, filepath.Join(productDir, "manifest.json"), &manifest)
	if manifest.Schema != 1 || manifest.Product != product || manifest.Bin != product || len(manifest.Versions) != 1 {
		t.Fatalf("unexpected product manifest: %+v", manifest)
	}
	targets := manifest.Versions[version].Targets
	offer := targets[target]
	wantFile := path.Join(version, product+"-v"+version+"-"+target+".tar.gz")
	if len(targets) != 1 || offer.File != wantFile {
		t.Fatalf("manifest targets = %+v, want %s at %s", targets, target, wantFile)
	}
	file := filepath.Join(productDir, filepath.FromSlash(offer.File))
	archive := releaseFile(t, file)
	if want := fmt.Sprintf("%x", sha256.Sum256(archive)); offer.SHA256 != want {
		t.Errorf("manifest SHA-256 = %q, want %q", offer.SHA256, want)
	}
	if offer.Size != int64(len(archive)) {
		t.Errorf("manifest size = %d, want %d", offer.Size, len(archive))
	}

	// Use the install script's extraction flags to check the resulting package layout and executable.
	installed := t.TempDir()
	if out, err := exec.CommandContext(t.Context(), "tar", "-xzf", file, "-C", installed, "--strip-components=1").CombinedOutput(); err != nil {
		t.Fatalf("installer extraction: %v\n%s", err, out)
	}
	binary := filepath.Join(installed, "bin", product)
	if got := releaseFile(t, binary); !bytes.Equal(got, releaseFile(t, filepath.Join(dist, product))) {
		t.Errorf("installed %s differs from the staged binary", product)
	}
	if out, err := exec.CommandContext(t.Context(), binary).CombinedOutput(); err != nil || string(out) != version+"\n" {
		t.Errorf("installed binary version = %q, want %q, error: %v", out, version, err)
	}
	wantPaths := map[string]bool{path.Join(product, "bin", product): true}
	for rel, want := range skills {
		name := path.Join("skills", rel)
		wantPaths[path.Join(product, name)] = true
		if got := releaseFile(t, filepath.Join(installed, filepath.FromSlash(name))); string(got) != want {
			t.Errorf("installed skill file %s = %q, want %q", name, got, want)
		}
	}
	z, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	reader := tar.NewReader(z)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Typeflag != tar.TypeReg || !wantPaths[header.Name] {
			t.Errorf("unexpected archive entry %q (type %d)", header.Name, header.Typeflag)
		}
		delete(wantPaths, header.Name)
	}
	if len(wantPaths) != 0 {
		t.Errorf("archive is missing entries: %v", wantPaths)
	}
}

func TestNativeReleaseRejectsInvalidSkillInputs(t *testing.T) {
	for _, tc := range []struct {
		name, declarations, wantError string
	}{
		{"nonlocal", `["../guide"]`, "invalid or duplicate CLI skill"},
		{"duplicate-slug", `["ai/guide","another/guide"]`, "invalid or duplicate CLI skill"},
		{"missing-instructions", `["ai/missing"]`, "missing skill instructions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			template := filepath.Join(workspace, "packages/templates/app-template-default")
			putReleaseFixture(t, filepath.Join(template, "package.json"), `{"nocobase":{"cli":{"skills":`+tc.declarations+`}}}`)
			putReleaseFixture(t, filepath.Join(template, "ai/guide/SKILL.md"), "# Guide")
			err := compileRelease(t.TempDir(), workspace, buildTarget{runtime.GOOS, runtime.GOARCH})
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("compileRelease error = %v, want %q", err, tc.wantError)
			}
		})
	}
	t.Run("symlink-in-skill-tree", func(t *testing.T) {
		dist := t.TempDir()
		binary := filepath.Join(dist, "nocobase-app")
		putReleaseFixture(t, binary, "binary contents")
		skill := filepath.Join(dist, "skills", "guide")
		putReleaseFixture(t, filepath.Join(skill, "SKILL.md"), "# Guide")
		if err := os.Symlink("SKILL.md", filepath.Join(skill, "linked.md")); err != nil {
			t.Fatal(err)
		}
		if err := distribution.StageProduct(binary, "nocobase-app", "1.2.3", "linux-x64", filepath.Join(dist, "runners")); err == nil || !strings.Contains(err.Error(), "invalid CLI skill file") {
			t.Fatalf("stageProduct error = %v, want rejection of a symlink", err)
		}
		if _, err := os.Stat(filepath.Join(dist, "runners/stable/nocobase-app/manifest.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("invalid archive has a published manifest: %v", err)
		}
	})
	t.Run("skill-directory-outside-template", func(t *testing.T) {
		workspace := t.TempDir()
		template := filepath.Join(workspace, "packages/templates/app-template-default")
		putReleaseFixture(t, filepath.Join(template, "package.json"), `{"nocobase":{"cli":{"skills":["guide"]}}}`)
		outside := filepath.Join(workspace, "outside")
		putReleaseFixture(t, filepath.Join(outside, "SKILL.md"), "# Outside the template")
		if err := os.Symlink(outside, filepath.Join(template, "guide")); err != nil {
			t.Fatal(err)
		}
		dist := t.TempDir()
		err := compileRelease(dist, workspace, buildTarget{runtime.GOOS, runtime.GOARCH})
		if err == nil || !strings.Contains(err.Error(), "missing skill instructions") {
			t.Fatalf("compileRelease error = %v, want rejection of the escaping skill directory", err)
		}
		if _, err := os.Stat(filepath.Join(dist, "skills")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("escaping skill reached the staging directory: %v", err)
		}
	})
}

func TestCompileReleaseRejectsIncompatibleVersions(t *testing.T) {
	for _, version := range []string{"01.2.3", "1.2.3+foo+bar", "1.2.3+" + strings.Repeat("a", 59)} {
		for _, product := range []string{"cli", "runner"} {
			t.Run(product+"/"+version, func(t *testing.T) {
				workspace, dist := t.TempDir(), t.TempDir()
				cliVersion, runnerVersion := "1.2.3", "4.5.6"
				if product == "cli" {
					cliVersion = version
				} else {
					runnerVersion = version
				}
				putReleaseFixture(t, filepath.Join(workspace, "packages/templates/app-template-default/package.json"), `{"nocobase":{"cli":{"skills":[]}}}`)
				putReleaseFixture(t, filepath.Join(workspace, "packages/app/agent-runner/package.json"), `{"version":"`+runnerVersion+`"}`)
				putReleaseFixture(t, filepath.Join(dist, "package.json"), `{"version":"`+cliVersion+`"}`)
				if err := compileRelease(dist, workspace, buildTarget{runtime.GOOS, runtime.GOARCH}); err == nil || !strings.Contains(err.Error(), "invalid native package version") {
					t.Fatalf("compileRelease error = %v, want rejection of the incompatible %s version", err, product)
				}
			})
		}
	}
}

func TestInstallerRejectsMalformedReleaseArchives(t *testing.T) {
	regular := tar.Header{Name: "dist/nocobase", Typeflag: tar.TypeReg, Mode: 0755}
	for _, tc := range []struct {
		name          string
		headers       []tar.Header
		corruptFooter bool
	}{
		{"duplicate", []tar.Header{regular, regular}, false},
		{"directory-file-collision", []tar.Header{{Name: "dist/nocobase/", Typeflag: tar.TypeDir}, regular}, false},
		{"symlink", []tar.Header{{Name: "dist/nocobase", Typeflag: tar.TypeSymlink, Linkname: "elsewhere"}}, false},
		{"hardlink", []tar.Header{{Name: "dist/nocobase", Typeflag: tar.TypeLink, Linkname: "elsewhere"}}, false},
		{"gzip-checksum", []tar.Header{regular}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var archive bytes.Buffer
			gzipWriter := gzip.NewWriter(&archive)
			tarWriter := tar.NewWriter(gzipWriter)
			for _, header := range tc.headers {
				if err := tarWriter.WriteHeader(&header); err != nil {
					t.Fatal(err)
				}
			}
			if err := tarWriter.Close(); err != nil {
				t.Fatal(err)
			}
			if err := gzipWriter.Close(); err != nil {
				t.Fatal(err)
			}
			data := archive.Bytes()
			if tc.corruptFooter {
				data[len(data)-8] ^= 1 // CRC32 is the first four bytes of the gzip trailer.
			}
			root := t.TempDir()
			file := filepath.Join(root, "release.tar.gz")
			if err := os.WriteFile(file, data, 0600); err != nil {
				t.Fatal(err)
			}
			dest := filepath.Join(root, "instance")
			_, err := (installer.Installer{}).Install(t.Context(), installer.InstallOptions{Dir: dest, Archive: file, NoStart: true})
			var installErr *installer.Error
			if !errors.As(err, &installErr) || installErr.Code != "UNPACK_FAILED" {
				t.Fatalf("installer error = %v, want UNPACK_FAILED", err)
			}
			for _, name := range []string{"releases", "current"} {
				if _, err := os.Lstat(filepath.Join(dest, name)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("failed installation retained %s: %v", name, err)
				}
			}
		})
	}
}

func putReleaseFixture(t *testing.T, file, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func releaseFile(t *testing.T, file string) []byte {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func readReleaseJSON(t *testing.T, file string, value any) {
	t.Helper()
	if err := json.Unmarshal(releaseFile(t, file), value); err != nil {
		t.Fatalf("decode %s: %v", file, err)
	}
}
