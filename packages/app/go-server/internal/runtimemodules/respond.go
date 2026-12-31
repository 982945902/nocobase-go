package runtimemodules

import (
	"net/http"
	"strconv"
	"strings"
)

// Respond serves a file after the caller authorizes the source and checks its
// content hash. file is the path after that hash, including the build ID.
func Respond(w http.ResponseWriter, r *http.Request, build *Build, file string, immutable bool) {
	var output File
	var found bool
	if build != nil {
		if name, ok := strings.CutPrefix(file, build.ID+"/"); ok {
			output, found = build.Files[name]
		}
	}
	headers := w.Header()
	headers.Set("X-Content-Type-Options", "nosniff")
	headers.Set("Cache-Control", "no-store")
	if !found {
		headers.Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(`{"error":{"code":404,"reason":"NOT_FOUND","message":"The module file does not exist."}}`))
		}
		return
	}
	if immutable {
		headers.Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	headers.Set("Content-Type", output.ContentType)
	headers.Set("Content-Length", strconv.Itoa(len(output.Contents)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(output.Contents)
	}
}
