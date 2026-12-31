package runtimemodules

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func writeFixture(t *testing.T, directory, name, content string) {
	t.Helper()
	file := filepath.Join(directory, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T) (Options, Source) {
	t.Helper()
	root := t.TempDir()
	writeFixture(t, root, "client/runtime-modules/manifest.json", `{"version":1,"modules":{
		"react":{"shim":"shared/react.js","exports":["useState","useMemo"]},
		"react/jsx-runtime":{"shim":"shared/jsx.js","exports":["jsx","jsxs"]},
		"#components/ui/button":{"shim":"shared/button.js","exports":["Button"]}
	},"types":"types/index.d.ts","theme":null}`)
	writeFixture(t, root, "plugin/node_modules/fixture-icons/package.json", `{"name":"fixture-icons","version":"1.0.0","exports":"./index.js","sideEffects":false,"type":"module"}`)
	writeFixture(t, root, "plugin/node_modules/fixture-icons/index.js", `import {useMemo} from "react"; export const Icon = () => useMemo(() => 'included-icon', []); export const Unused = () => 'unused-icon';`)
	options := Options{Manifest: DirectoryManifestSource(filepath.Join(root, "client/runtime-modules")), PublicBasePath: "/crm/", CacheDir: filepath.Join(root, "cache")}
	source := Source{
		Scope: "approvalFlows/trip", PublicPath: "/api/approvalFlows/trip/modules",
		Bundle:   &Bundle{Packages: []string{"fixture-icons"}, ResolveDir: filepath.Join(root, "plugin")},
		Entries:  []string{"steps/start.tsx", "steps/fin.tsx"},
		AssetURL: func(name string) string { return "/crm/api/approvalFlows/trip/assets/" + name },
		Files: map[string]string{
			"steps/start.tsx":            `import {label} from '../lib/label'; export default () => <p>{label}</p>;`,
			"steps/fin.tsx":              `import {useState} from 'react'; import {Button} from '#components/ui/button'; import {Progress} from '#components/ui/progress'; import {Icon} from 'fixture-icons'; import {label} from '../lib/label'; import cat from '../cat.svg'; export default () => <Button><img src={cat}/><Icon/><Progress value={useState(label)[0]}/></Button>; export const load = () => import('react');`,
			"lib/label/index.ts":         `export const label = 'ready';`,
			"components/ui/progress.tsx": `export const Progress = ({value}: {value: string}) => <div data-progress={value}/>;`,
			"cat.svg":                    `<svg xmlns="http://www.w3.org/2000/svg"/>`,
		},
	}
	return options, source
}

func TestCompileAndServe(t *testing.T) {
	options, source := fixture(t)
	compiler := New(options)
	t.Cleanup(compiler.Close)
	var wg sync.WaitGroup
	builds := make([]*Build, 8)
	for i := range builds {
		wg.Go(func() {
			build, err := compiler.Compile(context.Background(), source)
			if err != nil {
				t.Error(err)
				return
			}
			builds[i] = build
		})
	}
	wg.Wait()
	build := builds[0]
	if build == nil {
		t.FailNow()
	}
	for _, other := range builds {
		if other != build {
			t.Fatal("parallel requests did not share the build")
		}
	}
	if build.Hash != Hash(source.Files) || build.BaseURL != "/crm/api/approvalFlows/trip/modules/"+build.Hash+"/"+build.ID {
		t.Fatalf("invalid build address: %#v", build)
	}
	if entry := build.Entries["steps/fin.tsx"]; entry.JS != build.BaseURL+"/steps/fin.js" || entry.CSS != nil {
		t.Fatalf("unexpected entry: %+v", entry)
	}
	fin := string(build.Files["steps/fin.js"].Contents)
	for _, text := range []string{"/crm/runtime-modules/shared/react.js", "/crm/runtime-modules/shared/button.js", "included-icon", "/crm/api/approvalFlows/trip/assets/cat.svg", "data-progress", "chunks/"} {
		if !strings.Contains(fin, text) {
			t.Errorf("compiled entry missing %q: %s", text, fin)
		}
	}
	if strings.Contains(fin, "unused-icon") || build.Files["steps/fin.js.map"].Contents == nil {
		t.Fatal("tree-shaking or source maps missing")
	}
	if !reflect.DeepEqual(build.Imports["react"], []string{"*", "useMemo", "useState"}) || !reflect.DeepEqual(build.Imports["#components/ui/button"], []string{"Button"}) {
		t.Errorf("imports = %v", build.Imports)
	}
	if cache := compiler.cacheRoot(); cache.path != options.CacheDir || cache.read(buildCacheKey(t, cache), build.Hash, build.ID, build.BaseURL) == nil {
		t.Fatal("persistent cache entry missing")
	}
	restarted := New(options)
	t.Cleanup(restarted.Close)
	other, err := restarted.Compile(context.Background(), source)
	if err != nil || other == build || !reflect.DeepEqual(other, build) {
		t.Fatalf("restarted compiler: build matches=%v, error=%v", reflect.DeepEqual(other, build), err)
	}
	for _, test := range []struct {
		method, file string
		immutable    bool
		code         int
		cache        string
		body         bool
	}{
		{"GET", build.ID + "/steps/fin.js", true, 200, "public, max-age=31536000, immutable", true},
		{"HEAD", build.ID + "/steps/fin.js", false, 200, "no-store", false},
		{"GET", "wrong/steps/fin.js", true, 404, "no-store", true},
	} {
		response := httptest.NewRecorder()
		Respond(response, httptest.NewRequest(test.method, "/", nil), build, test.file, test.immutable)
		if response.Code != test.code || response.Header().Get("Cache-Control") != test.cache || (response.Body.Len() > 0) != test.body {
			t.Errorf("response = %d %v %q", response.Code, response.Header(), response.Body)
		}
	}
	source.AssetURL = func(name string) string { return "/changed/" + name }
	changed, err := compiler.Compile(context.Background(), source)
	if err != nil || changed.Hash != build.Hash || changed.ID == build.ID || !strings.Contains(string(changed.Files["steps/fin.js"].Contents), "/changed/cat.svg") {
		t.Fatalf("asset route changed: %+v", err)
	}
}

func buildCacheKey(t *testing.T, cache cacheDirectory) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(cache.path, "*", "*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("cache files = %v, error = %v", files, err)
	}
	return strings.TrimSuffix(filepath.Base(files[0]), ".json")
}

