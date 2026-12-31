package apidocs

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nocobase.local/server/internal/apierror"
)

const exportedDocument = `{
  "openapi": "3.1.0",
  "info": {"title": "A <test> & title", "version": "3.0.0"},
  "servers": [{"url": "/stock"}],
  "paths": {"/api/things": {"get": {"operationId": "listThings"}}},
  "components": {"securitySchemes": {
    "cookieAuth": {"type": "apiKey", "in": "cookie", "name": "stock.session_token"},
    "bearerAuth": {"type": "http", "scheme": "bearer"}
  }},
  "x-stock-extension": {"number": 9007199254740993}
}`

func TestDocsRoutes(t *testing.T) {
	dir := t.TempDir()
	documentPath := filepath.Join(dir, DocumentFilename)
	assetsDir := filepath.Join(dir, SwaggerUIDirectory)
	mustWrite(t, documentPath, exportedDocument)
	mustWrite(t, filepath.Join(assetsDir, "swagger-ui.css"), "body { margin: 0; }")
	mustWrite(t, filepath.Join(assetsDir, "LICENSE"), "stock license")

	mux := http.NewServeMux()
	if err := Register(mux, Options{
		DocumentPath:      documentPath,
		SwaggerUIDir:      assetsDir,
		PublicBasePath:    "/nested/app/",
		SessionCookieName: "nested-app.session_token",
		CanRead: func(r *http.Request) (bool, error) {
			switch r.Header.Get("Authorization") {
			case "allow":
				return true, nil
			case "forbid":
				return false, apierror.New(apierror.Options{
					Status: apierror.PermissionDenied, Reason: "DOCS_FORBIDDEN", Domain: "authentication",
				})
			default:
				return false, nil
			}
		},
	}); err != nil {
		t.Fatal(err)
	}
	handler := http.StripPrefix("/nested/app", mux)
	request := func(method, path, credential string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "/nested/app"+path, nil)
		r.Header.Set("Authorization", credential)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}

	for _, path := range []string{"/api/swagger", docsPath, docsPath + "/initializer.js", docsPath + "/swagger-ui.css", docsPath + "/LICENSE"} {
		w := request(http.MethodGet, path, "")
		if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "API_DOCS_UNAUTHENTICATED") {
			t.Errorf("unauthorized %s: %d %s", path, w.Code, w.Body)
		}
	}
	if w := request(http.MethodGet, docsPath, "forbid"); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "DOCS_FORBIDDEN") {
		t.Errorf("forbidden: %d %s", w.Code, w.Body)
	}
	w := request(http.MethodGet, "/api/swagger", "allow")
	var served struct {
		Servers []struct{ URL string }
		Paths   map[string]map[string]struct{ OperationID string }
	}
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &served) != nil {
		t.Fatalf("OpenAPI response: %d %s", w.Code, w.Body)
	}
	if len(served.Servers) != 1 || served.Servers[0].URL != "/nested/app" || served.Paths["/api/things"]["get"].OperationID != "listThings" {
		t.Fatalf("OpenAPI server or operation: %+v", served)
	}
	for _, substring := range []string{"nested-app.session_token", `"bearerAuth"`, "9007199254740993"} {
		if !strings.Contains(w.Body.String(), substring) {
			t.Errorf("OpenAPI omits %q", substring)
		}
	}

	w = request(http.MethodGet, docsPath, "allow")
	for _, substring := range []string{"<title>A &lt;test&gt; &amp; title API</title>", `src="docs/swagger-ui-bundle.js"`, `href="docs/swagger-ui.css"`} {
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), substring) {
			t.Errorf("Swagger page omits %q: %d %s", substring, w.Code, w.Body)
		}
	}
	if w := request(http.MethodGet, docsPath+"/initializer.js", "allow"); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "url: '../swagger'") {
		t.Errorf("initializer: %d %s", w.Code, w.Body)
	}
	w = request(http.MethodGet, docsPath+"/swagger-ui.css", "allow")
	if w.Code != http.StatusOK || w.Body.String() != "body { margin: 0; }" || w.Header().Get("Content-Type") != "text/css; charset=utf-8" || w.Header().Get("Cache-Control") != "private, max-age=3600" {
		t.Errorf("asset: %d %s", w.Code, w.Body)
	}
	if w := request(http.MethodHead, docsPath+"/swagger-ui.css", "allow"); w.Code != http.StatusOK || w.Body.Len() != 0 || w.Header().Get("Content-Length") == "" {
		t.Errorf("HEAD asset: %d %s", w.Code, w.Body)
	}
	for _, suffix := range []string{"/LICENSE", "/%2e%2e%2fopenapi.json"} {
		if w := request(http.MethodGet, docsPath+suffix, "allow"); w.Code != http.StatusNotFound {
			t.Errorf("disallowed asset %s: %d %s", suffix, w.Code, w.Body)
		}
	}
	if w := request(http.MethodGet, docsPath+"/favicon-16x16.png", "allow"); w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "API_DOCS_ASSETS_MISSING") {
		t.Errorf("missing asset: %d %s", w.Code, w.Body)
	}
}

