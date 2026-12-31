// Package tscli packages and runs NocoBase application and plugin commands in the Go server.
package tscli

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/evanw/esbuild/pkg/api"
)

//go:embed *.mjs *.cjs
var sources embed.FS

const sourceNamespace = "nocobase-cli"

// Package bundles the exact ./cli export of owner. entry is the plugin package
// directory or the file selected by that export. output is a standalone ES module.
func Package(ctx context.Context, entry, owner, output string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entry, err := filepath.Abs(entry)
	if err != nil {
		return err
	}
	info, err := os.Stat(entry)
	if err != nil {
		return err
	}
	root := entry
	if !info.IsDir() {
		root, err = packageRoot(filepath.Dir(entry))
		if err != nil {
			return err
		}
	}
	manifest, err := os.ReadFile(filepath.Join(root, "package.json"))
	if err != nil {
		return err
	}
	var pkg struct {
		Name    string
		Exports map[string]json.RawMessage
	}
	if err := json.Unmarshal(manifest, &pkg); err != nil {
		return fmt.Errorf("read CLI package manifest: %w", err)
	}
	if owner == "" || pkg.Name != owner || len(pkg.Exports["./cli"]) == 0 {
		return fmt.Errorf("package %q must declare the exact ./cli export of %q", root, owner)
	}
	var expected string
	if !info.IsDir() {
		expected, err = filepath.EvalSymlinks(entry)
		if err != nil {
			return err
		}
	}
	return packageBundle(ctx, root, owner, expected, "", output)
}

func packageBundle(ctx context.Context, root, owner, expected, registry, output string) error {
	build, buildErr := api.Context(api.BuildOptions{
		AbsWorkingDir: root,
		Stdin: &api.StdinOptions{
			Contents:   `export { dispatch } from "nbcli:dispatch.mjs"`,
			ResolveDir: root,
			Sourcefile: "nocobase-cli-entry.mjs",
		},
		Bundle:     true,
		Format:     api.FormatESModule,
		Platform:   api.PlatformBrowser,
		Conditions: []string{"node"},
		MainFields: []string{"browser", "module", "main"},
		Target:     api.ES2022,
		LogLevel:   api.LogLevelSilent,
		Define:     map[string]string{"process.env.NODE_ENV": `"production"`},
		Inject:     []string{"nbcli:platform.mjs"},
		Plugins:    []api.Plugin{bundlePlugin(root, owner, expected, registry)},
	})
	if buildErr != nil {
		return fmt.Errorf("configure CLI bundle for %s: %w", owner, buildErr)
	}
	defer build.Dispose()
	stop := context.AfterFunc(ctx, build.Cancel)
	defer stop()
	bundle := build.Rebuild()
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(bundle.Errors) != 0 {
		return fmt.Errorf("package CLI %s: %s", owner, strings.Join(api.FormatMessages(bundle.Errors, api.FormatMessagesOptions{Kind: api.ErrorMessage}), ""))
	}
	source := bundle.OutputFiles[0].Contents
	if _, err := invoke(ctx, output, source, nil, true, nil); err != nil {
		return fmt.Errorf("validate CLI bundle for %s: %w", owner, err)
	}
	return os.WriteFile(output, source, 0o644)
}

func packageRoot(dir string) (string, error) {
	for {
		if _, err := os.Stat(filepath.Join(dir, "package.json")); !os.IsNotExist(err) {
			return dir, err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("cannot locate CLI package manifest")
		}
		dir = parent
	}
}