func TestResolverBoundaries(t *testing.T) {
	options, source := fixture(t)
	compiler := New(options)
	t.Cleanup(compiler.Close)
	source.Entries = []string{"entry.tsx"}
	for _, test := range []struct{ text, message string }{
		{`import value from 'node:fs'; export default value;`, "not available"},
		{`export {default} from 'https://example.invalid/foreign.js';`, "not available"},
		{`export {default} from '../outside.ts';`, "not a file of this source"},
		{`export {Button} from '#components/ui/missing';`, "neither installed"},
		{`export {default} from 'fixture-icons/../../outside.ts';`, "not available"},
		{"export const load = (name: string) => import(`../${name}.ts`);", "not a string literal"},
		{"export const load = (name: string) => import(/* @vite-ignore */name);", "not a string literal"},
		{"export const load = (name: string) => require(`../${name}.ts`);", "Use ES module imports"},
		{"export const load = async () => import('thing', { nonsense: 1 });", "not recognized"},
		{"//# sourceMappingURL=file:///does-not-exist.map\nexport default () => <div />;", "Source map directives"},
	} {
		source.Files = map[string]string{"entry.tsx": test.text}
		_, err := compiler.Compile(context.Background(), source)
		var problem *CompileError
		if !errors.As(err, &problem) || !strings.Contains(err.Error(), test.message) {
			t.Errorf("%s: error = %v", test.text, err)
			continue
		}
		if p := problem.Problems[0]; p.File == nil || *p.File != "entry.tsx" {
			t.Errorf("problem location = %+v", p)
		}
		if _, repeat := compiler.Compile(context.Background(), source); err != repeat {
			t.Error("compile error was not cached")
		}
	}
	// Evaluation in the Go server would throw. The source only becomes browser output.
	source.Files = map[string]string{"entry.tsx": `throw Error('browser only'); export default () => <p/>;`}
	if _, err := compiler.Compile(context.Background(), source); err != nil {
		t.Fatal(err)
	}
	missing := New(Options{})
	defer missing.Close()
	var unavailable *UnavailableError
	if _, err := missing.Compile(context.Background(), source); !errors.As(err, &unavailable) {
		t.Fatalf("missing manifest error = %v", err)
	}
}

