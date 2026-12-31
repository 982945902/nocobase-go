// Package distribution serves the application CLI and runner distributions.
package distribution

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// PackageCatalog derives the CLI catalog and installer scripts from the staged OpenAPI document.
func PackageCatalog(root, dir string) error {
	output, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	extractor, err := filepath.Abs("internal/agents/distribution/extract.mts")
	if err != nil {
		return err
	}
	if _, err := os.Stat(extractor); os.IsNotExist(err) {
		extractor = "packages/app/go-server/internal/agents/distribution/extract.mts"
	}
	command := exec.Command("node", "--import", "tsx", extractor, output)
	command.Dir = root
	if log, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("extract distribution metadata: %w\n%s", err, log)
	}
	return nil
}

// PackageDistribution includes artifacts supplied by the original application build.
func PackageDistribution(root, dir string) error {
	if err := PackageCatalog(root, dir); err != nil {
		return err
	}
	built := filepath.Join(root, "packages/templates/app-template-default/dist/runners")
	if _, err := os.Stat(built); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	source, err := os.OpenRoot(built)
	if err != nil {
		return err
	}
	defer source.Close()
	assets := source.FS()
	return fs.WalkDir(assets, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || (filepath.Base(name) != "manifest.json" && name != "runner-npm.json" && !strings.HasSuffix(name, ".tar.gz")) {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("distribution asset %s is not a regular file", name)
		}
		return copyAsset(assets, name, filepath.Join(dir, "runners", name))
	})
}

func copyAsset(source fs.FS, name, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
		return err
	}
	file, err := source.Open(name)
	if err != nil {
		return err
	}
	defer file.Close()
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, file)
	closeErr := out.Close()
	if err != nil {
		return err
	}
	return closeErr
}
