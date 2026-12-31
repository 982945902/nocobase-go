// Package spa serves a built NocoBase client at the application's public mount path.
package spa

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

const immutable = "public, max-age=31536000, immutable"

type Projection func(context.Context) (config, public map[string]any, err error)

// New serves dir/index.html and the build's assets. Requests must retain the full
// application URL path. Config and public contain resolved browser values.
func New(dir, basePath string, config, public map[string]any, projection ...Projection) (http.Handler, error) {
	if len(projection) > 1 {
		return nil, fmt.Errorf("expected at most one browser configuration source")
	}
	basePath = strings.Trim(strings.TrimSpace(basePath), "/")
	if basePath != "" {
		if !validPath(basePath) || strings.ContainsAny(basePath, "%?#") {
			return nil, fmt.Errorf("invalid SPA base path %q", basePath)
		}
		basePath = "/" + basePath
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve SPA directory: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open SPA directory: %w", err)
	}
	defer root.Close()
	index, err := openRegular(root, "index.html")
	if err != nil {
		return nil, fmt.Errorf("open SPA index: %w", err)
	}
	index.Close()

	page, err := newPageRenderer((&url.URL{Path: basePath}).EscapedPath(), config, public)
	if err != nil {
		return nil, fmt.Errorf("encode SPA runtime config: %w", err)
	}
	h := &handler{dir: dir, basePath: basePath, page: page}
	if len(projection) == 1 {
		h.project = projection[0]
	}
	return h, nil
}

type handler struct {
	dir      string
	basePath string
	page     pageRenderer
	project  Projection
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name, valid := h.relativePath(r.URL)
	if !valid {
		notFound(w, r)
		return
	}

	segment, _, _ := strings.Cut(name, "/")
	switch segment {
	case "api", "@vite", "@id", "@fs", "@react-refresh":
		notFound(w, r)
		return
	}
	if name == "ws" {
		notFound(w, r)
		return
	}

	cache := "no-cache"
	asset := segment == "assets" || segment == "runtime-modules"
	if segment == "assets" {
		cache = immutable
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		if asset {
			w.Header().Set("Allow", "GET, HEAD")
			writeError(w, r, http.StatusMethodNotAllowed, `{"error":"Method not allowed"}`)
		} else {
			notFound(w, r)
		}
		return
	}

	root, err := os.OpenRoot(h.dir)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, `{"error":"Internal server error"}`)
		return
	}
	defer root.Close()

	if name != "" && name != "index.html" && serveAsset(w, r, root, name, cache) {
		return
	}
	if asset || !isPageRequest(r, name) {
		notFound(w, r)
		return
	}

	index, err := openRegular(root, "index.html")
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, `{"error":"Internal server error"}`)
		return
	}
	defer index.Close()
	if r.Method == http.MethodHead {
		setPageHeaders(w.Header())
		return
	}
	body, err := io.ReadAll(index)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, `{"error":"Internal server error"}`)
		return
	}
	page := h.page
	if h.project != nil {
		config, public, err := h.project(r.Context())
		if err == nil {
			page, err = newPageRenderer(h.page.basePath, config, public)
		}
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, `{"error":"Internal server error"}`)
			return
		}
	}
	setPageHeaders(w.Header())
	_, _ = io.WriteString(w, page.render(string(body)))
}

func (h *handler) relativePath(requestURL *url.URL) (string, bool) {
	// URL.Path is already decoded. Encoded separators must not change segment boundaries.
	raw := strings.ToLower(requestURL.RawPath)
	if strings.Contains(raw, "%2f") || strings.Contains(raw, "%5c") {
		return "", false
	}
	fullPath := requestURL.Path
	if h.basePath != "" && fullPath == h.basePath {
		return "", true
	}
	name, ok := strings.CutPrefix(fullPath, h.basePath+"/")
	return name, ok && (name == "" || validPath(strings.TrimSuffix(name, "/")))
}

func validPath(name string) bool {
	if name == "." || !fs.ValidPath(name) || strings.ContainsAny(name, "\\\x00\r\n") {
		return false
	}
	for segment := range strings.SplitSeq(name, "/") {
		if strings.HasPrefix(segment, ".") {
			return false
		}
	}
	return true
}

func isPageRequest(r *http.Request, name string) bool {
	switch strings.ToLower(r.Header.Get("Sec-Fetch-Dest")) {
	case "", "document", "iframe", "frame", "empty":
	default:
		return false
	}
	for field := range strings.SplitSeq(r.URL.RawQuery, "&") {
		key, _, _ := strings.Cut(field, "=")
		key, _ = url.QueryUnescape(key)
		switch key {
		case "html-proxy", "import", "raw", "url", "worker", "sharedworker":
			return false
		}
	}
	ext := strings.ToLower(path.Ext(strings.TrimSuffix(name, "/")))
	if ext != "" && ext != ".html" {
		return false
	}
	accept := strings.ToLower(r.Header.Get("Accept"))
	return accept == "" || strings.Contains(accept, "text/html") || strings.Contains(accept, "*/*")
}

func openRegular(root *os.Root, name string) (*os.File, error) {
	info, err := root.Stat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	return root.Open(name)
}

func serveAsset(w http.ResponseWriter, r *http.Request, root *os.Root, name, cache string) bool {
	if strings.HasSuffix(name, "/") {
		return false
	}
	file, err := openRegular(root, name)
	if err != nil {
		return false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	setAssetHeaders(w.Header(), name, cache, info)
	if r.Method == http.MethodGet {
		_, _ = io.Copy(w, file)
	}
	return true
}

func setAssetHeaders(headers http.Header, name, cache string, info fs.FileInfo) {
	contentType := contentTypes[strings.ToLower(path.Ext(name))]
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	headers.Set("Cache-Control", cache)
	headers.Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	headers.Set("Content-Type", contentType)
	headers.Set("Last-Modified", info.ModTime().UTC().Format(http.TimeFormat))
}

func setPageHeaders(headers http.Header) {
	headers.Set("Cache-Control", "no-cache")
	headers.Set("Content-Type", "text/html; charset=utf-8")
}

func notFound(w http.ResponseWriter, r *http.Request) {
	writeError(w, r, http.StatusNotFound, `{"error":"Not found"}`)
}

func writeError(w http.ResponseWriter, r *http.Request, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, body)
	}
}

var contentTypes = map[string]string{
	".css":         "text/css; charset=utf-8",
	".gif":         "image/gif",
	".html":        "text/html; charset=utf-8",
	".ico":         "image/x-icon",
	".jpeg":        "image/jpeg",
	".jpg":         "image/jpeg",
	".js":          "text/javascript; charset=utf-8",
	".json":        "application/json; charset=utf-8",
	".map":         "application/json; charset=utf-8",
	".mjs":         "text/javascript; charset=utf-8",
	".png":         "image/png",
	".svg":         "image/svg+xml",
	".txt":         "text/plain; charset=utf-8",
	".wasm":        "application/wasm",
	".webmanifest": "application/manifest+json",
	".webp":        "image/webp",
	".woff":        "font/woff",
	".woff2":       "font/woff2",
}
