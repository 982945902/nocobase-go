package runtimemodules

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const Directory = "runtime-modules"

type SharedModule struct {
	Shim    string   `json:"shim"`
	Exports []string `json:"exports"`
}

type Manifest struct {
	Version     int                     `json:"version"`
	Modules     map[string]SharedModule `json:"modules"`
	Theme       *string                 `json:"theme"`
	ThemeDigest *string                 `json:"themeDigest,omitempty"`
	Types       string                  `json:"types"`
}

// ManifestSource returns one coherent view of the trusted client build. A nil
// manifest means the application was built without runtime modules.
type ManifestSource interface {
	Load(context.Context) (ManifestSnapshot, error)
}

type ManifestSnapshot struct {
	Manifest *Manifest
	Digest   string
	Theme    string
}

type manifestSourceFunc func(context.Context) (ManifestSnapshot, error)

func (f manifestSourceFunc) Load(ctx context.Context) (ManifestSnapshot, error) { return f(ctx) }

// DirectoryManifestSource snapshots the manifest and its theme on first use.
func DirectoryManifestSource(directory string) ManifestSource {
	load := sync.OnceValues(func() (ManifestSnapshot, error) {
		root, err := os.OpenRoot(directory)
		if os.IsNotExist(err) {
			return ManifestSnapshot{}, nil
		}
		if err != nil {
			return ManifestSnapshot{}, err
		}
		defer root.Close()
		return loadManifest(root.ReadFile)
	})
	return manifestSourceFunc(func(context.Context) (ManifestSnapshot, error) { return load() })
}

// ViteManifestSource reloads the manifest and theme from an administratively
// configured development server. baseURL names its runtime-modules directory.
func ViteManifestSource(baseURL string) ManifestSource {
	return manifestSourceFunc(func(ctx context.Context) (ManifestSnapshot, error) {
		base, err := url.Parse(strings.TrimRight(baseURL, "/") + "/")
		if err != nil || base.Host == "" || base.User != nil || (base.Scheme != "http" && base.Scheme != "https") || base.RawQuery != "" || base.Fragment != "" {
			return ManifestSnapshot{}, fmt.Errorf("invalid runtime module Vite URL")
		}
		return loadManifest(func(file string) ([]byte, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, base.JoinPath(file).String(), nil)
			if err != nil {
				return nil, err
			}
			res, err := viteClient.Do(req)
			if err != nil {
				return nil, err
			}
			defer res.Body.Close()
			if res.StatusCode != http.StatusOK {
				return nil, fs.ErrNotExist
			}
			const limit = 8 << 20
			data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
			if len(data) > limit {
				return nil, fmt.Errorf("runtime module manifest resource exceeds %d bytes", limit)
			}
			return data, err
		})
	})
}

var viteClient = &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func loadManifest(read func(string) ([]byte, error)) (ManifestSnapshot, error) {
	data, err := read("manifest.json")
	if os.IsNotExist(err) {
		return ManifestSnapshot{}, nil
	}
	if err != nil {
		return ManifestSnapshot{}, err
	}
	var manifest Manifest
	if json.Unmarshal(data, &manifest) != nil || manifest.Version != 1 || manifest.Modules == nil {
		return ManifestSnapshot{}, nil
	}
	for _, module := range manifest.Modules {
		if !safePath(module.Shim) {
			return ManifestSnapshot{}, nil
		}
	}
	if manifest.Types != "" && !safePath(manifest.Types) {
		return ManifestSnapshot{}, nil
	}
	snapshot := ManifestSnapshot{Manifest: &manifest, Digest: digest(data)[:16]}
	if manifest.Theme != nil && *manifest.Theme != "" {
		if !safePath(*manifest.Theme) {
			return ManifestSnapshot{}, nil
		}
		theme, err := read(*manifest.Theme)
		if err != nil && !os.IsNotExist(err) {
			return ManifestSnapshot{}, err
		}
		snapshot.Theme = string(theme)
	}
	return snapshot, nil
}

func safePath(file string) bool {
	return file != "." && fs.ValidPath(file) && !strings.ContainsAny(file, "\\\x00%#?\r\n")
}

func urlPath(file string) string {
	return (&url.URL{Path: file}).EscapedPath()
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
