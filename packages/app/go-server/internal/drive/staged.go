package drive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"
	"sync"

	"nocobase.local/server/internal/apierror"
)

// FormPart is the metadata visible to the form parser in the VM. A positive
// handle represents a file. Other fields only carry their field name.
type FormPart struct {
	Field  string `json:"field"`
	Handle int    `json:"handle"`
	Name   string `json:"name"`
	Type   string `json:"type"`
	Size   int64  `json:"size"`
}

// StagedForm owns the temporary files for one request. Successfully published
// objects belong to the caller, which receives their records from Put.
type StagedForm struct {
	plan  uploadPlan
	parts []FormPart

	mu     sync.Mutex
	dir    string
	files  []stagedFile
	closed bool
}

type stagedFile struct {
	path  string
	index int
	used  bool
}

// StageMultipart parses the authorized request and stages file bytes on local disk.
func (s *Service) StageMultipart(w http.ResponseWriter, r *http.Request, options UploadOptions, maxFiles int) (_ *StagedForm, err error) {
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
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	boundary := params["boundary"]
	if err != nil || mediaType != "multipart/form-data" || boundary == "" || r.Body == nil {
		return nil, multipartError(err)
	}
	ctx := r.Context()
	body := contextReader{ctx, http.MaxBytesReader(w, r.Body, bodyLimit)}
	reader := multipart.NewReader(body, boundary)
	form := &StagedForm{plan: plan, parts: []FormPart{}}
	defer func() {
		if err != nil {
			if cleanupErr := form.Close(); cleanupErr != nil {
				err = errors.Join(err, cleanupErr)
			}
		}
	}()
	for {
		part, readErr := reader.NextRawPart()
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return nil, multipartError(readErr)
		}
		disposition, params, parseErr := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		field, named := params["name"]
		if parseErr != nil || disposition != "form-data" || !named {
			return nil, multipartError(parseErr)
		}
		meta := FormPart{Field: field}
		filename, isFile := params["filename"]
		if isFile {
			if len(form.files) == maxFiles {
				if maxFiles == 1 && !options.Multiple {
					return nil, fileError(apierror.InvalidArgument, "INVALID_FILE", "Exactly one File is required.", 0, nil)
				}
				return nil, fileError(apierror.InvalidArgument, "TOO_MANY_FILES", fmt.Sprintf("An upload may carry at most %d files.", maxFiles), 0, nil)
			}
			meta.Handle = len(form.files) + 1
			meta.Name = filename
			meta.Type = strings.ToLower(part.Header.Get("Content-Type"))
			if meta.Type == "" {
				meta.Type = "text/plain"
			}
			if err := form.stageFile(part, &meta); err != nil {
				return nil, err
			}
		} else if _, err := io.Copy(io.Discard, part); err != nil {
			return nil, multipartError(err)
		}
		if len(form.parts) >= 1000 {
			return nil, multipartError(multipart.ErrMessageTooLarge)
		}
		form.parts = append(form.parts, meta)
	}
	// The multipart parser ends at the closing boundary. Apply the body limit
	// to any remaining epilogue as well.
	if _, err := io.Copy(io.Discard, body); err != nil {
		return nil, multipartError(err)
	}
	return form, nil
}

func (form *StagedForm) stageFile(part io.Reader, meta *FormPart) error {
	if form.dir == "" {
		dir, err := os.MkdirTemp("", "nocobase-form-")
		if err != nil {
			return err
		}
		form.dir = dir
	}
	file, err := os.CreateTemp(form.dir, "part-")
	if err != nil {
		return err
	}
	input := &partReader{Reader: part}
	size, err := io.Copy(file, io.LimitReader(input, form.plan.limit+1))
	closeErr := file.Close()
	if input.err != nil {
		return multipartError(input.err)
	}
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if size > form.plan.limit {
		return form.plan.tooLarge()
	}
	meta.Size = size
	form.files = append(form.files, stagedFile{path: file.Name(), index: len(form.parts)})
	return nil
}

// Parts returns the form entries in wire order, without file or field contents.
func (form *StagedForm) Parts() []FormPart {
	return slices.Clone(form.parts)
}

// Put publishes one staged file and consumes its handle on success.
func (form *StagedForm) Put(ctx context.Context, handle int, key string) (FileRecord, error) {
	form.mu.Lock()
	defer form.mu.Unlock()
	if form.closed || handle <= 0 || handle > len(form.files) || form.files[handle-1].used {
		return FileRecord{}, fileError(apierror.InvalidArgument, "INVALID_FILE", "Invalid staged file handle.", 0, nil)
	}
	staged := &form.files[handle-1]
	meta := form.parts[staged.index]
	filename := SanitizeFilename(meta.Name)
	ext := filenameExtension(filename)
	id, _, _ := strings.Cut(path.Base(key), ".")
	if !idPattern.MatchString(id) || id[14] != '4' || !strings.ContainsRune("89ab", rune(id[19])) ||
		key != objectKey(form.plan.prefix, id, ext) {
		return FileRecord{}, ErrInvalidKey
	}
	file, err := os.Open(staged.path)
	if err != nil {
		return FileRecord{}, err
	}
	defer file.Close()
	record, err := form.plan.store(ctx, id, filename, ext, meta.Type, file, meta.Size)
	if err != nil {
		return FileRecord{}, err
	}
	staged.used = true
	return record, nil
}

// Close removes the temporary files and prevents further puts.
func (form *StagedForm) Close() error {
	form.mu.Lock()
	defer form.mu.Unlock()
	form.closed = true
	if form.dir == "" {
		return nil
	}
	if err := os.RemoveAll(form.dir); err != nil {
		return err
	}
	form.dir = ""
	return nil
}
