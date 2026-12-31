package drive

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"nocobase.local/server/internal/apierror"
)

func newStagingService(t *testing.T) (*Service, *Disk) {
	t.Helper()
	disk := &Disk{name: "local", location: t.TempDir(), visibility: "public", maxFileSizeMb: 2}
	return &Service{defaultDisk: disk.name, disks: map[string]diskEntry{disk.name: {disk: disk}}}, disk
}

type stagedTestPart struct {
	field, name, mime, body string
}

func stagedRequest(t *testing.T, parts ...stagedTestPart) (string, string) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, part := range parts {
		if part.name == "" {
			if err := writer.WriteField(part.field, part.body); err != nil {
				t.Fatal(err)
			}
			continue
		}
		header := make(textproto.MIMEHeader)
		header.Set("Content-Disposition", multipart.FileContentDisposition(part.field, part.name))
		header.Set("Content-Type", part.mime)
		out, err := writer.CreatePart(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(out, part.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return writer.FormDataContentType(), body.String()
}

func stageRequest(t *testing.T, s *Service, mime string, body io.Reader, options UploadOptions, maxFiles int) (*StagedForm, error) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/upload", body)
	r.Header.Set("Content-Type", mime)
	form, err := s.StageMultipart(httptest.NewRecorder(), r, options, maxFiles)
	if form != nil {
		t.Cleanup(func() {
			if err := form.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	return form, err
}

func checkStagingError(t *testing.T, err error, reason string, code int) {
	t.Helper()
	var failure *apierror.Error
	if !errors.As(err, &failure) {
		t.Fatalf("expected %s error, got %v", reason, err)
	}
	payload := failure.Payload("")
	if payload.Reason != reason || payload.Code != code || payload.Domain != "file" {
		t.Fatalf("expected %s with status %d, got %+v", reason, code, payload)
	}
}

func checkEmptyStaging(t *testing.T, dir string) {
	t.Helper()
	items, err := os.ReadDir(dir)
	if err != nil || len(items) != 0 {
		t.Fatalf("temporary files remain: %v, %v", items, err)
	}
}

func TestStageMultipartPreservesEntriesAndPublishesOnlyOnce(t *testing.T) {
	s, disk := newStagingService(t)
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	limit, err := s.UploadLimitMB("")
	if err != nil || limit != 2 {
		t.Fatalf("default limit = %d, %v", limit, err)
	}
	if _, err := s.UploadLimitMB("missing"); !errors.Is(err, ErrDiskNotFound) {
		t.Fatalf("missing disk limit: %v", err)
	}

	mime, body := stagedRequest(t,
		stagedTestPart{field: "file", body: "ignored field content"},
		stagedTestPart{field: "file", name: `C:\client\one.TXT`, mime: "Text/Plain", body: "good"},
		stagedTestPart{field: "wrong-field", name: "two", mime: "application/octet-stream"},
		stagedTestPart{field: "last", body: "ignored"},
	)
	prefix := "files/nested"
	form, err := stageRequest(t, s, mime, strings.NewReader(body), UploadOptions{StoragePrefix: &prefix, MaxFileBytes: 4, AccessPath: "/assets", Private: true}, 2)
	if err != nil {
		t.Fatal(err)
	}
	wantParts := []FormPart{
		{Field: "file"},
		{Field: "file", Handle: 1, Name: `C:\client\one.TXT`, Type: "text/plain", Size: 4},
		{Field: "wrong-field", Handle: 2, Name: "two", Type: "application/octet-stream"},
		{Field: "last"},
	}
	if parts := form.Parts(); !slices.Equal(parts, wantParts) {
		t.Fatalf("parts = %+v, want %+v", parts, wantParts)
	}
	for _, file := range form.files {
		info, err := os.Stat(file.path)
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Fatalf("staged file mode = %o", mode)
		}
	}
	id := uuid.NewString()
	key := prefix + "/" + id + ".txt"
	if exists, err := disk.Exists(t.Context(), key); exists || err != nil {
		t.Fatalf("object exists before Put: %v, %v", exists, err)
	}
	for _, invalid := range []string{
		"../" + key,
		"local:" + key,
		"local/" + key,
		prefix + "//" + id + ".txt",
		prefix + "/" + id + ".TXT",
		prefix + "/" + id,
		prefix + "/" + id[:14] + "1" + id[15:] + ".txt",
		prefix + "/" + id[:19] + "7" + id[20:] + ".txt",
	} {
		if _, err := form.Put(t.Context(), 1, invalid); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("key %q: %v", invalid, err)
		}
	}
	if _, err := form.Put(t.Context(), 0, key); err == nil {
		t.Fatal("ordinary field has a file handle")
	}
	if err := disk.Put(t.Context(), key, strings.NewReader("first")); err != nil {
		t.Fatal(err)
	}
	if record, err := form.Put(t.Context(), 1, key); !errors.Is(err, fs.ErrExist) || record != (FileRecord{}) {
		t.Fatalf("collision = %+v, %v", record, err)
	}
	checkStoredBody(t, disk, key, "first")

	id = uuid.NewString()
	key = prefix + "/" + id + ".txt"
	record, err := form.Put(t.Context(), 1, key)
	if err != nil {
		t.Fatal(err)
	}
	if record.ID != id || record.Disk != disk.Name() || record.Key != key || record.Filename != "one.TXT" ||
		record.Ext != "txt" || record.MIMEType != "text/plain" || record.Size != 4 || record.ContentURL != "/assets/"+id+".txt" {
		t.Fatalf("wrong record: %+v", record)
	}
	if meta, err := disk.Metadata(key); err != nil || meta.Visibility != "private" {
		t.Fatalf("private object metadata: %+v, %v", meta, err)
	}
	if _, err := form.Put(t.Context(), 1, prefix+"/"+uuid.NewString()+".txt"); err == nil {
		t.Fatal("published handle was reusable")
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	checkEmptyStaging(t, temp)
	checkStoredBody(t, disk, key, "good")
	if _, err := form.Put(t.Context(), 2, prefix+"/"+uuid.NewString()); err == nil {
		t.Fatal("closed form accepted an unused handle")
	}
}

func checkStoredBody(t *testing.T, disk *Disk, key, want string) {
	t.Helper()
	file, err := disk.Open(key)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	got, err := io.ReadAll(file)
	if err != nil || string(got) != want {
		t.Fatalf("stored body = %q, %v, want %q", got, err, want)
	}
}

func TestStageMultipartRejectsAndCleansUp(t *testing.T) {
	s, disk := newStagingService(t)
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	first := stagedTestPart{field: "file", name: "first.txt", mime: "text/plain", body: "good"}
	second := stagedTestPart{field: "another", name: "second.txt", mime: "text/plain", body: "x"}
	mime, exact := stagedRequest(t, first)
	duplicateMIME, duplicate := stagedRequest(t, first, second)
	second.body = "extra"
	largeMIME, large := stagedRequest(t, first, second)
	const limit = 4
	bodyLimit := int(multipartBodyLimit(limit, 1))
	padded := exact + strings.Repeat("x", bodyLimit-len(exact))
	fieldMIME, fieldBody := stagedRequest(t, first, stagedTestPart{field: "note", body: strings.Repeat("x", bodyLimit)})
	form, err := stageRequest(t, s, mime, io.MultiReader(strings.NewReader(padded)), UploadOptions{MaxFileBytes: limit, Multiple: true}, 1)
	if err != nil {
		t.Fatalf("exact body and file limits: %v", err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	checkEmptyStaging(t, temp)

	for _, test := range []struct {
		name, mime, body, reason string
		maxFiles, code           int
		multiple, stream         bool
	}{
		{"second file too large", largeMIME, large, "FILE_TOO_LARGE", 2, 413, true, true},
		{"declared oversized body", mime, padded + "x", "BODY_TOO_LARGE", 1, 413, false, false},
		{"oversized epilogue", mime, padded + "x", "BODY_TOO_LARGE", 1, 413, false, true},
		{"oversized ordinary field", fieldMIME, fieldBody, "BODY_TOO_LARGE", 1, 413, false, true},
		{"duplicate single file", duplicateMIME, duplicate, "INVALID_FILE", 1, 400, false, true},
		{"duplicate multi file", duplicateMIME, duplicate, "TOO_MANY_FILES", 1, 400, true, true},
		{"missing boundary", "multipart/form-data; charset=utf-8", exact, "INVALID_MULTIPART", 1, 400, false, true},
		{"missing closing boundary", mime, exact[:strings.LastIndex(exact, "\r\n--")], "INVALID_MULTIPART", 1, 400, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var body io.Reader = strings.NewReader(test.body)
			if test.stream {
				body = io.MultiReader(body)
			}
			form, err := stageRequest(t, s, test.mime, body, UploadOptions{MaxFileBytes: limit, Multiple: test.multiple}, test.maxFiles)
			if form != nil {
				t.Fatalf("failed stage returned a form: %+v", form.Parts())
			}
			checkStagingError(t, err, test.reason, test.code)
			checkEmptyStaging(t, temp)
			checkEmptyStaging(t, disk.location)
		})
	}
}

func TestStageMultipartConcurrentPutsAreExclusive(t *testing.T) {
	s, disk := newStagingService(t)
	const filename = "same.txt"
	key := "objects/" + uuid.NewString() + ".txt"
	start := make(chan struct{})
	type result struct {
		body   string
		record FileRecord
		err    error
	}
	results := make(chan result, 2)
	bodies := []string{"first", "second"}
	forms := make([]*StagedForm, len(bodies))
	for i, body := range bodies {
		mime, payload := stagedRequest(t, stagedTestPart{field: "file", name: filename, mime: "text/plain", body: body})
		form, err := stageRequest(t, s, mime, strings.NewReader(payload), UploadOptions{}, 1)
		if err != nil {
			t.Fatal(err)
		}
		forms[i] = form
	}
	for i, form := range forms {
		go func() {
			<-start
			record, err := form.Put(t.Context(), 1, key)
			results <- result{bodies[i], record, err}
		}()
	}
	close(start)
	winner, loser := <-results, <-results
	if winner.err != nil {
		winner, loser = loser, winner
	}
	if winner.err != nil || winner.record.Key != key || !errors.Is(loser.err, fs.ErrExist) || loser.record != (FileRecord{}) {
		t.Fatalf("concurrent puts = %+v, %+v", winner, loser)
	}
	checkStoredBody(t, disk, key, winner.body)
}

func TestStageMultipartStreamsLargeFile(t *testing.T) {
	s, disk := newStagingService(t)
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	const size = 2 << 20
	const boundary = "stream-boundary"
	const header = "--" + boundary + "\r\nContent-Disposition: form-data; name=\"file\"; filename=\"large.bin\"\r\nContent-Type: application/octet-stream\r\n\r\n"
	payload := &stagedPayloadReader{remaining: size, halfway: func() {
		dirs, err := os.ReadDir(temp)
		if err != nil || len(dirs) != 1 {
			t.Fatalf("staging directory during read: %v, %v", dirs, err)
		}
		files, err := os.ReadDir(filepath.Join(temp, dirs[0].Name()))
		if err != nil || len(files) != 1 {
			t.Fatalf("staging files during read: %v, %v", files, err)
		}
		info, err := files[0].Info()
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() <= 0 || info.Size() >= size {
			t.Fatalf("staged byte count halfway through input = %d", info.Size())
		}
	}}
	body := io.MultiReader(strings.NewReader(header), payload, strings.NewReader("\r\n--"+boundary+"--\r\n"))
	form, err := stageRequest(t, s, "multipart/form-data; boundary="+boundary, body, UploadOptions{}, 1)
	if err != nil {
		t.Fatal(err)
	}
	parts := form.Parts()
	if payload.halfway != nil || len(parts) != 1 || parts[0].Size != size {
		t.Fatalf("unexpected staged form: %+v", parts)
	}
	key := "objects/" + uuid.NewString() + ".bin"
	record, err := form.Put(t.Context(), 1, key)
	if err != nil || record.Size != size {
		t.Fatalf("large put = %+v, %v", record, err)
	}
	file, err := disk.Open(key)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var last [2]byte
	if _, err := file.ReadAt(last[:], size-2); err != nil || string(last[:]) != "xx" {
		t.Fatalf("last bytes = %q, %v", last, err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	checkEmptyStaging(t, temp)
}

type stagedPayloadReader struct {
	remaining int
	halfway   func()
}

func (r *stagedPayloadReader) Read(p []byte) (int, error) {
	if r.remaining == 0 {
		return 0, io.EOF
	}
	if r.remaining <= 1<<20 && r.halfway != nil {
		r.halfway()
		r.halfway = nil
	}
	n := min(len(p), r.remaining)
	for i := range p[:n] {
		p[i] = 'x'
	}
	r.remaining -= n
	return n, nil
}
