package runtimemodules

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"

	"github.com/MoeForge/moejs/syntax"
	"github.com/evanw/esbuild/pkg/api"
)

var compilerVersion = func() string {
	version := "runtimemodules-v1"
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, dep := range info.Deps {
			if dep.Path == "github.com/evanw/esbuild" || dep.Path == "github.com/MoeForge/moejs" {
				version += ":" + dep.Path + "@" + dep.Version
				if dep.Replace != nil {
					version += "=" + dep.Replace.Path + "@" + dep.Replace.Version
				}
			}
		}
	}
	return version
}()

const sourceNamespace = "nocobase-runtime-source"
const assetNamespace = "nocobase-runtime-asset"

var codeExtensions = []string{".tsx", ".ts", ".jsx", ".js"}
var loaders = map[string]api.Loader{".tsx": api.LoaderTSX, ".ts": api.LoaderTS, ".jsx": api.LoaderJSX, ".js": api.LoaderJS, ".json": api.LoaderJSON}
var componentName = regexp.MustCompile(`^#components/ui/([a-z0-9-]+)$`)
var packageName = regexp.MustCompile(`^(?:@[a-zA-Z0-9_-][a-zA-Z0-9_.-]*/)?[a-zA-Z0-9_-][a-zA-Z0-9_.-]*$`)
var mapPragma = regexp.MustCompile(`(?://|/\*)[#@] sourceMappingURL=`)

func bundledPackage(dir, name string) string {
	pkg := filepath.Join(dir, "browser-packages", filepath.FromSlash(name))
	if info, err := os.Stat(filepath.Join(pkg, "package.json")); err == nil && info.Mode().IsRegular() {
		return pkg
	}
	return ""
}

func (c *Compiler) bundleVersions(bundle *Bundle) []string {
	if bundle == nil {
		return nil
	}
	key := bundle.ResolveDir + "\x00" + strings.Join(bundle.Packages, "\x00")
	c.mu.Lock()
	versions, exists := c.versions[key]
	c.mu.Unlock()
	if exists {
		return versions
	}
	for _, name := range bundle.Packages {
		version := ""
		packaged := bundledPackage(bundle.ResolveDir, name)
		for directory := bundle.ResolveDir; ; directory = filepath.Dir(directory) {
			file := filepath.Join(directory, "node_modules", filepath.FromSlash(name), "package.json")
			if packaged != "" {
				file = filepath.Join(packaged, "package.json")
			}
			if data, err := os.ReadFile(file); err == nil {
				var pkg struct {
					Version string `json:"version"`
				}
				if json.Unmarshal(data, &pkg) == nil {
					version = pkg.Version
				}
				break
			}
			if packaged != "" || filepath.Dir(directory) == directory {
				break
			}
		}
		versions = append(versions, name+"@"+version)
	}
	c.mu.Lock()
	if current, ok := c.versions[key]; ok {
		versions = current
	} else {
		c.versions[key] = versions
	}
	c.mu.Unlock()
	return versions
}

