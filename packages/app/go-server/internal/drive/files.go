package drive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/text/unicode/norm"

	"nocobase.local/server/internal/apierror"
)

const (
	DefaultUploadManyMaxFiles = 20
	multipartPartOverhead     = 16 * 1024
)

var (
	extPattern        = regexp.MustCompile(`^[a-z0-9]{1,32}$`)
	idPattern         = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)
	mimePattern       = regexp.MustCompile(`^[a-zA-Z0-9!#$&^_.+-]+/[a-zA-Z0-9!#$&^_.+-]+$`)
	prefixPattern     = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)
	accessPathPattern = regexp.MustCompile(`^(?:/[a-zA-Z0-9_-]+)+$`)
)

// FileRecord is the metadata a plugin persists alongside its access rules and ownership fields.
type FileRecord struct {
	ID         string    `json:"id"`
	Disk       string    `json:"disk"`
	Key        string    `json:"key"`
	Filename   string    `json:"filename"`
	Ext        string    `json:"ext"`
	MIMEType   string    `json:"mimeType"`
	Size       int64     `json:"size"`
	CreatedAt  time.Time `json:"createdAt"`
	UpdatedAt  time.Time `json:"updatedAt"`
	ContentURL string    `json:"contentUrl,omitempty"`
}

type UploadOptions struct {
	Disk string
	// A nil prefix uses objects. An explicit empty prefix selects the disk root.
	StoragePrefix *string
	AccessPath    string
	MaxFileBytes  int64 // zero uses the disk limit
	Private       bool  // use private visibility even when the disk defaults to public
	Multiple      bool  // preserve uploadMany semantics when its limit is one
}

type UploadInput struct {
	Filename, MIMEType string
	Body               io.Reader
	Size               *int64 // optional exact byte count
}

// Upload writes a new object and returns its record. Plugins authorize the
// operation and own the database transaction that persists the returned record.
func (s *Service) Upload(ctx context.Context, options UploadOptions, input UploadInput) (FileRecord, error) {
	plan, err := s.uploadPlan(options)
	if err != nil {
		return FileRecord{}, err
	}
	return plan.upload(ctx, input)
}

type uploadPlan struct {
	disk               *Disk
	prefix, accessPath string
	limit              int64
	explicitLimit      bool
	private            bool
}

// UploadLimitMB returns the configured limit of the selected disk in MiB.
func (s *Service) UploadLimitMB(name string) (int64, error) {
	disk, err := s.Use(name)
	if err != nil {
		return 0, err
	}
	return disk.MaxFileSizeMb(), nil
}

func (s *Service) ValidateExposure(disk, accessPath string, storagePrefix *string) error {
	if accessPath == "" {
		return errors.New("missing file access path")
	}
	_, err := s.uploadPlan(UploadOptions{Disk: disk, AccessPath: accessPath, StoragePrefix: storagePrefix})
	return err
}

func (s *Service) uploadPlan(options UploadOptions) (uploadPlan, error) {
	disk, err := s.Use(options.Disk)
	if err != nil {
		return uploadPlan{}, err
	}
	prefix, err := normalizeStoragePrefix(options.StoragePrefix)
	if err != nil {
		return uploadPlan{}, err
	}
	if options.AccessPath != "" && !accessPathPattern.MatchString(options.AccessPath) {
		return uploadPlan{}, errors.New("invalid file access path")
	}
	if options.MaxFileBytes < 0 || options.MaxFileBytes == math.MaxInt64 {
		return uploadPlan{}, errors.New("invalid file upload limit")
	}
	limit := disk.maxFileSizeMb << 20
	explicit := options.MaxFileBytes > 0
	if explicit {
		limit = options.MaxFileBytes
	}
	return uploadPlan{disk, prefix, options.AccessPath, limit, explicit, options.Private}, nil
}

func (plan uploadPlan) upload(ctx context.Context, input UploadInput) (FileRecord, error) {
	if input.Body == nil || (input.Size != nil && *input.Size < 0) {
		return FileRecord{}, fileError(apierror.InvalidArgument, "INVALID_FILE", "Exactly one File is required.", 0, nil)
	}
	expected := int64(-1)
	if input.Size != nil {
		expected = *input.Size
	}
	if expected > plan.limit {
		return FileRecord{}, plan.tooLarge()
	}
	filename := SanitizeFilename(input.Filename)
	return plan.store(ctx, uuid.NewString(), filename, filenameExtension(filename), input.MIMEType, input.Body, expected)
}