func TestViteManifestUpdates(t *testing.T) {
	var theme atomic.Value
	theme.Store("@theme inline { --color-primary: red; }")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/crm/runtime-modules/manifest.json":
			_, _ = w.Write([]byte(`{"version":1,"modules":{},"theme":"theme.css"}`))
		case "/crm/runtime-modules/theme.css":
			_, _ = w.Write([]byte(theme.Load().(string)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	source := ViteManifestSource(server.URL + "/crm/runtime-modules")
	first, err := source.Load(context.Background())
	if err != nil || first.Manifest == nil || !strings.Contains(first.Theme, "red") {
		t.Fatalf("first load: %+v %v", first, err)
	}
	theme.Store("@theme inline { --color-primary: blue; }")
	second, err := source.Load(context.Background())
	if err != nil || second.Theme == first.Theme || second.Digest != first.Digest {
		t.Fatalf("second load: %+v %v", second, err)
	}
}

func TestStockManifest(t *testing.T) {
	root := os.Getenv("NOCOBASE_STOCK_DIST")
	if root == "" {
		t.Skip("set NOCOBASE_STOCK_DIST to a built NocoBase client distribution")
	}
	client := filepath.Join(root, "client", Directory)
	options := Options{
		Manifest: DirectoryManifestSource(client), PublicBasePath: "/crm",
		TailwindDir: filepath.Join(root, "node_modules", "tailwindcss"), CacheDir: t.TempDir(),
	}
	bundleDir := os.Getenv("NOCOBASE_STOCK_BUNDLE_DIR")
	if repo := os.Getenv("NOCOBASE_STOCK_REPO"); repo != "" {
		distribution := t.TempDir()
		if err := PackageDistribution(repo, distribution); err != nil {
			t.Fatal(err)
		}
		bundleDir = filepath.Join(distribution, "runtime")
		options.TailwindDir = filepath.Join(bundleDir, "tailwindcss")
		for _, file := range []string{"tailwindcss/LICENSE", "browser-packages/lucide-react/LICENSE"} {
			if notice, err := os.ReadFile(filepath.Join(bundleDir, filepath.FromSlash(file))); err != nil || len(notice) == 0 {
				t.Fatalf("packaged notice %q: %v", file, err)
			}
		}
	}
	compiler := New(options)
	t.Cleanup(compiler.Close)
	manifest, err := compiler.Manifest(context.Background())
	if err != nil || manifest == nil {
		t.Fatalf("stock manifest = %v, error = %v", manifest, err)
	}
	for _, id := range []string{"react", "react/jsx-runtime", "#components/ui/button"} {
		module := manifest.Modules[id]
		if _, err := os.Stat(filepath.Join(client, filepath.FromSlash(module.Shim))); err != nil || module.Shim == "" {
			t.Fatalf("missing stock %s shim %q: %v", id, module.Shim, err)
		}
	}
	source := Source{
		Scope: "approvalFlows/trip", PublicPath: "/api/approvalFlows/trip/modules", Entries: []string{"steps/fin.tsx"},
		StyleScope: "[data-approval-page]",
		Files: map[string]string{"steps/fin.tsx": `
			import { useState } from 'react';
			import { Button } from '#components/ui/button';
			// hidden
			export default function Step() {
			  const [value] = useState(1);
			  return <Button className="mt-4 md:flex dark:bg-primary text-primary p-[7px] data-open:opacity-90 no-scrollbar" data-value={value} />;
			}`},
	}
	if bundleDir != "" {
		source.Bundle = &Bundle{Packages: []string{"lucide-react"}, ResolveDir: bundleDir}
		source.Files["steps/fin.tsx"] = "import { Check } from 'lucide-react';\n" + strings.Replace(source.Files["steps/fin.tsx"], `data-value={value} />`, `data-value={value}><Check/></Button>`, 1)
	}
	build, err := compiler.Compile(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	if problems := IncompatibleImports(build.Imports, manifest); len(problems) > 0 {
		t.Fatalf("stock shim imports incompatible: %v", problems)
	}
	script := string(build.Files["steps/fin.js"].Contents)
	for _, id := range []string{"react", "react/jsx-runtime", "#components/ui/button"} {
		if !strings.Contains(script, "/crm/runtime-modules/"+manifest.Modules[id].Shim) {
			t.Errorf("script missing stock %s shim: %s", id, script)
		}
	}
	css := string(build.Files["styles.css"].Contents)
	for _, want := range []string{`:where([data-approval-page]) .hidden`, `:where([data-approval-page]) .mt-4`, `:where([data-approval-page]) .text-primary`, `:where([data-approval-page]) .dark\:bg-primary`, `:where([data-approval-page]) .md\:flex`, `:where([data-approval-page]) .p-\[7px\]`, `:where([data-approval-page]) .data-open\:opacity-90`, `:where([data-approval-page]) .no-scrollbar`, "@media"} {
		if !strings.Contains(css, want) {
			t.Errorf("stock CSS missing %q: %s", want, css)
		}
	}
	for _, unwanted := range []string{"box-sizing", "--primary: oklch", "@reference"} {
		if strings.Contains(css, unwanted) {
			t.Errorf("stock CSS unexpectedly contains %q: %s", unwanted, css)
		}
	}
	noStyles := ""
	source.Stylesheet = &noStyles
	other, err := compiler.Compile(context.Background(), source)
	if err != nil || other.ID == build.ID || other.Hash != build.Hash || other.Entries["steps/fin.tsx"].CSS != nil {
		t.Fatalf("disabled styles: %v", err)
	}
}
