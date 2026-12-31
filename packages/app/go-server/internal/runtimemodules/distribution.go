package runtimemodules

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// PackageDistribution stages the trusted runtime-module dependencies from the
// installed workspace into a Go application distribution. JavaScript assets
// are consumed by esbuild and MoeJS directly, without a Node installation.
func PackageDistribution(root, dist string) error {
	for _, pkg := range []struct {
		source, target string
		required       []string
		include        func(string) bool
	}{
		{
			"packages/app/app-server/node_modules/tailwindcss", "runtime/tailwindcss",
			[]string{"index.css", "dist/lib.mjs"},
			func(name string) bool {
				if path.Ext(name) == ".css" && path.Dir(name) == "." {
					return true
				}
				return path.Dir(name) == "dist" && path.Ext(name) == ".mjs" && !strings.HasSuffix(name, ".d.mjs")
			},
		},
		{
			"packages/plugins/app-plugin-approvals/node_modules/lucide-react", "runtime/browser-packages/lucide-react",
			[]string{"dist/esm/lucide-react.js"},
			func(name string) bool {
				switch path.Ext(name) {
				case ".js", ".mjs", ".cjs":
					return true
				case ".map":
					return strings.HasSuffix(name, ".js.map") || strings.HasSuffix(name, ".mjs.map") || strings.HasSuffix(name, ".cjs.map")
				default:
					return false
				}
			},
		},
	} {
		source := filepath.Join(root, filepath.FromSlash(pkg.source))
		target := filepath.Join(dist, filepath.FromSlash(pkg.target))
		if err := stagePackage(source, target, pkg.required, pkg.include); err != nil {
			return fmt.Errorf("package runtime dependency %s: %w", path.Base(pkg.target), err)
		}
	}
	return nil
}

func stagePackage(source, target string, required []string, include func(string) bool) error {
	for _, required := range append([]string{"package.json", "LICENSE"}, required...) {
		if _, err := os.Stat(filepath.Join(source, required)); err != nil {
			return err
		}
	}
	files := os.DirFS(source)
	return fs.WalkDir(files, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == "node_modules" || strings.HasPrefix(entry.Name(), ".") && name != "." {
				return fs.SkipDir
			}
			return nil
		}
		base := strings.ToUpper(entry.Name())
		notice := strings.HasPrefix(base, "LICENSE") || strings.HasPrefix(base, "LICENCE") || strings.HasPrefix(base, "COPYING") || strings.HasPrefix(base, "NOTICE")
		if name != "package.json" && !notice && !include(name) {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("runtime dependency asset %q is not a regular file", name)
		}
		input, err := files.Open(name)
		if err != nil {
			return err
		}
		defer input.Close()
		file := filepath.Join(target, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			return err
		}
		output, err := os.Create(file)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(output, input)
		closeErr := output.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
}
