package drive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/google/uuid"
	"nocobase.local/server/internal/backup/lease"
)

var (
	ErrInvalidKey        = errors.New("invalid Drive key")
	ErrDiskNotFound      = errors.New("Drive disk is not configured")
	ErrDiskUnavailable   = errors.New("Drive disk is unavailable")
	ErrTooLarge          = errors.New("file exceeds the Drive upload limit")
	ErrSizeMismatch      = errors.New("stored file size does not match the uploaded file")
	ErrURLUnavailable    = errors.New("Drive disk cannot generate a storage URL")
	ErrInvalidVisibility = errors.New("invalid Drive object visibility")
)

const stagingPrefix = ".nocobase-backup-upload-"

// Disk stores objects on a filesystem or object storage service. Keys use slash-separated paths.
type Disk struct {
	name, location, visibility, publicURL string
	cloud                                 cloudBackend
	// A stored location must remain below storage/uploads even if symlinks change after startup.
	storageRoot, storedLocation string
	maxFileSizeMb               int64
}

type Metadata struct {
	Size       int64
	ModifiedAt time.Time
	Visibility string
}

func (d *Disk) Name() string         { return d.name }
func (d *Disk) MaxFileSizeMb() int64 { return d.maxFileSizeMb }
func (d *Disk) Remote() bool         { return d.cloud != nil }

func (d *Disk) directoryMode() fs.FileMode {
	if d.visibility == "public" {
		return 0o755
	}
	return 0o750
}

func validKey(key string) bool {
	if key == "" || strings.ContainsAny(key, "\\:") || strings.ContainsFunc(key, unicode.IsControl) {
		return false
	}
	for part := range strings.SplitSeq(key, "/") {
		if part == "" || part == "." || part == ".." || part == ".nocobase-backup" ||
			strings.HasPrefix(part, stagingPrefix) || strings.HasPrefix(part, ".nocobase-restore-") {
			return false
		}
	}
	return true
}

func (d *Disk) root(create bool) (*os.Root, error) {
	if d.storedLocation != "" {
		if create {
			if err := os.MkdirAll(d.storageRoot, 0o750); err != nil {
				return nil, err
			}
		}
		storage, err := os.OpenRoot(d.storageRoot)
		if err != nil {
			return nil, err
		}
		defer storage.Close()
		// The uploads directory itself may not be a link to a sibling under storage.
		if create {
			if err := storage.Mkdir("uploads", d.directoryMode()); err != nil && !errors.Is(err, fs.ErrExist) {
				return nil, err
			}
		}
		info, err := storage.Lstat("uploads")
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, ErrDiskUnavailable
		}
		uploads, err := storage.OpenRoot("uploads")
		if err != nil {
			return nil, err
		}
		defer uploads.Close()
		opened, err := uploads.Stat(".")
		if err != nil {
			return nil, err
		}
		if !os.SameFile(info, opened) {
			return nil, ErrDiskUnavailable
		}
		if create {
			if err := uploads.MkdirAll(d.storedLocation, d.directoryMode()); err != nil {
				return nil, err
			}
		}
		return uploads.OpenRoot(d.storedLocation)
	}
	if create {
		if err := os.MkdirAll(d.location, d.directoryMode()); err != nil {
			return nil, err
		}
	}
	return os.OpenRoot(d.location)
}

// Put publishes an object atomically, replacing an existing object at the same key.
// Put is a trusted storage primitive. Use Service.Upload for user uploads and limits.
func (d *Disk) Put(ctx context.Context, key string, source io.Reader) error {
	_, err := d.put(ctx, key, source, -1, -1, false, false)
	return err
}

func (d *Disk) PutPrivate(ctx context.Context, key string, source io.Reader, size int64) error {
	if size < 0 {
		return ErrSizeMismatch
	}
	_, err := d.put(ctx, key, source, size, size, true, true)
	return err
}

