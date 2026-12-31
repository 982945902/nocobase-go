package runtimemodules

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
)

type cacheDirectory struct {
	path      string
	temporary bool
}

func prepareCache(directory string) cacheDirectory {
	if directory == "" {
		return cacheDirectory{}
	}
	if absolute, err := filepath.Abs(directory); err == nil && privateCache(absolute) {
		return cacheDirectory{path: absolute}
	}
	if temporary, err := os.MkdirTemp("", "nocobase-runtime-modules-"); err == nil {
		return cacheDirectory{path: temporary, temporary: true}
	}
	return cacheDirectory{}
}

func (c cacheDirectory) read(key, hash, id, baseURL string) *Build {
	if c.path == "" {
		return nil
	}
	root, err := os.OpenRoot(c.path)
	if err != nil {
		return nil
	}
	defer root.Close()
	file := filepath.Join(key[:2], key+".json")
	info, err := root.Lstat(file)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	data, err := root.ReadFile(file)
	if err != nil {
		return nil
	}
	var build Build
	if json.Unmarshal(data, &build) != nil || build.Hash != hash || build.ID != id || build.BaseURL != baseURL || build.Files == nil || build.Entries == nil || build.Imports == nil {
		return nil
	}
	for path, file := range build.Files {
		if !safePath(path) || file.ContentType != contentType(path) {
			return nil
		}
	}
	return &build
}

func (c cacheDirectory) store(key string, build *Build) {
	if c.path == "" {
		return
	}
	dir := filepath.Join(c.path, key[:2])
	if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		return
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() || info.Mode().Perm() != fs.FileMode(0o700) {
		return
	}
	staging, err := os.CreateTemp(dir, "build-*.tmp")
	if err != nil {
		return
	}
	defer os.Remove(staging.Name())
	written := json.NewEncoder(staging).Encode(build)
	if err := staging.Close(); err != nil || written != nil {
		return
	}
	_ = os.Rename(staging.Name(), filepath.Join(dir, key+".json"))
}
