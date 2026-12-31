package webpush

import (
	_ "embed"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

//go:generate go run ./cmd/extract-worker ../../../../plugins/app-plugin-notification-web-push/server/worker.ts push-worker.js

//go:embed push-worker.js
var workerBody string

type manifestIcon struct {
	Src   string `json:"src"`
	Sizes string `json:"sizes"`
	Type  string `json:"type"`
}

type manifest struct {
	ID         string          `json:"id"`
	Name       string          `json:"name"`
	ShortName  string          `json:"short_name"`
	StartURL   string          `json:"start_url"`
	Scope      string          `json:"scope"`
	Display    string          `json:"display"`
	ThemeColor string          `json:"theme_color"`
	Icons      [1]manifestIcon `json:"icons"`
}

// Register serves the install manifest and push service worker under the full public base path.
// title reads the current client.app.title, or can be nil to use the template default.
func Register(mux *http.ServeMux, basePath string, title func() string) {
	scope := strings.TrimSuffix(basePath, "/") + "/"
	options, _ := json.Marshal(struct {
		Title string `json:"title"`
		API   string `json:"api"`
	}{Title: "Notification", API: scope + "api"})
	worker := "const options = " + string(options) + ";\n" + workerBody

	RegisterManifest(mux, basePath, title)
	mux.HandleFunc("GET "+scope+"push-worker.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		if r.Method != http.MethodHead {
			_, _ = io.WriteString(w, worker)
		}
	})
}

func RegisterManifest(mux *http.ServeMux, basePath string, title func() string) {
	scope := strings.TrimSuffix(basePath, "/") + "/"
	mux.HandleFunc("GET "+scope+"manifest.webmanifest", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/manifest+json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		if r.Method == http.MethodHead {
			return
		}
		var name string
		if title != nil {
			// Match JavaScript String.trim(), including the byte order mark.
			name = strings.Trim(title(), "\t\n\v\f\r \u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000\ufeff")
		}
		if name == "" {
			name = "NocoBase"
		}
		body, _ := json.Marshal(manifest{
			ID: scope, Name: name, ShortName: name, StartURL: scope, Scope: scope,
			Display: "standalone", ThemeColor: "#002ad1",
			Icons: [1]manifestIcon{{Src: scope + "assets/favicon.svg", Sizes: "any", Type: "image/svg+xml"}},
		})
		_, _ = w.Write(body)
	})
}
