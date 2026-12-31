package appearance

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
)

func TestAppearanceUpdatesAndProjection(t *testing.T) {
	mux, db, cfg := appearanceFixture(t, map[string]string{"APP_DEFAULT_LOCALE": "ja-JP"})
	initial := request(t, mux, http.MethodGet, appearancePath, "", nil, 200)
	data := decodeView(t, initial)
	if data.Revision != "0" || !data.StoreEnabled || !data.CanManage || !data.UploadsEnabled {
		t.Fatalf("initial appearance = %+v", data)
	}
	if len(data.Items) < 2 || data.Items[0].Path != localePath || data.Items[1].Path != "client.personalSettings.openMode" {
		t.Fatalf("initial appearance field order = %+v", data.Items)
	}
	changed := request(t, mux, http.MethodPatch, appearancePath, "application/json", strings.NewReader(`{"revision":"0","title":"Go workspace","defaultLocale":"zh-CN","watermark":false}`), 200)
	data = decodeView(t, changed)
	if data.Revision != "1" {
		t.Fatalf("revision = %q, want 1", data.Revision)
	}
	foundShadow := false
	for _, setting := range data.Items {
		if setting.Path == localePath {
			foundShadow = setting.Value == "ja-JP" && setting.StoreValue == "zh-CN" && setting.BaseValue == "en-US" && setting.Status == "lockedByEnv"
		}
	}
	if !foundShadow {
		t.Fatalf("locale provenance missing from %s", changed.Body.String())
	}
	runtime, revision, err := ProjectWithRevision(t.Context(), db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	app := runtime.Config["app"].(map[string]any)
	if revision != "1" || app["title"] != "Go workspace" || app["watermark"] != false || DefaultLocale(runtime) != "ja-JP" {
		t.Fatalf("revision %q, runtime %+v", revision, runtime)
	}
	stale := request(t, mux, http.MethodPatch, appearancePath, "application/json", strings.NewReader(`{"revision":"0","title":"lost write"}`), 409)
	if !strings.Contains(stale.Body.String(), `"reason":"CONFIG_REVISION_CONFLICT"`) {
		t.Fatalf("conflict response = %s", stale.Body.String())
	}
	invalid := request(t, mux, http.MethodPatch, appearancePath, "application/json", strings.NewReader(`{"revision":"1","favicon":"javascript:alert(1)"}`), 400)
	if !strings.Contains(invalid.Body.String(), `"reason":"CONFIG_INVALID"`) {
		t.Fatalf("invalid response = %s", invalid.Body.String())
	}
	noop := request(t, mux, http.MethodPatch, appearancePath, "application/json", strings.NewReader(`{"revision":"1","title":"Go workspace"}`), 200)
	if data := decodeView(t, noop); data.Revision != "1" {
		t.Fatalf("no-op revision = %q", data.Revision)
	}
	reset := request(t, mux, http.MethodPatch, appearancePath, "application/json", strings.NewReader(`{"revision":"1","title":null,"watermark":null,"defaultLocale":null}`), 200)
	if data := decodeView(t, reset); data.Revision != "2" {
		t.Fatalf("reset revision = %q", data.Revision)
	}
	runtime, err = Project(t.Context(), db, cfg)
	if err != nil || runtime.Config["app"].(map[string]any)["title"] != "File title" {
		t.Fatalf("projection after reset = %+v, %v", runtime, err)
	}
}

func TestAppearanceAssetUploadAndPublicRead(t *testing.T) {
	mux, _, cfg := appearanceFixture(t, nil)
	svg := []byte(`<?xml version="1.0"?><!-- sample --><svg xmlns="http://www.w3.org/2000/svg"/>`)
	upload := func(name, contentType string, data []byte, wantStatus int) *httptest.ResponseRecorder {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		header := textproto.MIMEHeader{"Content-Disposition": {`form-data; name="file"; filename="` + name + `"`}, "Content-Type": {contentType}}
		part, err := form.CreatePart(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(data); err != nil {
			t.Fatal(err)
		}
		if err := form.Close(); err != nil {
			t.Fatal(err)
		}
		return request(t, mux, http.MethodPost, assetPath, form.FormDataContentType(), &body, wantStatus)
	}
	response := upload("brand.SVG", "image/svg+xml", svg, 201)
	var payload struct{ Data struct{ URL string } }
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(payload.Data.URL, assetPath+"/") {
		t.Fatalf("asset URL = %q", payload.Data.URL)
	}
	file := filepath.Join(cfg.Paths.Storage, "appearance", filepath.Base(payload.Data.URL))
	data, err := os.ReadFile(file)
	if err != nil || !bytes.Equal(data, svg) {
		t.Fatalf("stored SVG = %q, %v", data, err)
	}
	// A fresh mux with no database or principal can serve the existing file.
	public := http.NewServeMux()
	if err := Register(public, nil, nil, authorization.New(nil), cfg); err != nil {
		t.Fatal(err)
	}
	served := request(t, public, http.MethodGet, payload.Data.URL, "", nil, 200)
	if !bytes.Equal(served.Body.Bytes(), svg) || served.Header().Get("Content-Type") != "image/svg+xml" || served.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" || served.Header().Get("X-Content-Type-Options") != "nosniff" || !strings.HasPrefix(served.Header().Get("Content-Security-Policy"), "sandbox;") {
		t.Fatalf("asset body=%q headers=%v", served.Body.Bytes(), served.Header())
	}
	request(t, public, http.MethodGet, assetPath+"/different.png", "", nil, 404)
	upload("renamed.png", "image/png", svg, 400)
	upload("larger.png", "image/png", make([]byte, assetLimit+1), 413)
}

func TestAppearanceReadDoesNotGrantManagement(t *testing.T) {
	mux, _, _ := appearanceFixture(t, nil)
	get := httptest.NewRequest(http.MethodGet, appearancePath, nil)
	get.Header.Set("X-Test-Principal", "reader")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, get)
	if w.Code != http.StatusOK {
		t.Fatalf("reader GET denied: %d %s", w.Code, w.Body.String())
	}
	data := decodeView(t, w)
	if data.CanManage || len(data.Items[0].Actions) != 0 {
		t.Fatalf("reader granted management: %+v", data)
	}
	for _, path := range []string{appearancePath, assetPath} {
		method := http.MethodPatch
		if path == assetPath {
			method = http.MethodPost
		}
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("X-Test-Principal", "reader")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Fatalf("reader %s %s = %d, want 403", method, path, w.Code)
		}
	}
}

