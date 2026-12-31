package knowledge

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/drive"
)

// TextExtractor reads an uploaded file. Unsupported types
// return ErrUnsupportedFile and remain available for download.
type TextExtractor interface {
	Extract(context.Context, string, io.Reader) (string, error)
}

var ErrUnsupportedFile = errors.New("unsupported file type")

type upload struct {
	row        record
	inserted   bool
	prepared   bool
	content    string
	status     string
	parseError any
}

func filesUnavailable() error {
	return invalid("FILES_UNAVAILABLE", "This application stores no files.")
}

func (s *service) uploadDisk() (*drive.Disk, error) {
	if s.h.Drive == nil {
		return nil, filesUnavailable()
	}
	disk, err := s.h.Drive.Use(s.disk)
	if err != nil {
		return nil, invalid("FILES_UNAVAILABLE", "The storage disk is unavailable.")
	}
	return disk, nil
}

func (r *request) acceptFile(source io.Reader, name, kind string) (*upload, error) {
	disk, err := r.s.uploadDisk()
	if err != nil {
		return nil, err
	}
	name = drive.SanitizeFilename(name)
	if name == "." || name == ".." {
		name = "file"
	}
	kind, _, _ = mime.ParseMediaType(kind)
	if kind == "" || kind == "application/octet-stream" {
		kind = ""
		if dot := strings.LastIndexByte(name, '.'); dot > 0 {
			kind, _, _ = mime.ParseMediaType(mime.TypeByExtension(strings.ToLower(name[dot:])))
		}
		if kind == "" {
			buffered := bufio.NewReaderSize(source, 512)
			sample, err := buffered.Peek(512)
			if err != nil && !errors.Is(err, io.EOF) {
				return nil, err
			}
			kind = http.DetectContentType(sample)
			kind, _, _ = mime.ParseMediaType(kind)
			source = buffered
		}
	}
	prefix := "knowledge"
	digest := sha256.New()
	stored, err := r.s.h.Drive.Upload(r.ctx, drive.UploadOptions{
		Disk: disk.Name(), StoragePrefix: &prefix, MaxFileBytes: r.s.maxBytes, Private: true,
	}, drive.UploadInput{Filename: name, MIMEType: kind, Body: io.TeeReader(source, digest)})
	if errors.Is(err, drive.ErrTooLarge) {
		return nil, failure(413, "FILE_TOO_LARGE", "The file exceeds the upload size limit.")
	}
	if errors.Is(err, drive.ErrInvalidVisibility) {
		return nil, invalid("FILES_UNAVAILABLE", "The storage disk cannot store private files.")
	}
	if err != nil {
		return nil, err
	}
	author := r.authorIdentity()
	row := record{
		"id": stored.ID, "disk": stored.Disk, "key": stored.Key, "filename": stored.Filename,
		"ext": stored.Ext, "mimeType": stored.MIMEType, "size": stored.Size,
		"uploaderKind": author.Type, "uploaderId": author.ID, "sha256": hex.EncodeToString(digest.Sum(nil)),
		"createdAt": iso(stored.CreatedAt), "updatedAt": iso(stored.UpdatedAt),
	}
	return &upload{row: row}, nil
}

func (r *request) multipart(allowed string) (record, *upload, error) {
	if r.s.h.Drive == nil {
		return nil, nil, filesUnavailable()
	}
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media != "multipart/form-data" {
		return nil, nil, failure(415, "UNSUPPORTED_CONTENT_TYPE", "Use multipart/form-data for uploads.")
	}
	r.Body = http.MaxBytesReader(r.w, r.Body, r.s.maxBytes+(1<<20))
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		var maxSize *http.MaxBytesError
		if errors.As(err, &maxSize) {
			return nil, nil, failure(413, "FILE_TOO_LARGE", "The file exceeds the upload size limit.")
		}
		return nil, nil, invalid("INVALID_ARGUMENT", "Invalid multipart upload.")
	}
	defer r.MultipartForm.RemoveAll()
	if len(r.MultipartForm.File["file"]) != 1 || len(r.MultipartForm.File) != 1 {
		return nil, nil, invalid("INVALID_FILE", "Upload one file.")
	}
	fields := record{}
	for key, values := range r.MultipartForm.Value {
		if len(values) != 1 || len(values[0]) > 4000 {
			return nil, nil, invalid("INVALID_ARGUMENT", "Invalid upload field: "+key)
		}
		if key == "expectedVersion" || key == "baseVersion" {
			number, err := parameter(values[0], 0, 1, 1<<31-1)
			if err != nil || number == 0 {
				return nil, nil, invalid("INVALID_VERSION", "Invalid upload version.")
			}
			fields[key] = float64(number)
		} else {
			fields[key] = values[0]
		}
	}
	if err := checked(fields, "", allowed); err != nil {
		return nil, nil, err
	}
	f, header, err := r.FormFile("file")
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	file, err := r.acceptFile(f, header.Filename, header.Header.Get("Content-Type"))
	return fields, file, err
}