func (d *Disk) put(ctx context.Context, key string, source io.Reader, expected, limit int64, exclusive, private bool) (int64, error) {
	if !validKey(key) {
		return 0, ErrInvalidKey
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if d.cloud != nil {
		return d.putCloud(ctx, key, source, expected, limit, exclusive, private)
	}
	root, err := d.root(true)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	parentName := filepath.FromSlash(path.Dir(key))
	if err := root.MkdirAll(parentName, d.directoryMode()); err != nil {
		return 0, err
	}
	parent, err := root.OpenRoot(parentName)
	if err != nil {
		return 0, err
	}
	defer parent.Close()
	staging := stagingPrefix + uuid.NewString()
	file, err := parent.OpenFile(staging, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	defer parent.Remove(staging)
	var input io.Reader = contextReader{ctx, source}
	if limit >= 0 {
		input = io.LimitReader(input, limit+1)
	}
	size, err := io.Copy(file, input)
	if err == nil {
		switch {
		case limit >= 0 && size > limit:
			err = ErrTooLarge
		case expected >= 0 && size != expected:
			err = ErrSizeMismatch
		default:
			err = ctx.Err()
		}
	}
	if err == nil && d.visibility == "public" && !private {
		err = file.Chmod(0o644)
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	name := path.Base(key)
	if exclusive {
		return size, parent.Link(staging, name)
	}
	release, err := lease.Wait(ctx, lease.DeletionPath(root.Name()), true)
	if err != nil {
		return 0, err
	}
	defer release()
	return size, parent.Rename(staging, name)
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

// Open returns a seekable object. The caller closes it.
func (d *Disk) Open(key string) (*os.File, error) {
	return d.OpenContext(context.Background(), key)
}

// OpenContext opens a seekable file for an object using ctx for any remote read.
func (d *Disk) OpenContext(ctx context.Context, key string) (*os.File, error) {
	if !validKey(key) {
		return nil, ErrInvalidKey
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if d.cloud != nil {
		return d.openCloud(ctx, key)
	}
	root, err := d.root(false)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	name := filepath.FromSlash(key)
	info, err := root.Stat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fs.ErrNotExist
	}
	// A concurrent replacement with a FIFO must never block the request.
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err = file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		file.Close()
		if err != nil {
			return nil, err
		}
		return nil, fs.ErrNotExist
	}
	return file, nil
}

// Exists checks for an object without reading its contents or visibility.
func (d *Disk) Exists(ctx context.Context, key string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !validKey(key) {
		return false, ErrInvalidKey
	}
	var err error
	if d.cloud != nil {
		_, err = d.cloud.metadata(ctx, key)
		err = cloudError("check existence", err)
	} else {
		var file *os.File
		file, err = d.OpenContext(ctx, key)
		if err == nil {
			err = file.Close()
		}
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (d *Disk) Metadata(key string) (Metadata, error) {
	if d.cloud != nil {
		if !validKey(key) {
			return Metadata{}, ErrInvalidKey
		}
		ctx := context.Background()
		meta, err := d.cloud.metadata(ctx, key)
		if err != nil {
			return Metadata{}, cloudError("get metadata", err)
		}
		meta.Visibility, err = d.cloud.objectVisibility(ctx, key)
		return meta, cloudError("get visibility", err)
	}
	file, err := d.Open(key)
	if err != nil {
		return Metadata{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return Metadata{}, err
	}
	visibility := "private"
	if info.Mode().Perm()&0o004 != 0 {
		visibility = "public"
	}
	return Metadata{Size: info.Size(), ModifiedAt: info.ModTime().UTC(), Visibility: visibility}, nil
}

// SetVisibility updates access to an object where the disk supports per-object permissions.
func (d *Disk) SetVisibility(key, visibility string) error {
	var mode fs.FileMode
	switch visibility {
	case "private":
		mode = 0o600
	case "public":
		mode = 0o644
	default:
		return ErrInvalidVisibility
	}
	if d.cloud != nil {
		if !validKey(key) {
			return ErrInvalidKey
		}
		return cloudError("set visibility", d.cloud.setVisibility(context.Background(), key, visibility))
	}
	file, err := d.Open(key)
	if err != nil {
		return err
	}
	defer file.Close()
	return file.Chmod(mode)
}

// Delete treats a missing object as success and only removes the named file.
func (d *Disk) Delete(key string) error {
	return d.DeleteContext(context.Background(), key)
}

// DeleteContext deletes an object, or succeeds if it is already absent.
func (d *Disk) DeleteContext(ctx context.Context, key string) error {
	if !validKey(key) {
		return ErrInvalidKey
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if d.cloud != nil {
		err := cloudError("delete", d.cloud.delete(ctx, key))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	root, err := d.root(false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	name := filepath.FromSlash(key)
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		return fmt.Errorf("cannot delete a Drive directory")
	}
	release, err := lease.Wait(ctx, lease.DeletionPath(root.Name()), true)
	if err != nil {
		return err
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// URL returns a public or signed storage URL. Private filesystem objects use the plugin's content route.
func (d *Disk) URL(key string) (string, error) {
	return d.url(context.Background(), key)
}

func (d *Disk) url(ctx context.Context, key string) (string, error) {
	if !validKey(key) {
		return "", ErrInvalidKey
	}
	if d.cloud != nil {
		return d.storageURL(ctx, key)
	}
	base, valid := parsePublicURL(d.publicURL)
	if d.visibility != "public" || !valid {
		return "", ErrURLUnavailable
	}
	metadata, err := d.Metadata(key)
	if err != nil {
		return "", err
	}
	if metadata.Visibility != "public" {
		return "", ErrURLUnavailable
	}
	base.Path = strings.TrimRight(base.Path, "/") + "/" + key
	if base.RawPath != "" {
		base.RawPath = strings.TrimRight(base.RawPath, "/") + "/" + (&url.URL{Path: key}).EscapedPath()
	}
	return base.String(), nil
}

func parsePublicURL(raw string) (*url.URL, bool) {
	if raw == "" || strings.ContainsAny(raw, "\\\r\n\t") || strings.HasPrefix(raw, "//") {
		return nil, false
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Fragment != "" || strings.HasPrefix(u.Path, "//") || strings.Contains(u.Path, "\\") {
		return nil, false
	}
	return u, (u.Scheme == "" && u.Host == "" && strings.HasPrefix(u.Path, "/")) ||
		((u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "")
}
