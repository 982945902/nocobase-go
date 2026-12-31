package appearance

import (
	"bytes"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"nocobase.local/server/internal/apierror"
)

const (
	assetLimit     = 2 * 1024 * 1024
	multipartLimit = assetLimit + 16*1024
	assetDirectory = "appearance"
)

type imageType struct {
	contentType string
	aliases     []string
}

var imageTypes = map[string]imageType{
	".png":  {contentType: "image/png"},
	".jpg":  {"image/jpeg", []string{"image/pjpeg"}},
	".jpeg": {"image/jpeg", []string{"image/pjpeg"}},
	".webp": {contentType: "image/webp"},
	".svg":  {contentType: "image/svg+xml"},
	".ico":  {"image/x-icon", []string{"image/vnd.microsoft.icon", "image/ico"}},
}

var (
	assetName   = regexp.MustCompile(`^[0-9a-f-]{36}\.(png|jpe?g|webp|svg|ico)$`)
	svgPreamble = regexp.MustCompile(`(?is)^(?:<\?.*?\?>|<!--.*?-->|<!doctype\b[^>\[\]]*(?:\[.*?\])?\s*>)`)
	svgRoot     = regexp.MustCompile(`(?i)^<svg[\s/>]`)
)

func assetError(status apierror.Status, reason, message string, httpStatus int) error {
	return apierror.New(apierror.Options{Status: status, Reason: reason, Domain: "config", Message: message, HTTPStatus: httpStatus})
}

func UploadTooLarge() error {
	return assetError(apierror.InvalidArgument, "FILE_TOO_LARGE", "A brand image may have at most 2 MB.", http.StatusRequestEntityTooLarge)
}

func (s service) upload(w http.ResponseWriter, r *http.Request) {
	if _, _, err := s.authorize(r, manageAccess); err != nil {
		apierror.Write(w, r, err)
		return
	}
	if r.ContentLength > multipartLimit {
		apierror.Write(w, r, UploadTooLarge())
		return
	}
	if !s.cfg.StoreEnabled() {
		apierror.Write(w, r, assetError(apierror.FailedPrecondition, "CONFIG_STORE_DISABLED", "The application has no configuration store, so a brand image cannot be saved here.", 0))
		return
	}
	if s.disk == "" {
		apierror.Write(w, r, assetError(apierror.FailedPrecondition, "DRIVE_UNAVAILABLE", "The application has no default disk to store images on.", 0))
		return
	}
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType != "multipart/form-data" && !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "multipart/form-data") {
		apierror.Write(w, r, assetError(apierror.InvalidArgument, "UNSUPPORTED_MEDIA_TYPE", "Expected multipart/form-data.", http.StatusUnsupportedMediaType))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, multipartLimit)
	if err := r.ParseMultipartForm(multipartLimit); err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			apierror.Write(w, r, UploadTooLarge())
		} else {
			apierror.Write(w, r, assetError(apierror.InvalidArgument, "INVALID_FILE", "Invalid multipart body.", 0))
		}
		return
	}
	defer r.MultipartForm.RemoveAll()
	if _, err := io.Copy(io.Discard, r.Body); err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			apierror.Write(w, r, UploadTooLarge())
		} else {
			apierror.Write(w, r, assetError(apierror.InvalidArgument, "INVALID_FILE", "Invalid multipart body.", 0))
		}
		return
	}
	files := r.MultipartForm.File["file"]
	if len(files) != 1 || len(r.MultipartForm.Value["file"]) != 0 {
		apierror.Write(w, r, assetError(apierror.InvalidArgument, "INVALID_FILE", "Send exactly one image as the `file` field.", 0))
		return
	}
	if files[0].Size > assetLimit {
		apierror.Write(w, r, UploadTooLarge())
		return
	}
	extension := strings.ToLower(filepath.Ext(files[0].Filename))
	kind, recognized := imageTypes[extension]
	contentType := strings.ToLower(files[0].Header.Get("Content-Type"))
	invalid := assetError(apierror.InvalidArgument, "INVALID_FILE", "Use a PNG, JPEG, WebP, SVG or ICO image.", 0)
	if !recognized || (contentType != "" && contentType != kind.contentType && !slices.Contains(kind.aliases, contentType)) {
		apierror.Write(w, r, invalid)
		return
	}
	file, err := files[0].Open()
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	defer file.Close()
	data := make([]byte, files[0].Size)
	if _, err := io.ReadFull(file, data); err != nil {
		apierror.Write(w, r, err)
		return
	}
	if !matchesSignature(data, extension) {
		apierror.Write(w, r, invalid)
		return
	}
	id, err := uuid.NewRandom()
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	name := id.String() + extension
	if err := s.saveAsset(name, data); err != nil {
		apierror.Write(w, r, err)
		return
	}
	writeData(w, http.StatusCreated, map[string]string{"url": assetPath + "/" + name})
}

func (s service) saveAsset(name string, data []byte) error {
	if err := os.MkdirAll(s.disk, 0755); err != nil {
		return err
	}
	disk, err := os.OpenRoot(s.disk)
	if err != nil {
		return err
	}
	defer disk.Close()
	if err := disk.Mkdir(assetDirectory, 0755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	path := filepath.Join(assetDirectory, name)
	file, err := disk.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		_ = disk.Remove(path)
		return err
	}
	return nil
}

func (s service) asset(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("file")
	notFound := assetError(apierror.NotFoundStatus, "APPEARANCE_ASSET_NOT_FOUND", "No brand image has this name.", 0)
	if !assetName.MatchString(name) || s.disk == "" {
		apierror.Write(w, r, notFound)
		return
	}
	disk, err := os.OpenRoot(s.disk)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			err = notFound
		}
		apierror.Write(w, r, err)
		return
	}
	defer disk.Close()
	file, err := disk.Open(filepath.Join(assetDirectory, name))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			err = notFound
		}
		apierror.Write(w, r, err)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		apierror.Write(w, r, notFound)
		return
	}
	ext := filepath.Ext(name)
	header := w.Header()
	header.Set("Content-Type", imageTypes[ext].contentType)
	header.Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Cache-Control", "public, max-age=31536000, immutable")
	if ext == ".svg" {
		header.Set("Content-Security-Policy", "sandbox; default-src 'none'; style-src 'unsafe-inline'")
	}
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, file)
	}
}

func matchesSignature(data []byte, extension string) bool {
	switch extension {
	case ".png":
		return bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n"))
	case ".jpg", ".jpeg":
		return bytes.HasPrefix(data, []byte("\xff\xd8\xff"))
	case ".webp":
		return len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP"
	case ".ico":
		return bytes.HasPrefix(data, []byte("\x00\x00\x01\x00"))
	case ".svg":
		text := strings.TrimSpace(strings.TrimPrefix(string(data[:min(len(data), 4096)]), "\ufeff"))
		for {
			prefix := svgPreamble.FindStringIndex(text)
			if prefix == nil {
				return svgRoot.MatchString(text)
			}
			text = strings.TrimSpace(text[prefix[1]:])
		}
	}
	return false
}
