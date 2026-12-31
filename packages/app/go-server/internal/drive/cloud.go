package drive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const (
	defaultSignedURLTTL = 30 * time.Minute
	maxSignedURLTTL     = 7 * 24 * time.Hour
)

type cloudBackend interface {
	put(context.Context, string, io.ReadSeeker, int64, bool, bool) error
	get(context.Context, string) (io.ReadCloser, Metadata, error)
	metadata(context.Context, string) (Metadata, error)
	objectVisibility(context.Context, string) (string, error)
	setVisibility(context.Context, string, string) error
	delete(context.Context, string) error
	publicURL(string) (string, error)
	signedURL(context.Context, string, string, time.Duration) (string, error)
}

func openCloudStagingFile() (*os.File, error) {
	file, err := os.CreateTemp("", "nocobase-drive-*")
	if err != nil {
		return nil, err
	}
	// Keep the seekable descriptor without leaving an object or a path to clean up.
	if err := os.Remove(file.Name()); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func (d *Disk) putCloud(ctx context.Context, key string, source io.Reader, expected, limit int64, exclusive, private bool) (int64, error) {
	checkSize := func(size int64) error {
		switch {
		case limit >= 0 && size > limit:
			return ErrTooLarge
		case expected >= 0 && size != expected:
			return ErrSizeMismatch
		default:
			return ctx.Err()
		}
	}
	// A bounded, replayable body lets both SDKs send a fixed Content-Length.
	if input, ok := source.(interface {
		io.ReadSeeker
		Len() int
	}); ok {
		size := int64(input.Len())
		if err := checkSize(size); err != nil {
			return 0, err
		}
		return size, cloudError("put", d.cloud.put(ctx, key, input, size, exclusive, private))
	}
	file, err := openCloudStagingFile()
	if err != nil {
		return 0, err
	}
	defer file.Close()
	var input io.Reader = contextReader{ctx, source}
	if limit >= 0 {
		input = io.LimitReader(input, limit+1)
	}
	size, err := io.Copy(file, input)
	if err != nil {
		return 0, err
	}
	if err := checkSize(size); err != nil {
		return 0, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return 0, err
	}
	return size, cloudError("put", d.cloud.put(ctx, key, file, size, exclusive, private))
}

func (d *Disk) openCloud(ctx context.Context, key string) (*os.File, error) {
	body, meta, err := d.cloud.get(ctx, key)
	if err != nil {
		return nil, cloudError("get", err)
	}
	defer body.Close()
	file, err := openCloudStagingFile()
	if err != nil {
		return nil, err
	}
	ready := false
	defer func() {
		if !ready {
			file.Close()
		}
	}()
	size, err := io.Copy(file, body)
	if err != nil {
		return nil, cloudError("read", err)
	}
	if meta.Size >= 0 && size != meta.Size {
		return nil, ErrSizeMismatch
	}
	if !meta.ModifiedAt.IsZero() {
		timestamp := unix.NsecToTimeval(meta.ModifiedAt.UnixNano())
		if err := unix.Futimes(int(file.Fd()), []unix.Timeval{timestamp, timestamp}); err != nil {
			return nil, err
		}
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	ready = true
	return file, nil
}

func (d *Disk) storageURL(ctx context.Context, key string) (string, error) {
	visibility, err := d.cloud.objectVisibility(ctx, key)
	if err != nil {
		return "", cloudError("get visibility", err)
	}
	if visibility == "public" {
		link, err := d.cloud.publicURL(key)
		return link, cloudError("generate public URL", err)
	}
	return d.SignedURL(ctx, key, "", defaultSignedURLTTL)
}

// SignedURL signs a cloud download, optionally overriding Content-Disposition.
func (d *Disk) SignedURL(ctx context.Context, key, disposition string, expires time.Duration) (string, error) {
	if !validKey(key) {
		return "", ErrInvalidKey
	}
	if d.cloud == nil || strings.ContainsAny(disposition, "\r\n") {
		return "", ErrURLUnavailable
	}
	if expires <= 0 {
		expires = defaultSignedURLTTL
	}
	expires = min(expires, maxSignedURLTTL).Truncate(time.Second)
	if expires < time.Second {
		return "", ErrURLUnavailable
	}
	link, err := d.cloud.signedURL(ctx, key, disposition, expires)
	return link, cloudError("sign download URL", err)
}

func cloudURLLifetime(expires time.Duration, temporary bool, expiration time.Time) (time.Duration, error) {
	if temporary {
		expires = min(expires, time.Until(expiration).Truncate(time.Second))
	}
	if expires < time.Second {
		return 0, ErrURLUnavailable
	}
	return expires, nil
}

func cloudCredential(entry map[string]any, field string) any {
	if value, ok := entry["credentials."+field]; ok {
		return value
	}
	return asObject(entry["credentials"])[field]
}

func appendCloudKey(base url.URL, key string) string {
	if base.RawPath != "" {
		base.RawPath = strings.TrimRight(base.RawPath, "/") + "/" + (&url.URL{Path: key}).EscapedPath()
	}
	base.Path = strings.TrimRight(base.Path, "/") + "/" + key
	return base.String()
}

func cloudError(operation string, err error) error {
	if err == nil {
		return nil
	}
	// Never return SDK errors, which can include credentials and signed URLs.
	switch {
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.Is(err, ErrURLUnavailable):
		return ErrURLUnavailable
	case errors.Is(err, ErrInvalidVisibility):
		return ErrInvalidVisibility
	}
	var awsStatus interface{ HTTPStatusCode() int }
	var ossStatus interface{ HttpStatusCode() int }
	var status int
	switch {
	case errors.As(err, &awsStatus):
		status = awsStatus.HTTPStatusCode()
	case errors.As(err, &ossStatus):
		status = ossStatus.HttpStatusCode()
	}
	switch status {
	case http.StatusNotFound:
		return fs.ErrNotExist
	case http.StatusConflict, http.StatusPreconditionFailed:
		if operation == "put" {
			return fs.ErrExist
		}
	}
	if status != 0 {
		return fmt.Errorf("Drive cloud %s failed (HTTP %d)", operation, status)
	}
	return fmt.Errorf("Drive cloud %s failed", operation)
}
