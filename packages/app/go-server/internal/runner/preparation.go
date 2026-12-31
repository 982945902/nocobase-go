package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"nocobase.local/server/internal/jsjson"
)

type preparation struct {
	dir, prompt, hash string
}

func preparationHash(dir, prompt string) (string, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	h := sha256.New()
	h.Write(jsjson.AppendString(nil, prompt))
	var header [96]byte
	for _, name := range [...]string{"pnpm-lock.yaml", "package-lock.json", "yarn.lock", "bun.lock", "bun.lockb", "npm-shrinkwrap.json", "deno.lock", "Cargo.lock", "Gemfile.lock", "poetry.lock", "uv.lock", "Pipfile.lock", "composer.lock", "go.sum"} {
		prefix := append(jsjson.AppendString(append(header[:0], '['), name), ',')
		info, err := root.Stat(name)
		if errors.Is(err, os.ErrNotExist) {
			h.Write(append(prefix, "null]"...))
			continue
		}
		if err != nil {
			return "", err
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("invalid lockfile %s", name)
		}
		f, err := root.Open(name)
		if err != nil {
			return "", err
		}
		h.Write(append(strconv.AppendInt(prefix, info.Size(), 10), ']'))
		n, err := io.CopyN(h, f, info.Size())
		current, statErr := f.Stat()
		if err = errors.Join(err, statErr, f.Close()); err != nil {
			return "", err
		}
		if !os.SameFile(info, current) || n != current.Size() || !current.ModTime().Equal(info.ModTime()) {
			return "", fmt.Errorf("lockfile %s changed during preparation", name)
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (s Store) preparationPath(dir string) string {
	return filepath.Join(s.Home, "preparation", fmt.Sprintf("%x.json", sha256.Sum256([]byte(dir))))
}

func (w *workspace) trackPreparation(dir, prompt string) error {
	if strings.TrimSpace(prompt) == "" {
		prompt = ""
	}
	hash, err := preparationHash(dir, prompt)
	if err != nil {
		return err
	}
	var record struct {
		Hash string `json:"hash"`
	}
	if readJSON(w.store.preparationPath(dir), &record) != nil || record.Hash != hash {
		w.pending = append(w.pending, preparation{dir, prompt, hash})
	}
	return nil
}

func (s Store) confirmPreparation(pending []preparation) error {
	for _, p := range pending {
		resolved, err := filepath.EvalSymlinks(p.dir)
		if err != nil {
			return err
		}
		if resolved != p.dir {
			continue
		}
		hash, err := preparationHash(p.dir, p.prompt)
		if err != nil {
			return err
		}
		if hash == p.hash {
			if err := writeJSON(s.preparationPath(p.dir), fields{"hash": hash}); err != nil {
				return err
			}
		}
	}
	return nil
}
