package drive

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
)

const probeDirectory = "nocobase-check"

var (
	errProbeClosed = errors.New("Drive probe is closed")
	errProbeStep   = errors.New("invalid Drive probe step")
)

// Probe confines one storage check to a disk and a single temporary object.
// The slot serializes physical operations even when a caller stops waiting.
type Probe struct {
	disk     *Disk
	slot     chan struct{}
	closed   chan struct{}
	close    sync.Once
	closeErr error

	key   string
	owned bool
	// A local probe keeps the exact directory it wrote into open for cleanup.
	parent      *os.Root
	localFile   *os.File
	localObject fs.FileInfo
}

func (s *Service) NewProbe(name string) (*Probe, error) {
	if name == "" {
		return nil, ErrDiskNotFound
	}
	s.mu.RLock()
	entry, found := s.disks[name]
	s.mu.RUnlock()
	if !found {
		return nil, ErrDiskNotFound
	}
	if entry.disk == nil || !entry.description.Complete {
		return nil, ErrDiskUnavailable
	}
	return &Probe{disk: entry.disk, slot: make(chan struct{}, 1), closed: make(chan struct{})}, nil
}

// Do performs a single physical step. Only a matching read can return content.
func (p *Probe) Do(ctx context.Context, step, key string) (string, error) {
	name, ok := strings.CutPrefix(key, probeDirectory+"/")
	id, suffix := strings.CutSuffix(name, ".txt")
	if !ok || !suffix || len(id) != 36 || uuid.Validate(id) != nil {
		return "", ErrInvalidKey
	}
	switch step {
	case "put", "get", "getUrl", "getSignedUrl", "delete":
	default:
		return "", errProbeStep
	}

	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	select {
	case <-p.closed:
		return "", errProbeClosed
	case <-ctx.Done():
		return "", ctx.Err()
	case p.slot <- struct{}{}:
	}
	select {
	case <-p.closed:
		<-p.slot
		return "", errProbeClosed
	default:
	}
	type result struct {
		value string
		err   error
	}
	finished := make(chan result, 1)
	go func() {
		defer func() { <-p.slot }()
		value, err := p.runStep(ctx, step, key, name)
		finished <- result{value, err}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case result := <-finished:
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return result.value, result.err
	}
}

func (p *Probe) runStep(ctx context.Context, step, key, name string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if p.key == "" {
		p.key = key
	} else if p.key != key {
		return "", ErrInvalidKey
	}
	if step == "put" {
		if p.owned {
			return "", fs.ErrExist
		}
		var err error
		if p.disk.cloud == nil {
			err = p.putLocal(ctx, name)
		} else {
			// Wait for the provider's response even if JS has stopped waiting.
			// An interrupted response can't establish ownership for cleanup.
			_, err = p.disk.put(context.WithoutCancel(ctx), key, strings.NewReader(checkContent),
				int64(len(checkContent)), int64(len(checkContent)), true, false)
		}
		p.owned = err == nil
		return "", err
	}
	if step == "delete" {
		return "", p.remove(ctx, name)
	}
	if !p.owned {
		return "", fs.ErrNotExist
	}
	switch step {
	case "get":
		return p.read(ctx, name)
	case "getUrl":
		if p.disk.cloud != nil {
			_, err := p.disk.url(ctx, key)
			return "", err
		}
		base, valid := parsePublicURL(p.disk.publicURL)
		if p.disk.visibility != "public" || !valid {
			return "", ErrURLUnavailable
		}
		file, err := p.openLocal(name)
		if err != nil {
			return "", err
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			return "", err
		}
		if info.Mode().Perm()&0o004 == 0 {
			return "", ErrURLUnavailable
		}
		_ = appendCloudKey(*base, key)
		return "", nil
	default: // getSignedUrl
		_, err := p.disk.SignedURL(ctx, key, "", time.Minute)
		return "", err
	}
}

