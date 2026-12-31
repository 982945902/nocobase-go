package tsrepository

import (
	"context"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/evanw/esbuild/pkg/api"
	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/tsvariants"
)

//go:embed adapter.ts
var adapter string

//go:embed plugin.ts
var pluginAdapter string

const (
	adapterModule = "@nocobase/app-server/router"
	validatorPath = "packages/app/app-server/src/router/repository-routes.ts"
)

// Package bundles the repository declarations and their upstream validators
// for a deployment that does not include the NocoBase TypeScript workspace.
func Package(entry, output string) error {
	source, err := bundle(entry, false)
	if err != nil {
		return err
	}
	return writeBundle(output, source)
}

// PackagePlugin verifies the actual server plugin definition and its guarded
// repository mounts and bundles them for Compile.
func PackagePlugin(entry, output string) (owner string, hasDatabase bool, err error) {
	source, err := bundle(entry, true)
	if err != nil {
		return "", false, err
	}
	program, err := compileDeclarations(moe.Compiler{}, entry, string(source))
	if err != nil {
		return "", false, err
	}
	manifest, err := readDeclarations(context.Background(), program)
	if err != nil {
		return "", false, err
	}
	if manifest.Owner == "" {
		return "", false, fmt.Errorf("repository plugin %s did not declare a package name", entry)
	}
	if err := writeBundle(output, source); err != nil {
		return "", false, err
	}
	return manifest.Owner, manifest.HasDatabase, nil
}

func bundle(entry string, pluginRoot bool) ([]byte, error) {
	entry, err := filepath.Abs(entry)
	if err != nil {
		return nil, err
	}
	root := filepath.Dir(entry)
	for {
		if _, err := os.Stat(filepath.Join(root, validatorPath)); err == nil {
			break
		}
		parent := filepath.Dir(root)
		if parent == root {
			return nil, fmt.Errorf("cannot locate NocoBase repository route sources for %s", entry)
		}
		root = parent
	}
	quotedEntry := strconv.Quote(filepath.ToSlash(entry))
	code := "import " + quotedEntry + "; export { repositoryExposures } from 'nocobase-repository-adapter';"
	if pluginRoot {
		baseDir := strconv.Quote(filepath.ToSlash(filepath.Dir(filepath.Dir(entry))))
		code = "import plugin from " + quotedEntry + "; import { inspectPlugin } from 'nocobase-repository-plugin'; export function repositoryExposures(request) { return inspectPlugin(plugin, " + baseDir + ", request); }"
		code += "\nexport function validateConfig(input) { return validateVariant(plugin, input); }\n" + tsvariants.Adapter
	}
	result := api.Build(api.BuildOptions{
		AbsWorkingDir: root,
		Stdin: &api.StdinOptions{
			Contents:   code,
			ResolveDir: root,
			Loader:     api.LoaderJS,
		},
		Bundle:        true,
		Format:        api.FormatESModule,
		Target:        api.ES2022,
		Platform:      api.PlatformNeutral,
		LegalComments: api.LegalCommentsNone,
		TsconfigRaw:   `{}`,
		LogLevel:      api.LogLevelSilent,
		Define:        map[string]string{"import.meta.dirname": "__nocobaseRepositoryModuleDir"},
		Plugins:       []api.Plugin{compilationModules(root, entry, pluginRoot)},
	})
	if len(result.Errors) != 0 {
		return nil, fmt.Errorf("bundling repository routes: %s", strings.Join(api.FormatMessages(result.Errors, api.FormatMessagesOptions{
			Kind: api.ErrorMessage,
		}), ""))
	}
	if len(result.OutputFiles) != 1 {
		return nil, fmt.Errorf("bundling repository routes produced %d files", len(result.OutputFiles))
	}
	return result.OutputFiles[0].Contents, nil
}

func writeBundle(output string, source []byte) error {
	if err := os.MkdirAll(filepath.Dir(output), 0o755); err != nil {
		return err
	}
	return os.WriteFile(output, source, 0o644)
}

