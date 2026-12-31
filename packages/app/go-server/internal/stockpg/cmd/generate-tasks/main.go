// Command generate-tasks captures PostgreSQL stock migration actions at build time.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"nocobase.local/server/internal/tsdatabase"
)

func main() {
	packages := flag.String("packages", "../..", "upstream repository packages directory")
	catalog := flag.String("catalog", "internal/stockpg/baseline.json", "PostgreSQL baseline snapshot")
	output := flag.String("output", "internal/stockpg/tasks.json", "output stock task manifest")
	flag.Parse()
	if err := generate(context.Background(), *packages, *catalog, *output); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func generate(ctx context.Context, packages, catalog, output string) error {
	if os.Getenv("NOCOBASE_TS_DATABASE_POSTGRES_DSN") == "" {
		return fmt.Errorf("stock task capture requires NOCOBASE_TS_DATABASE_POSTGRES_DSN")
	}
	packages, err := filepath.Abs(packages)
	if err != nil {
		return err
	}
	catalog, err = filepath.Abs(catalog)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "node", "--import", "tsx", "capture.mts", packages, "--stock", catalog)
	cmd.Dir = "internal/tsdatabase"
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	raw, err := tsdatabase.CaptureStock(ctx, cmd, packages)
	if err != nil {
		return fmt.Errorf("capture PostgreSQL stock tasks: %w\n%s", err, &stderr)
	}
	var manifest bytes.Buffer
	if err := json.Indent(&manifest, raw, "", "  "); err != nil {
		return fmt.Errorf("decode captured PostgreSQL stock tasks: %w", err)
	}
	manifest.WriteByte('\n')
	if err := os.WriteFile(output, manifest.Bytes(), 0o644); err != nil {
		return err
	}
	_, err = stderr.WriteTo(os.Stderr)
	return err
}