func (r *request) insertFile(file *upload) error {
	_, err := set(r.ctx, r.db, "kb_files", "", file.row)
	file.inserted = err == nil
	return err
}

func (r *request) discard(file *upload) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.ctx), 20*time.Second)
	defer cancel()
	if file.inserted {
		// A failed commit can be ambiguous. Preserve the object if we cannot establish it has no row.
		row, err := one(ctx, r.s.h.DB, "kb_files", `WHERE "id"=?`, file.row["id"])
		if err != nil || row != nil {
			return
		}
	}
	_ = r.removeStored(ctx, file.row)
}

func (r *request) storedDisk(row record) (*drive.Disk, error) {
	if r.s.h.Drive == nil {
		return nil, filesUnavailable()
	}
	disk := str(row["disk"])
	if disk == "" {
		return nil, drive.ErrDiskNotFound
	}
	return r.s.h.Drive.Use(disk)
}

func (r *request) removeStored(ctx context.Context, row record) error {
	disk, err := r.storedDisk(row)
	if err != nil {
		return err
	}
	return disk.DeleteContext(ctx, str(row["key"]))
}

func (r *request) openFile(ctx context.Context, row record) (*os.File, error) {
	disk, err := r.storedDisk(row)
	if err != nil {
		return nil, err
	}
	return disk.OpenContext(ctx, str(row["key"]))
}

func (r *request) prepareFile(file *upload) {
	if file.prepared {
		return
	}
	file.prepared = true
	ctx, cancel := context.WithTimeout(r.ctx, 20*time.Second)
	defer cancel()
	source, err := r.openFile(ctx, file.row)
	if err == nil {
		defer source.Close()
		file.content, err = r.s.options.Extractor.Extract(ctx, str(file.row["ext"]), source)
	}
	switch {
	case errors.Is(err, ErrUnsupportedFile):
		file.content = ""
		file.status = "unsupported"
	case err != nil:
		file.content = ""
		file.status = "failed"
		file.parseError = truncate(err.Error(), 500)
	case r.s.ingest != nil:
		file.content = truncate(file.content, 1_000_000)
		file.status = "ready"
	case chars(file.content) > 1_000_000:
		file.content = ""
		file.status = "failed"
		file.parseError = "The extracted text exceeds its budget."
	default:
		file.status = "ready"
	}
}
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for at, ch := range s {
		if ch > 0xffff {
			n--
		}
		n--
		if n < 0 {
			return s[:at]
		}
	}
	return s
}
func (f *upload) apply(v versionChange) versionChange {
	v.file, v.content, v.hash, v.parseStatus, v.parseError = f.row["id"], f.content, str(f.row["sha256"]), f.status, f.parseError
	return v
}

func (r *request) uploadDoc() error {
	body, file, err := r.multipart("scope scopeId parentId title slug summary")
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			r.discard(file)
		}
	}()
	ref, err := r.scope(str(body["scope"]), str(body["scopeId"]))
	if err != nil {
		return err
	}
	parent, err := parentField(body)
	if err != nil {
		return err
	}
	if _, err := r.verifyParent(nil, ref, parent, Edit, 1); err != nil {
		return err
	}
	if str(body["title"]) == "" {
		body["title"] = truncate(str(file.row["filename"]), 200)
	}
	v, err := articleFields(body, "file")
	if err != nil {
		return err
	}
	r.prepareFile(file)
	var id string
	err = r.transact(func() error {
		if err := r.insertFile(file); err != nil {
			return err
		}
		var err error
		id, err = r.insertDoc(ref, parent, "file", str(body["slug"]), file.apply(v))
		return err
	})
	if err != nil {
		return err
	}
	committed = true
	return r.sendDoc(id, 200)
}