func compilationModules(root, entry string, pluginRoot bool) api.Plugin {
	validator := filepath.Join(root, validatorPath)
	pluginValidator := filepath.Join(root, "packages/app/app-server/src/plugins/define.ts")
	configDir := filepath.Join(root, "packages/app/app-server/src/config")
	configVariants := filepath.Join(configDir, "config-variants.ts")
	configRules := filepath.Join(configDir, "config-rules.ts")
	paths := map[string]string{
		"nocobase-server-plugin-validation":          pluginValidator,
		"nocobase-config-variant-validation":        configVariants,
		"nocobase-repository-route-validation":       validator,
		"nocobase-api-route-contribution":            filepath.Join(filepath.Dir(validator), "routes.ts"),
		"@nocobase/repository-input":                 filepath.Join(root, "packages/libs/repository-input/src/build-query.ts"),
		"@nocobase/repository-input/internal/errors": filepath.Join(root, "packages/libs/repository-input/src/errors.ts"),
	}
	// The upstream validator closes over HTTP and database code it only uses
	// when constructing a Hono router. This adapter runs the declarations and
	// validators; an attempt to call those runtime bindings fails immediately.
	const unavailable = `function unavailable() { throw new Error('HTTP runtime is unavailable while compiling repository routes.'); }
`
	virtual := map[string]string{
		"nocobase-repository-adapter":  adapter,
		"nocobase-repository-plugin":   pluginAdapter,
		"@nocobase/app-server/plugins": `export { defineServerPlugin } from 'nocobase-repository-plugin';`,
		"@nocobase/app-server/config":  `export { defineConfigVariant } from 'nocobase-config-variant-validation';`,
		adapterModule:                  `export { defineApiRoutes, defineRepositoryApiRoutes } from 'nocobase-repository-adapter';`,
		"node:path":                    pathModule,
		"nocobase-config-policy": `function unavailable() { throw new Error('Configuration policy is unavailable while compiling repository routes.'); }
export const isDeepStrictEqual = unavailable, isSecretPath = unavailable;`,
		"@nocobase/db": `
export { buildRepositoryPolicy } from './packages/libs/db/src/repository/policy/build.ts';
export { normalizeRepositoryPolicy } from './packages/libs/db/src/repository/policy/normalize.ts';
export { ref } from './packages/libs/db/src/repository/policy/refs.ts';
export const databaseManagerToken = Symbol('databaseManager');
` + unavailable + `export const getRepositoryMutationIdentity = unavailable;`,
		"@nocobase/app-plugin-authentication": `export { authenticationToken } from 'nocobase-repository-plugin';`,
		"hono":                                `export { Hono } from 'nocobase-repository-plugin';`,
		"hono/body-limit":                     unavailable + `export const bodyLimit = unavailable;`,
		"hono/streaming":                      unavailable + `export const stream = unavailable;`,
	}
	if pluginRoot {
		virtual["@nocobase/app-plugin-file/server"] = `export { defineFileRepositoryApiRoutes } from 'nocobase-repository-adapter';`
	}
	runtimeOnly := map[string]string{
		"./api-error.js": unavailable + `export const appErrorDomain = 'app';
export const ApiError = unavailable, apiErrorHandler = unavailable, toApiError = unavailable;`,
		"./idempotency.js": unavailable + `export const repositoryIdempotencyToken = Symbol('repositoryIdempotency');
export const executeIdempotentMutation = unavailable, mutationDigest = unavailable;`,
		"./openapi/repository-document.js": unavailable + `export const describeRepositoryEndpoint = unavailable;`,
	}
	const namespace = "repository-route-compile"
	return api.Plugin{Name: namespace, Setup: func(build api.PluginBuild) {
		build.OnResolve(api.OnResolveOptions{Filter: `.*`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
			// The entry's top-level declaration is consumed even if its package
			// marks bare imports as side-effect free for client bundlers.
			if args.Path == filepath.ToSlash(entry) {
				return api.OnResolveResult{Path: entry}, nil
			}
			if strings.HasPrefix(args.Path, "nocobase-") && args.Namespace != namespace && args.Importer != "<stdin>" {
				return api.OnResolveResult{}, fmt.Errorf("unsupported repository route import %q", args.Path)
			}
			if path, ok := paths[args.Path]; ok {
				return api.OnResolveResult{Path: path}, nil
			}
			if _, ok := virtual[args.Path]; ok {
				return api.OnResolveResult{Path: args.Path, Namespace: namespace}, nil
			}
			if args.Importer == pluginValidator && args.Path == "../config/config-variants.js" {
				return api.OnResolveResult{Path: configVariants}, nil
			}
			if args.Importer == configVariants && args.Path == "./config-rules.js" {
				return api.OnResolveResult{Path: configRules}, nil
			}
			// The declaration helper uses only pure config rules. These imports
			// belong to registration and runtime policy and are tree-shaken.
			if (args.Importer == configVariants && args.Path == "node:util") ||
				(args.Importer == configRules && args.Path == "@nocobase/config/providers/env") {
				return api.OnResolveResult{Path: "nocobase-config-policy", Namespace: namespace, SideEffects: api.SideEffectsFalse}, nil
			}
			if _, ok := runtimeOnly[args.Path]; ok && args.Importer == validator {
				return api.OnResolveResult{Path: args.Path, Namespace: namespace}, nil
			}
			if strings.HasPrefix(args.Path, ".") || filepath.IsAbs(args.Path) {
				return api.OnResolveResult{}, nil
			}
			return api.OnResolveResult{}, fmt.Errorf("unsupported repository route import %q", args.Path)
		})
		build.OnLoad(api.OnLoadOptions{Filter: `.*`, Namespace: namespace}, func(args api.OnLoadArgs) (api.OnLoadResult, error) {
			contents, ok := virtual[args.Path]
			if !ok {
				contents = runtimeOnly[args.Path]
			}
			return api.OnLoadResult{Contents: &contents, ResolveDir: root, Loader: api.LoaderTS}, nil
		})
		build.OnLoad(api.OnLoadOptions{Filter: `\.[cm]?[jt]s$`, Namespace: "file"}, func(args api.OnLoadArgs) (api.OnLoadResult, error) {
			data, err := os.ReadFile(args.Path)
			if err != nil {
				return api.OnLoadResult{}, err
			}
			if !strings.Contains(string(data), "import.meta.dirname") {
				return api.OnLoadResult{}, nil
			}
			dir := filepath.Dir(args.Path)
			contents := "const __nocobaseRepositoryModuleDir = " + strconv.Quote(filepath.ToSlash(dir)) + ";\n" + string(data)
			loader := api.LoaderJS
			if strings.HasSuffix(args.Path, "ts") {
				loader = api.LoaderTS
			}
			return api.OnLoadResult{Contents: &contents, ResolveDir: dir, Loader: loader}, nil
		})
	}}
}

const pathModule = `
function isAbsolute(path) { return path.startsWith('/'); }
function normalize(path) {
  if (!isAbsolute(path)) throw new Error('Expected an absolute repository plugin path.');
  const parts = [];
  for (const part of path.split('/')) {
    if (part === '..') parts.pop();
    else if (part && part !== '.') parts.push(part);
  }
  return '/' + parts.join('/');
}
function resolve(...paths) {
  let result = '';
  for (const path of paths) result = isAbsolute(path) ? path : result + '/' + path;
  return normalize(result);
}
export default { isAbsolute, normalize, resolve };
`