func (plan uploadPlan) store(ctx context.Context, id, filename, ext, mimeType string, body io.Reader, expected int64) (FileRecord, error) {
	key := objectKey(plan.prefix, id, ext)
	size, err := plan.disk.put(ctx, key, body, expected, plan.limit, true, plan.private)
	if errors.Is(err, ErrTooLarge) {
		return FileRecord{}, plan.tooLarge()
	}
	if errors.Is(err, ErrSizeMismatch) {
		return FileRecord{}, fileError(apierror.Internal, "INVALID_FILE_METADATA", "Stored file size does not match the uploaded file.", 0, err)
	}
	if err != nil {
		return FileRecord{}, err
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	record := FileRecord{ID: id, Disk: plan.disk.Name(), Key: key, Filename: filename, Ext: ext, MIMEType: ValidMIME(mimeType), Size: size, CreatedAt: now, UpdatedAt: now}
	if plan.accessPath != "" {
		record.ContentURL = plan.accessPath + "/" + objectKey("", id, ext)
	}
	return record, nil
}

func (plan uploadPlan) tooLarge() error {
	message, metadata := fmt.Sprintf("A file may have at most %d MB.", plan.disk.MaxFileSizeMb()), map[string]any{"maxFileSizeMb": plan.disk.MaxFileSizeMb()}
	if plan.explicitLimit {
		message, metadata = fmt.Sprintf("A file may have at most %d bytes.", plan.limit), map[string]any{"maxSize": plan.limit}
	}
	return apierror.New(apierror.Options{Status: apierror.InvalidArgument, HTTPStatus: http.StatusRequestEntityTooLarge, Domain: "file", Reason: "FILE_TOO_LARGE", Message: message, Metadata: metadata, Cause: ErrTooLarge})
}

// UploadMultipart streams the file parts of an authorized request. The single
// file action uses maxFiles=1 and the multi-file action accepts up to maxFiles.
// If any part fails, the batch is removed before the error is returned.
func (s *Service) UploadMultipart(w http.ResponseWriter, r *http.Request, options UploadOptions, maxFiles int) (records []FileRecord, err error) {
	if maxFiles < 0 {
		return nil, errors.New("invalid maximum number of upload files")
	}
	if maxFiles == 0 {
		maxFiles = DefaultUploadManyMaxFiles
	}
	plan, err := s.uploadPlan(options)
	if err != nil {
		return nil, err
	}
	bodyLimit := multipartBodyLimit(plan.limit, maxFiles)
	if r.ContentLength > bodyLimit {
		return nil, bodyTooLarge()
	}
	if !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "multipart/form-data;") {
		return nil, fileError(apierror.InvalidArgument, "UNSUPPORTED_MEDIA_TYPE", "Expected multipart/form-data.", http.StatusUnsupportedMediaType, nil)
	}
	invalidField := func(message string) error {
		reason := "INVALID_FILES"
		if maxFiles == 1 && !options.Multiple {
			reason = "INVALID_FILE"
		}
		return fileError(apierror.InvalidArgument, reason, message, 0, nil)
	}
	r.Body = http.MaxBytesReader(w, r.Body, bodyLimit)
	reader, err := r.MultipartReader()
	if err != nil {
		return nil, multipartError(err)
	}
	var owned []FileRecord
	defer func() {
		if err != nil {
			if failure := s.DiscardUploads(owned); failure != nil {
				err = failure
			}
		}
	}()
	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, multipartError(err)
		}
		_, disposition, _ := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		filename, isFile := disposition["filename"]
		if part.FormName() != "file" {
			if isFile {
				return nil, invalidField("Send every file as the `file` field.")
			}
			if _, err := io.Copy(io.Discard, part); err != nil {
				return nil, multipartError(err)
			}
			continue
		}
		if !isFile {
			return nil, invalidField("Send every file as the `file` field.")
		}
		if len(owned) == maxFiles {
			if maxFiles == 1 && !options.Multiple {
				return nil, invalidField("Exactly one File is required.")
			}
			return nil, fileError(apierror.InvalidArgument, "TOO_MANY_FILES", fmt.Sprintf("An upload may carry at most %d files.", maxFiles), 0, nil)
		}
		body := &partReader{Reader: part}
		record, err := plan.upload(r.Context(), UploadInput{Filename: filename, MIMEType: part.Header.Get("Content-Type"), Body: body})
		if err != nil {
			if body.err != nil {
				return nil, multipartError(body.err)
			}
			return nil, err
		}
		owned = append(owned, record)
	}
	if _, err := io.Copy(io.Discard, contextReader{r.Context(), r.Body}); err != nil {
		return nil, multipartError(err)
	}
	if len(owned) == 0 {
		if maxFiles == 1 && !options.Multiple {
			return nil, invalidField("Exactly one File is required.")
		}
		return nil, invalidField("At least one File is required.")
	}
	return owned, nil
}