func (r *request) replaceFile() error {
	id := r.PathValue("id")
	if _, err := r.permitDoc(id, Edit); err != nil {
		return err
	}
	body, file, err := r.multipart("expectedVersion note")
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			r.discard(file)
		}
	}()
	note, err := textField(body, "note", 500, false, true)
	if err != nil {
		return err
	}
	r.prepareFile(file)
	err = r.transact(func() error {
		state, err := r.permitDoc(id, Edit)
		if err != nil {
			return err
		}
		if state.doc["kind"] != "file" {
			return invalid("INVALID_FILE", "This document is not a file.")
		}
		if state.doc["archivedAt"] != nil {
			return archived()
		}
		expected := integer(state.doc["currentVersion"])
		if _, ok := body["expectedVersion"]; ok {
			expected, err = numberField(body, "expectedVersion", 1)
			if err != nil {
				return err
			}
		}
		if err := r.insertFile(file); err != nil {
			return err
		}
		data := file.apply(versionChange{title: str(state.doc["title"]), summary: str(state.doc["summary"]), note: nilIfEmpty(note)})
		_, err = r.appendVersion(state, data, expected)
		return err
	})
	if err != nil {
		return err
	}
	committed = true
	return r.sendDoc(id, 200)
}

func fileMissing() error { return failure(404, "FILE_NOT_FOUND", "Knowledge file not found.") }

func (r *request) docFileURL(id string, version int) string {
	url := r.fileURL("docs", id)
	if version > 0 {
		url += "?version=" + strconv.Itoa(version)
	}
	return url
}
func (r *request) fileURL(collection, id string) string {
	return strings.TrimRight(r.s.h.Config.App.PublicBasePath, "/") + "/api/knowledge/" + collection + "/" + url.PathEscape(id) + "/file"
}
func (r *request) fileInfo(id any, version record, link string) (record, error) {
	row, err := one(r.ctx, r.db, "kb_files", `WHERE "id"=?`, id)
	if err != nil || row == nil {
		return nil, err
	}
	separator := "?"
	if strings.Contains(link, "?") {
		separator = "&"
	}
	return record{"id": row["id"], "filename": row["filename"], "ext": row["ext"], "mimeType": row["mimeType"], "size": row["size"], "parseStatus": version["parseStatus"], "parseError": version["parseError"], "contentUrl": link, "downloadUrl": link + separator + "download=true"}, nil
}
func (r *request) downloadDoc() error {
	state, err := r.permitDoc(r.PathValue("id"), Read)
	if err != nil {
		return err
	}
	number, err := versionQuery(r.URL.Query())
	if err != nil {
		return err
	}
	if number == 0 {
		number = integer(state.doc["currentVersion"])
	}
	row, err := r.findVersion(state.doc["id"], number)
	if err != nil {
		return err
	}
	return r.serveFile(row["fileId"])
}
func (r *request) serveFile(id any) error {
	if id == nil {
		return fileMissing()
	}
	row, err := one(r.ctx, r.db, "kb_files", `WHERE "id"=?`, id)
	if err != nil {
		return err
	}
	if row == nil {
		return fileMissing()
	}
	f, err := r.openFile(r.ctx, row)
	if errors.Is(err, os.ErrNotExist) {
		return fileMissing()
	}
	if err != nil {
		return err
	}
	defer f.Close()
	disposition := "attachment"
	kind, _, err := mime.ParseMediaType(str(row["mimeType"]))
	if err != nil {
		kind = "application/octet-stream"
	}
	if r.URL.Query().Get("download") != "true" {
		switch kind {
		case "image/png", "image/jpeg", "image/gif", "image/webp", "image/avif", "image/bmp", "application/pdf", "text/plain", "text/markdown", "text/csv":
			disposition = "inline"
		}
	}
	r.w.Header().Set("Content-Type", kind)
	r.w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": str(row["filename"])}))
	r.w.Header().Set("X-Content-Type-Options", "nosniff")
	r.w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	r.w.Header().Set("Cache-Control", "private, no-store")
	http.ServeContent(r.w, r.Request, str(row["filename"]), time.Time{}, f)
	return nil
}
func (r *request) reparse() error {
	body, err := r.body()
	if err != nil {
		return err
	}
	if err := checked(body, "", "version"); err != nil {
		return err
	}
	id := r.PathValue("id")
	state, err := r.permitDoc(id, Edit)
	if err != nil {
		return err
	}
	number := integer(state.doc["currentVersion"])
	if _, ok := body["version"]; ok {
		number, err = numberField(body, "version", 1)
		if err != nil {
			return err
		}
	}
	row, err := r.findVersion(id, number)
	if err != nil {
		return err
	}
	if row["fileId"] == nil {
		return fileMissing()
	}
	if row["parseStatus"] != "failed" {
		return failure(409, "KNOWLEDGE_NOT_FAILED", "Only a failed extraction can be retried.")
	}
	file, err := one(r.ctx, r.db, "kb_files", `WHERE "id"=?`, row["fileId"])
	if err != nil {
		return err
	}
	if file == nil {
		return fileMissing()
	}
	parsed := &upload{row: file}
	r.prepareFile(parsed)
	if err := r.transact(func() error {
		state, err := r.permitDoc(id, Edit)
		if err != nil {
			return err
		}
		fresh, err := r.findVersion(state.doc["id"], number)
		if err != nil {
			return err
		}
		if fresh["parseStatus"] != "failed" {
			return failure(409, "KNOWLEDGE_NOT_FAILED", "This extraction has already finished.")
		}
		return r.finishParsing(fresh, parsed, state.doc, state.space)
	}); err != nil {
		return err
	}
	return r.sendDoc(id, 200)
}

