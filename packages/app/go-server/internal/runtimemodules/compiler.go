// Package runtimemodules compiles trusted-to-render client source to browser ESM.
// Runtime modules run in the host page's origin. Callers own author and reader authorization.
package runtimemodules

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

type Bundle struct {
	Packages   []string
	ResolveDir string // Trusted plugin installation directory.
}

type Source struct {
	Scope         string
	Files         map[string]string
	Entries       []string
	PublicPath    string
	Bundle        *Bundle
	ComponentsDir string
	AssetURL      func(file string) string
	Stylesheet    *string // nil defaults to styles.css. An empty string disables CSS.
	StyleScope    string  // Trusted selector for the wrapper in which the client renders the page.
}

type File struct {
	Contents    []byte `json:"contents"`
	ContentType string `json:"contentType"`
}

type Entry struct {
	JS  string  `json:"js"`
	CSS *string `json:"css"`
}

// Build and its contents can be shared by concurrent callers. Treat them as read-only.
type Build struct {
	Hash    string              `json:"hash"`
	ID      string              `json:"id"`
	BaseURL string              `json:"baseUrl"`
	Files   map[string]File     `json:"files"`
	Entries map[string]Entry    `json:"entries"`
	Imports map[string][]string `json:"imports"`
}

type Problem struct {
	File    *string `json:"file"`
	Line    *int    `json:"line"`
	Column  *int    `json:"column"`
	Message string  `json:"message"`
}

type CompileError struct{ Problems []Problem }

func (e *CompileError) Error() string {
	var messages []string
	for _, p := range e.Problems {
		message := p.Message
		if p.File != nil {
			location := *p.File
			if p.Line != nil {
				location += fmt.Sprintf(":%d", *p.Line)
			}
			message = location + ": " + message
		}
		messages = append(messages, message)
	}
	return "The runtime module does not compile: " + strings.Join(messages, "; ")
}

type UnavailableError struct{}

func (*UnavailableError) Error() string {
	return "This application was built without runtime modules: rebuild it with the runtimeModules Vite plugin of @nocobase/dev-config."
}

func Hash(files map[string]string) string {
	hash := sha256.New()
	names := slices.Collect(maps.Keys(files))
	// JavaScript sorts paths by UTF-16 code units.
	slices.SortFunc(names, func(a, b string) int {
		order := func(r rune) rune {
			if r >= 0xe000 && r < 0x10000 {
				return r + 0x100000
			}
			return r
		}
		return strings.Compare(strings.Map(order, a), strings.Map(order, b))
	})
	for _, name := range names {
		io.WriteString(hash, name)
		io.WriteString(hash, "\x00")
		io.WriteString(hash, files[name])
		io.WriteString(hash, "\x00")
	}
	return hex.EncodeToString(hash.Sum(nil)[:8])
}

type ImportProblem struct {
	ID      string   `json:"id"`
	Missing []string `json:"missing"`
}

func IncompatibleImports(imports map[string][]string, manifest *Manifest) []ImportProblem {
	problems := []ImportProblem{}
	for _, id := range slices.Sorted(maps.Keys(imports)) {
		module, exists := manifest.Modules[id]
		missing := []string{}
		for _, name := range imports[id] {
			if !exists || (name != "default" && name != "*" && !slices.Contains(module.Exports, name)) {
				missing = append(missing, name)
			}
		}
		if !exists || len(missing) > 0 {
			problems = append(problems, ImportProblem{id, missing})
		}
	}
	return problems
}

type Options struct {
	Manifest       ManifestSource
	PublicBasePath string
	CacheDir       string // Empty keeps builds in memory only.
	MemoryEntries  int    // Zero selects the default of 200. Negative disables memory retention.
	TailwindDir    string // Trusted installed tailwindcss package, needed to generate styles.
}

func DefaultCacheDir(appRoot, appName string) string {
	return filepath.Join(os.TempDir(), "nocobase-runtime-modules", digest([]byte(appRoot + "\x00" + appName))[:12])
}

