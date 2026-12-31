package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

type resolvedDisk struct {
	config    Disk
	root      string
	protected []string
}

func resolveDisks(target Target, extra []string) (map[string]resolvedDisk, error) {
	result := make(map[string]resolvedDisk)
	roots := make(map[string]bool)
	for _, disk := range target.Disks {
		if disk.Driver != "fs" {
			continue
		}
		root, err := canonical(disk.Root)
		if err != nil {
			return nil, err
		}
		if roots[root] {
			return nil, problem("BACKUP_INVALID_TARGET", "Two file disks resolve to the same root directory.")
		}
		roots[root] = true
		result[disk.Name] = resolvedDisk{config: disk, root: root}
	}
	absolute := append(slices.Clone(target.SkipPaths), extra...)
	for _, c := range target.Connections {
		if c.Dialect == "sqlite" && c.Filename != ":memory:" {
			for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
				absolute = append(absolute, c.Filename+suffix)
			}
		}
	}
	for i, name := range absolute {
		resolved, err := canonical(name)
		if err != nil {
			return nil, err
		}
		absolute[i] = resolved
	}
	for name, disk := range result {
		skips := make(map[string]bool)
		for _, file := range absolute {
			if rel, ok := relativeBelow(disk.root, file); ok {
				skips[rel] = true
			}
		}
		for root := range roots {
			if root != disk.root {
				if rel, ok := relativeBelow(disk.root, root); ok {
					skips[rel] = true
				}
			}
		}
		for _, exclude := range disk.config.ExcludePaths {
			if !safePath(exclude) {
				return nil, problem("BACKUP_UNSAFE_PATH", "A disk exclusion contains an unsafe path.")
			}
			resolved, err := canonical(filepath.Join(disk.root, exclude))
			if err != nil {
				return nil, err
			}
			rel, ok := relativeBelow(disk.root, resolved)
			if !ok || rel == "." {
				return nil, problem("BACKUP_UNSAFE_PATH", "A disk exclusion must resolve beneath its filesystem disk root.")
			}
			skips[exclude], skips[rel] = true, true
		}
		if skips["."] {
			return nil, problem("BACKUP_INVALID_TARGET", "An excluded path is a filesystem disk root.")
		}
		disk.protected = sortedKeys(skips)
		result[name] = disk
	}
	return result, nil
}

func sortedKeys[T any](items map[string]T) []string {
	keys := make([]string, 0, len(items))
	for name := range items {
		keys = append(keys, name)
	}
	slices.Sort(keys)
	return keys
}

func captureDisk(ctx context.Context, disk resolvedDisk, payload string) (*FileInventory, []Entry, error) {
	skipped := make(map[string]bool, len(disk.protected))
	for _, name := range disk.protected {
		skipped[name] = true
	}
	var entries []Entry
	var total int64
	var walk func(*os.File, string) error
	walk = func(dir *os.File, prefix string) error {
		children, err := dir.ReadDir(-1)
		if err != nil {
			return err
		}
		slices.SortFunc(children, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
		for _, child := range children {
			if err := ctx.Err(); err != nil {
				return err
			}
			key := child.Name()
			if prefix != "" {
				key = prefix + "/" + key
			}
			if !safePath(key) {
				return problem("BACKUP_UNSAFE_PATH", "A disk contains an unsafe file path.")
			}
			if internalPath(child.Name()) || child.Type()&fs.ModeSymlink != 0 {
				skipped[key] = true
				continue
			}
			if slices.ContainsFunc(disk.protected, func(path string) bool { return beneath(path, key) }) {
				continue
			}
			if !child.IsDir() && !child.Type().IsRegular() {
				skipped[key] = true
				continue
			}
			flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK
			if child.IsDir() {
				flags |= unix.O_DIRECTORY
			}
			fd, err := unix.Openat(int(dir.Fd()), child.Name(), flags, 0)
			if errors.Is(err, fs.ErrNotExist) {
				return problem("BACKUP_DISK_CHANGED", "A Drive file disappeared during capture.")
			}
			if err != nil {
				return err
			}
			source := os.NewFile(uintptr(fd), key)
			if child.IsDir() {
				err = walk(source, key)
			} else {
				path := "files/" + disk.config.Name + "/" + key
				var entry Entry
				entry, err = copyDiskFile(ctx, source, payload, path)
				if err == nil {
					entries = append(entries, entry)
					total += entry.Size
				}
			}
			source.Close()
			if err != nil {
				return err
			}
		}
		return nil
	}
	fd, err := unix.Open(disk.root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err == nil {
		root := os.NewFile(uintptr(fd), disk.root)
		err = walk(root, "")
		root.Close()
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, err
	}
	return &FileInventory{Count: len(entries), Size: total, SkippedPaths: sortedKeys(skipped)}, entries, nil
}

func copyDiskFile(ctx context.Context, source *os.File, dir, path string) (Entry, error) {
	info, err := source.Stat()
	if err != nil {
		return Entry{}, err
	}
	if !info.Mode().IsRegular() {
		return Entry{}, problem("BACKUP_UNSAFE_PATH", "A disk entry is no longer a regular file.")
	}
	destination := filepath.Join(dir, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
		return Entry{}, err
	}
	out, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return Entry{}, err
	}
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(out, hash), cancelReader{ctx, source})
	if err = errors.Join(err, out.Close()); err != nil {
		return Entry{}, err
	}
	current, err := source.Stat()
	if err != nil {
		return Entry{}, err
	}
	if size != info.Size() || size != current.Size() || !current.ModTime().Equal(info.ModTime()) {
		return Entry{}, problem("BACKUP_FILE_CHANGED", "A local Drive file was modified while backup was reading it.")
	}
	return Entry{Path: path, Size: size, SHA256: hex.EncodeToString(hash.Sum(nil))}, nil
}

