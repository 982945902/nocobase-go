// Package apidocs serves a build's OpenAPI document and protected Swagger UI.
package apidocs

import (
	"html"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"nocobase.local/server/internal/apierror"
)

const docsPath = "/api/swagger/docs"

// Options identifies a distribution's artifacts and the public API mount.
// CanRead authorizes all documentation requests. A nil check hides the routes.
type Options struct {
	DocumentPath      string
	SwaggerUIDir      string
	PublicBasePath    string
	SessionCookieName string
	CanRead           func(*http.Request) (bool, error)
}

// Register installs the docs routes on the application-local API mux. The
// application strips any public mount prefix before dispatching to this mux.
func Register(mux *http.ServeMux, options Options) error {
	loadDocument := cacheArtifact(func() (document, error) {
		return loadForServing(options)
	})
	assets := make(map[string]func() ([]byte, error), len(swaggerUIAssets))
	for name, mediaType := range swaggerUIAssets {
		if mediaType == "" {
			continue
		}
		assets[name] = cacheArtifact(func() ([]byte, error) {
			if options.SwaggerUIDir == "" {
				return nil, os.ErrNotExist
			}
			return os.ReadFile(filepath.Join(options.SwaggerUIDir, name))
		})
	}
	documentRoute := func(w http.ResponseWriter, r *http.Request, renderPage bool) error {
		doc, err := loadDocument()
		if err != nil {
			return apierror.New(apierror.Options{
				Status: apierror.Unavailable, Reason: "API_DOCS_DOCUMENT_UNAVAILABLE", Domain: apierror.AppDomain,
				Message: "The OpenAPI document is unavailable in this build.", Cause: err,
			})
		}
		if renderPage {
			writeContent(w, r, "text/html; charset=utf-8", "no-store", doc.page)
		} else {
			writeContent(w, r, "application/json", "no-store", doc.json)
		}
		return nil
	}
	mux.Handle("GET /api/swagger", protect(options.CanRead, func(w http.ResponseWriter, r *http.Request) error {
		return documentRoute(w, r, false)
	}))
	mux.Handle("GET "+docsPath, protect(options.CanRead, func(w http.ResponseWriter, r *http.Request) error {
		return documentRoute(w, r, true)
	}))
	mux.Handle("GET "+docsPath+"/{file}", protect(options.CanRead, func(w http.ResponseWriter, r *http.Request) error {
		name := r.PathValue("file")
		if name == "initializer.js" {
			writeContent(w, r, "text/javascript; charset=utf-8", "no-cache", initializer)
			return nil
		}
		load, ok := assets[name]
		if !ok {
			apierror.NotFound(w, r)
			return nil
		}
		body, err := load()
		if err != nil {
			return apierror.New(apierror.Options{
				Status: apierror.Unavailable, Reason: "API_DOCS_ASSETS_MISSING", Domain: apierror.AppDomain,
				Message: "The Swagger UI files are not installed with this build.", Cause: err,
			})
		}
		w.Header().Add("Vary", "Authorization, Cookie")
		writeContent(w, r, swaggerUIAssets[name], "private, max-age=3600", body)
		return nil
	}))
	return nil
}

func protect(canRead func(*http.Request) (bool, error), next func(http.ResponseWriter, *http.Request) error) http.Handler {
	return apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		if canRead == nil {
			apierror.NotFound(w, r)
			return nil
		}
		allowed, err := canRead(r)
		if err != nil {
			return err
		}
		if !allowed {
			return apierror.New(apierror.Options{
				Status: apierror.Unauthenticated, Reason: "API_DOCS_UNAUTHENTICATED", Domain: apierror.AppDomain,
				Message: "Sign in or present an API key to read the API documentation.",
			})
		}
		return next(w, r)
	})
}

func writeContent(w http.ResponseWriter, r *http.Request, contentType, cache string, body []byte) {
	headers := w.Header()
	headers.Set("Content-Type", contentType)
	headers.Set("Cache-Control", cache)
	headers.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

// Successful reads stay cached for the lifetime of the registered routes. A
// missing artifact may be installed after the application starts.
func cacheArtifact[T any](load func() (T, error)) func() (T, error) {
	var mu sync.Mutex
	var value T
	var loaded bool
	return func() (T, error) {
		mu.Lock()
		defer mu.Unlock()
		if loaded {
			return value, nil
		}
		var err error
		value, err = load()
		loaded = err == nil
		return value, err
	}
}

var initializer = []byte(`window.ui = SwaggerUIBundle({
  url: '../swagger',
  dom_id: '#swagger-ui',
  deepLinking: true,
  persistAuthorization: true,
  validatorUrl: null,
});
`)

func page(title string) string {
	return `<!doctype html>
<html lang="en">
  <head>
    <meta charset="utf-8" />
    <meta name="viewport" content="width=device-width, initial-scale=1" />
    <title>` + html.EscapeString(title) + ` API</title>
    <link rel="icon" type="image/png" href="docs/favicon-32x32.png" sizes="32x32" />
    <link rel="icon" type="image/png" href="docs/favicon-16x16.png" sizes="16x16" />
    <link rel="stylesheet" href="docs/swagger-ui.css" />
  </head>
  <body>
    <div id="swagger-ui"></div>
    <script src="docs/swagger-ui-bundle.js"></script>
    <script src="docs/initializer.js"></script>
  </body>
</html>
`
}