func multipartBodyLimit(fileLimit int64, maxFiles int) int64 {
	if fileLimit > math.MaxInt64/int64(maxFiles)-multipartPartOverhead {
		return math.MaxInt64
	}
	return int64(maxFiles) * (fileLimit + multipartPartOverhead)
}

func bodyTooLarge() error {
	return fileError(apierror.InvalidArgument, "BODY_TOO_LARGE", "Upload request body is too large.", http.StatusRequestEntityTooLarge, nil)
}

func multipartError(cause error) error {
	var tooLarge *http.MaxBytesError
	if errors.As(cause, &tooLarge) {
		return bodyTooLarge()
	}
	var apiErr *apierror.Error
	if errors.As(cause, &apiErr) {
		return cause
	}
	return fileError(apierror.InvalidArgument, "INVALID_MULTIPART", "Invalid multipart body.", 0, cause)
}

type partReader struct {
	io.Reader
	err error
}

func (r *partReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}

// DiscardUploads removes objects the caller knows have no committed record.
// A caller that receives an ambiguous commit error must check ownership first.
func (s *Service) DiscardUploads(records []FileRecord) error {
	var cleanup error
	for _, record := range records {
		disk, err := s.Use(record.Disk)
		if err == nil {
			err = disk.Delete(record.Key)
		}
		cleanup = errors.Join(cleanup, err)
	}
	if cleanup != nil {
		return fileError(apierror.Internal, "FILE_CLEANUP_FAILED", "Upload failed and some objects could not be removed.", 0, cleanup)
	}
	return nil
}

type DownloadOptions struct {
	Disk          string // optionally pin an exposure to a single disk
	StoragePrefix *string
	Public        bool
	Redirect      bool
	AccessPaths   []string
	Authorize     func(*http.Request, FileRecord) error
}

// ServeDownload serves a plugin-owned record as an attachment. The caller
// resolves the record by ID before calling. The key must match the configured
// exposure prefix and the ID and extension generated at upload time.
func (s *Service) ServeDownload(w http.ResponseWriter, r *http.Request, record FileRecord, options DownloadOptions) error {
	w.Header().Set("Cache-Control", "private, no-store")
	missing := func() error { return fileError(apierror.NotFoundStatus, "FILE_NOT_FOUND", "File not found.", 0, nil) }
	if !options.Public && options.Authorize == nil {
		return missing()
	}
	if options.Authorize != nil {
		if err := options.Authorize(r, record); err != nil {
			return err
		}
	}
	prefix, err := normalizeStoragePrefix(options.StoragePrefix)
	if err != nil {
		return err
	}
	if !idPattern.MatchString(record.ID) || (record.Ext != "" && !extPattern.MatchString(record.Ext)) ||
		record.Disk == "" || (options.Disk != "" && record.Disk != options.Disk) || record.Key != objectKey(prefix, record.ID, record.Ext) {
		return missing()
	}
	disk, err := s.Use(record.Disk)
	if err != nil {
		return err
	}
	if options.Redirect && disk.cloud != nil {
		exists, err := disk.Exists(r.Context(), record.Key)
		if err != nil {
			return err
		}
		if !exists {
			return missing()
		}
		link, err := disk.SignedURL(r.Context(), record.Key, AttachmentDisposition(record.Filename), defaultSignedURLTTL)
		if err != nil {
			return err
		}
		target, err := url.Parse(link)
		if err != nil || target.Host == "" || target.User != nil || (target.Scheme != "https" && target.Scheme != "http") {
			return ErrURLUnavailable
		}
		if strings.EqualFold(target.Host, r.Host) {
			for _, prefix := range options.AccessPaths {
				if strings.HasPrefix(target.Path, prefix) {
					return fileError(apierror.Internal, "STORAGE_URL_UNAVAILABLE", "Storage URL points back to a file access route.", 0, nil)
				}
			}
		}
		w.Header().Set("Location", link)
		w.WriteHeader(http.StatusFound)
		return nil
	}
	file, err := disk.OpenContext(r.Context(), record.Key)
	if errors.Is(err, fs.ErrNotExist) {
		return missing()
	}
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if record.Size != info.Size() {
		return fileError(apierror.Internal, "INVALID_FILE_METADATA", "Stored file size does not match the file record.", 0, nil)
	}
	header := w.Header()
	header.Set("Content-Type", ValidMIME(record.MIMEType))
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	header.Set("Content-Disposition", AttachmentDisposition(record.Filename))
	http.ServeContent(w, r, "", info.ModTime(), file)
	return nil
}