type Compiler struct {
	options   Options
	tailwind  *tailwindCompiler
	mu        sync.Mutex
	inflight  map[string]*buildJob
	cached    map[string]*list.Element
	recent    list.List
	versions  map[string][]string
	closed    bool
	started   bool
	active    sync.WaitGroup
	waitClose sync.Once
	cacheRoot func() cacheDirectory
}

type buildJob struct {
	key   string
	done  chan struct{}
	build *Build
	err   error
}

func New(options Options) *Compiler {
	options.PublicBasePath = strings.TrimRight(options.PublicBasePath, "/")
	if options.PublicBasePath != "" && !strings.HasPrefix(options.PublicBasePath, "/") {
		options.PublicBasePath = "/" + options.PublicBasePath
	}
	if options.MemoryEntries == 0 {
		options.MemoryEntries = 200
	}
	return &Compiler{
		options: options, tailwind: newTailwindCompiler(options.TailwindDir),
		inflight: make(map[string]*buildJob), cached: make(map[string]*list.Element), versions: make(map[string][]string),
		cacheRoot: sync.OnceValue(func() cacheDirectory { return prepareCache(options.CacheDir) }),
	}
}

func (c *Compiler) Manifest(ctx context.Context) (*Manifest, error) {
	loaded, err := c.loadManifest(ctx)
	return loaded.Manifest, err
}

func (c *Compiler) loadManifest(ctx context.Context) (ManifestSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return ManifestSnapshot{}, err
	}
	if c.options.Manifest == nil {
		return ManifestSnapshot{}, nil
	}
	return c.options.Manifest.Load(ctx)
}

var errClosed = errors.New("runtime module compiler is closed")

