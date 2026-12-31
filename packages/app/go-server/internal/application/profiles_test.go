package application

import (
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"nocobase.local/server/internal/config"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPackagedProfiles(t *testing.T) {
	dirs := os.Getenv("NB_PROFILE_DIST")
	if dirs == "" {
		t.Skip("set NB_PROFILE_DIST to packaged dist directories separated by the OS path list separator")
	}
	for _, dir := range filepath.SplitList(dirs) {
		t.Run(filepath.Base(filepath.Dir(dir)), func(t *testing.T) {
			doc, err := os.ReadFile(filepath.Join(dir, "openapi.json"))
			if err != nil {
				t.Fatal(err)
			}
			var api struct {
				Paths map[string]map[string]struct{ OperationID string }
			}
			if err = json.Unmarshal(doc, &api); err != nil {
				t.Fatal(err)
			}
			var ops []string
			for path, methods := range api.Paths {
				for method, operation := range methods {
					if operation.OperationID != "" {
						ops = append(ops, strings.ToUpper(method)+"\t"+path+"\t"+operation.OperationID)
					}
				}
			}
			if len(ops) == 0 {
				t.Fatal("missing OpenAPI operations")
			}
			t.Run("sqlite", func(t *testing.T) { exerciseProfile(t, dir, ops, t.TempDir(), map[string]string{}) })
			if os.Getenv("NB_DATABASE_TEST_PG_HOST") != "" {
				t.Run("postgres", func(t *testing.T) { exerciseProfile(t, dir, ops, t.TempDir(), postgresEnv(t)) })
			}
			for _, file := range filepath.SplitList(os.Getenv("NB_APP_TEST_MYSQL_ADMIN_FILES")) {
				t.Run(filepath.Base(filepath.Dir(file)), func(t *testing.T) { exerciseProfile(t, dir, ops, mysqlRoot(t, file), map[string]string{}) })
			}
		})
	}
}

func exerciseProfile(t *testing.T, dir string, ops []string, root string, env map[string]string) {
	password := rand.Text()
	env["AUTH_SECRET"], env["INITIAL_ADMIN_USERNAME"], env["INITIAL_ADMIN_PASSWORD"] = rand.Text()+rand.Text(), "profileadmin", password
	cfg, err := config.Load(config.Options{Root: root, CodeDir: dir, BaseEnv: env})
	if err != nil {
		t.Fatal(err)
	}
	if err := Provision(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	a, err := Start(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := a.Close(); err != nil {
			t.Error(err)
		}
	}()
	checkRoutes(t, a, ops)
	preview, err := PreviewUpgrade(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if preview.Pending != 0 || len(preview.Changes) != 0 || preview.AutomaticRepairs != 0 {
		t.Fatalf("fresh profile has pending upgrades: %+v", preview)
	}
	var departmentMigrations int
	if err := a.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM __nocobase_migrations WHERE package_name='@nocobase/app-plugin-department'`).Scan(&departmentMigrations); err != nil {
		t.Fatal(err)
	}
	if (departmentMigrations != 0) != cfg.HasPlugin("department") {
		t.Fatalf("unexpected Department migration count %d", departmentMigrations)
	}
	origin := "http://127.0.0.1:13000"
	login := httptest.NewRequest("POST", origin+"/main/api/auth/sign-in/username", strings.NewReader(`{"username":"profileadmin","password":"`+password+`"}`))
	login.Header.Set("Content-Type", "application/json")
	login.Header.Set("Origin", origin)
	w := httptest.NewRecorder()
	a.ServeHTTP(w, login)
	if w.Code != 200 {
		t.Fatalf("sign-in %d", w.Code)
	}
	paths := []string{"/api/users", "/api/authorization/permissions", "/api/foundation/plugins", "/api/agents", "/api/agents/chatPreferences", "/api/notifications/preferences", "/api/notificationInApp/messages", "/api/agents/conversations", "/api/databaseExplorer/connections", "/api/file/storage"}
	if cfg.HasPlugin("knowledge") {
		paths = append(paths, "/api/knowledge/capabilities", "/api/knowledge/spaces?scope=default")
	}
	if cfg.HasPlugin("approvals") {
		paths = append(paths, "/api/approvalFlows/tasks/counts")
	}
	if cfg.HasPlugin("mail") {
		paths = append(paths, "/api/mail/settings/accounts")
	}
	if cfg.HasPlugin("demo-mode") {
		paths = append(paths, "/api/demoMode/status")
	}
	if cfg.HasPlugin("mail") && cfg.HasPlugin("knowledge") {
		paths = append(paths, "/api/scheduler/schedules")
	}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			r := httptest.NewRequest("GET", origin+"/main"+path, nil)
			for _, cookie := range w.Result().Cookies() {
				r.AddCookie(cookie)
			}
			res := httptest.NewRecorder()
			a.ServeHTTP(res, r)
			if path == "/api/knowledge/spaces?scope=default" {
				var response struct{ Error struct{ Reason string } }
				if res.Code != http.StatusBadRequest || json.Unmarshal(res.Body.Bytes(), &response) != nil || response.Error.Reason != "INVALID_SCOPE" {
					t.Fatalf("unbound space: got %d %s", res.Code, response.Error.Reason)
				}
				return
			}
			if res.Code != http.StatusOK || !json.Valid(res.Body.Bytes()) {
				t.Fatalf("got %d or invalid JSON", res.Code)
			}
			if path == "/api/scheduler/schedules" {
				var response struct {
					Meta struct {
						Jobs struct{ Queues []struct{ Scope string } }
					}
				}
				if err := json.Unmarshal(res.Body.Bytes(), &response); err != nil {
					t.Fatal(err)
				}
				var scopes []string
				for _, queue := range response.Meta.Jobs.Queues {
					if queue.Scope == "@nocobase/app-plugin-mail" || queue.Scope == "@nocobase/app-plugin-knowledge" {
						scopes = append(scopes, queue.Scope)
					}
				}
				if len(scopes) != 2 || scopes[0] != "@nocobase/app-plugin-mail" || scopes[1] != "@nocobase/app-plugin-knowledge" {
					t.Fatalf("unexpected mail and knowledge scheduler queues: %v", scopes)
				}
			}
			if path == "/api/file/storage" {
				var storage struct {
					Data struct {
						Usages []struct {
							ID    string
							Stats *struct{ Files, Bytes int64 }
						}
					}
				}
				if err := json.Unmarshal(res.Body.Bytes(), &storage); err != nil {
					t.Fatal(err)
				}
				want := []string{"agents.chatAttachments"}
				if cfg.HasPlugin("approvals") {
					want = append(want, "approvalFlows.attachments")
				}
				if cfg.HasPlugin("knowledge") {
					want = append(want, "knowledge.files")
				}
				if cfg.HasPlugin("file-example") {
					want = append(want, "attachments", "profileAvatars", "orderAttachments")
				}
				if len(storage.Data.Usages) != len(want) {
					t.Fatalf("missing plugin storage usage, expected %v", want)
				}
				for i, item := range storage.Data.Usages {
					if item.ID != want[i] || item.Stats == nil || item.Stats.Files != 0 || item.Stats.Bytes != 0 {
						t.Errorf("unexpected fresh storage usage for %s: %+v", want[i], item)
					}
				}
			}
		})
	}
}
