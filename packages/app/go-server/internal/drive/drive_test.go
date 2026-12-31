package drive

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/stockdb"
	"nocobase.local/server/internal/stockpg"
)

func TestStorageManagementSQLite(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := stockdb.Install(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	testManagement(t, db)
}

func TestStorageManagementPostgres(t *testing.T) {
	dsn := os.Getenv("STOCKPG_TEST_ADMIN_DSN")
	if dsn == "" {
		t.Skip("STOCKPG_TEST_ADMIN_DSN is unset")
	}
	pg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid PostgreSQL connection settings")
	}
	admin := stdlib.OpenDB(*pg)
	t.Cleanup(func() { _ = admin.Close() })
	name := "drive_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	execute(t, admin, `CREATE DATABASE `+name)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, `DROP DATABASE `+name); err != nil {
			t.Error(err)
		}
	})
	manager, err := database.NewManager(config.Database{Dialect: "postgres", Database: name, Host: pg.Host, Port: int(pg.Port), Username: pg.User, Password: pg.Password}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	db, err := manager.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stockpg.Install(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	testManagement(t, db)
}

func execute(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func testManagement(t *testing.T, db *sql.DB) {
	t.Helper()
	var timestamp any = time.Now().UTC()
	if !database.IsPostgres(db) {
		timestamp = "2026-01-01T00:00:00.000"
	}
	for _, user := range []string{"reader", "checker", "member", "scoped"} {
		execute(t, db, `INSERT INTO "user" (id, name, email, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`, user, user, user+"@example.com", timestamp, timestamp)
	}
	for _, row := range []struct{ user, grants string }{
		{"reader", `[{"resource":{"type":"resource","id":"fileStorage"},"actions":[{"action":"read"}]}]`},
		{"checker", `[{"resource":{"type":"settings","id":"file-storage"},"actions":[{"action":"check"}]}]`},
		{"scoped", `[{"resource":{"type":"resource","id":"fileStorage"},"actions":[{"action":"read"},{"action":"check"}]}]`},
	} {
		execute(t, db, `INSERT INTO authorization_permission_sets (id, key, grants, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`, row.user, row.user, row.grants, timestamp, timestamp)
		execute(t, db, `INSERT INTO authorization_permission_set_assignments (id, subject_type, subject_id, permission_set_key, created_at, updated_at) VALUES (?, 'user', ?, ?, ?, ?)`, row.user, row.user, row.user, timestamp, timestamp)
	}
	for _, row := range []struct{ key, value string }{
		{"drive.default", `"photos"`}, {"drive.disks.photos.driver", `"fs"`}, {"drive.disks.photos.visibility", `"private"`},
		{"drive.disks.photos.location", `"storage/uploads/photos"`}, {"drive.disks.photos.maxFileSizeMb", `3`},
		{"drive.disks.local.location", `"storage/uploads/ignored"`},
		{"drive.disks.escape.driver", `"fs"`}, {"drive.disks.escape.location", `"storage/uploads/../other"`},
	} {
		execute(t, db, `INSERT INTO config_entries (path, value, updated_at) VALUES (?, ?, ?)`, row.key, row.value, timestamp)
	}
	for _, disk := range []string{"photos", "old"} {
		execute(t, db, `INSERT INTO ag_chat_attachments (id,disk,key,filename,ext,mime_type,size,uploader_id,created_at,updated_at)
			VALUES (?, ?, 'objects/file', 'example', '', 'application/octet-stream', 9, 'reader', ?, ?)`, uuid.NewString(), disk, timestamp, timestamp)
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "config.yml"), []byte(`drive:
  disks:
    s3:
      driver: s3
      region: local
      endpoint: https://user:credential@endpoint.example/path-token
      visibility: private
      credentials: {accessKeyId: example, secretAccessKey: never-publish}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	s := New(cfg, db)
	if err := s.RegisterAgentsUsage(); err != nil {
		t.Fatal(err)
	}
	authz := authorization.New(db)
	mux := http.NewServeMux()
	principal := func(r *http.Request) (authorization.Principal, error) {
		return authorization.Principal{Type: authorization.UserPrincipal, ID: r.Header.Get("User")}, nil
	}
	permissions := func(r *http.Request) (*authorization.Permissions, error) {
		if r.Header.Get("Authorization") == "" {
			return nil, nil
		}
		return authz.ResolveCredential(r.Context(), authorization.Principal{Type: authorization.UserPrincipal, ID: "scoped"}, authorization.CredentialScope{
			Allows: func(check authorization.Check) bool { return check == storageRead },
		})
	}
	if err := s.Mount(mux, authz, principal, permissions); err != nil {
		t.Fatal(err)
	}
	if limits := s.PublicUploadLimits(); limits == nil || limits.Default != "photos" || limits.Disks["photos"].MaxFileSizeMb != 3 {
		t.Fatalf("wrong client limits: %+v", limits)
	}
	request := func(method, path, user string, status int) []byte {
		t.Helper()
		r := httptest.NewRequest(method, path, nil)
		if user == "key" {
			r.Header.Set("Authorization", "Bearer scoped-test")
		} else {
			r.Header.Set("User", user)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != status || w.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("%s %s as %s: %d %s", method, path, user, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	request("GET", "/api/file/storage", "", 401)
	if body := request("GET", "/api/file/storage", "member", 403); !bytes.Contains(body, []byte("FILE_STORAGE_ACCESS_REQUIRED")) {
		t.Fatal(string(body))
	}
	if body := request("POST", "/api/file/disks/photos/check", "reader", 403); !bytes.Contains(body, []byte("FILE_STORAGE_CHECK_REQUIRED")) {
		t.Fatal(string(body))
	}
	request("GET", "/api/file/storage", "key", 200)
	request("POST", "/api/file/disks/photos/check", "key", 403)
	request("POST", "/api/file/disks/missing/check", "checker", 404)
	if body := request("POST", "/api/file/disks/s3/check", "checker", 200); !bytes.Contains(body, []byte("CONFIG_INCOMPLETE")) {
		t.Fatal(string(body))
	}
	check := request("POST", "/api/file/disks/photos/check", "checker", 200)
	var result struct {
		Data CheckResult `json:"data"`
	}
	if err := json.Unmarshal(check, &result); err != nil {
		t.Fatal(err)
	}
	if !result.Data.OK || len(result.Data.Steps) != 4 || *result.Data.Steps[2].Detail != "APPLICATION" {
		t.Fatal(string(check))
	}
	if entries, err := os.ReadDir(filepath.Join(cfg.Paths.Storage, "uploads/photos/nocobase-check")); err != nil || len(entries) != 0 {
		t.Fatalf("probe not cleaned: %v, %v", entries, err)
	}
	body := request("GET", "/api/file/storage", "reader", 200)
	for _, secret := range []string{root, "path-token", "credential", "never-publish", "ignored"} {
		if bytes.Contains(body, []byte(secret)) {
			t.Fatalf("storage exposed %q: %s", secret, body)
		}
	}
	var view struct {
		Data StorageView `json:"data"`
	}
	if err := json.Unmarshal(body, &view); err != nil {
		t.Fatal(err)
	}
	if view.Data.DefaultDisk != "photos" || view.Data.CanCheck || len(view.Data.Usages) != 1 {
		t.Fatal(string(body))
	}
	stats := view.Data.Usages[0].Stats
	if stats == nil || stats.Files != 1 || stats.Bytes != 9 || len(stats.Disks) != 2 {
		t.Fatal(string(body))
	}
	disks := map[string]DiskDescription{}
	for _, disk := range view.Data.Disks {
		disks[disk.Name] = disk
	}
	photos := disks["photos"]
	if photos.LastCheck == nil || !photos.LastCheck.OK || photos.MaxFileSizeMb != 3 || photos.Sources.Location != "config" || photos.Location.Path != nil || !photos.Location.OutsideApp {
		t.Fatal(string(body))
	}
	if disks["local"].Sources.Location != "code" || disks["s3"].Complete || *disks["s3"].Location.EndpointHost != "endpoint.example" || disks["escape"].Complete {
		t.Fatal(string(body))
	}
}

func TestStorageLocationRelativeToApplication(t *testing.T) {
	root, external := t.TempDir(), t.TempDir()
	code := filepath.Join(root, "dist")
	if err := os.MkdirAll(filepath.Join(code, "data"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{
		"inside":  "data",
		"outside": external,
		"broken":  "missing",
	} {
		if err := os.Symlink(target, filepath.Join(code, name)); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(t.TempDir(), "app")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, storage, path, location string
	}{
		{name: "default", location: "storage"},
		{name: "blank environment", storage: " \t ", location: "storage"},
		{name: "explicit in-app storage", storage: " dist/storage ", path: "storage/", location: "dist/storage"},
		{name: "code root", storage: "dist", path: "./", location: "dist"},
		{name: "dot-prefixed child", storage: "dist/..files", path: "..files/", location: "dist/..files"},
		{name: "internal link", storage: "dist/inside/new", path: "inside/new/", location: "dist/inside/new"},
		{name: "external link", storage: "dist/outside/new", location: "dist/outside/new"},
		{name: "broken link", storage: "dist/broken/new", location: "dist/broken/new"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.Load(config.Options{Root: alias, BaseEnv: map[string]string{"APP_STORAGE_DIR": tc.storage}})
			if err != nil {
				t.Fatal(err)
			}
			s := New(cfg, nil)
			disk, err := s.Use("local")
			if err != nil || disk.location != filepath.Join(alias, tc.location) {
				t.Fatalf("disk did not use the configured storage: %v", err)
			}
			view := s.storage(t.Context(), false)
			if len(view.Disks) != 1 || view.Disks[0].Name != "local" {
				t.Fatalf("expected one local disk, got %+v", view.Disks)
			}
			location := view.Disks[0].Location
			if tc.path == "" {
				if !location.OutsideApp || location.Path != nil {
					t.Fatal("disk outside the application should have no displayed path")
				}
			} else if location.OutsideApp || location.Path == nil || *location.Path != tc.path {
				t.Fatalf("expected application-relative path %q, got %+v", tc.path, location)
			}
		})
	}
}

func TestUploadBatchRollbackAndSafeDownload(t *testing.T) {
	root := t.TempDir()
	s := New(config.Config{Paths: config.Paths{Root: root, Storage: root}}, nil)
	options := UploadOptions{MaxFileBytes: 4, AccessPath: "/assets"}
	request := func(contents ...string) *http.Request {
		t.Helper()
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		for _, content := range contents {
			part, err := writer.CreateFormFile("file", `path\one.TXT`)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := part.Write([]byte(content)); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "/upload", &body)
		r.Header.Set("Content-Type", writer.FormDataContentType())
		return r
	}
	if _, err := s.UploadMultipart(httptest.NewRecorder(), request("good", "oversize"), options, 2); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("oversized upload: %v", err)
	}
	if items, err := os.ReadDir(filepath.Join(root, "objects")); err != nil || len(items) != 0 {
		t.Fatalf("failed batch leaked files: %v, %v", items, err)
	}
	files, err := s.UploadMultipart(httptest.NewRecorder(), request("safe"), options, 1)
	if err != nil {
		t.Fatal(err)
	}
	record := files[0]
	if record.Filename != "one.TXT" || record.Ext != "txt" || record.Size != 4 {
		t.Fatalf("wrong record: %+v", record)
	}
	serve := func(record FileRecord, options DownloadOptions) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", record.ContentURL, nil)
		if err := s.ServeDownload(w, r, record, options); err != nil {
			apierror.Write(w, r, err)
		}
		return w
	}
	if w := serve(record, DownloadOptions{}); w.Code != 404 || strings.Contains(w.Body.String(), "safe") {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := serve(record, DownloadOptions{Public: true}); w.Code != 200 || w.Body.String() != "safe" || w.Header().Get("Content-Disposition") != "attachment; filename*=UTF-8''one.TXT" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal(w.Code, w.Header(), w.Body.String())
	}
	record.Key = "config.yml"
	if w := serve(record, DownloadOptions{Public: true}); w.Code != 404 {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestLocalPublicURLRespectsObjectVisibility(t *testing.T) {
	disk := &Disk{location: t.TempDir(), visibility: "public", publicURL: "/assets"}
	const key = "objects/a b#"
	if err := disk.Put(t.Context(), key, strings.NewReader("hello")); err != nil {
		t.Fatal(err)
	}
	if url, err := disk.URL(key); err != nil || url != "/assets/objects/a%20b%23" {
		t.Fatalf("public object URL: %q, %v", url, err)
	}
	if err := disk.SetVisibility(key, "private"); err != nil {
		t.Fatal(err)
	}
	if _, err := disk.URL(key); !errors.Is(err, ErrURLUnavailable) {
		t.Fatalf("private object URL: %v", err)
	}
	if metadata, err := disk.Metadata(key); err != nil || metadata.Visibility != "private" || metadata.Size != 5 {
		t.Fatalf("private object metadata: %+v, %v", metadata, err)
	}
}

func TestDiskConfinesExternalSymlinks(t *testing.T) {
	root, external := t.TempDir(), t.TempDir()
	disk := &Disk{location: root}
	if err := os.WriteFile(filepath.Join(external, "existing"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := disk.Open("link/existing"); err == nil {
		t.Fatal("read escaped the disk")
	}
	if err := disk.Put(t.Context(), "link/written", strings.NewReader("value")); err == nil {
		t.Fatal("write escaped the disk")
	}
	if err := disk.Delete("link/existing"); err == nil {
		t.Fatal("delete escaped the disk")
	}
	if payload, err := os.ReadFile(filepath.Join(external, "existing")); err != nil || string(payload) != "secret" {
		t.Fatalf("external file changed: %q %v", payload, err)
	}
	if _, err := os.Stat(filepath.Join(external, "written")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("external file written: %v", err)
	}
}

func TestStoredDiskRejectsUploadsSymlink(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "sibling"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sibling", filepath.Join(root, "uploads")); err != nil {
		t.Fatal(err)
	}
	disk := &Disk{storageRoot: root, storedLocation: "photos"}
	if err := disk.Put(t.Context(), "image.png", strings.NewReader("image")); !errors.Is(err, ErrDiskUnavailable) {
		t.Fatalf("operation used a symlink at storage/uploads: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "sibling", "photos")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unexpected directory creation: %v", err)
	}
}
