package distribution

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/online"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/stockdb"
)

func TestDistributionRoutes(t *testing.T) {
	root := t.TempDir()
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	dbConfig := config.Database{Dialect: "sqlite", Filename: filepath.Join(root, "test.sqlite")}
	if socket := os.Getenv("NB_AGENTS_DIST_TEST_PG_HOST"); socket != "" {
		dbConfig = config.Database{Dialect: "postgres", Host: socket, Port: 5432, Username: "nbparity", Database: "postgres"}
		adminManager, err := database.NewManager(dbConfig, root)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = adminManager.Close() })
		admin, err := adminManager.Open(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		name := "nb_distribution_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+name+" TEMPLATE nocobase_reference"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := admin.ExecContext(ctx, "DROP DATABASE "+name); err != nil {
				t.Error(err)
			}
		})
		dbConfig.Database = name
	}
	manager, err := database.NewManager(dbConfig, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { manager.Close() })
	db, err := manager.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if !database.IsPostgres(db) {
		if _, err := stockdb.Install(t.Context(), db); err != nil {
			t.Fatal(err)
		}
	}
	dbExec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	stamp := timestamp(time.Now())
	dbExec(`INSERT INTO config_meta (id,revision,updated_at) VALUES ('store',0,?) ON CONFLICT(id) DO NOTHING`, stamp)
	for _, name := range []string{"test-admin", "test-member"} {
		dbExec(`INSERT INTO "user" (id,name,email,created_at,updated_at) VALUES (?,?,?,?,?)`, name, name, name+"@example.test", stamp, stamp)
	}
	dbExec(`INSERT INTO authorization_permission_sets (id,key,grants,created_at,updated_at) VALUES ('test-root','root','[]',?,?) ON CONFLICT(key) DO NOTHING`, stamp, stamp)
	dbExec(`INSERT INTO authorization_permission_set_assignments (id,subject_type,subject_id,permission_set_key,created_at,updated_at) VALUES ('test-admin-root','user','test-admin','root',?,?)`, stamp, stamp)
	acl := authorization.New(db)
	for _, key := range []string{"agents.cli/use", "agents.cliAccess/read", "agents.cliAccess/manage", "agents.mcp/read", "agents.mcp/manage", "agents.agents/manage", "agents.runners/manage", online.RunSelf, "example.records/read"} {
		resource, action, _ := strings.Cut(key, "/")
		if err := acl.Register(authorization.ActionAccess(resource, action), authorization.ActionOptions{CredentialAllowed: true}); err != nil {
			t.Fatal(err)
		}
	}
	principal := func(r *http.Request) (authorization.Principal, error) {
		if name := r.Header.Get("X-Test-User"); name != "" {
			return authorization.Principal{Type: authorization.UserPrincipal, ID: name}, nil
		}
		return authorization.Principal{}, apierror.NewHTTP(http.StatusUnauthorized, "Sign in.")
	}
	h := &host.Host{DB: db, Config: cfg, Authz: acl, Principal: principal, Permissions: func(r *http.Request) (*authorization.Permissions, error) {
		p, err := principal(r)
		if err != nil {
			return nil, err
		}
		if r.Header.Get("X-API-Key") == "dist-fixture-key" {
			return acl.ResolveCredential(r.Context(), p, authorization.CredentialScope{Allows: func(check authorization.Check) bool {
				return check == authorization.ActionAccess("agents.cliAccess", "read")
			}})
		}
		return acl.Resolve(r.Context(), p)
	}}
	put := func(path, body string) {
		t.Helper()
		name := filepath.Join(cfg.Paths.Code, path)
		if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	put("agents-cli.json", `{
		"version":4,
		"commands":[
			{"id":"cli:settings:get","summary":"Read settings","method":"GET","path":"/build/api/agents/cli/settings","action":"agents.cliAccess/read","identities":["person","run"]},
			{"id":"cli:settings:update","summary":"Change settings","method":"PATCH","path":"/build/api/agents/cli/settings","action":"agents.cliAccess/manage","identities":["person"]},
			{"id":"cli:download-token:create","summary":"Create download token","method":"POST","path":"/build/api/agents/dist/downloadTokens","action":"agents.cli/use","identities":["person","run"]},
			{"id":"example:read","summary":"Read a record","method":"GET","path":"/build/api/example/{id}","action":"example.records/read","identities":["person","run"]},
			{"id":"run:self","summary":"Show this run","method":"GET","path":"/build/api/agents/runs/current","action":"agents.runs/self","identities":["run"]}
		],
		"readCommands":["cli:settings:get","example:read","run:self"],"cliModules":[],"mcpModules":[],"reservedBins":["sh"]
	}`)
	put("runners/runner-npm.json", `{"package":"@nocobase/agent-runner","version":"3.0.0-beta.3"}`)
	const file = "1.2.3/nocobase-app.tar.gz"
	const archive = "archive fixture"
	put("runners/stable/nocobase-app/"+file, archive)
	put("runners/stable/nocobase-app/manifest.json", fmt.Sprintf(`{"schema":1,"product":"nocobase-app","versions":{"1.2.3":{"targets":{"universal":{"file":%q,"sha256":%q,"size":%d}}},"2.0.0":{"targets":{"linux-x64":{"file":"missing.tar.gz","sha256":%q,"size":1}}}}}`, file, credentialHash(archive), len(archive), credentialHash("x")))
	mux := http.NewServeMux()
	if err := Register(mux, h); err != nil {
		t.Fatal(err)
	}
	mux.HandleFunc("GET /api/example/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Nocobase-Run-Token") != "" && r.Header.Get("Authorization") != "" {
			t.Error("issued credential reached the route with a competing bearer credential")
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/not-in-catalog", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	api := ExternalCLI(h, mux)
	request := func(method, path, who, body string, headers map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if who != "" {
			r.Header.Set("X-Test-User", who)
		}
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, r)
		return rec
	}
	require := func(response *httptest.ResponseRecorder, status int, contains string) {
		t.Helper()
		if response.Code != status || !strings.Contains(response.Body.String(), contains) {
			t.Errorf("status=%d wanted %d (%s)", response.Code, status, contains)
		}
	}
	const cliSettings = "/api/agents/cli/settings"
	const key = "test-runner-key"
	const registration = "test-registration-token"
	dbExec(`INSERT INTO ag_runners(id,name,hostname,os,arch,version,protocol_version,status,owner_user_id,created_at,updated_at) VALUES ('dist-test-runner','Test runner','localhost','linux','x64','0.1.0',1,'upgrade_required','test-member',?,?)`, stamp, stamp)
	dbExec(`INSERT INTO ag_runner_credentials(id,runner_id,key_hash,key_prefix,created_at) VALUES ('dist-test-key','dist-test-runner',?,'fgk_',?)`, credentialHash(key), stamp)
	dbExec(`INSERT INTO ag_registration_tokens(id,token_hash,expires_at,created_at) VALUES ('dist-test-register',?,?,?)`, credentialHash(registration), timestamp(time.Now().Add(time.Hour)), stamp)
	require(request(http.MethodGet, distPath+"/manifest", "", "", map[string]string{registrationTokenHeader: registration}), 200, `"version":"1.2.3"`)
	require(request(http.MethodGet, distPath+"/manifest", "", "", map[string]string{runnerKeyHeader: key}), 200, `"version":"1.2.3"`)
	require(request(http.MethodGet, distPath+"/manifest", "test-admin", "", map[string]string{runnerKeyHeader: "invalid", registrationTokenHeader: registration}), 401, "RUNNER_KEY_INVALID")
	dbExec(`UPDATE ag_registration_tokens SET used_at=? WHERE id='dist-test-register'`, stamp)
	require(request(http.MethodGet, distPath+"/manifest", "test-admin", "", map[string]string{registrationTokenHeader: registration}), 401, "REGISTRATION_TOKEN_INVALID")
	dbExec(`UPDATE ag_runner_credentials SET revoked_at=? WHERE id='dist-test-key'`, stamp)
	require(request(http.MethodGet, distPath+"/manifest", "test-admin", "", map[string]string{runnerKeyHeader: key}), 401, "RUNNER_REVOKED")
	require(request(http.MethodPost, distPath+"/downloadTokens", "test-admin", "", nil), 403, "CLI_DISABLED")
	settings := request(http.MethodPatch, cliSettings, "test-admin", `{"enabled":true,"readOnly":true,"bin":"stock-app","displayName":"Example App"}`, nil)
	require(settings, 200, `"bin":"stock-app"`)
	require(request(http.MethodPatch, cliSettings, "test-admin", `{"revision":"0","enabled":false}`, nil), 409, "CONFIG_REVISION_CONFLICT")
	require(request(http.MethodPatch, cliSettings, "test-admin", `{"bin":"sh"}`, nil), 400, "INVALID_INPUT")
	require(request(http.MethodPatch, cliSettings, "test-admin", `{"readOnly":false}`, map[string]string{"X-Nocobase-Client": "cli"}), 403, "CLI_READ_ONLY")
	require(request(http.MethodGet, "/api/agents/mcp/info", "test-admin", "", nil), 200, `"endpoint":"/main/api/mcp"`)
	require(request(http.MethodPatch, "/api/agents/mcp/settings", "test-admin", `{"enabled":true,"excludedModules":["cli","cli"]}`, nil), 200, `"excludedModules":["cli"]`)
	require(request(http.MethodGet, "/api/cli/manifest", "test-member", "", nil), 403, "CLI_FORBIDDEN")
	manifest := request(http.MethodGet, "/api/cli/manifest", "test-admin", "", nil)
	require(manifest, 200, `"path":"/main/api/agents/cli/settings"`)
	if strings.Contains(manifest.Body.String(), "cli:settings:update") {
		t.Fatal("read-only manifest disclosed a write command")
	}
	require(request(http.MethodGet, "/api/cli/manifest", "test-admin", "", map[string]string{"If-None-Match": manifest.Header().Get("ETag")}), 304, "")
	const cliManifest = "/api/cli/manifest"
	const cliInfo = "/api/agents/cli/info"
	const downloadPath = distPath + "/products/nocobase-app/versions/1.2.3/files/nocobase-app.tar.gz"
	const downloadMint = distPath + "/downloadTokens"
	const artifactTarget = distPath + "/products/nocobase-app/targets/linux-x64"
	dbExec(`INSERT INTO authorization_permission_sets (id,key,title,grants,created_at,updated_at) VALUES ('test-dist-manager','dist-manager','Distribution test','[]',?,?)`, stamp, stamp)
	dbExec(`INSERT INTO authorization_permission_set_assignments (id,subject_type,subject_id,permission_set_key,created_at,updated_at) VALUES ('test-member-manager','user','test-member','dist-manager',?,?)`, stamp, stamp)
	setMemberGrants := func(keys ...string) {
		t.Helper()
		grants := make([]authorization.Grant, 0, len(keys))
		for _, key := range keys {
			resource, action, _ := strings.Cut(key, "/")
			grants = append(grants, authorization.Grant{Resource: authorization.ActionAccess(resource, action).Resource, Actions: []authorization.GrantAction{{Action: action}}})
		}
		raw, err := json.Marshal(grants)
		if err != nil {
			t.Fatal(err)
		}
		dbExec(`UPDATE authorization_permission_sets SET grants=? WHERE key='dist-manager'`, string(raw))
	}
	setMemberGrants("agents.agents/manage", "agents.cliAccess/read")
	memberRequest := func(method, path string, headers map[string]string) *httptest.ResponseRecorder {
		return request(method, path, "test-member", "", headers)
	}
	tagged := map[string]string{"X-Nocobase-Client": "CLI"}
	bearer := map[string]string{"Authorization": "Bearer\tfixture"}
	managerInfo := memberRequest(http.MethodGet, cliInfo, tagged)
	require(managerInfo, 200, `"allowed":false`)
	require(managerInfo, 200, `"canManage":true`)
	require(managerInfo, 200, `"canManageAccess":false`)
	require(managerInfo, 200, `"available":true`)
	require(memberRequest(http.MethodGet, cliSettings, nil), 200, `"enabled":true`)
	require(memberRequest(http.MethodGet, cliSettings, tagged), 403, "CLI_FORBIDDEN")
	require(memberRequest(http.MethodGet, cliSettings, bearer), 403, "CLI_FORBIDDEN")
	require(memberRequest(http.MethodHead, cliSettings, bearer), 403, "")
	require(memberRequest(http.MethodGet, "/api/agents/cli/%73ettings", tagged), 403, "CLI_FORBIDDEN")
	require(memberRequest(http.MethodGet, "/api/example/nested%2Frecord", tagged), 403, "CLI_FORBIDDEN")
	require(memberRequest(http.MethodGet, "/api/not-in-catalog", tagged), 204, "")
	require(memberRequest(http.MethodGet, cliManifest, nil), 403, "CLI_FORBIDDEN")
	require(memberRequest(http.MethodPost, downloadMint, nil), 403, `"reason":"FORBIDDEN"`)
	for _, path := range []string{distPath + "/manifest", artifactTarget, downloadPath} {
		require(memberRequest(http.MethodGet, path, nil), 403, `"reason":"FORBIDDEN"`)
	}
	setMemberGrants("agents.agents/manage", "agents.cliAccess/read", "agents.cli/use", "example.records/read", online.RunSelf)
	require(memberRequest(http.MethodGet, cliInfo, nil), 200, `"allowed":true`)
	require(memberRequest(http.MethodGet, cliSettings, tagged), 200, `"enabled":true`)
	memberManifest := memberRequest(http.MethodGet, cliManifest, nil)
	require(memberManifest, 200, `"id":"cli:settings:get"`)
	require(memberRequest(http.MethodGet, distPath+"/manifest", nil), 200, `"version":"1.2.3"`)
	require(memberRequest(http.MethodGet, artifactTarget, nil), 200, `"universal":true`)
	require(memberRequest(http.MethodGet, downloadPath, nil), 200, archive)
	require(memberRequest(http.MethodPost, downloadMint, nil), 201, `"maxDownloads":3`)
	require(memberRequest(http.MethodGet, cliSettings, map[string]string{"Authorization": "Bearer fixture", "X-API-Key": "dist-fixture-key"}), 200, `"enabled":true`)
	require(memberRequest(http.MethodGet, cliSettings, map[string]string{"X-Nocobase-Client": "CLI", "X-API-Key": "dist-fixture-key"}), 403, "CLI_FORBIDDEN")
	require(memberRequest(http.MethodGet, cliManifest, map[string]string{"X-API-Key": "dist-fixture-key"}), 403, "CLI_FORBIDDEN")

	onlineService := online.New(h, online.Options{})
	h.ResolveOnline = func(r *http.Request, accept bool) (*host.OnlineIdentity, error) {
		identity, err := onlineService.Admit(r, online.RoutePolicy{Accept: accept})
		if identity == nil || err != nil {
			return nil, err
		}
		return &host.OnlineIdentity{ExecutionID: identity.ExecutionID, Permissions: identity.Permissions}, nil
	}
	execution, err := onlineService.Begin(t.Context(), online.Start{UserID: "test-member", ExecutionID: "dist-execution"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(execution.Close)
	var onlineHeaders map[string]string
	onlineRequest := func(method, path string) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		_, err := execution.Call(t.Context(), online.Tool{Name: "test-manifest", Execute: func(ctx context.Context, _ map[string]any) (any, error) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				onlineHeaders = map[string]string{runTokenHeader: r.Header.Get(runTokenHeader)}
				api.ServeHTTP(response, r)
			})
			_, _, err := online.Dispatch(ctx, handler, method, path, nil)
			return nil, err
		}}, `{}`)
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	checkOnlineManifest := func(response *httptest.ResponseRecorder, wantExample bool) {
		t.Helper()
		var body struct {
			Data struct {
				Identity cliIdentity
				Commands []command
			}
		}
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &body) != nil {
			t.Fatalf("online manifest status=%d", response.Code)
		}
		identity := body.Data.Identity
		if identity.Kind != "person" || identity.UserID != "test-member" || identity.RunID != "" || len(identity.Settings) != 0 || slices.Contains(identity.Actions, online.RunSelf) {
			t.Fatal("online manifest did not retain a scoped person identity")
		}
		if slices.ContainsFunc(body.Data.Commands, func(cmd command) bool { return cmd.ID == "run:self" }) {
			t.Fatal("online manifest offered run:self")
		}
		if slices.ContainsFunc(body.Data.Commands, func(cmd command) bool { return cmd.ID == "example:read" }) != wantExample {
			t.Fatalf("online manifest example command availability did not match live grant: want %t", wantExample)
		}
	}
	checkOnlineManifest(onlineRequest(http.MethodGet, cliManifest), true)
	onlineHeaders["X-Nocobase-Client"] = "CLI"
	onlineHeaders["Authorization"] = "Bearer fixture"
	setMemberGrants("agents.agents/manage", "agents.cliAccess/read")
	checkOnlineManifest(memberRequest(http.MethodGet, cliManifest, onlineHeaders), false)
	require(memberRequest(http.MethodGet, cliManifest, map[string]string{"If-None-Match": memberManifest.Header().Get("ETag")}), 403, "CLI_FORBIDDEN")
	require(memberRequest(http.MethodGet, cliInfo, nil), 200, `"allowed":false`)
	require(memberRequest(http.MethodGet, cliSettings, tagged), 403, "CLI_FORBIDDEN")
	require(memberRequest(http.MethodGet, cliSettings, map[string]string{"Authorization": "Bearer fixture", "X-API-Key": "unverified"}), 403, "CLI_FORBIDDEN")
	require(memberRequest(http.MethodGet, cliSettings, map[string]string{"X-Nocobase-Client": "CLI", runTokenHeader: "unrecognized"}), 403, "CLI_FORBIDDEN")
	require(memberRequest(http.MethodPost, downloadMint, nil), 403, `"reason":"FORBIDDEN"`)
	require(memberRequest(http.MethodGet, downloadPath, nil), 403, `"reason":"FORBIDDEN"`)
	require(request(http.MethodPatch, cliSettings, "test-admin", `{"enabled":false}`, nil), 200, `"enabled":false`)
	require(memberRequest(http.MethodGet, "/api/example/nested%2Frecord", onlineHeaders), 204, "")
	require(memberRequest(http.MethodGet, "/api/example/nested%2Frecord", tagged), 403, "CLI_DISABLED")
	checkOnlineManifest(memberRequest(http.MethodGet, cliManifest, onlineHeaders), false)
	execution.Close()
	require(memberRequest(http.MethodGet, cliManifest, onlineHeaders), 401, "ONLINE_AGENT_TOKEN_INVALID")
	require(memberRequest(http.MethodGet, "/api/example/nested%2Frecord", onlineHeaders), 401, "ONLINE_AGENT_TOKEN_INVALID")
	setMemberGrants("agents.runners/manage", "agents.cliAccess/read")
	require(memberRequest(http.MethodGet, distPath+"/manifest", nil), 200, `"version":"1.2.3"`)
	require(memberRequest(http.MethodPost, downloadMint, nil), 403, `"reason":"FORBIDDEN"`)
	require(request(http.MethodPatch, cliSettings, "test-admin", `{"enabled":true,"excludedModules":["cli"]}`, nil), 200, `"enabled":true`)
	require(memberRequest(http.MethodGet, cliSettings, tagged), 403, "CLI_MODULE_CLOSED")
	require(request(http.MethodPatch, cliSettings, "test-admin", `{"excludedModules":[]}`, nil), 200, `"enabled":true`)
	h.ResolveRun = func(r *http.Request) (string, authorization.Principal, []string, error) {
		if r.Header.Get(runTokenHeader) != "fgr_fixture" {
			return "", authorization.Principal{}, nil, apierror.NewHTTP(401, "Invalid run token.")
		}
		return "run-id", authorization.Principal{Type: authorization.UserPrincipal, ID: "test-admin"}, []string{"agents.cliAccess/read", online.RunSelf}, nil
	}
	runHeaders := map[string]string{runTokenHeader: "fgr_fixture", "X-Nocobase-Client": "CLI"}
	runManifest := request(http.MethodGet, cliManifest, "", "", runHeaders)
	require(runManifest, 200, `"kind":"run"`)
	require(runManifest, 200, `"id":"run:self"`)
	require(request(http.MethodGet, cliSettings, "", "", runHeaders), 200, `"enabled":true`)
	require(request(http.MethodGet, "/api/cli/manifest", "test-admin", "", map[string]string{runTokenHeader: "invalid"}), 401, "")
	h.GenerateID = func() (string, error) { return "", fmt.Errorf("ID source unavailable") }
	require(request(http.MethodPost, distPath+"/downloadTokens", "test-admin", "", nil), http.StatusInternalServerError, "")
	var tokenCount int
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM ag_download_tokens WHERE created_by_id='test-admin'`).Scan(&tokenCount); err != nil || tokenCount != 0 {
		t.Fatalf("failed mint stored %d tokens: %v", tokenCount, err)
	}
	const tokenID = "700000000000000031"
	h.GenerateID = func() (string, error) { return tokenID, nil }
	mint := request(http.MethodPost, distPath+"/downloadTokens", "test-admin", "", nil)
	h.GenerateID = nil
	var minted struct{ Data struct{ Token string } }
	if mint.Code != 201 || json.Unmarshal(mint.Body.Bytes(), &minted) != nil || !strings.HasPrefix(minted.Data.Token, "fgdl_") {
		t.Fatal("download token was not created")
	}
	var storedID string
	if err := db.QueryRowContext(t.Context(), `SELECT id FROM ag_download_tokens WHERE token_hash=?`, credentialHash(minted.Data.Token)).Scan(&storedID); err != nil || storedID != tokenID {
		t.Fatalf("download token record id = %q, %v", storedID, err)
	}
	token := map[string]string{downloadTokenHeader: minted.Data.Token}
	require(request(http.MethodGet, distPath+"/products/nocobase-runner/targets/linux-x64?accept=npm", "test-admin", "", nil), 200, `"package":"@nocobase/agent-runner"`)
	require(request(http.MethodGet, distPath+"/products/nocobase-runner/targets/linux-x64?accept=npm", "", "", token), 401, "DOWNLOAD_TOKEN_INVALID")
	require(request(http.MethodGet, distPath+"/products/nocobase-app/targets/linux-x64?format=env", "", "", token), 200, "universal=true")
	require(request(http.MethodGet, distPath+"/products/nocobase-app/targets/darwin-arm64", "", "", token), 401, "DOWNLOAD_TOKEN_INVALID")
	var downloads sync.WaitGroup
	results := make(chan int, 5)
	for range 5 {
		downloads.Go(func() {
			got := request(http.MethodGet, downloadPath, "", "", token)
			if got.Code == 200 && (got.Body.String() != archive || got.Header().Get("X-Checksum-SHA256") != credentialHash(archive)) {
				t.Error("download body or checksum did not match the built artifact")
			}
			results <- got.Code
		})
	}
	downloads.Wait()
	close(results)
	var served int
	for status := range results {
		if status == 200 {
			served++
		} else if status != 401 {
			t.Errorf("concurrent download returned %d", status)
		}
	}
	if served != maxDownloads {
		t.Errorf("served %d downloads for a token limited to %d", served, maxDownloads)
	}
	var stored string
	if err := db.QueryRowContext(t.Context(), `SELECT token_hash FROM ag_download_tokens WHERE token_hash=?`, credentialHash(minted.Data.Token)).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != credentialHash(minted.Data.Token) {
		t.Fatal("download token was not stored as a digest")
	}
}
