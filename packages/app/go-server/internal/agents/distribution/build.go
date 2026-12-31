package distribution

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type BuildResult struct {
	Built            bool   `json:"built"`
	SkippedReason    string `json:"skippedReason,omitempty"`
	Out              string `json:"out,omitempty"`
	RunnerNPMVersion string `json:"runnerNpmVersion,omitempty"`
}

// BuildCLI packages the native client that was compiled alongside the server.
func BuildCLI(root, out string) (BuildResult, error) {
	var result BuildResult
	dir := filepath.Join(root, "dist")
	destination := out
	if !filepath.IsAbs(destination) {
		destination = filepath.Join(root, destination)
	}
	var manifest struct {
		Version  string
		Nocobase struct {
			CLI         struct{ Bin any }
			BuildTarget struct{ Platform, Arch string }
		}
	}
	err := readJSON(filepath.Join(dir, "package.json"), &manifest)
	if errors.Is(err, os.ErrNotExist) {
		err = readJSON(filepath.Join(root, "package.json"), &manifest)
	}
	if err == nil {
		pin := installedRunner(root, dir)
		if pin.Version != "" {
			data, err := json.MarshalIndent(pin, "", "  ")
			if err != nil {
				return result, err
			}
			if err := writeChannelFile(destination, "runner-npm.json", append(data, '\n')); err != nil {
				return result, err
			}
			result.RunnerNPMVersion = pin.Version
		}
	}
	if os.Getenv("NOCOBASE_SKIP_CLI_BUILD") == "1" {
		result.SkippedReason = "env"
		return result, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		result.SkippedReason = "no-manifest"
		return result, nil
	}
	if err != nil {
		return result, err
	}
	bin, _ := manifest.Nocobase.CLI.Bin.(string)
	if strings.TrimSpace(bin) == "" {
		result.SkippedReason = "no-cli-brand"
		return result, nil
	}
	binary := filepath.Join(dir, "nocobase-app")
	info, err := os.Lstat(binary)
	if errors.Is(err, os.ErrNotExist) {
		result.SkippedReason = "no-cli-client"
		return result, nil
	}
	if err != nil {
		return result, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 || bin == runnerProduct {
		return result, fmt.Errorf("invalid native application CLI %q", bin)
	}
	target := manifest.Nocobase.BuildTarget
	if target.Arch == "amd64" {
		target.Arch = "x64"
	}
	if err := StageProduct(binary, bin, manifest.Version, target.Platform+"-"+target.Arch, destination); err != nil {
		return result, err
	}
	result.Built, result.Out = true, out
	return result, nil
}

func installedRunner(root, dir string) npmSource {
	const name = "@nocobase/agent-runner"
	for _, base := range []string{dir, root} {
		var pkg struct{ Version string }
		if readJSON(filepath.Join(base, "node_modules", name, "package.json"), &pkg) == nil {
			pin := npmSource{Package: name, Version: pkg.Version}
			if pin.valid() && !strings.Contains(pin.Version, "+") {
				return pin
			}
		}
	}
	var pin npmSource
	if readJSON(filepath.Join(dir, "runners", "runner-npm.json"), &pin) == nil && pin.Package == name && pin.valid() && !strings.Contains(pin.Version, "+") {
		return pin
	}
	store := assetStore{channel: "stable", dirs: []string{filepath.Join(dir, "runners")}}
	if runner := store.product(runnerProduct); runner != nil && !strings.Contains(runner.current, "+") {
		return npmSource{Package: name, Version: runner.current}
	}
	return npmSource{}
}
