package distribution

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"nocobase.local/server/internal/cliclient"
)

// StageProduct publishes a native binary and its packaged skills on the stable channel.
func StageProduct(binary, name, version, target, out string) error {
	if !productName.MatchString(name) || !cliclient.ValidReleaseVersion(version) || !targetName.MatchString(target) {
		return fmt.Errorf("invalid native product, version or target")
	}
	dir := filepath.Join(out, "stable", name)
	if err := os.MkdirAll(filepath.Join(dir, version), 0755); err != nil {
		return err
	}
	input, err := os.Open(binary)
	if err != nil {
		return err
	}
	defer input.Close()
	stat, err := input.Stat()
	if err != nil {
		return err
	}
	path := version + "/" + name + "-v" + version + "-" + target + ".tar.gz"
	output, err := os.CreateTemp(filepath.Join(dir, version), ".product-*")
	if err != nil {
		return err
	}
	defer os.Remove(output.Name())
	defer output.Close()
	hash := sha256.New()
	z := gzip.NewWriter(io.MultiWriter(output, hash))
	tw := tar.NewWriter(z)
	if err := tw.WriteHeader(&tar.Header{Name: name + "/bin/" + name, Mode: 0755, Size: stat.Size()}); err != nil {
		return err
	}
	if _, err = io.Copy(tw, input); err != nil {
		return err
	}
	if filepath.Base(binary) == "nocobase-app" {
		root := filepath.Join(filepath.Dir(binary), "skills")
		if _, err := os.Stat(root); err == nil {
			err = fs.WalkDir(os.DirFS(root), ".", func(rel string, entry fs.DirEntry, err error) error {
				if err != nil || entry.IsDir() {
					return err
				}
				if !entry.Type().IsRegular() {
					return fmt.Errorf("invalid CLI skill file %q", rel)
				}
				f, err := os.Open(filepath.Join(root, rel))
				if err != nil {
					return err
				}
				defer f.Close()
				info, err := f.Stat()
				if err != nil {
					return err
				}
				if err := tw.WriteHeader(&tar.Header{Name: name + "/skills/" + rel, Mode: int64(info.Mode().Perm()), Size: info.Size()}); err != nil {
					return err
				}
				_, err = io.Copy(tw, f)
				return err
			})
			if err != nil {
				return err
			}
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	if err = tw.Close(); err != nil {
		return err
	}
	if err = z.Close(); err != nil {
		return err
	}
	info, err := output.Stat()
	if err != nil {
		return err
	}
	if err := output.Chmod(0644); err != nil {
		return err
	}
	if err := output.Close(); err != nil {
		return err
	}
	if err := os.Rename(output.Name(), filepath.Join(dir, path)); err != nil {
		return err
	}
	manifest := struct {
		Schema   int                      `json:"schema"`
		Product  string                   `json:"product"`
		Bin      string                   `json:"bin"`
		Versions map[string]storedVersion `json:"versions"`
	}{1, name, name, make(map[string]storedVersion)}
	if existing := (assetStore{}).loadProduct(dir, name); existing != nil {
		manifest.Versions = existing.Versions
	}
	v := manifest.Versions[version]
	if v.Targets == nil {
		v.Targets = make(map[string]storedFile)
	}
	v.Targets[target] = storedFile{File: path, SHA256: hex.EncodeToString(hash.Sum(nil)), Size: info.Size()}
	manifest.Versions[version] = v
	data, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	return writeChannelFile(dir, "manifest.json", data)
}

func writeChannelFile(dir, name string, data []byte) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".channel-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Chmod(0644)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, name))
}