func (c *Compiler) compile(source preparedSource, loaded ManifestSnapshot, hash, id, baseURL string) (*Build, error) {
	entries := make([]api.EntryPoint, 0, len(source.Entries))
	entryFiles := make(map[string]string, len(source.Entries))
	for i, entry := range source.Entries {
		if _, ok := source.Files[entry]; !ok {
			return nil, &CompileError{[]Problem{{File: &entry, Message: "The entry is not a file of the source."}}}
		}
		// Resolve only virtual names. esbuild checks entry paths against the
		// filesystem and expands globs before invoking its resolver plugins.
		input := "nocobase-runtime-entry-" + strconv.Itoa(i)
		entryFiles[input] = entry
		entries = append(entries, api.EntryPoint{InputPath: input, OutputPath: strings.TrimSuffix(entry, path.Ext(entry))})
	}
	shims := make(map[string]string, len(loaded.Manifest.Modules))
	shimModules := make(map[string]string, len(loaded.Manifest.Modules))
	for name, module := range loaded.Manifest.Modules {
		url := c.options.PublicBasePath + "/" + Directory + "/" + urlPath(module.Shim)
		shims[name] = url
		shimModules[url] = name
	}
	build := &Build{Hash: hash, ID: id, BaseURL: baseURL, Files: make(map[string]File), Entries: make(map[string]Entry), Imports: make(map[string][]string)}
	if len(entries) == 0 {
		return build, nil
	}
	workDir := filepath.VolumeName(os.TempDir()) + string(filepath.Separator)
	outDir := filepath.Join(workDir, "out")
	result := api.Build(api.BuildOptions{
		AbsWorkingDir: workDir, EntryPointsAdvanced: entries, Bundle: true, Format: api.FormatESModule,
		Platform: api.PlatformBrowser, Target: api.ES2022, Splitting: true,
		MinifyWhitespace: true, MinifySyntax: true, MinifyIdentifiers: true, LegalComments: api.LegalCommentsNone,
		Sourcemap: api.SourceMapExternal, Metafile: true, Outdir: outDir, ChunkNames: "chunks/[hash]",
		JSX: api.JSXAutomatic, Define: map[string]string{"process.env.NODE_ENV": `"production"`},
		TsconfigRaw: `{}`, LogLevel: api.LogLevelSilent, Plugins: []api.Plugin{sourcePlugin(source, entryFiles, shims)},
		LogOverride: map[string]api.LogLevel{"unsupported-dynamic-import": api.LogLevelError},
	})
	if len(result.Errors) > 0 {
		return nil, compileErrors(result.Errors)
	}
	for _, output := range result.OutputFiles {
		relative, err := filepath.Rel(outDir, output.Path)
		file := filepath.ToSlash(relative)
		if err != nil || !safePath(file) {
			return nil, fmt.Errorf("invalid runtime module output path %q", output.Path)
		}
		contents := output.Contents
		if path.Ext(file) == ".map" {
			contents, err = normalizeSourceMap(contents)
			if err != nil {
				return nil, err
			}
		}
		build.Files[file] = File{contents, contentType(file)}
	}
	imports, err := readImports(build.Files, shimModules, result.Metafile)
	if err != nil {
		return nil, err
	}
	build.Imports = imports
	var css *string
	if source.stylesheet != "" && loaded.Theme != "" {
		if _, exists := build.Files[source.stylesheet]; exists {
			return nil, &CompileError{[]Problem{{Message: "The stylesheet path is already used by another output."}}}
		}
		text, err := c.tailwind.generate(source.Files, loaded.Theme, source.StyleScope)
		if err != nil {
			return nil, err
		}
		build.Files[source.stylesheet] = File{[]byte(text), contentType(source.stylesheet)}
		value := baseURL + "/" + urlPath(source.stylesheet)
		css = &value
	}
	for index, entry := range source.Entries {
		output := entries[index].OutputPath + ".js"
		if _, exists := build.Files[output]; !exists {
			return nil, fmt.Errorf("unavailable runtime module output %q", output)
		}
		build.Entries[entry] = Entry{baseURL + "/" + urlPath(output), css}
	}
	return build, nil
}

func sourcePlugin(source preparedSource, entryFiles, shims map[string]string) api.Plugin {
	type internalResolve struct{}
	return api.Plugin{Name: sourceNamespace, Setup: func(build api.PluginBuild) {
		build.OnResolve(api.OnResolveOptions{Filter: `.*`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
			if _, nested := args.PluginData.(internalResolve); nested {
				return api.OnResolveResult{}, nil
			}
			if args.Kind == api.ResolveEntryPoint {
				if file, exists := entryFiles[strings.TrimPrefix(args.Path, "./")]; exists {
					return api.OnResolveResult{Path: file, Namespace: sourceNamespace}, nil
				}
				return resolveError("The entry is not a file of the source.")
			}
			if shim, exists := shims[args.Path]; exists {
				return api.OnResolveResult{Path: shim, External: true}, nil
			}
			if args.Namespace != sourceNamespace {
				return api.OnResolveResult{}, nil
			}
			if strings.HasPrefix(args.Path, "./") || strings.HasPrefix(args.Path, "../") {
				file := findFile(source.Files, path.Join(path.Dir(args.Importer), args.Path))
				if file == "" {
					return resolveError(fmt.Sprintf("%q is not a file of this source.", args.Path))
				}
				if _, code := loaders[path.Ext(file)]; code {
					return api.OnResolveResult{Path: file, Namespace: sourceNamespace}, nil
				}
				if url := source.assets[file]; url != "" {
					return api.OnResolveResult{Path: file, Namespace: assetNamespace, PluginData: url}, nil
				}
				return resolveError(fmt.Sprintf("%q cannot be imported by runtime code.", args.Path))
			}
			if component := componentName.FindStringSubmatch(args.Path); component != nil {
				if file := findFile(source.Files, source.componentsDir+"/"+component[1]); file != "" {
					return api.OnResolveResult{Path: file, Namespace: sourceNamespace}, nil
				}
				return resolveError(fmt.Sprintf("The component %q is neither installed in the application nor carried in %s/.", component[1], source.componentsDir))
			}
			if source.Bundle != nil {
				for _, name := range source.Bundle.Packages {
					if args.Path != name && !strings.HasPrefix(args.Path, name+"/") {
						continue
					}
					if !safePath(args.Path) {
						break
					}
					request := args.Path
					if pkg := bundledPackage(source.Bundle.ResolveDir, name); pkg != "" {
						request = pkg + filepath.FromSlash(strings.TrimPrefix(request, name))
					}
					resolved := build.Resolve(request, api.ResolveOptions{Kind: args.Kind, ResolveDir: source.Bundle.ResolveDir, PluginData: internalResolve{}})
					if len(resolved.Errors) != 0 {
						return api.OnResolveResult{Errors: resolved.Errors}, nil
					}
					if resolved.External || resolved.Namespace != "file" || !filepath.IsAbs(resolved.Path) {
						break
					}
					sideEffects := api.SideEffectsFalse
					if resolved.SideEffects {
						sideEffects = api.SideEffectsTrue
					}
					return api.OnResolveResult{Path: resolved.Path, Namespace: "file", SideEffects: sideEffects, Warnings: resolved.Warnings, Suffix: resolved.Suffix}, nil
				}
			}
			return resolveError(fmt.Sprintf("%q is not available to runtime code: the application does not share it and it is not bundled.", args.Path))
		})
		build.OnLoad(api.OnLoadOptions{Filter: `.*`, Namespace: sourceNamespace}, func(args api.OnLoadArgs) (api.OnLoadResult, error) {
			text := source.Files[args.Path]
			loader := loaders[path.Ext(args.Path)]
			if loader == api.LoaderNone || loader == api.LoaderDefault {
				loader = api.LoaderTSX
			}
			if loader != api.LoaderJSON {
				if issues := checkBrowserSource(args.Path, text, loader); len(issues) > 0 {
					return api.OnLoadResult{Errors: issues}, nil
				}
			}
			// Keep the virtual files separate from the filesystem resolver.
			return api.OnLoadResult{Contents: &text, Loader: loader}, nil
		})
		build.OnLoad(api.OnLoadOptions{Filter: `.*`, Namespace: assetNamespace}, func(args api.OnLoadArgs) (api.OnLoadResult, error) {
			encoded, err := json.Marshal(args.PluginData)
			if err != nil {
				return api.OnLoadResult{}, err
			}
			text := "export default " + string(encoded) + ";"
			return api.OnLoadResult{Contents: &text, Loader: api.LoaderJS}, nil
		})
	}}
}