// ResumeFileIngestion recovers file versions left parsing by an interrupted
// process. The host may call it at startup and periodically in bounded batches.
func ResumeFileIngestion(ctx context.Context, h *host.Host, options Options, limit int) (int, error) {
	return newService(h, options).resumeIngestion(ctx, limit)
}

func (s *service) resumeIngestion(ctx context.Context, limit int) (int, error) {
	invoke := s.parseRunner.Load()
	if s.ingest != nil && invoke == nil {
		return 0, nil
	}
	h := s.h
	r := &request{ctx: ctx, s: s, db: h.DB}
	rows, err := read(ctx, h.DB, "kb_doc_versions", `WHERE "parse_status"='parsing' ORDER BY "created_at"`+limitRows(h.DB, "?"), min(max(limit, 1), 100))
	if err != nil {
		return 0, err
	}
	completed := 0
	for _, row := range rows {
		stored, err := one(ctx, h.DB, "kb_files", `WHERE "id"=?`, row["fileId"])
		if err != nil {
			return completed, err
		}
		parsed := &upload{row: stored}
		if stored == nil {
			parsed.status, parsed.parseError = "failed", "The file is gone."
		} else {
			r.prepareFile(parsed)
		}
		err = r.transact(func() error {
			doc, err := r.findDoc(str(row["docId"]))
			if err != nil || doc == nil {
				return err
			}
			space, err := r.spaceByID(doc["spaceId"])
			if err != nil || space == nil {
				return err
			}
			fresh, err := r.findVersion(doc["id"], integer(row["version"]))
			if err != nil || fresh["parseStatus"] != "parsing" {
				return err
			}
			if invoke != nil {
				if err := r.finishExtraction(fresh, parsed, doc, space, *invoke); err != nil {
					return err
				}
				completed++
				return nil
			}
			if err := r.finishParsing(fresh, parsed, doc, space); err != nil {
				return err
			}
			completed++
			return nil
		})
		if err != nil {
			return completed, err
		}
	}
	return completed, nil
}

// The caller checks the current parse status while holding the document write lock.
func (r *request) finishParsing(row record, parsed *upload, doc, space record) error {
	if _, err := set(r.ctx, r.db, "kb_doc_versions", `WHERE "id"=?`, record{"parseStatus": parsed.status, "parseError": parsed.parseError, "content": parsed.content}, row["id"]); err != nil {
		return err
	}
	if integer(row["version"]) == integer(doc["currentVersion"]) {
		return r.replaceChunks(doc, space, integer(row["version"]), parsed.content)
	}
	r.changed(str(space["id"]), str(doc["id"]), "")
	return nil
}
