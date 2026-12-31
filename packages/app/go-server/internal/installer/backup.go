package installer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"nocobase.local/server/internal/backup"
	"nocobase.local/server/internal/config"
)

func readJSON(path string, out any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}
func fail(code string, exit int, err error) error { return failure(code, exit, "%v", err) }

func copyFile(source, dest string, mode fs.FileMode) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", source)
	}
	out, err := os.CreateTemp(filepath.Dir(dest), ".installer-copy-")
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Chmod(mode)
	}
	if err == nil {
		err = out.Sync()
	}
	if err = errors.Join(err, out.Close()); err != nil {
		return err
	}
	return os.Rename(out.Name(), dest)
}

type databaseInventory struct {
	SQLite   []string
	External []string
}

func inventory(l layout, id string, env map[string]string) (databaseInventory, error) {
	cfg, err := config.Load(config.Options{Root: l.release(id), Env: env})
	if err != nil {
		return databaseInventory{}, fail("CONFIG_CHECK_FAILED", 2, err)
	}
	var db databaseInventory
	for name, conn := range cfg.Database.Connections {
		dialect, _ := conn["dialect"].(string)
		if dialect != "sqlite" {
			db.External = append(db.External, name)
			continue
		}
		filename, _ := conn["filename"].(string)
		if field, ok := conn["database"].(string); ok {
			filename = field
		}
		if filename == ":memory:" {
			continue
		}
		if filename == "" {
			return db, fmt.Errorf("SQLite connection %q does not define a filename", name)
		}
		if !filepath.IsAbs(filename) {
			filename = filepath.Join(cfg.Paths.Storage, filename)
		}
		filename = filepath.Clean(filename)
		if !slices.Contains(db.SQLite, filename) {
			db.SQLite = append(db.SQLite, filename)
		}
	}
	slices.Sort(db.SQLite)
	slices.Sort(db.External)
	return db, nil
}

var sqliteSuffixes = []string{"", "-wal", "-shm", "-journal"}

type backupFile struct {
	Database string   `json:"database"`
	Present  []string `json:"present"`
}
type backupManifest struct {
	Version  int          `json:"version"`
	SQLite   []backupFile `json:"sqlite"`
	External []string     `json:"external,omitempty"`
}

func snapshot(ctx context.Context, l layout, from, to string, db databaseInventory) (_ string, err error) {
	release, err := backup.EnterStoppedApplication(ctx, l.path("storage"))
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, release()) }()
	dir, err := os.MkdirTemp(l.path("backups"), ".staging-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	b := backupManifest{Version: 1, External: db.External}
	for _, name := range []string{"config.yml", "app.env"} {
		if err = copyFile(l.path(name), filepath.Join(dir, name), 0600); err != nil {
			return "", err
		}
	}
	for i, file := range db.SQLite {
		item := backupFile{Database: file}
		for _, suffix := range sqliteSuffixes {
			src := file + suffix
			info, e := os.Lstat(src)
			if errors.Is(e, fs.ErrNotExist) {
				continue
			}
			if e != nil {
				return "", e
			}
			if !info.Mode().IsRegular() {
				return "", fmt.Errorf("database member %s must be a regular file", src)
			}
			if err = copyFile(src, filepath.Join(dir, fmt.Sprintf("%d%s", i, suffix)), 0600); err != nil {
				return "", err
			}
			item.Present = append(item.Present, suffix)
		}
		b.SQLite = append(b.SQLite, item)
	}
	if err = writeJSON(filepath.Join(dir, "manifest.json"), b); err != nil {
		return "", err
	}
	ref := filepath.Join("backups", time.Now().UTC().Format("20060102T150405.000000000Z")+"_"+from+"_to_"+to)
	if err = os.Rename(dir, l.path(ref)); err != nil {
		return "", err
	}
	return ref, nil
}
func restore(ctx context.Context, l layout, ref string) (_ bool, err error) {
	release, err := backup.EnterStoppedApplication(ctx, l.path("storage"))
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, release()) }()
	dir, err := backupPath(l, ref)
	if err != nil {
		return false, err
	}
	var b backupManifest
	if err = readJSON(filepath.Join(dir, "manifest.json"), &b); err != nil {
		return false, err
	}
	if b.Version != 1 {
		return false, fmt.Errorf("unsupported SQLite backup manifest version %d", b.Version)
	}
	seen := make(map[string]bool, len(b.SQLite))
	for i, item := range b.SQLite {
		if !filepath.IsAbs(item.Database) || filepath.Clean(item.Database) != item.Database || seen[item.Database] {
			return false, fmt.Errorf("invalid database path in backup %s", ref)
		}
		seen[item.Database] = true
		for _, suffix := range item.Present {
			if !slices.Contains(sqliteSuffixes, suffix) {
				return false, fmt.Errorf("invalid journal suffix in backup %s", ref)
			}
			info, err := os.Lstat(filepath.Join(dir, fmt.Sprintf("%d%s", i, suffix)))
			if err != nil {
				return false, err
			}
			if !info.Mode().IsRegular() {
				return false, fmt.Errorf("invalid backup file for %s", item.Database)
			}
		}
	}
	for i, item := range b.SQLite {
		for _, suffix := range sqliteSuffixes {
			dest := item.Database + suffix
			if slices.Contains(item.Present, suffix) {
				if err = os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
					return false, err
				}
				if err = copyFile(filepath.Join(dir, fmt.Sprintf("%d%s", i, suffix)), dest, 0600); err != nil {
					return false, err
				}
			} else if err = os.Remove(dest); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return false, err
			}
		}
	}
	return len(b.SQLite) > 0, nil
}

func validateLayoutEnv(l layout, env map[string]string) error {
	for key, file := range map[string]string{"APP_CONFIG_FILE": "config.yml", "APP_STORAGE_DIR": "storage"} {
		path := env[key]
		if path == "" || filepath.Clean(path) != l.path(file) {
			return fmt.Errorf("%s must point to shared %s", key, file)
		}
	}
	if strings.ContainsRune(l.root, '\n') {
		return fmt.Errorf("installation path must not contain line breaks")
	}
	return nil
}