func bundlePlugin(root, owner, expected, registry string) api.Plugin {
	return api.Plugin{Name: sourceNamespace, Setup: func(build api.PluginBuild) {
		build.OnResolve(api.OnResolveOptions{Filter: `^nbcli:`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
			name := strings.TrimPrefix(args.Path, "nbcli:")
			switch name {
			case "plugin":
				resolved := build.Resolve(owner+"/cli", api.ResolveOptions{ResolveDir: root, Kind: api.ResolveJSImportStatement})
				if len(resolved.Errors) != 0 {
					return api.OnResolveResult{Errors: resolved.Errors}, nil
				}
				if expected != "" && resolved.Path != expected {
					return api.OnResolveResult{}, fmt.Errorf("expected %s ./cli to resolve to %q, got %q", owner, expected, resolved.Path)
				}
				return api.OnResolveResult{Path: resolved.Path}, nil
			case "owner":
				return api.OnResolveResult{Path: owner, Namespace: "nocobase-cli-owner"}, nil
			}
			if suffix, ok := strings.CutPrefix(name, "oclif/"); ok {
				resolved := build.Resolve("@oclif/core", api.ResolveOptions{ResolveDir: root, Kind: api.ResolveJSRequireCall, PluginData: true})
				if len(resolved.Errors) != 0 {
					return api.OnResolveResult{Errors: resolved.Errors}, nil
				}
				return api.OnResolveResult{Path: filepath.Join(filepath.Dir(resolved.Path), suffix+".js")}, nil
			}
			return api.OnResolveResult{Path: name, Namespace: sourceNamespace}, nil
		})
		build.OnResolve(api.OnResolveOptions{Filter: `^\./.*\.mjs$`, Namespace: sourceNamespace}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
			return api.OnResolveResult{Path: strings.TrimPrefix(args.Path, "./"), Namespace: sourceNamespace}, nil
		})
		build.OnLoad(api.OnLoadOptions{Filter: ".", Namespace: "nocobase-cli-owner"}, func(args api.OnLoadArgs) (api.OnLoadResult, error) {
			ownerJSON, _ := json.Marshal(args.Path)
			contents := "export default " + string(ownerJSON)
			return api.OnLoadResult{Contents: &contents}, nil
		})
		build.OnLoad(api.OnLoadOptions{Filter: ".", Namespace: sourceNamespace}, func(args api.OnLoadArgs) (api.OnLoadResult, error) {
			if args.Path == "registry.mjs" && registry != "" {
				return api.OnLoadResult{Contents: &registry, ResolveDir: root}, nil
			}
			data, err := sources.ReadFile(args.Path)
			if err != nil {
				return api.OnLoadResult{}, err
			}
			contents := string(data)
			return api.OnLoadResult{Contents: &contents, ResolveDir: root}, nil
		})
		build.OnResolve(api.OnResolveOptions{Filter: `^(node:.*|@oclif/core|@nocobase/logging|os|ejs|supports-color|\./config|\./help|\./handle|\./default-context\.(ts|js)|\./invocation\.(ts|js)|\./command/invocation\.(ts|js))$`}, resolvePlatform)
	}}
}

func resolvePlatform(args api.OnResolveArgs) (api.OnResolveResult, error) {
	path := filepath.ToSlash(args.Importer)
	oclif := strings.Contains(path, "/@oclif/core/lib/")
	appCLI := strings.Contains(path, "/app-cli/")
	var name string
	switch args.Path {
	case "@oclif/core":
		if args.PluginData != true {
			name = "oclif.mjs"
		}
	case "node:util":
		name = "util.mjs"
	case "node:path":
		name = "path.mjs"
	case "node:process":
		name = "platform.mjs"
	case "os":
		if strings.Contains(path, "/clean-stack/") {
			name = "os.mjs"
		}
	case "@nocobase/logging":
		if appCLI && strings.Contains(filepath.Base(path), "diagnostics.") {
			name = "unavailable.cjs"
		}
	case "node:fs":
		name = "unavailable.cjs"
	case "node:fs/promises":
		name = "fs-promises.mjs"
	case "supports-color":
		if oclif {
			name = "color.mjs"
		}
	case "ejs":
		if oclif {
			name = "templates.mjs"
		}
	case "./config":
		if oclif && filepath.Base(path) == "command.js" {
			name = "config.mjs"
		}
	case "./help":
		if oclif && filepath.Base(path) == "flags.js" {
			name = "unavailable.cjs"
		}
	case "./handle":
		if oclif && strings.HasSuffix(path, "/errors/index.js") {
			name = "unavailable.cjs"
		}
	case "./default-context.ts", "./default-context.js":
		if appCLI {
			name = "app-context.mjs"
		}
	case "./invocation.ts", "./invocation.js", "./command/invocation.ts", "./command/invocation.js":
		if appCLI {
			name = "invocation.mjs"
		}
	default:
		if oclif && strings.HasPrefix(args.Path, "node:") {
			name = "unavailable.cjs"
		}
	}
	if name == "" {
		return api.OnResolveResult{}, nil
	}
	return api.OnResolveResult{Path: name, Namespace: sourceNamespace}, nil
}