func appearanceFixture(t *testing.T, env map[string]string) (*http.ServeMux, *sql.DB, config.Config) {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "config.yml"), []byte("client:\n  app:\n    title: File title\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if env == nil {
		env = map[string]string{}
	}
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: env, ConfigPath: "config.yml"})
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(root, "fixture.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`
		CREATE TABLE config_meta (id TEXT PRIMARY KEY, revision INTEGER NOT NULL, updated_at TEXT NOT NULL);
		INSERT INTO config_meta VALUES ('store', 0, '');
		CREATE TABLE config_entries (path TEXT PRIMARY KEY, value JSON, sealed_value TEXT, updated_at TEXT NOT NULL, updated_by TEXT);
		CREATE TABLE "user" (id TEXT PRIMARY KEY, kind TEXT, disabled_at TEXT, deleted_at TEXT);
		INSERT INTO "user" VALUES ('manager', 'person', NULL, NULL), ('reader', 'person', NULL, NULL);
		CREATE TABLE authorization_permission_sets (key TEXT PRIMARY KEY, grants TEXT);
		INSERT INTO authorization_permission_sets VALUES ('root', '[]'), ('appearance-reader', '[{"resource":{"type":"resource","id":"config.appearance"},"actions":[{"action":"read"}]}]');
		CREATE TABLE authorization_permission_set_assignments (subject_type TEXT, subject_id TEXT, permission_set_key TEXT);
		INSERT INTO authorization_permission_set_assignments VALUES ('user', 'manager', 'root'), ('user', 'reader', 'appearance-reader');
	`); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	if err := Register(mux, db, func(r *http.Request) (authorization.Principal, error) {
		id := r.Header.Get("X-Test-Principal")
		if id == "" {
			id = "manager"
		}
		return authorization.Principal{Type: authorization.UserPrincipal, ID: id}, nil
	}, authorization.New(db), cfg); err != nil {
		t.Fatal(err)
	}
	return mux, db, cfg
}

func request(t *testing.T, mux http.Handler, method, path, contentType string, body io.Reader, status int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, body)
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s %s = %d, want %d: %s", method, path, w.Code, status, w.Body.String())
	}
	return w
}

func decodeView(t *testing.T, response *httptest.ResponseRecorder) view {
	t.Helper()
	var payload struct{ Data view }
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	return payload.Data
}
