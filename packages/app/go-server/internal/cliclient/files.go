package cliclient

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

func accepts(patterns []string, file string) bool {
	if len(patterns) == 0 {
		return true
	}
	for _, pattern := range patterns {
		if !strings.HasPrefix(pattern, ".") || strings.HasSuffix(strings.ToLower(file), strings.ToLower(pattern)) {
			return true
		}
	}
	return false
}

func (c *client) getFile(name string, limit *int64, patterns []string) (localFile, *failure) {
	full := c.localPath(name)
	info, err := os.Stat(full)
	if err != nil || !info.Mode().IsRegular() {
		return localFile{}, usage("%s is not a file.", name)
	}
	if limit != nil && info.Size() > *limit {
		return localFile{}, usage("%s is larger than %d bytes.", name, *limit)
	}
	if !accepts(patterns, name) {
		return localFile{}, usage("%s is not one of %s.", name, strings.Join(patterns, ", "))
	}
	return localFile{path: full, name: filepath.Base(full), size: info.Size()}, nil
}

func (c *client) changedFiles(spec *changedSpec, flag string) ([]localFile, *failure) {
	if !filepath.IsLocal(spec.Dir) || !filepath.IsLocal(spec.Manifest) {
		return nil, usage("--%s: invalid changed-files manifest path.", flag)
	}
	var root string
	for dir := c.Cwd; dir != ""; dir = filepath.Dir(dir) {
		candidate := filepath.Join(dir, spec.Dir)
		if info, err := os.Lstat(candidate); err == nil && info.IsDir() {
			root = candidate
			break
		}
		if filepath.Dir(dir) == dir {
			break
		}
	}
	if root == "" {
		return nil, usage("--%s: no %s directory here or above; this run has none.", flag, spec.Dir)
	}
	opened, err := os.OpenRoot(root)
	if err != nil {
		return nil, usage("--%s: cannot read %s.", flag, spec.Dir)
	}
	defer opened.Close()
	var manifest []struct{ Path, Hash string }
	data, err := opened.ReadFile(spec.Manifest)
	if err != nil || json.Unmarshal(data, &manifest) != nil || manifest == nil {
		return nil, usage("--%s: cannot read %s.", flag, filepath.Join(spec.Dir, spec.Manifest))
	}
	listed := make(map[string]string, len(manifest))
	for _, entry := range manifest {
		listed[entry.Path] = entry.Hash
	}
	var files []localFile
	var validation *failure
	err = fs.WalkDir(opened.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == "." {
			return err
		}
		if strings.HasPrefix(entry.Name(), ".") {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() || !accepts(spec.Accept, path) {
			return nil
		}
		file, err := opened.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
		hash := sha256.New()
		size, err := io.Copy(hash, file)
		if err != nil {
			return err
		}
		if listed[path] == hex.EncodeToString(hash.Sum(nil)) {
			return nil
		}
		if size > spec.MaxBytes {
			validation = usage("%s is larger than %d bytes.", filepath.Join(spec.Dir, path), spec.MaxBytes)
			return fs.SkipAll
		}
		files = append(files, localFile{path: filepath.Join(root, path), name: path, size: size})
		return nil
	})
	if validation != nil {
		return nil, validation
	}
	if err != nil {
		return nil, usage("--%s: cannot list %s: %v.", flag, spec.Dir, err)
	}
	if len(files) == 0 {
		return nil, usage("--%s: nothing changed in %s.", flag, spec.Dir)
	}
	if len(files) > spec.MaxFiles {
		return nil, usage("--%s: %d files changed in %s; send at most %d at once.", flag, len(files), spec.Dir, spec.MaxFiles)
	}
	return files, nil
}

func saveDownload(res *http.Response, cwd, out string) (answer, *failure) {
	_, fields, _ := mime.ParseMediaType(res.Header.Get("Content-Disposition"))
	name := strings.ReplaceAll(fields["filename"], "\\", "/")
	if _, last, ok := strings.Cut(name, "/"); ok {
		name = filepath.Base(last)
	}
	name = strings.TrimSpace(strings.Map(func(ch rune) rune {
		if ch < 32 || ch == 127 {
			return -1
		}
		return ch
	}, name))
	if name == "" || name == "." || name == ".." || !filepath.IsLocal(name) {
		name = "file"
	}
	dir, target := cwd, out
	if out != "" {
		if info, err := os.Stat(out); err == nil && info.IsDir() {
			dir, target = out, ""
		}
	}
	if target != "" {
		dir = filepath.Dir(target)
	}
	tmp, err := os.CreateTemp(dir, ".nocobase-download-*")
	if err != nil {
		return answer{}, downloadFailure(name, err)
	}
	defer os.Remove(tmp.Name())
	size, err := io.Copy(tmp, res.Body)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return answer{}, downloadFailure(name, err)
	}
	if target != "" {
		err = os.Rename(tmp.Name(), target)
	} else {
		target = filepath.Join(dir, name)
		ext := filepath.Ext(name)
		for n := 2; ; n++ {
			err = os.Link(tmp.Name(), target)
			if !os.IsExist(err) {
				break
			}
			target = filepath.Join(dir, fmt.Sprintf("%s (%d)%s", strings.TrimSuffix(name, ext), n, ext))
		}
	}
	if err != nil {
		return answer{}, downloadFailure(name, err)
	}
	media, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if media == "" {
		media = "application/octet-stream"
	}
	return answer{Data: map[string]any{"path": target, "filename": name, "mimeType": media, "size": size}, Meta: map[string]any{"message": fmt.Sprintf("Saved %s (%d bytes) to %s.", name, size, target)}}, nil
}

func downloadFailure(name string, err error) *failure {
	return fail("DOWNLOAD_FAILED", fmt.Sprintf("Could not save %s: %v", name, err), exitGeneral)
}
