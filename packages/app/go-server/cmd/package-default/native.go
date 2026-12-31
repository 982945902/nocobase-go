package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"

	"nocobase.local/server/internal/agents/distribution"
	"nocobase.local/server/internal/cliclient"
)

type buildTarget struct{ platform, arch string }

func compileRelease(dir, workspace string, dest buildTarget) error {
	if (dest.platform != "darwin" && dest.platform != "linux") || (dest.arch != "amd64" && dest.arch != "arm64") {
		return fmt.Errorf("unsupported native target %s/%s", dest.platform, dest.arch)
	}
	target := dest.platform + "-" + dest.arch
	if dest.arch == "amd64" {
		target = dest.platform + "-x64"
	}
	var cli, runner struct{ Version string }
	template, err := os.OpenRoot(filepath.Join(workspace, "packages/templates/app-template-default"))
	if err != nil {
		return err
	}
	defer template.Close()
	metadata, err := template.ReadFile("package.json")
	if err != nil {
		return err
	}
	var source struct {
		Nocobase struct{ CLI struct{ Skills []string } }
	}
	if err := json.Unmarshal(metadata, &source); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, rel := range source.Nocobase.CLI.Skills {
		slug := filepath.Base(rel)
		if !filepath.IsLocal(rel) || slug == "." || slug == ".." || seen[slug] {
			return fmt.Errorf("invalid or duplicate CLI skill %q", rel)
		}
		seen[slug] = true
		if info, err := template.Lstat(filepath.Join(rel, "SKILL.md")); err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("missing skill instructions for %q", rel)
		}
		src, err := fs.Sub(template.FS(), filepath.ToSlash(filepath.Clean(rel)))
		if err != nil {
			return err
		}
		if err := os.CopyFS(filepath.Join(dir, "skills", slug), src); err != nil {
			return err
		}
	}
	for file, out := range map[string]any{filepath.Join(dir, "package.json"): &cli, filepath.Join(workspace, "packages/app/agent-runner/package.json"): &runner} {
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(data, out); err != nil {
			return err
		}
	}
	if !cliclient.ValidReleaseVersion(cli.Version) || !cliclient.ValidReleaseVersion(runner.Version) {
		return fmt.Errorf("invalid native package version")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	for _, entry := range []struct{ pkg, name, version string }{
		{".", "nocobase", ""}, {"./cmd/app-host", "app-host", ""}, {"./cmd/backup", "app-backup", ""}, {"./cmd/installer", "app-installer", ""}, {"./cmd/nocobase", "nocobase-app", cli.Version}, {"./cmd/agent-runner", "nocobase-runner", runner.Version},
	} {
		ld := "-s -w"
		if entry.name == "nocobase-app" {
			ld += " -X main.version=" + entry.version
		}
		if entry.name == "nocobase-runner" {
			ld += " -X nocobase.local/server/internal/runner.Version=" + entry.version
		}
		binary := filepath.Join(abs, entry.name)
		build := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-ldflags", ld, "-o", binary, entry.pkg)
		build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+dest.platform, "GOARCH="+dest.arch)
		build.Stderr = os.Stderr
		if err := build.Run(); err != nil {
			return fmt.Errorf("build %s: %w", entry.name, err)
		}
		if entry.version != "" {
			if err := distribution.StageProduct(binary, entry.name, entry.version, target, filepath.Join(abs, "runners")); err != nil {
				return err
			}
		}
	}
	return nativeManifest(filepath.Join(dir, "package.json"), dest)
}

func nativeManifest(path string, dest buildTarget) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var manifest map[string]any
	if err := json.Unmarshal(data, &manifest); err != nil {
		return err
	}
	metadata, ok := manifest["nocobase"].(map[string]any)
	if !ok {
		return fmt.Errorf("missing NocoBase deployment metadata")
	}
	metadata["runtime"] = "go"
	metadata["buildTarget"] = map[string]string{"platform": dest.platform, "arch": dest.arch}
	for _, key := range []string{"main", "type", "exports", "scripts", "engines", "dependencies", "devDependencies"} {
		delete(manifest, key)
	}
	data, err = json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0644)
}