func (p *Probe) read(ctx context.Context, name string) (string, error) {
	var file io.ReadCloser
	var err error
	if p.disk.cloud == nil {
		file, err = p.openLocal(name)
	} else {
		file, _, err = p.disk.cloud.get(ctx, p.key)
		err = cloudError("get", err)
	}
	if err != nil {
		return "", err
	}
	defer file.Close()
	var content [len(checkContent) + 1]byte
	n, err := io.ReadFull(contextReader{ctx, file}, content[:])
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		if p.disk.cloud != nil {
			err = cloudError("read", err)
		}
		return "", err
	}
	if string(content[:n]) == checkContent {
		return checkContent, nil
	}
	return "", nil
}

func (p *Probe) putLocal(ctx context.Context, name string) error {
	if p.parent == nil {
		root, err := p.disk.root(true)
		if err != nil {
			return err
		}
		defer root.Close()
		if err := root.Mkdir(probeDirectory, p.disk.directoryMode()); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		info, err := root.Lstat(probeDirectory)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return ErrDiskUnavailable
		}
		parent, err := root.OpenRoot(probeDirectory)
		if err != nil {
			return err
		}
		opened, err := parent.Stat(".")
		if err != nil || !os.SameFile(info, opened) {
			parent.Close()
			return ErrDiskUnavailable
		}
		p.parent = parent
	}
	mode := fs.FileMode(0o600)
	if p.disk.visibility == "public" {
		mode = 0o644
	}
	staging := stagingPrefix + uuid.NewString()
	file, err := p.parent.OpenFile(staging, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer p.parent.Remove(staging)
	defer func() {
		if p.localFile != file {
			file.Close()
		}
	}()
	if _, err := io.WriteString(file, checkContent); err != nil {
		return err
	}
	if err := file.Chmod(mode); err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := p.parent.Link(staging, name); err != nil {
		return err
	}
	// Holding the descriptor prevents a replacement from reusing this inode.
	p.localFile, p.localObject = file, info
	return nil
}

func (p *Probe) openLocal(name string) (*os.File, error) {
	file, err := p.parent.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !os.SameFile(info, p.localObject) {
		file.Close()
		if err != nil {
			return nil, err
		}
		return nil, fs.ErrNotExist
	}
	return file, nil
}

func (p *Probe) remove(ctx context.Context, name string) error {
	if !p.owned {
		return nil
	}
	var err error
	if p.disk.cloud != nil {
		err = p.disk.DeleteContext(ctx, p.key)
	} else {
		if err := ctx.Err(); err != nil {
			return err
		}
		var info fs.FileInfo
		info, err = p.parent.Lstat(name)
		if err == nil && os.SameFile(info, p.localObject) {
			err = p.parent.Remove(name)
		}
	}
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		p.owned = false
		if p.localFile != nil {
			err := p.localFile.Close()
			p.localFile, p.localObject = nil, nil
			return err
		}
		return nil
	}
	return err
}

// Close waits for an in-flight step before cleaning up an object this probe
// created. Its independent context permits cleanup after JS cancellation.
func (p *Probe) Close() error {
	p.close.Do(func() {
		close(p.closed)
		p.slot <- struct{}{}
		defer func() { <-p.slot }()
		ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
		defer cancel()
		p.closeErr = p.remove(ctx, strings.TrimPrefix(p.key, probeDirectory+"/"))
		if p.localFile != nil {
			p.localFile.Close()
		}
		if p.parent != nil {
			if err := p.parent.Close(); p.closeErr == nil {
				p.closeErr = err
			}
		}
	})
	return p.closeErr
}

// ProbeErrorName returns a safe code from the storage check's error vocabulary.
// Unrecognized errors have no public name.
func ProbeErrorName(err error) string {
	if name := checkErrorName(err); name != "" {
		return name
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "ENOENT"
	case errors.Is(err, fs.ErrExist):
		return "EEXIST"
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		switch errno {
		case syscall.EDQUOT:
			return "EDQUOT"
		case syscall.ECONNREFUSED:
			return "ECONNREFUSED"
		case syscall.ECONNRESET:
			return "ECONNRESET"
		case syscall.EHOSTUNREACH:
			return "EHOSTUNREACH"
		case syscall.ENETUNREACH:
			return "ENETUNREACH"
		case syscall.EPIPE:
			return "EPIPE"
		}
	}
	return ""
}