func (c *Compiler) Compile(ctx context.Context, source Source) (*Build, error) {
	loaded, err := c.loadManifest(ctx)
	if err != nil {
		return nil, err
	}
	if loaded.Manifest == nil {
		return nil, &UnavailableError{}
	}
	prepared, err := prepareSource(source)
	if err != nil {
		return nil, err
	}
	hash := Hash(source.Files)
	var styleVersion string
	if prepared.stylesheet != "" && loaded.Theme != "" {
		styleVersion, err = c.tailwind.version()
		if err != nil {
			return nil, err
		}
	}
	versions := c.bundleVersions(source.Bundle)
	// Include the implementation version so upgrades never reuse an address for different output.
	keyData, err := json.Marshal([]any{
		compilerVersion, source.Scope, hash, source.Entries, source.PublicPath, versions,
		prepared.componentsDir, prepared.stylesheet, source.StyleScope, loaded.Digest,
		digest([]byte(loaded.Theme)), c.options.PublicBasePath, styleVersion, prepared.assets,
	})
	if err != nil {
		return nil, err
	}
	key := digest(keyData)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, errClosed
	}
	if cached := c.cached[key]; cached != nil {
		c.recent.MoveToFront(cached)
		job := cached.Value.(*buildJob)
		c.mu.Unlock()
		return job.build, job.err
	}
	job := c.inflight[key]
	if job == nil {
		job = &buildJob{key: key, done: make(chan struct{})}
		c.inflight[key] = job
		c.started = true
		c.active.Add(1)
		// The shared job can outlive the first requester. Snapshot mutable caller inputs.
		prepared.Files = maps.Clone(source.Files)
		prepared.Entries = slices.Clone(source.Entries)
		if source.Bundle != nil {
			prepared.Bundle = &Bundle{slices.Clone(source.Bundle.Packages), source.Bundle.ResolveDir}
		}
		go c.run(job, prepared, hash, loaded)
	}
	c.mu.Unlock()
	select {
	case <-job.done:
		return job.build, job.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *Compiler) run(job *buildJob, source preparedSource, hash string, loaded ManifestSnapshot) {
	defer c.active.Done()
	id := job.key[:16]
	baseURL := c.options.PublicBasePath + strings.TrimRight(source.PublicPath, "/") + "/" + hash + "/" + id
	cache := c.cacheRoot()
	job.build = cache.read(job.key, hash, id, baseURL)
	if job.build == nil {
		job.build, job.err = c.compile(source, loaded, hash, id, baseURL)
		if job.err == nil {
			cache.store(job.key, job.build)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.inflight, job.key)
	var sourceError *CompileError
	if c.options.MemoryEntries > 0 && (job.err == nil || errors.As(job.err, &sourceError)) {
		c.cached[job.key] = c.recent.PushFront(job)
		if c.recent.Len() > c.options.MemoryEntries {
			last := c.recent.Back()
			delete(c.cached, last.Value.(*buildJob).key)
			c.recent.Remove(last)
		}
	}
	close(job.done)
}

type Failure struct {
	Source Source
	Error  error
}

func (c *Compiler) Precompile(ctx context.Context, sources []Source) []Failure {
	var failures []Failure
	for _, source := range sources {
		if _, err := c.Compile(ctx, source); err != nil {
			failures = append(failures, Failure{source, err})
		}
	}
	return failures
}

// Close waits for current builds and removes any private fallback directory.
func (c *Compiler) Close() {
	c.waitClose.Do(func() {
		c.mu.Lock()
		c.closed = true
		started := c.started
		c.mu.Unlock()
		c.active.Wait()
		if started {
			if cache := c.cacheRoot(); cache.temporary {
				_ = os.RemoveAll(cache.path)
			}
		}
		c.mu.Lock()
		clear(c.cached)
		c.recent.Init()
		c.mu.Unlock()
	})
}

type preparedSource struct {
	Source
	componentsDir string
	stylesheet    string
	assets        map[string]string
}

func prepareSource(source Source) (preparedSource, error) {
	prepared := preparedSource{Source: source, componentsDir: strings.TrimRight(source.ComponentsDir, "/"), stylesheet: "styles.css"}
	if source.ComponentsDir == "" {
		prepared.componentsDir = "components/ui"
	}
	if source.Stylesheet != nil {
		prepared.stylesheet = *source.Stylesheet
	}
	publicPath := strings.TrimRight(source.PublicPath, "/")
	if strings.HasPrefix(source.PublicPath, "//") || (publicPath != "" && (!strings.HasPrefix(publicPath, "/") || !safePath(publicPath[1:]))) {
		return prepared, fmt.Errorf("invalid runtime module public path %q", source.PublicPath)
	}
	if !safePath(prepared.componentsDir) {
		return prepared, fmt.Errorf("invalid runtime module components directory %q", prepared.componentsDir)
	}
	if prepared.stylesheet != "" && (!safePath(prepared.stylesheet) || path.Ext(prepared.stylesheet) != ".css") {
		return prepared, fmt.Errorf("invalid runtime module stylesheet %q", prepared.stylesheet)
	}
	if source.Bundle != nil {
		if !filepath.IsAbs(source.Bundle.ResolveDir) {
			return prepared, fmt.Errorf("runtime module bundle directory must be absolute")
		}
		for _, name := range source.Bundle.Packages {
			if !packageName.MatchString(name) {
				return prepared, fmt.Errorf("invalid runtime module bundle package %q", name)
			}
		}
	}
	for name := range source.Files {
		if !safePath(name) {
			return prepared, &CompileError{[]Problem{{File: &name, Message: "The file path is not a relative source path."}}}
		}
	}
	if source.AssetURL != nil {
		prepared.assets = make(map[string]string)
		for _, name := range slices.Sorted(maps.Keys(source.Files)) {
			if _, code := loaders[path.Ext(name)]; code {
				continue
			}
			if url := source.AssetURL(name); url != "" {
				prepared.assets[name] = url
			}
		}
	}
	return prepared, nil
}