func checkBrowserSource(file, text string, loader api.Loader) []api.Message {
	if index := mapPragma.FindStringIndex(text); index != nil {
		before := text[:index[0]]
		return []api.Message{{Text: "Source map directives are not supported in runtime modules.", Location: &api.Location{File: file, Namespace: sourceNamespace, Line: strings.Count(before, "\n") + 1, Column: len(before) - strings.LastIndexByte(before, '\n') - 1}}}
	}
	if !strings.Contains(text, "import") && !strings.Contains(text, "require") && !strings.Contains(text, `\`) {
		return nil
	}
	// A transform (without bundling) sees computed imports before esbuild can
	// expand a template into a filesystem glob. Require is a Node primitive.
	marker := "__nocobase_require_" + digest([]byte(text))[:16]
	result := api.Transform(text, api.TransformOptions{
		Loader: loader, Sourcefile: file, Target: api.ES2022, TsconfigRaw: `{}`, LogLevel: api.LogLevelSilent,
		LogOverride: map[string]api.LogLevel{"unsupported-dynamic-import": api.LogLevelError},
		Define:      map[string]string{"require": marker},
	})
	if len(result.Errors) > 0 {
		return result.Errors
	}
	if strings.Contains(string(result.Code), marker) {
		return []api.Message{{Text: "Use ES module imports in runtime modules.", Location: &api.Location{File: file, Namespace: sourceNamespace}}}
	}
	return nil
}

func resolveError(message string) (api.OnResolveResult, error) {
	return api.OnResolveResult{Errors: []api.Message{{Text: message}}}, nil
}

func findFile(files map[string]string, name string) string {
	if !safePath(name) {
		return ""
	}
	if _, found := files[name]; found {
		return name
	}
	for _, suffix := range []string{"", "/index"} {
		for _, extension := range codeExtensions {
			candidate := name + suffix + extension
			if _, found := files[candidate]; found {
				return candidate
			}
		}
	}
	return ""
}

func compileErrors(messages []api.Message) error {
	problems := make([]Problem, 0, len(messages))
	for _, message := range messages {
		p := Problem{Message: message.Text}
		if loc := message.Location; loc != nil {
			file := strings.TrimPrefix(loc.File, sourceNamespace+":")
			p.File = &file
			if loc.Line > 0 {
				line, column := loc.Line, loc.Column+1
				p.Line, p.Column = &line, &column
			}
		}
		problems = append(problems, p)
	}
	return &CompileError{problems}
}

func contentType(file string) string {
	switch path.Ext(file) {
	case ".js":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".map":
		return "application/json; charset=utf-8"
	default:
		return "application/octet-stream"
	}
}

func normalizeSourceMap(contents []byte) ([]byte, error) {
	var sourceMap map[string]json.RawMessage
	if err := json.Unmarshal(contents, &sourceMap); err != nil {
		return nil, err
	}
	var sources []string
	if err := json.Unmarshal(sourceMap["sources"], &sources); err != nil {
		return nil, err
	}
	changed := false
	for i, name := range sources {
		if strings.HasPrefix(name, sourceNamespace+":") || strings.HasPrefix(name, assetNamespace+":") {
			continue
		}
		name = strings.ReplaceAll(name, "\\", "/")
		if index := max(strings.LastIndex(name, "/node_modules/"), strings.LastIndex(name, "/browser-packages/")); index >= 0 {
			sources[i] = name[index+1:]
			changed = true
		}
	}
	if !changed {
		return contents, nil
	}
	encoded, err := json.Marshal(sources)
	if err != nil {
		return nil, err
	}
	sourceMap["sources"] = encoded
	return json.Marshal(sourceMap)
}

var staticImport = regexp.MustCompile(`(?:^|[;\n}])\s*import\s*([\w$]+)?\s*,?\s*(\*\s*as\s*[\w$]+|\{[^}]*\})?\s*(?:from\s*)?["']([^"']+)["']`)
var staticExport = regexp.MustCompile(`(?:^|[;\n}])\s*export\s*(\*(?:\s*as\s*[\w$]+)?|\{[^}]*\})\s*from\s*["']([^"']+)["']`)
var importAlias = regexp.MustCompile(`\s+as\s+`)

func readImports(files map[string]File, shims map[string]string, metafile string) (map[string][]string, error) {
	var meta struct {
		Outputs map[string]struct {
			Imports []struct {
				Path, Kind string
				External   bool
			}
		}
	}
	if err := json.Unmarshal([]byte(metafile), &meta); err != nil {
		return nil, err
	}
	found := make(map[string]map[string]struct{})
	add := func(url string, names ...string) {
		name, exists := shims[url]
		if !exists {
			return
		}
		if found[name] == nil {
			found[name] = make(map[string]struct{})
		}
		for _, imported := range names {
			found[name][imported] = struct{}{}
		}
	}
	static := make(map[string]bool)
	for name, file := range meta.Outputs {
		for _, imported := range file.Imports {
			if _, shared := shims[imported.Path]; !imported.External || !shared {
				continue
			}
			add(imported.Path)
			if imported.Kind == "dynamic-import" || imported.Kind == "require-call" {
				add(imported.Path, "*")
			} else {
				static[strings.TrimPrefix(strings.ReplaceAll(name, "\\", "/"), "out/")] = true
			}
		}
	}
	readNames := func(url, bindings string) {
		if strings.HasPrefix(bindings, "*") {
			add(url, "*")
			return
		}
		for _, name := range strings.Split(strings.Trim(bindings, "{}"), ",") {
			name = strings.Trim(strings.TrimSpace(importAlias.Split(name, 2)[0]), `"'`)
			if name != "" {
				add(url, name)
			}
		}
	}
	for name, file := range files {
		if path.Ext(name) != ".js" || !static[name] {
			continue
		}
		text := string(file.Contents)
		if module, err := syntax.ParseModule(name, text, syntax.Options{}); err == nil {
			for _, statement := range module.Body {
				switch declaration := statement.(type) {
				case *syntax.ImportDecl:
					url := declaration.Source.Value
					if declaration.Default != nil {
						add(url, "default")
					}
					if declaration.Namespace != nil {
						add(url, "*")
					}
					for _, specification := range declaration.Specs {
						add(url, specification.Imported.Name)
					}
				case *syntax.ExportNamed:
					if declaration.Source == nil {
						continue
					}
					for _, specification := range declaration.Specs {
						add(declaration.Source.Value, specification.Local.Name)
					}
				case *syntax.ExportAll:
					add(declaration.Source.Value, "*")
				}
			}
			continue
		}
		// The browser target may support a syntax feature the server parser
		// does not. Fall back to reading esbuild's generated declarations.
		for _, m := range staticImport.FindAllStringSubmatch(text, -1) {
			if m[1] != "" {
				add(m[3], "default")
			}
			readNames(m[3], m[2])
		}
		for _, m := range staticExport.FindAllStringSubmatch(text, -1) {
			readNames(m[2], m[1])
		}
	}
	imports := make(map[string][]string, len(found))
	for name, names := range found {
		imports[name] = slices.Sorted(maps.Keys(names))
		if imports[name] == nil {
			imports[name] = []string{}
		}
	}
	return imports, nil
}