func normalizeStoragePrefix(prefix *string) (string, error) {
	if prefix == nil {
		return "objects", nil
	}
	if !strings.ContainsFunc(*prefix, unicode.IsControl) {
		var parts []string
		for part := range strings.SplitSeq(strings.TrimSpace(*prefix), "/") {
			if part == "" {
				continue
			}
			if !prefixPattern.MatchString(part) || !validKey(part) {
				return "", ErrInvalidKey
			}
			parts = append(parts, part)
		}
		return strings.Join(parts, "/"), nil
	}
	return "", ErrInvalidKey
}

func objectKey(prefix, id, ext string) string {
	if ext != "" {
		id += "." + ext
	}
	if prefix != "" {
		return prefix + "/" + id
	}
	return id
}

func filenameExtension(filename string) string {
	if dot := strings.LastIndexByte(filename, '.'); dot > 0 {
		ext := strings.ToLower(filename[dot+1:])
		if extPattern.MatchString(ext) {
			return ext
		}
	}
	return ""
}

func SanitizeFilename(name string) string {
	if i := strings.LastIndexAny(name, "/\\"); i >= 0 {
		name = name[i+1:]
	}
	name = norm.NFC.String(strings.ToValidUTF8(name, "\uFFFD"))
	name = strings.TrimFunc(strings.Map(func(ch rune) rune {
		if unicode.IsControl(ch) || ch == '\u061C' || ch == '\u200E' || ch == '\u200F' ||
			(ch >= '\u202A' && ch <= '\u202E') || (ch >= '\u2066' && ch <= '\u2069') {
			return -1
		}
		return ch
	}, name), filenameSpace)
	if name == "" {
		return "file"
	}
	if utf8.RuneCountInString(name) <= 255 {
		return name
	}
	chars := []rune(name)
	var extension string
	if dot := strings.LastIndexByte(name, '.'); dot > 0 && utf16Length(name[dot:]) <= 33 {
		extension = name[dot:]
	}
	return strings.TrimRightFunc(string(chars[:255-utf8.RuneCountInString(extension)]), filenameSpace) + extension
}

func filenameSpace(ch rune) bool {
	return unicode.IsSpace(ch) || ch == '\uFEFF'
}

func AttachmentDisposition(filename string) string {
	var encoded strings.Builder
	encoded.WriteString("attachment; filename*=UTF-8''")
	const hex = "0123456789ABCDEF"
	for _, b := range []byte(SanitizeFilename(filename)) {
		if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || strings.ContainsRune("-_.!~", rune(b)) {
			encoded.WriteByte(b)
		} else {
			encoded.WriteByte('%')
			encoded.WriteByte(hex[b>>4])
			encoded.WriteByte(hex[b&15])
		}
	}
	return encoded.String()
}

func ValidMIME(value string) string {
	if mimePattern.MatchString(value) {
		return strings.ToLower(value)
	}
	return "application/octet-stream"
}
