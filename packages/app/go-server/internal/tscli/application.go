package tscli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// PackageApplication bundles commands under the application's cli/commands directory.
// Use .ts for source checkouts and .js for built applications.
func PackageApplication(ctx context.Context, appDir, extension, output string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if extension != ".ts" && extension != ".js" {
		return fmt.Errorf("unsupported application CLI command extension %q", extension)
	}
	root, err := filepath.Abs(appDir)
	if err != nil {
		return err
	}
	directory := filepath.Join(root, "cli", "commands")
	var imports, entries strings.Builder
	seen := make(map[string]string)
	err = filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if path == directory && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if path == directory {
			if !entry.IsDir() {
				return fmt.Errorf("expected an application CLI command directory at %s", path)
			}
			return nil
		}
		name := entry.Name()
		private := strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".")
		if entry.IsDir() {
			if private || name == "lib" {
				return filepath.SkipDir
			}
			return nil
		}
		if private || !entry.Type().IsRegular() || !strings.HasSuffix(name, extension) || strings.HasSuffix(name, ".d"+extension) {
			return nil
		}
		rel := filepath.ToSlash(path[len(directory)+1:])
		id := strings.ReplaceAll(strings.TrimSuffix(rel, extension), "/", ":")
		file := "cli/commands/" + rel
		if other, ok := seen[id]; ok {
			return fmt.Errorf("duplicate application CLI command %q from %s and %s", strings.ReplaceAll(id, ":", " "), other, file)
		}
		seen[id] = file
		for _, part := range strings.Split(id, ":") {
			if part == "" || strings.HasPrefix(part, "-") || len(strings.Fields(part)) != 1 || strings.TrimSpace(part) != part {
				return fmt.Errorf("invalid application CLI command path %s", file)
			}
		}
		idJSON, _ := json.Marshal(id)
		fileJSON, _ := json.Marshal(file)
		importJSON, _ := json.Marshal("./" + file)
		index := len(seen)
		fmt.Fprintf(&imports, "import * as command%d from %s;\n", index, importJSON)
		fmt.Fprintf(&entries, "  [%s, command%d.default, %s],\n", idJSON, index, fileJSON)
		return nil
	})
	if err != nil {
		return err
	}
	if len(seen) == 0 {
		if err := os.Remove(output); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(output), 0o755); err != nil {
		return err
	}
	registry := imports.String() + `export default {
  topic: 'app',
  description: "This app's own commands.",
  application: true,
  entries: [
` + entries.String() + `  ],
};
`
	return packageBundle(ctx, root, "application", "", registry, output)
}
