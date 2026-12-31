package skills

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/scheduler"
	"nocobase.local/server/internal/stockdb"
)

func testDB(t *testing.T, pg bool) *sql.DB {
	t.Helper()
	cfg := config.Database{Dialect: "sqlite", Filename: filepath.Join(t.TempDir(), "skills.sqlite")}
	if pg {
		socket := os.Getenv("NB_DATABASE_TEST_PG_HOST")
		if socket == "" {
			t.Skip("requires isolated PostgreSQL")
		}
		cfg = config.Database{Dialect: "postgres", Host: socket, Port: 5432, Username: os.Getenv("NB_DATABASE_TEST_PG_USERNAME"), Database: "postgres"}
		admin := testConnection(t, cfg)
		cfg.Database = "skills_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+cfg.Database+" TEMPLATE nocobase_reference"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := admin.ExecContext(context.Background(), "DROP DATABASE "+cfg.Database); err != nil {
				t.Error(err)
			}
		})
	}
	db := testConnection(t, cfg)
	if !pg {
		if _, err := stockdb.Install(t.Context(), db); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func testConnection(t *testing.T, cfg config.Database) *sql.DB {
	t.Helper()
	manager, err := database.NewManager(cfg, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	db, err := manager.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	return db
}

type trial struct {
	t    *testing.T
	mux  *http.ServeMux
	host *host.Host
}

func testServer(t *testing.T, db *sql.DB, options Options) trial {
	t.Helper()
	ctx := t.Context()
	write := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	now := nowString()
	write(`INSERT INTO "user"(id,name,email,created_at,updated_at) VALUES('skills-admin','Skills Admin','skills@example.invalid',?,?)`, now, now)
	write(`INSERT INTO authorization_permission_sets(id,key,title,grants,created_at,updated_at) VALUES('skills-root','root','Root','[]',?,?) ON CONFLICT(key) DO NOTHING`, now, now)
	write(`INSERT INTO authorization_permission_set_assignments(id,subject_type,subject_id,permission_set_key,created_at,updated_at) VALUES('skills-root-assignment','user','skills-admin','root',?,?)`, now, now)
	az := authorization.New(db)
	for _, action := range []string{"read", "manage"} {
		if err := az.Register(authorization.ActionAccess("agents.skills", action), authorization.ActionOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	principal := authorization.Principal{Type: authorization.UserPrincipal, ID: "skills-admin"}
	cfg := config.Config{Paths: config.Paths{Storage: t.TempDir()}, App: config.App{Name: "skills-tests"}}
	schedule, err := scheduler.New(db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(schedule.Close)
	h := &host.Host{DB: db, Config: cfg, Authz: az, Scheduler: schedule,
		Principal:   func(*http.Request) (authorization.Principal, error) { return principal, nil },
		Permissions: func(r *http.Request) (*authorization.Permissions, error) { return az.Resolve(r.Context(), principal) },
		ScopeAccess: func(ctx context.Context, scope, id, actor string) (bool, bool, error) {
			visible := scope == "workdir" && actor == principal.ID && (id == "mine" || id == "readonly")
			return visible, visible && id == "mine", nil
		},
	}
	mux := http.NewServeMux()
	if err = RegisterWithOptions(mux, h, options); err != nil {
		t.Fatal(err)
	}
	return trial{t, mux, h}
}

func (p trial) request(method, path string, input any, status int) *httptest.ResponseRecorder {
	p.t.Helper()
	var body io.Reader
	if input != nil {
		body = bytes.NewReader(jsonBytes(input))
	}
	r := httptest.NewRequest(method, path, body)
	r.Header.Set("Content-Type", "application/json")
	return p.serve(r, status)
}

func (p trial) serve(r *http.Request, status int) *httptest.ResponseRecorder {
	p.t.Helper()
	w := httptest.NewRecorder()
	p.mux.ServeHTTP(w, r)
	if w.Code != status {
		p.t.Fatalf("%s %s: status %d, want %d: %s", r.Method, r.URL, w.Code, status, w.Body.String())
	}
	return w
}

func response[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var value struct {
		Data T `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &value); err != nil {
		t.Fatal(err)
	}
	return value.Data
}

func (p trial) upload(data []byte, extra bool, status int) *httptest.ResponseRecorder {
	p.t.Helper()
	var body bytes.Buffer
	m := multipart.NewWriter(&body)
	f, err := m.CreateFormFile("file", "upload.zip")
	if err != nil {
		p.t.Fatal(err)
	}
	if _, err = f.Write(data); err != nil {
		p.t.Fatal(err)
	}
	if extra {
		if err = m.WriteField("extra", "ignored?"); err != nil {
			p.t.Fatal(err)
		}
	}
	if err = m.Close(); err != nil {
		p.t.Fatal(err)
	}
	r := httptest.NewRequest("POST", basePath+"/uploads", &body)
	r.Header.Set("Content-Type", m.FormDataContentType())
	return p.serve(r, status)
}

func TestSkillRoutesSQLiteAndPostgres(t *testing.T) {
	for _, dialect := range []string{"SQLite", "Postgres"} {
		t.Run(dialect, func(t *testing.T) { testLifecycle(t, testServer(t, testDB(t, dialect == "Postgres"), Options{})) })
	}
}

func testLifecycle(t *testing.T, p trial) {
	ctx := t.Context()
	var visibility string
	if err := p.host.DB.QueryRowContext(ctx, `SELECT visibility FROM schedule_definitions WHERE app_name='skills-tests' AND scope='@nocobase/app-plugin-agents' AND job_name='SkillBlobsCollect'`).Scan(&visibility); err != nil || visibility != "system" {
		t.Fatalf("skill collector schedule: %q, %v", visibility, err)
	}
	bin := []byte{0, 17, 255}
	blob := response[uploadInfo](t, p.upload(bin, false, 201))
	if blob.Text || blob.Size != len(bin) {
		t.Fatalf("binary upload = %+v", blob)
	}
	p.upload(bin, true, 400)
	markdown1 := "---\nname: start\ndescription: A first skill\ncompatibility: Local\nmetadata:\n  owner: Team\n---\n\nFirst version.\n"
	file := map[string]any{"path": "scripts/check.bin", "hash": blob.ID, "executable": true}
	created := response[detail](t, p.request("POST", basePath, map[string]any{"content": markdown1, "files": []any{file}}, 201))
	if created.Version != 1 || created.ScriptCount != 1 || created.Metadata["owner"] != "Team" || len(created.Files) != 1 {
		t.Fatalf("created = %+v", created)
	}
	id := created.ID
	global := "/api/settings/agents/skillAttachments/global/default"
	personal := "/api/me/agents/skillAttachments/workdir/"
	p.request("PUT", global, map[string]any{"skillIds": []string{id, id}}, 200)
	p.request("PUT", personal+"mine", map[string]any{"skillIds": []string{id}}, 200)
	p.request("PUT", personal+"readonly", map[string]any{"skillIds": []string{id}}, 403)
	p.request("GET", personal+"another", nil, 404)
	runSkills, err := ForRun(ctx, p.host.DB, []Target{{"global", "default"}, {"workdir", "mine"}, {"agent", "legacy"}}, "claim")
	if err != nil || len(runSkills) != 1 || runSkills[0].BundleURL != "/api/agents/runners/runs/claim/skills/start" {
		t.Fatalf("claim = %+v, %v", runSkills, err)
	}
	markdown2 := "---\nname: renamed\ndescription: An updated skill\n---\n\nSecond version.\n"
	saved := response[view](t, p.request("PATCH", basePath+"/"+id, map[string]any{"expectedRevision": 1, "content": markdown2, "files": []any{}}, 200))
	if !saved.CanEdit || saved.Version != 2 || saved.Slug != "renamed" {
		t.Fatalf("save = %+v", saved)
	}
	p.request("PATCH", basePath+"/"+id, map[string]any{"expectedRevision": 1, "content": markdown2, "files": []any{}}, 409)
	bundle, err := Bundle(ctx, p.host, runSkills[0])
	if err != nil || len(bundle.Files) != 2 || bundle.Version != "1" || bundle.Files[0].Content != markdown1 || bundle.Files[1].Content != "ABH/" || !bundle.Files[1].Executable {
		t.Fatalf("bundle = %+v, %v", bundle, err)
	}
	snapshot, err := Snapshot(ctx, p.host, "start", runSkills[0].Hash)
	if err != nil || snapshot.Markdown != markdown1 || len(snapshot.Files) != 1 || snapshot.Files[0].Text != nil {
		t.Fatalf("snapshot = %+v, %v", snapshot, err)
	}
	history := response[[]versionView](t, p.request("GET", basePath+"/"+id+"/versions", nil, 200))
	if len(history) != 2 || history[0].Version != 2 || history[1].CreatedByName == nil || *history[1].CreatedByName != "Skills Admin" {
		t.Fatalf("history = %+v", history)
	}
	p.request("GET", basePath+"/"+id+"/versions/1", nil, 200)
	content := p.request("GET", basePath+"/"+id+"/versions/1/file?path=scripts/check.bin", nil, 200)
	if !bytes.Equal(content.Body.Bytes(), bin) || content.Header().Get("Content-Disposition") != "attachment; filename=check.bin" {
		t.Fatalf("download = %v %s", content.Body.Bytes(), content.Header())
	}
	archive := p.request("GET", basePath+"/"+id+"/archive?version=1", nil, 200)
	stored := response[uploadInfo](t, p.upload(archive.Body.Bytes(), false, 201))
	p.request("POST", basePath+"/import", map[string]any{"archive": stored.ID, "skillId": id, "expectedRevision": 2}, 201)
	restored := response[view](t, p.request("POST", basePath+"/"+id+"/versions/1/restore", map[string]any{"expectedRevision": 3}, 200))
	if restored.Slug != "start" || restored.Version != 4 {
		t.Fatalf("restore = %+v", restored)
	}
	p.request("POST", basePath+"/"+id+"/versions/4/restore", map[string]any{"expectedRevision": 4}, 400)
	responses := make(chan int, 2)
	save := jsonBytes(map[string]any{"expectedRevision": 4, "content": markdown1, "files": []any{file}})
	for range 2 {
		go func() {
			w := httptest.NewRecorder()
			p.mux.ServeHTTP(w, httptest.NewRequest("PATCH", basePath+"/"+id, bytes.NewReader(save)))
			responses <- w.Code
		}()
	}
	a, b := <-responses, <-responses
	if min(a, b) != 200 || max(a, b) != 409 {
		t.Fatalf("concurrent saves got %d and %d", a, b)
	}
	p.request("GET", basePath, nil, 200)
	removed, err := CollectGarbage(ctx, p.host, -time.Second)
	if err != nil || removed != 1 {
		t.Fatalf("collect unused archive = %v, %v", removed, err)
	}
	p.request("DELETE", basePath+"/"+id, nil, 204)
	if removed, err = CollectGarbage(ctx, p.host, -time.Second); err != nil || removed != 1 {
		t.Fatalf("collect deleted skill = %v, %v", removed, err)
	}
	p.request("GET", basePath+"/"+id, nil, 404)
	testShipped(t, p)
}

func testShipped(t *testing.T, p trial) {
	ctx := t.Context()
	dir := t.TempDir()
	folder := filepath.Join(dir, "shipped")
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(folder, "SKILL.md"), []byte("---\nname: shipped\ndescription: From a release\n---\n"+body), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(folder, "help.txt"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("first")
	release := ShippedDeclaration{AppID: "example", AppName: "Example", Version: "1.0.0", Directory: dir}
	generationErr := errors.New("ID generator failed")
	calls := 0
	p.host.GenerateID = func() (string, error) {
		calls++
		if calls == 3 {
			return "", generationErr
		}
		return fmt.Sprintf("900000000000000000%d", calls), nil
	}
	if _, err := DeclareShipped(ctx, p.host, release); !errors.Is(err, generationErr) {
		t.Fatalf("shipped declaration should return the ID failure, got %v", err)
	}
	var count int
	if err := p.host.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM ag_skills WHERE id='9000000000000000001'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("shipped skill survived a failed ID allocation: count=%d, error=%v", count, err)
	}
	blob := filepath.Join((service{h: p.host}).blobDirectory(), hashBytes([]byte("first")))
	if _, err := os.Stat(blob); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("shipped blob survived a failed ID allocation: %v", err)
	}
	p.host.GenerateID = nil
	installed, err := DeclareShipped(ctx, p.host, release)
	if err != nil || len(installed) != 1 || installed[0].Outcome != "installed" || installed[0].SkillID == nil {
		t.Fatalf("ship = %+v, %v", installed, err)
	}
	endpoint := basePath + "/" + *installed[0].SkillID
	p.request("PATCH", endpoint, map[string]any{"expectedRevision": 1, "content": "---\nname: shipped\ndescription: My fork\n---\nMy edit", "files": []any{}}, 200)
	release.Version = "2.0.0"
	write("second")
	kept, err := DeclareShipped(ctx, p.host, release)
	if err != nil || len(kept) != 1 || kept[0].Outcome != "kept" {
		t.Fatalf("keep edits = %+v, %v", kept, err)
	}
	if removed, err := CollectGarbage(ctx, p.host, -time.Second); err != nil || removed != 0 {
		t.Fatalf("collect must keep shipped offer = %v, %v", removed, err)
	}
	offer := response[shippedUpdate](t, p.request("GET", endpoint+"/shippedUpdate", nil, 200))
	if len(offer.Files) != 1 || *offer.Files[0].Content != "second" {
		t.Fatalf("offer = %+v", offer)
	}
	p.request("POST", endpoint+"/dismissShippedUpdate", map[string]any{"hash": offer.Hash}, 200)
	p.request("POST", endpoint+"/applyShippedUpdate", map[string]any{"hash": offer.Hash, "expectedRevision": 2}, 409)
	release.Version = "3.0.0"
	write("third")
	if _, err = DeclareShipped(ctx, p.host, release); err != nil {
		t.Fatal(err)
	}
	offer = response[shippedUpdate](t, p.request("GET", endpoint+"/shippedUpdate", nil, 200))
	applied := response[view](t, p.request("POST", endpoint+"/applyShippedUpdate", map[string]any{"hash": offer.Hash, "expectedRevision": 2}, 200))
	if applied.Version != 3 || applied.Shipped == nil || applied.Shipped.Modified || *applied.Shipped.Version != "3.0.0" {
		t.Fatalf("apply = %+v", applied)
	}
	release.Version = "2.9.0"
	if skipped, err := DeclareShipped(ctx, p.host, release); err != nil || len(skipped) != 1 || skipped[0].Outcome != "skipped" {
		t.Fatalf("downgrade = %+v, %v", skipped, err)
	}
}

func TestPolicyProtectsMutationsAndDescribesVisibleAttachments(t *testing.T) {
	p := testServer(t, testDB(t, false), Options{
		CanEdit:   func(_ context.Context, value Skill) bool { return value.Metadata["locked"] != "true" },
		CanDelete: func(_ context.Context, value Skill) bool { return value.Metadata["locked"] != "true" },
		CanAttach: func(_ context.Context, value Skill, target Target) bool {
			return value.Metadata["locked"] != "true" || target.Scope == "workdir"
		},
		Describe: func(_ context.Context, _ *authorization.Permissions, scope string, ids []string) (map[string]ScopeDescription, error) {
			if scope == "workdir" && len(ids) == 1 && ids[0] == "mine" {
				return map[string]ScopeDescription{"mine": {"My folder", "/workdir/mine"}}, nil
			}
			return nil, nil
		},
	})
	input := map[string]any{"content": "---\nname: guarded\ndescription: Protected skill\nmetadata:\n  locked: 'true'\n---\n"}
	created := response[detail](t, p.request("POST", basePath, input, 201))
	endpoint := basePath + "/" + created.ID
	p.request("PUT", "/api/settings/agents/skillAttachments/global/default", map[string]any{"skillIds": []string{created.ID}}, 403)
	p.request("PUT", "/api/me/agents/skillAttachments/workdir/mine", map[string]any{"skillIds": []string{created.ID}}, 200)
	got := response[view](t, p.request("GET", endpoint, nil, 200))
	if got.CanEdit || got.CanDelete || len(got.Attachments) != 1 || got.Attachments[0].Href != "/workdir/mine" {
		t.Fatalf("guarded view = %+v", got)
	}
	input["expectedRevision"], input["files"] = 1, []any{}
	p.request("PATCH", endpoint, input, 403)
	p.request("DELETE", endpoint, nil, 403)
}

func TestVersionHashMatchesOriginal(t *testing.T) {
	content := "---\nname: compare\ndescription: Hash parity\n---\n\n<>&\u2028\u2029\\u2028"
	files := []manifestEntry{}
	for _, path := range []string{"a-", "A", "Å", "_a", "é", "e", "9", "a.1"} {
		files = append(files, manifestEntry{Path: path, BlobHash: strings.Repeat("a", 64)})
	}
	const expected = "72344e97193da76e1106d0c4d4557c511e4aa81eb0ecdcc0bae0db57e178d68e"
	if got := versionHash(content, files); got != expected {
		t.Fatalf("content hash = %s, want %s", got, expected)
	}
}

func TestArchiveBoundary(t *testing.T) {
	for _, example := range []struct {
		Name string
		Mode os.FileMode
	}{{"../outside", 0644}, {"C:/outside", 0644}, {"symbolic", os.ModeSymlink | 0777}, {"x/../../outside", 0644}} {
		t.Run(example.Name, func(t *testing.T) {
			var body bytes.Buffer
			zw := zip.NewWriter(&body)
			header := &zip.FileHeader{Name: example.Name, Method: zip.Store}
			header.SetMode(example.Mode)
			if _, err := zw.CreateHeader(header); err != nil {
				t.Fatal(err)
			}
			if err := zw.Close(); err != nil {
				t.Fatal(err)
			}
			if _, _, err := readArchive(body.Bytes()); err == nil || !strings.Contains(err.Error(), "unsupported entries") {
				t.Fatalf("archive was not refused at the archive boundary: %v", err)
			}
		})
	}
}
