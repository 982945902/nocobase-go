package online

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"mvdan.cc/sh/v3/interp"
)

const scratchBytes = 1 << 20
const scratchEntries = 512

type virtualFS struct {
	mu      sync.Mutex
	entries map[string]*virtualEntry
	bytes   int
	files   int
}

type virtualEntry struct {
	name string
	data []byte
	dir  bool
	mode fs.FileMode
}

func newVirtualFS() *virtualFS {
	v := &virtualFS{entries: make(map[string]*virtualEntry)}
	v.add("/", true, nil)
	v.add("/tmp", true, nil)
	v.add("/skills", true, nil)
	return v
}

func (v *virtualFS) add(name string, dir bool, data []byte) *virtualEntry {
	mode := fs.FileMode(0444)
	if writable(name) || name == "/tmp" {
		mode = 0600
	}
	if dir {
		mode |= fs.ModeDir | 0111
	}
	entry := &virtualEntry{name: path.Base(name), data: data, dir: dir, mode: mode}
	v.entries[name] = entry
	return entry
}

func (e virtualEntry) Name() string               { return e.name }
func (e virtualEntry) Size() int64                { return int64(len(e.data)) }
func (e virtualEntry) Mode() fs.FileMode          { return e.mode }
func (e virtualEntry) Type() fs.FileMode          { return e.mode.Type() }
func (e virtualEntry) ModTime() time.Time         { return time.Time{} }
func (e virtualEntry) IsDir() bool                { return e.dir }
func (e virtualEntry) Sys() any                   { return nil }
func (e virtualEntry) Info() (fs.FileInfo, error) { return e, nil }

func virtualPath(ctx context.Context, name string) (string, error) {
	if len(name) > 4096 || strings.ContainsAny(name, "\x00\\") {
		return "", fs.ErrInvalid
	}
	if !path.IsAbs(name) {
		name = path.Join(interp.HandlerCtx(ctx).Dir, name)
	}
	return path.Clean(name), nil
}

func writable(name string) bool { return strings.HasPrefix(name, "/tmp/") }

func (v *virtualFS) stat(ctx context.Context, name string, _ bool) (fs.FileInfo, error) {
	name, err := virtualPath(ctx, name)
	if err != nil {
		return nil, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if e := v.entries[name]; e != nil {
		return *e, nil
	}
	return nil, fs.ErrNotExist
}

func (v *virtualFS) dir(ctx context.Context, name string) ([]fs.DirEntry, error) {
	name, err := virtualPath(ctx, name)
	if err != nil {
		return nil, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if e := v.entries[name]; e == nil || !e.dir {
		return nil, fs.ErrNotExist
	}
	var entries []fs.DirEntry
	for entry, info := range v.entries {
		if entry != name && path.Dir(entry) == name {
			entries = append(entries, *info)
		}
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return entries, nil
}

func (v *virtualFS) access(ctx context.Context, name string, mode interp.AccessMode) error {
	info, err := v.stat(ctx, name, true)
	if err != nil {
		return err
	}
	if mode&interp.AccessWrite != 0 && info.Mode()&0200 == 0 || mode&interp.AccessExec != 0 && !info.IsDir() {
		return fs.ErrPermission
	}
	return nil
}

func (v *virtualFS) open(ctx context.Context, name string, flags int, _ fs.FileMode) (io.ReadWriteCloser, error) {
	name, err := virtualPath(ctx, name)
	if err != nil {
		return nil, err
	}
	write := flags&(os.O_WRONLY|os.O_RDWR) != 0
	if name == "/dev/null" {
		return &nullFile{}, nil
	}
	if flags&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC) != 0 && !writable(name) {
		return nil, fs.ErrPermission
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	entry := v.entries[name]
	if entry == nil {
		if flags&os.O_CREATE == 0 {
			return nil, fs.ErrNotExist
		}
		if parent := v.entries[path.Dir(name)]; parent == nil || !parent.dir {
			return nil, fs.ErrNotExist
		}
		if v.files == scratchEntries {
			return nil, errors.New("sandbox file limit reached")
		}
		v.files++
		entry = v.add(name, false, nil)
	} else if flags&os.O_EXCL != 0 {
		return nil, fs.ErrExist
	}
	if entry.dir {
		return nil, fs.ErrInvalid
	}
	if flags&os.O_TRUNC != 0 {
		v.bytes -= len(entry.data)
		entry.data = nil
	}
	return &virtualFile{fs: v, entry: entry, read: flags&os.O_WRONLY == 0, write: write, append: flags&os.O_APPEND != 0}, nil
}

type nullFile struct{}

func (*nullFile) Read([]byte) (int, error)    { return 0, io.EOF }
func (*nullFile) Write(p []byte) (int, error) { return len(p), nil }
func (*nullFile) Close() error                { return nil }

type virtualFile struct {
	fs                  *virtualFS
	entry               *virtualEntry
	off                 int
	read, write, append bool
}

func (f *virtualFile) Read(p []byte) (int, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if !f.read {
		return 0, fs.ErrPermission
	}
	if f.off >= len(f.entry.data) {
		return 0, io.EOF
	}
	n := copy(p, f.entry.data[f.off:])
	f.off += n
	return n, nil
}

func (f *virtualFile) Write(p []byte) (int, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if !f.write {
		return 0, fs.ErrPermission
	}
	if f.append {
		f.off = len(f.entry.data)
	}
	if end := f.off + len(p); end > len(f.entry.data) {
		delta := end - len(f.entry.data)
		if delta > scratchBytes-f.fs.bytes {
			return 0, errors.New("sandbox scratch limit reached")
		}
		f.entry.data = append(f.entry.data, make([]byte, delta)...)
		f.fs.bytes += delta
	}
	copy(f.entry.data[f.off:], p)
	f.off += len(p)
	return len(p), nil
}

func (*virtualFile) Close() error { return nil }

func (v *virtualFS) mkdir(ctx context.Context, name string, parents bool) error {
	name, err := virtualPath(ctx, name)
	if err != nil {
		return err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.mkdirLocked(name, parents)
}

func (v *virtualFS) mkdirLocked(name string, parents bool) error {
	if entry := v.entries[name]; entry != nil {
		if parents && entry.dir {
			return nil
		}
		return fs.ErrExist
	}
	if !writable(name) {
		return fs.ErrPermission
	}
	if parent := v.entries[path.Dir(name)]; parent == nil || !parent.dir {
		if !parents {
			return fs.ErrNotExist
		}
		if err := v.mkdirLocked(path.Dir(name), true); err != nil {
			return err
		}
	}
	if v.files == scratchEntries {
		return errors.New("sandbox file limit reached")
	}
	v.files++
	v.add(name, true, nil)
	return nil
}