type diskMove struct{ from, to string }
type diskStage struct {
	root, dir string
	created   bool
	moves     []diskMove
	applied   int
}

func stageDisk(ctx context.Context, disk resolvedDisk, archive DiskManifest, payload string) (stage *diskStage, err error) {
	info, err := os.Lstat(disk.root)
	created := errors.Is(err, fs.ErrNotExist)
	if err != nil && !created {
		return nil, err
	}
	if !created && !info.IsDir() {
		return nil, problem("RESTORE_DISK_PATH_CONFLICT", "A filesystem disk root must be a directory.")
	}
	if created {
		if err := os.MkdirAll(disk.root, 0700); err != nil {
			return nil, err
		}
	}
	dir, err := os.MkdirTemp(disk.root, ".nocobase-restore-")
	if err != nil {
		if created {
			_ = os.Remove(disk.root)
		}
		return nil, err
	}
	work := &diskStage{root: disk.root, dir: dir, created: created}
	defer func() {
		if err != nil {
			work.discard(false)
		}
	}()
	incoming, previous := filepath.Join(dir, "incoming"), filepath.Join(dir, "previous")
	if err := os.Mkdir(previous, 0700); err != nil {
		return nil, err
	}
	if err := copyTree(ctx, payload, incoming); err != nil {
		return nil, err
	}
	protected := append(slices.Clone(disk.protected), archive.SkippedPaths...)
	if err := work.plan(ctx, "", incoming, disk.root, previous, protected, false); err != nil {
		return nil, err
	}
	return work, nil
}

func copyTree(ctx context.Context, source, destination string) error {
	err := filepath.WalkDir(source, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		key, _ := filepath.Rel(source, path)
		to := filepath.Join(destination, key)
		if d.IsDir() {
			return os.Mkdir(to, 0700)
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
		out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, cancelReader{ctx, file})
		return errors.Join(err, out.Close())
	})
	if errors.Is(err, fs.ErrNotExist) {
		if _, statErr := os.Lstat(source); errors.Is(statErr, fs.ErrNotExist) {
			return nil
		}
	}
	return err
}

func children(dir string) (map[string]bool, error) {
	result := make(map[string]bool)
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return result, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, problem("RESTORE_DISK_PATH_CONFLICT", "A protected path has a non-directory parent.")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		result[entry.Name()] = true
	}
	return result, nil
}

func (d *diskStage) plan(ctx context.Context, prefix, source, target, saved string, protected []string, validateOnly bool) error {
	incoming, err := children(source)
	if err != nil {
		return err
	}
	current, err := children(target)
	if err != nil {
		return err
	}
	all := make(map[string]bool, len(incoming)+len(current))
	for name := range incoming {
		all[name] = true
	}
	for name := range current {
		all[name] = true
	}
	for _, name := range sortedKeys(all) {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := name
		if prefix != "" {
			key = prefix + "/" + name
		}
		if internalPath(name) || slices.ContainsFunc(protected, func(path string) bool { return beneath(path, key) }) {
			if incoming[name] {
				return problem("RESTORE_PROTECTED_PATH", "Backup disk data would overwrite protected path %q.", key)
			}
			continue
		}
		from, to, old := filepath.Join(source, name), filepath.Join(target, name), filepath.Join(saved, name)
		if slices.ContainsFunc(protected, func(path string) bool { return beneath(key, path) }) {
			if !validateOnly && current[name] {
				if err := os.Mkdir(old, 0700); err != nil {
					return err
				}
			}
			if err := d.plan(ctx, key, from, to, old, protected, validateOnly || !current[name]); err != nil {
				return err
			}
			if !validateOnly && !current[name] && incoming[name] {
				d.moves = append(d.moves, diskMove{from, to})
			}
			continue
		}
		if validateOnly {
			continue
		}
		if current[name] {
			d.moves = append(d.moves, diskMove{to, old})
		}
		if incoming[name] {
			d.moves = append(d.moves, diskMove{from, to})
		}
	}
	return nil
}

func (d *diskStage) apply(ctx context.Context) error {
	for _, move := range d.moves {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := os.Rename(move.from, move.to); err != nil {
			return err
		}
		d.applied++
	}
	return nil
}
func (d *diskStage) undo() error {
	for i := d.applied - 1; i >= 0; i-- {
		move := d.moves[i]
		if err := os.Rename(move.to, move.from); err != nil {
			return err
		}
	}
	return nil
}
func (d *diskStage) discard(success bool) {
	_ = os.RemoveAll(d.dir)
	if d.created && !success {
		_ = os.Remove(d.root)
	}
}

func localFileExists(disk resolvedDisk, key string) (bool, error) {
	if !safeDrivePath(key) {
		return false, problem("BACKUP_UNSAFE_PATH", "A referenced file contains an unsafe path.")
	}
	root, err := os.OpenRoot(disk.root)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer root.Close()
	path := ""
	for _, part := range strings.Split(key, "/") {
		path = filepath.Join(path, part)
		info, err := root.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return false, nil
		}
		if path == key {
			return info.Mode().IsRegular(), nil
		}
	}
	return false, nil
}
