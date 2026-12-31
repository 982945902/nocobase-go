// Package inventory generates a static reference manifest from a NocoBase checkout.
// It is independent of the Go server and uses the checkout's TypeScript parser.
package inventory

import (
	"context"
	_ "embed"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

//go:embed extract.mjs
var extractor string

// FindRoot finds the NocoBase checkout containing start.
func FindRoot(start string) (string, error) {
	dir, err := filepath.Abs(start)
	if err != nil {
		return "", err
	}
	for {
		_, serverErr := os.Stat(filepath.Join(dir, "packages", "app", "app-server", "package.json"))
		_, templateErr := os.Stat(filepath.Join(dir, "packages", "templates", "app-template-default", "package.json"))
		if serverErr == nil && templateErr == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if dir == parent {
			return "", fmt.Errorf("NocoBase checkout not found from %q", start)
		}
		dir = parent
	}
}

// Generate writes the versioned JSON reference manifest for root to w. It
// requires Node.js and the checkout's installed typescript6 workspace dependency.
func Generate(ctx context.Context, root string, w io.Writer) error {
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "node", "--input-type=module", "-", root)
	cmd.Dir = root
	cmd.Stdin = strings.NewReader(extractor)
	cmd.Stdout = w
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if details := strings.TrimSpace(stderr.String()); details != "" {
			return fmt.Errorf("generate v3 reference inventory: %w\n%s", err, details)
		}
		return fmt.Errorf("generate v3 reference inventory: %w", err)
	}
	return nil
}
