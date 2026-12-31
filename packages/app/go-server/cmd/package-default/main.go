// Command package-default stages browser assets and runtime metadata for a standalone Go deployment.
package main

import (
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"nocobase.local/server/internal/agents/distribution"
	"nocobase.local/server/internal/apidocs"
	"nocobase.local/server/internal/foundation"
	"nocobase.local/server/internal/runtimemodules"
	"nocobase.local/server/internal/serverplugins"
	"nocobase.local/server/internal/tsdatabase"
)

//go:embed inspection.mjs
var inspection string

//go:embed management.mjs
var managementMetadata string

func main() {
	root := flag.String("workspace", "../../..", "NocoBase workspace")
	out := flag.String("out", "", "new dist directory")
	document := flag.String("openapi", "", "default application OpenAPI CLI export")
	assetsOnly := flag.Bool("assets-only", false, "stage the stock web and distribution assets without building native binaries")
	target := buildTarget{}
	flag.StringVar(&target.platform, "os", runtime.GOOS, "native OS (darwin or linux)")
	flag.StringVar(&target.arch, "arch", runtime.GOARCH, "native architecture (amd64 or arm64)")
	flag.Parse()
	if *out == "" || *document == "" || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	if err := stage(*root, *out, *document, *assetsOnly, target); err != nil {
		log.Fatal(err)
	}
}

func stage(root, dest, document string, assetsOnly bool, target buildTarget) error {
	if _, err := os.Lstat(dest); err == nil {
		return fmt.Errorf("refusing to overwrite %s", dest)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(filepath.Dir(dest), ".dist-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	source := filepath.Join(root, "packages/templates/app-template-default/dist")
	if err := os.CopyFS(filepath.Join(dir, "client"), os.DirFS(filepath.Join(source, "client"))); err != nil {
		return err
	}
	approvals := filepath.Join(source, "approvals")
	if info, err := os.Lstat(approvals); err == nil {
		if !info.IsDir() {
			return fmt.Errorf("expected a built approvals directory at %s", approvals)
		}
		if err := os.CopyFS(filepath.Join(dir, "approvals"), os.DirFS(approvals)); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Mkdir(filepath.Join(dir, "runtime"), 0755); err != nil {
		return err
	}
	for _, file := range []string{"package.json", "config-manifest.json", "variables.json", "runtime/agents-access.ts"} {
		from := filepath.Join(source, file)

		if file == "runtime/agents-access.ts" {
			from = filepath.Join(root, "packages/plugins/app-plugin-agents/shared/access.ts")
		}
		data, err := os.ReadFile(from)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, file), data, 0644); err != nil {
			return err
		}
	}
	if err := foundation.PackageDistribution(root, dir); err != nil {
		return err
	}
	if err := apidocs.PackageDistribution(filepath.Join(root, "packages/app/app-server/dist"), document, dir); err != nil {
		return err
	}
	if err := serverplugins.PackageApplicationCommands(context.Background(), source, dir, ".js"); err != nil {
		return err
	}
	if err := serverplugins.Package(context.Background(), root, dir); err != nil {
		return err
	}
	output, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if err := extractManagement(context.Background(), source, output); err != nil {
		return fmt.Errorf("extract deployment CLI and OpenAPI metadata: %w", err)
	}
	if err := serverplugins.PackageNamedTasks(context.Background(), source, output); err != nil {
		return fmt.Errorf("package named PostgreSQL tasks: %w", err)
	}
	if assetsOnly {
		if err := distribution.PackageDistribution(root, dir); err != nil {
			return err
		}
	} else {
		if err := distribution.PackageCatalog(root, dir); err != nil {
			return err
		}
		if err := compileRelease(dir, root, target); err != nil {
			return err
		}
	}
	if err := runtimemodules.PackageDistribution(root, dir); err != nil {
		return err
	}
	return os.Rename(dir, dest)
}

func extractManagement(ctx context.Context, source, output string) error {
	extract := exec.CommandContext(ctx, "node", "--input-type=module", "-e", inspection+"\n"+managementMetadata, output)
	extract.Dir = source
	extract.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "TMPDIR=" + os.TempDir(), "CI=true", "NOCOBASE_DEV_ISOLATED=true"}
	_, err := tsdatabase.Capture(ctx, extract)
	return err
}