func TestDocsMissingAccessAndRetry(t *testing.T) {
	path := filepath.Join(t.TempDir(), DocumentFilename)
	request := func(mux *http.ServeMux) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/swagger", nil))
		return w
	}
	mux := http.NewServeMux()
	if err := Register(mux, Options{DocumentPath: path}); err != nil {
		t.Fatal(err)
	}
	if w := request(mux); w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "ROUTE_NOT_FOUND") {
		t.Fatalf("hidden docs: %d %s", w.Code, w.Body)
	}
	mux = http.NewServeMux()
	if err := Register(mux, Options{
		DocumentPath: path,
		CanRead:      func(*http.Request) (bool, error) { return true, nil },
	}); err != nil {
		t.Fatal(err)
	}
	if w := request(mux); w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), path) {
		t.Fatalf("missing document: %d %s", w.Code, w.Body)
	}
	mustWrite(t, path, exportedDocument)
	if w := request(mux); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"servers":[{"url":"/"}]`) {
		t.Fatalf("document after install: %d %s", w.Code, w.Body)
	}
}

func TestPackageDistribution(t *testing.T) {
	root := t.TempDir()
	stockDist := filepath.Join(root, "stock")
	stockAssets := filepath.Join(stockDist, SwaggerUIDirectory)
	out := filepath.Join(root, "out")
	documentPath := filepath.Join(root, "stock.json")
	mustWrite(t, documentPath, exportedDocument)
	files := []string{
		"swagger-ui-bundle.js", "swagger-ui.css", "favicon-32x32.png", "favicon-16x16.png",
		"swagger-ui-bundle.js.LICENSE.txt", "LICENSE", "NOTICE",
	}
	for _, name := range files {
		mustWrite(t, filepath.Join(stockAssets, name), "stock "+name)
	}
	mustWrite(t, filepath.Join(stockAssets, "package.json"), "not a Swagger asset")
	mustWrite(t, filepath.Join(out, "index.html"), "existing build")
	if err := PackageDistribution(stockDist, documentPath, out); err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		path := filepath.Join(out, SwaggerUIDirectory, name)
		if body, err := os.ReadFile(path); err != nil || string(body) != "stock "+name {
			t.Errorf("asset %s: %q, %v", name, body, err)
		}
	}
	if _, err := os.Stat(filepath.Join(out, SwaggerUIDirectory, "package.json")); !os.IsNotExist(err) {
		t.Errorf("unexpected stock file: %v", err)
	}
	if body, err := os.ReadFile(filepath.Join(out, DocumentFilename)); err != nil || string(body) != exportedDocument {
		t.Errorf("document differs from stock export: %v", err)
	}
	if body, err := os.ReadFile(filepath.Join(out, "index.html")); err != nil || string(body) != "existing build" {
		t.Errorf("existing build was changed: %q, %v", body, err)
	}
}

func mustWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}
