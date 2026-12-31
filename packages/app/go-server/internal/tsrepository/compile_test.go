package tsrepository_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/repoinput"
	"nocobase.local/server/internal/reporouter"
	"nocobase.local/server/internal/tsrepository"
)

const (
	examplePlugin     = "../../../../examples/app-plugin-repository-example/server/index.ts"
	exampleFilePlugin = "../../../../examples/app-plugin-file-example/server/plugin.ts"
	projects          = "repositoryExampleRelationProjects"
)

func TestPackagedExample(t *testing.T) {
	bundle := filepath.Join(t.TempDir(), "deployed", "repository.js")
	owner, hasDatabase, err := tsrepository.PackagePlugin(examplePlugin, bundle)
	if err != nil {
		t.Fatal(err)
	}
	if owner != "@nocobase/app-plugin-repository-example" || !hasDatabase {
		t.Fatalf("unexpected plugin declaration: name = %q, database = %t", owner, hasDatabase)
	}
	resolve, db := fixture(t)
	options, err := tsrepository.Compile(t.Context(), moe.Compiler{}, bundle, reporouter.Options{
		Resolve: resolve,
		Principal: func(r *http.Request) (any, error) {
			if r.Header.Get("Authorization") == "Bearer user" {
				return "user", nil
			}
			var guest *string
			return guest, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(options.Exposures) != 13 {
		t.Fatalf("got %d compiled exposures, want 13", len(options.Exposures))
	}
	var findOnly reporouter.Exposure
	for _, exposure := range options.Exposures {
		if exposure.Name == "repositoryExampleFindManyRecords" {
			findOnly = exposure
			break
		}
	}
	if len(findOnly.Actions) != 1 || findOnly.Actions[repoinput.FindMany].MaxLimit != 100 || !findOnly.Policy.Create.Deny {
		t.Fatalf("wrong read-only exposure: %+v", findOnly)
	}
	mux := http.NewServeMux()
	if err := reporouter.Register(mux, options); err != nil {
		t.Fatal(err)
	}
	handler := apierror.ServeMux(mux)
	post := func(path, body string, authenticated bool, status int, reason string) {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, "/api/"+path, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		if authenticated {
			request.Header.Set("Authorization", "Bearer user")
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		var envelope apierror.Body
		if response.Code != status || reason != "" && (json.Unmarshal(response.Body.Bytes(), &envelope) != nil || envelope.Error.Reason != reason) {
			t.Fatalf("%s: got %d %s, want %d %s", path, response.Code, response.Body.String(), status, reason)
		}
	}
	post(projects+"/createOne", `{`, false, 401, "AUTHENTICATION_REQUIRED")
	post(projects+"/deleteOne", `{}`, true, 404, "")
	post("repositoryExampleFindManyRecords/findMany", `{"limit":101}`, true, 400, "INVALID_PAGINATION")
	post(projects+"/createOne", `{"values":{"id":"p","name":"Project","tasks":{"create":{"id":"t","title":"Task","assignee":{"create":{"id":"u2","name":"Other","email":"other@example.test"}}}}}}`, true, 403, "RELATION_WRITE_FORBIDDEN")
	post(projects+"/createOne", `{"values":{"id":"p","name":"Project","tasks":{"create":{"id":"t","title":"Task","privateNote":"blocked"}}}}`, true, 403, "FIELD_WRITE_FORBIDDEN")
	post(projects+"/createOne", `{"values":{"id":"p","name":"Project","tags":{"connect":{"where":{"id":"tag"},"through":{"internalFlag":"bad"}}}}}`, true, 403, "FIELD_WRITE_FORBIDDEN")
	post(projects+"/createOne", `{"values":{"id":"p","name":"Project","owner":{"connect":{"id":"u"}},"profile":{"create":{"id":"profile","summary":"Summary"}},"tasks":{"create":{"id":"t","title":"Task","assignee":{"connect":{"id":"u"}}}},"tags":{"connect":{"where":{"id":"tag"},"through":{"role":"featured"}}}}}`, true, 200, "")
	post(projects+"/updateOne", `{"filter":{"id":"p"},"values":{"tasks":{"update":{"filter":{"id":"t"},"values":{"id":"changed"}}}}}`, true, 403, "FIELD_WRITE_FORBIDDEN")
	post(projects+"/updateOne", `{"filter":{"id":"p"},"values":{"tasks":{"upsert":{"filter":{"id":"t"},"create":{"id":"t","title":"New","privateNote":"blocked"},"update":{"title":"Updated"}}}}}`, true, 403, "FIELD_WRITE_FORBIDDEN")
	post(projects+"/updateOne", `{"filter":{"id":"p"},"values":{"tasks":{"upsert":{"filter":{"id":"t"},"create":{"id":"t","title":"New"},"update":{"privateNote":"blocked"}}}}}`, true, 403, "FIELD_WRITE_FORBIDDEN")
	post(projects+"/updateOne", `{"filter":{"id":"p"},"values":{"tasks":{"upsert":{"filter":{"id":"t"},"create":{"id":"t","title":"New"},"update":{"title":"Updated"}}}}}`, true, 200, "")
	var title, assignee, role string
	if err := db.QueryRow(`SELECT t.title, t.assignee_id, pt.role FROM repository_example_relation_tasks t JOIN repository_example_relation_project_tags pt ON pt.project_id = t.project_id WHERE t.id = 't'`).Scan(&title, &assignee, &role); err != nil {
		t.Fatal(err)
	}
	if title != "Updated" || assignee != "u" || role != "featured" {
		t.Fatalf("unexpected persisted relation state: %q %q %q", title, assignee, role)
	}
}

func TestPackagedFileExample(t *testing.T) {
	bundle := filepath.Join(t.TempDir(), "file.js")
	owner, hasDatabase, err := tsrepository.PackagePlugin(exampleFilePlugin, bundle)
	if err != nil {
		t.Fatal(err)
	}
	if owner != "@nocobase/app-plugin-file-example" || !hasDatabase {
		t.Fatalf("unexpected plugin declaration: name = %q, database = %t", owner, hasDatabase)
	}
	options, err := tsrepository.Compile(t.Context(), moe.Compiler{}, bundle, reporouter.Options{
		Principal: func(*http.Request) (any, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	wantPaths := map[string]string{
		"attachments":         "/uploads/attachments",
		"profileAvatars":      "/uploads/profile-avatars",
		"orderAttachments":    "/uploads/order-attachments",
		"fileExampleProfiles": "",
		"fileExampleOrders":   "",
	}
	for _, exposure := range options.Exposures {
		path, exists := wantPaths[exposure.Name]
		if !exists {
			t.Fatalf("unexpected exposure %q", exposure.Name)
		}
		delete(wantPaths, exposure.Name)
		file := exposure.File
		if path == "" {
			if file != nil || len(exposure.Actions) != 3 {
				t.Fatalf("incorrect business exposure: %+v", exposure)
			}
			continue
		}
		if file == nil || file.Disk != "local" || file.AccessPath != path || file.AccessMode != "stream" ||
			file.StoragePrefix != nil || file.UploadOne == nil || file.UploadMany == nil ||
			file.UploadOne.MaxSize != 0 || file.UploadMany.MaxSize != 0 || file.UploadMany.MaxFiles != 0 {
			t.Fatalf("incorrect file exposure %q: %+v", exposure.Name, file)
		}
		wantActions := []repoinput.Action{repoinput.FindMany, repoinput.FindOne, repoinput.Count, repoinput.Exists, repoinput.DeleteOne}
		if len(exposure.Actions) != len(wantActions) {
			t.Fatalf("incorrect CRUD actions for %q: %v", exposure.Name, exposure.Actions)
		}
		for _, action := range wantActions {
			if _, ok := exposure.Actions[action]; !ok {
				t.Fatalf("missing CRUD action %s for %q", action, exposure.Name)
			}
		}
		if exposure.Policy == nil || exposure.Policy.Create == nil || exposure.Policy.Create.Deny || exposure.Policy.Create.All {
			t.Fatalf("incorrect upload policy for %q: %+v", exposure.Name, exposure.Policy)
		}
		for _, action := range []repoinput.Action{"uploadOne", "uploadMany"} {
			target := reporouter.Target{Repository: exposure.Name, Action: action}
			handler := options.Wrap(target, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Fatal("anonymous request reached upload handler")
			}))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/"+exposure.Name+"/"+string(action), nil))
			if response.Code != http.StatusUnauthorized || !strings.Contains(response.Body.String(), "AUTHENTICATION_REQUIRED") {
				t.Fatalf("anonymous %s %s returned %d %s", exposure.Name, action, response.Code, response.Body.String())
			}
		}
	}
	if len(wantPaths) != 0 {
		t.Fatalf("missing exposures: %v", wantPaths)
	}
}

func TestFilePluginOptionsAndDynamicPolicy(t *testing.T) {
	entry := filePluginSource(t, `{name: 'files', disk: 'local', storagePrefix: '',
  policy: (id) => ({...policy, create: {scope: {ownerId: id}, defaults: {ownerId: id}}}),
  actions: {findOne: {}, uploadOne: {maxSize: 1024}, uploadMany: {maxSize: 2048, maxFiles: 7}}}`, "", "...routes.slice(1)")
	bundle := filepath.Join(filepath.Dir(entry), "file.js")
	if _, _, err := tsrepository.PackagePlugin(entry, bundle); err != nil {
		t.Fatal(err)
	}
	options, err := tsrepository.Compile(t.Context(), moe.Compiler{}, bundle, reporouter.Options{
		Principal: func(*http.Request) (any, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	exposure := options.Exposures[0]
	file := exposure.File
	if file == nil || file.AccessPath != "/uploads/files" || file.AccessMode != "" || file.StoragePrefix == nil || *file.StoragePrefix != "" ||
		file.UploadOne == nil || file.UploadOne.MaxSize != 1024 || file.UploadMany == nil ||
		file.UploadMany.MaxSize != 2048 || file.UploadMany.MaxFiles != 7 {
		t.Fatalf("incorrect file options: %+v", file)
	}
	if exposure.PolicyFor == nil {
		t.Fatal("missing dynamic policy resolver")
	}
	resolved, err := exposure.PolicyFor(t.Context(), map[string]any{"user": map[string]any{"id": "owner"}})
	if err != nil || resolved.Policy.Create == nil || resolved.Policy.Create.Defaults["ownerId"] != "owner" {
		t.Fatalf("unexpected dynamic upload policy: %+v, %v", resolved.Policy.Create, err)
	}
	root := resolved.Policy.Create.Scope["root"].(map[string]any)
	items := root["items"].([]any)
	if len(items) != 1 {
		t.Fatal(root)
	}
	condition := items[0].(map[string]any)
	if condition["operator"] != "$eq" || condition["value"] != "owner" || fmt.Sprint(condition["path"]) != "[ownerId]" {
		t.Fatal(root)
	}
}

func TestRejectsInvalidFilePlugin(t *testing.T) {
	for _, tc := range []struct{ name, overrides, missingGuard, roots, reason string }{
		{"uploadOne guard", "", "uploadOne", "...routes.slice(1)", "Missing authentication.required guard for /files/uploadOne"},
		{"uploadMany guard", "", "uploadMany", "...routes.slice(1)", "Missing authentication.required guard for /files/uploadMany"},
		{"missing root", "", "", "", "requires its corresponding root contribution"},
		{"fake root", "", "", "{scope: 'root', createRouter: routes[1].createRouter}", "Unsupported repository route contribution"},
		{"duplicate root", "", "", "routes[1], routes[1]", "root contribution is declared more than once"},
		{"disk type", "disk: true", "", "...routes.slice(1)", "disk is required"},
		{"access path", "accessPath: '/files/:id'", "", "...routes.slice(1)", "accessPath must be an absolute application path"},
		{"access mode", "accessMode: 'public'", "", "...routes.slice(1)", "Invalid file accessMode"},
		{"storage prefix", "storagePrefix: 'objects/../private'", "", "...routes.slice(1)", "dot path segments are forbidden"},
		{"upload config", "actions: {uploadOne: []}", "", "...routes.slice(1)", "must be a plain configuration object"},
		{"upload option", "actions: {uploadOne: {maxFiles: 1}}", "", "...routes.slice(1)", "unsupported option maxFiles"},
		{"upload size", "actions: {uploadOne: {maxSize: Infinity}}", "", "...routes.slice(1)", "maxSize must be a positive safe integer"},
		{"upload count", "actions: {uploadMany: {maxFiles: 1.5}}", "", "...routes.slice(1)", "maxFiles must be a positive safe integer"},
		{"CRUD option", "actions: {findMany: {maxLimit: 0}, uploadOne: {}}", "", "...routes.slice(1)", "maxLimit must be a positive safe integer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repositories := `{name: 'files', disk: 'local', policy, actions: {uploadOne: {}, uploadMany: {}}, ...{` + tc.overrides + `}}`
			entry := filePluginSource(t, repositories, tc.missingGuard, tc.roots)
			_, _, err := tsrepository.PackagePlugin(entry, filepath.Join(filepath.Dir(entry), "file.js"))
			if err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("want error containing %q, got %v", tc.reason, err)
			}
		})
	}
}

func TestRejectsOverlappingFileAccessPaths(t *testing.T) {
	entry := filePluginSource(t, `
{name: 'files', disk: 'local', actions: {uploadOne: {}}, policy},
{name: 'nestedFiles', disk: 'local', accessPath: '/uploads/files/nested', actions: {uploadOne: {}}, policy},
`, "", "...routes.slice(1)")
	_, _, err := tsrepository.PackagePlugin(entry, filepath.Join(filepath.Dir(entry), "file.js"))
	if err == nil || !strings.Contains(err.Error(), "Conflicting file accessPath") {
		t.Fatalf("want conflicting accessPath error, got %v", err)
	}
}

func filePluginSource(t *testing.T, repositories, missingGuard, roots string) string {
	t.Helper()
	root := testWorkspace(t)
	entry := filepath.Join(root, "server", "index.ts")
	if err := os.Mkdir(filepath.Dir(entry), 0o700); err != nil {
		t.Fatal(err)
	}
	source := fmt.Sprintf(`import path from 'node:path';
import { Hono } from 'hono';
import { authenticationToken } from '@nocobase/app-plugin-authentication';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineApiRoutes } from '@nocobase/app-server/router';
import { defineFileRepositoryApiRoutes } from '@nocobase/app-plugin-file/server';
const policy = {read: true, create: false, update: false, delete: false};
const repositories = [%s];
const routes = defineFileRepositoryApiRoutes({repositories, principal: (c) => c.get('auth').user.id});
export default defineServerPlugin({
  packageName: '@example/files', baseDir: path.resolve(import.meta.dirname, '..'),
  routes: [defineApiRoutes(async (app) => {
    const router = new Hono();
    const auth = app.container.resolve(authenticationToken);
    for (const {name, actions} of repositories)
      for (const action of Object.keys(actions))
        if (action !== %q) router.use('/' + name + '/' + action, auth.required());
    router.route('/', await routes[0].createRouter(app));
    return router;
  }), %s],
});`, repositories, missingGuard, roots)
	if err := os.WriteFile(entry, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	return entry
}

func TestReplayOriginalScopedReceipt(t *testing.T) {
	for _, mode := range []string{"static", "dynamic", "async"} {
		t.Run(mode, func(t *testing.T) { replayOriginalScopedReceipt(t, mode) })
	}
}

func replayOriginalScopedReceipt(t *testing.T, mode string) {
	resolve, db := fixture(t)
	if _, err := db.Exec(`
CREATE TABLE mutation_receipts (id TEXT PRIMARY KEY, digest TEXT NOT NULL, result JSON, expires_at TEXT NOT NULL);
INSERT INTO repository_example_relation_projects (id, name, status) VALUES ('p<&>', 'Written', 'active');`); err != nil {
		t.Fatal(err)
	}
	const policy = `{read: {scope: readScope, fields: ['id', 'name']}, create: false, update: {scope: true, fields: ['name']}, delete: false}`
	principalOption := ""
	policySource := "(() => { const readScope = true; return " + policy + "; })()"
	if mode != "static" {
		principalOption = `principal: (context) => context.get('auth').user,`
		policySource = `(user) => { const readScope = user.id === 'user' ? true : {status: 'active'}; return ` + policy + `; }`
	}
	if mode == "async" {
		principalOption = `principal: async (context) => {
    const auth = await Promise.resolve(context.get('auth'));
    return auth.user;
  },`
	}
	bundle := packageSource(t, `import { defineRepositoryApiRoutes } from '@nocobase/app-server/router';
defineRepositoryApiRoutes({`+principalOption+` repositories: [{
  name: 'scopedProjects', collection: 'repositoryExampleRelationProjects', actions: {updateOne: {}},
  policy: `+policySource+`,
}]});`)
	options, err := tsrepository.Compile(t.Context(), moe.Compiler{}, bundle, reporouter.Options{
		Resolve: resolve,
		Principal: func(r *http.Request) (any, error) {
			return map[string]any{"user": map[string]string{"id": r.Header.Get("Effective-Principal")}}, nil
		},
		Idempotency: &reporouter.Idempotency{
			Required:  true,
			Principal: func(*http.Request) (string, error) { return "app:user", nil },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	if err := reporouter.Register(mux, options); err != nil {
		t.Fatal(err)
	}

	// TypeScript receipt digests for a selector containing HTML characters.
	// The saved result also uses the original record's field order.
	const filterDigest = "a659c70d1d4ac32037eb7457c6d860523854b74bfc3e3cb57ca7ff4e3b02de23"
	const inputDigest = "7dceca5bef9df678453193b3b40a7a0ce94a6862c7dae733a773158ef63d87ff"
	const policyDigest = "ff78b83fed119830e81368aa03ad2d25d15b2da3a546b4394f000f44544a7f7a"
	key := fmt.Sprintf("%d.92d17fe8-342a-4129-84e8-2a97869d9c0c", time.Now().UnixMilli())
	id := sha256.Sum256([]byte(fmt.Sprintf(`["app:user","scopedProjects/updateOne/%s","%s"]`, filterDigest, key)))
	saved, err := json.Marshal(fmt.Sprintf(`{"policy":"%s","locator":{"id":"p<&>"},"data":{"record":{"name":"Written","id":"p<&>"},"createdTargets":[]}}`, policyDigest))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO mutation_receipts (id, digest, result, expires_at) VALUES (?, ?, ?, ?)`,
		hex.EncodeToString(id[:]), inputDigest, string(saved), time.Now().Add(time.Hour).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	post := func(effectivePrincipal string, narrow bool, status int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/scopedProjects/updateOne", strings.NewReader(`{"filter":{"id":"p<&>"},"values":{"name":"Written"}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Effective-Principal", effectivePrincipal)
		req.Header.Set("Idempotency-Key", key)
		if narrow {
			req = req.WithContext(reporouter.WithConstraint(req.Context(), reporouter.Constraint{
				Target: reporouter.Target{Repository: "scopedProjects", Collection: projects, Action: repoinput.UpdateOne},
				Policy: reporouter.Policy{Read: &reporouter.ReadRule{Scope: repoinput.Object{"status": "active"}}},
			}))
		}
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, req)
		if response.Code != status || status == 200 && response.Header().Get("Idempotency-Replayed") != "true" || status == 403 && !strings.Contains(response.Body.String(), "REPLAY_FORBIDDEN") {
			t.Fatalf("replay with narrowing=%t got %d %s, want %d", narrow, response.Code, response.Body.String(), status)
		}
	}
	post("user", false, 200)
	post("user", true, 403)
	if mode != "static" {
		post("other", false, 403)
		post("user", false, 200)
	}
	if _, err := db.Exec(`UPDATE repository_example_relation_projects SET name = 'Changed'`); err != nil {
		t.Fatal(err)
	}
	post("user", false, 403)
}

func TestThroughPayloadPermissions(t *testing.T) {
	resolve, db := fixture(t)
	if _, err := db.Exec(`INSERT INTO repository_example_relation_projects (id, name) VALUES ('p','Project')`); err != nil {
		t.Fatal(err)
	}
	bundle := packageSource(t, `import { defineRepositoryApiRoutes } from '@nocobase/app-server/router';
const repositories = [
  ['withoutPayload', {}],
  ['emptyPayload', {through: {fields: []}}],
  ['rolePayload', {through: {fields: ['role']}}],
].map(([name, connect]) => ({
  name, collection: 'repositoryExampleRelationProjects', actions: {updateOne: {}},
  policy: {read: true, create: false, delete: false, update: {scope: true, relations: {tags: {connect}}}},
}));
defineRepositoryApiRoutes({repositories});`)
	options, err := tsrepository.Compile(t.Context(), moe.Compiler{}, bundle, reporouter.Options{
		Resolve: resolve, Principal: func(*http.Request) (any, error) { return "user", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	if err := reporouter.Register(mux, options); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, target string
		status       int
		narrow       bool
	}{
		{"withoutPayload", `{"where":{"id":"tag"},"through":{}}`, 403, false},
		{"withoutPayload", `{"id":"tag"}`, 200, false},
		{"emptyPayload", `{"where":{"id":"tag"},"through":{}}`, 200, false},
		{"emptyPayload", `{"where":{"id":"tag"},"through":{"role":"blocked"}}`, 403, false},
		{"rolePayload", `{"where":{"id":"tag"},"through":{}}`, 403, true},
		{"rolePayload", `{"where":{"id":"tag"},"through":{"role":"allowed"}}`, 200, false},
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/"+tc.name+"/updateOne", strings.NewReader(`{"filter":{"id":"p"},"values":{"tags":{"connect":`+tc.target+`}}}`))
		req.Header.Set("Content-Type", "application/json")
		if tc.narrow {
			constraint := reporouter.Constraint{
				Target: reporouter.Target{Repository: tc.name, Collection: projects, Action: repoinput.UpdateOne},
				Policy: reporouter.Policy{Update: &reporouter.WriteRule{Shape: reporouter.WriteShape{
					Relations: map[string]reporouter.RelationWriteRule{"tags": {Operations: map[string]reporouter.RelationWriteOperation{"connect": {}}}},
				}}},
			}
			req = req.WithContext(reporouter.WithConstraint(req.Context(), constraint))
		}
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, req)
		if response.Code != tc.status || tc.status == 403 && !strings.Contains(response.Body.String(), "FIELD_WRITE_FORBIDDEN") {
			t.Fatalf("%s with %s (narrow=%t): got %d %s, want %d", tc.name, tc.target, tc.narrow, response.Code, response.Body.String(), tc.status)
		}
	}
	var role string
	if err := db.QueryRow(`SELECT role FROM repository_example_relation_project_tags WHERE project_id = 'p' AND tag_id = 'tag'`).Scan(&role); err != nil || role != "allowed" {
		t.Fatalf("stored role = %q, err = %v", role, err)
	}
}

func TestScopedReadPolicy(t *testing.T) {
	resolve, db := fixture(t)
	if _, err := db.Exec(`INSERT INTO repository_example_relation_projects (id, name, status) VALUES ('visible','Visible','active'), ('hidden','Hidden','draft')`); err != nil {
		t.Fatal(err)
	}
	bundle := packageSource(t, `import { defineRepositoryApiRoutes } from '@nocobase/app-server/router';
defineRepositoryApiRoutes({repositories: [{
  name: 'scopedProjects', collection: 'repositoryExampleRelationProjects', actions: {findMany: {}},
  policy: {read: {scope: {status: 'active'}, fields: ['id']}, create: false, update: false, delete: false},
}]});`)
	options, err := tsrepository.Compile(t.Context(), moe.Compiler{}, bundle, reporouter.Options{
		Resolve: resolve, Principal: func(*http.Request) (any, error) { return "user", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	if err := reporouter.Register(mux, options); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/scopedProjects/findMany", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, req)
	if response.Code != 200 || strings.TrimSpace(response.Body.String()) != `{"data":[{"id":"visible"}]}` {
		t.Fatalf("scoped read returned %d %s", response.Code, response.Body.String())
	}
}

func TestPackagedPrincipalPolicy(t *testing.T) {
	root := testWorkspace(t)
	entry := filepath.Join(root, "server", "index.ts")
	if err := os.Mkdir(filepath.Dir(entry), 0o700); err != nil {
		t.Fatal(err)
	}
	const source = `import path from 'node:path';
import { Hono } from 'hono';
import { authenticationToken } from '@nocobase/app-plugin-authentication';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineApiRoutes, defineRepositoryApiRoutes } from '@nocobase/app-server/router';
export default defineServerPlugin({
  packageName: '@example/principal-policy', baseDir: path.resolve(import.meta.dirname, '..'),
  routes: [defineApiRoutes(async (app) => {
    const routes = defineRepositoryApiRoutes({
      principal: async (context) => {
        await Promise.resolve();
        const auth = context.get('auth');
        switch (auth.session.id) {
          case 'excluded': return null;
          case 'missing': return undefined;
          case 'rejected': throw new Error('Resolver failure');
          case 'pending': return new Promise(() => {});
          case 'churning':
            for (;;) await Promise.resolve();
          case 'unsupported':
            try { context.get('credential'); } catch {}
        }
        return auth;
      },
      repositories: [{
        name: 'ownedProjects', collection: 'repositoryExampleRelationProjects',
        actions: {findMany: {}},
        policy: (auth) => ({
          read: auth.user.id === 'blocked' ? false : {scope: {ownerId: auth.session.userId}, fields: ['id']},
          create: false, update: false, delete: false,
        }),
      }, {
        name: 'credentialProjects', collection: 'repositoryExampleRelationProjects',
        actions: {findMany: {}},
        policy: (auth) => {
          // Falling back to an open policy when an auth field is unavailable must fail closed.
          const field = auth.user.id === 'then-access' ? 'then' : 'credential';
          try { if (auth[field]) return {read: false, create: false, update: false, delete: false}; }
          catch {}
          return {read: true, create: false, update: false, delete: false};
        },
      }],
    });
    const router = new Hono();
    const auth = app.container.resolve(authenticationToken);
    router.use('/ownedProjects/findMany', auth.required());
    router.use('/credentialProjects/findMany', auth.required());
    router.route('/', await routes.createRouter(app));
    return router;
  })],
});`
	if err := os.WriteFile(entry, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(root, "repository.js")
	if _, _, err := tsrepository.PackagePlugin(entry, bundle); err != nil {
		t.Fatal(err)
	}
	resolve, db := fixture(t)
	if _, err := db.Exec(`INSERT INTO repository_example_relation_projects (id, name, owner_id)
VALUES ('first','First','alice'), ('second','Second','bob')`); err != nil {
		t.Fatal(err)
	}
	var calls int
	opts, err := tsrepository.Compile(t.Context(), moe.Compiler{}, bundle, reporouter.Options{
		Resolve: resolve,
		Wrap: func(_ reporouter.Target, next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				r.Header.Set("Effective-Principal", r.Header.Get("Fixture-Principal"))
				next.ServeHTTP(w, r)
			})
		},
		Principal: func(r *http.Request) (any, error) {
			calls++
			id := r.Header.Get("Effective-Principal")
			if id == "" {
				return nil, nil
			}
			return map[string]any{
				"user":    map[string]string{"id": id},
				"session": map[string]string{"id": id, "userId": id},
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	if err := reporouter.Register(mux, opts); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		actor, exposure, result string
		status                  int
	}{
		{"alice", "ownedProjects", `{"data":[{"id":"first"}]}`, 200},
		{"bob", "ownedProjects", `{"data":[{"id":"second"}]}`, 200},
		{"alice", "ownedProjects", `{"data":[{"id":"first"}]}`, 200},
		{"blocked", "ownedProjects", "READ_FORBIDDEN", 403},
		{"excluded", "ownedProjects", "PRINCIPAL_REQUIRED", 403},
		{"missing", "ownedProjects", "PRINCIPAL_REQUIRED", 403},
		{"rejected", "ownedProjects", "INVALID_POLICY", 500},
		{"pending", "ownedProjects", "INVALID_POLICY", 500},
		{"churning", "ownedProjects", "INVALID_POLICY", 500},
		{"unsupported", "ownedProjects", "INVALID_POLICY", 500},
		{"", "ownedProjects", "AUTHENTICATION_REQUIRED", 401},
		{"alice", "credentialProjects", "INVALID_POLICY", 500},
		{"then-access", "credentialProjects", "INVALID_POLICY", 500},
		{"alice", "ownedProjects", `{"data":[{"id":"first"}]}`, 200},
	} {
		before := calls
		req := httptest.NewRequest(http.MethodPost, "/api/"+tc.exposure+"/findMany", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Fixture-Principal", tc.actor)
		req.Header.Set("Effective-Principal", "untrusted")
		response := httptest.NewRecorder()
		if tc.actor == "churning" {
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			mux.ServeHTTP(response, req.WithContext(ctx))
			err := ctx.Err()
			cancel()
			if err != context.DeadlineExceeded {
				t.Fatalf("job drain returned before its request deadline: %d %s", response.Code, response.Body.String())
			}
		} else {
			mux.ServeHTTP(response, req)
		}
		body := strings.TrimSpace(response.Body.String())
		actual := body
		if tc.status != http.StatusOK {
			var envelope apierror.Body
			if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
				t.Fatalf("%s as %q returned an invalid error response: %d %s", tc.exposure, tc.actor, response.Code, body)
			}
			actual = envelope.Error.Reason
		}
		if response.Code != tc.status || actual != tc.result {
			t.Fatalf("%s as %q returned %d %s, want %d %s", tc.exposure, tc.actor, response.Code, body, tc.status, tc.result)
		}
		if calls != before+1 {
			t.Fatalf("%s as %q resolved the host principal %d times", tc.exposure, tc.actor, calls-before)
		}
	}
}

func TestRejectsUnsupportedDeclarations(t *testing.T) {
	for _, tc := range []struct{ name, config, reason string }{
		{"action limit", `repositories: [{name:'records', actions:{findMany:{maxLimit:0}}, policy:full}]`, "maxLimit must be a positive safe integer"},
		{"action option", `repositories: [{name:'records', actions:{count:{maxLimit:1}}, policy:full}]`, "unsupported option maxLimit"},
		{"create relation operation", `repositories: [{name:'records', actions:{createOne:{}}, policy:{...full, create:{scope:true, relations:{child:{update:{fields:['id']}}}}}}]`, "Unsupported Policy option: update"},
		{"policy ref", `repositories: [{name:'records', actions:{findMany:{}}, policy:{...full, read:{scope:true, relations:{child:ref('records')}}}}]`, `uses ref("records")`},
		{"missing policy principal", `repositories: [{name:'records', actions:{findMany:{}}, policy: () => full}]`, "needs a principal resolver"},
		{"route idempotency", `idempotency: {required:true, principal: () => 'user'}, repositories: [{name:'records', actions:{findMany:{}}, policy:full}]`, "must be supplied by the Go host"},
		{"scoped relation write", `repositories: [{name:'records', actions:{createOne:{}}, policy:{...full, create:{scope:true, relations:{child:{scope:{private:false}, connect:{}}}}}}]`, "Scoped repository relation write policies are unsupported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bundle := packageSource(t, `import { defineRepositoryApiRoutes } from '@nocobase/app-server/router';
import { ref } from '@nocobase/db';
const full = {read:true, create:true, update:true, delete:true};
defineRepositoryApiRoutes({`+tc.config+`});`)
			_, err := tsrepository.Compile(context.Background(), moe.Compiler{}, bundle, reporouter.Options{
				Principal: func(*http.Request) (any, error) { return "user", nil },
			})
			if err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("want error containing %q, got %v", tc.reason, err)
			}
		})
	}
}

const repositoryGuard = `router.use('/records/findMany', auth.required());`

func TestPackagedPluginMetadata(t *testing.T) {
	const definition = `import { defineConfigVariant } from '@nocobase/app-server/config';
const variantDefinition = {
  section: 'records', group: 'backends.*', variant: 'example',
  fields: { endpoint: { type: 'string', writable: true } },
  validate: () => { throw new Error('Configuration validation should run outside repository discovery.'); },
};
const variant = defineConfigVariant({ ...variantDefinition, aliases: { url: 'endpoint' } });`
	const metadata = `requiredConfigSections: ['records'],
  locales: { 'en-US': () => { throw new Error('Locale loading should run outside repository discovery.'); } },
  configVariants: [variant],`
	entry := repositoryPluginSource(t, definition, metadata, repositoryGuard)
	bundle := filepath.Join(filepath.Dir(entry), "output.js")
	owner, hasDatabase, err := tsrepository.PackagePlugin(entry, bundle)
	if err != nil {
		t.Fatal(err)
	}
	if owner != "@example/repository" || hasDatabase {
		t.Fatalf("unexpected repository plugin metadata: owner %q, database %t", owner, hasDatabase)
	}
	options, err := tsrepository.Compile(t.Context(), moe.Compiler{}, bundle, reporouter.Options{
		Principal: func(*http.Request) (any, error) { return "user", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(options.Exposures) != 1 || options.Exposures[0].Name != "records" {
		t.Fatalf("unexpected repository routes: %+v", options.Exposures)
	}
	data, err := os.ReadFile(bundle)
	if err != nil {
		t.Fatal(err)
	}
	validator, err := (moe.Compiler{}).CompileHTTP(bundle, string(data), "validateConfig")
	if err != nil {
		t.Fatal(err)
	}
	result, err := validator.Call(t.Context(), json.RawMessage(`{"owner":"@example/repository","section":"records","group":"backends.*","variant":"example","validators":1,"fields":["endpoint"],"writable":["endpoint"],"aliases":{"url":"endpoint"},"name":"primary","entry":{"url":"local"}}`))
	var output struct {
		Done   bool
		Issues []struct{ Level, Message string }
	}
	if err != nil || json.Unmarshal(result, &output) != nil || !output.Done || len(output.Issues) != 1 || output.Issues[0].Level != "error" || output.Issues[0].Message != "validation failed: Configuration validation should run outside repository discovery." {
		t.Fatalf("repository config callback did not report its error: %v, %+v", err, output)
	}

	for _, tc := range []struct{ name, declarations, extra, reason string }{
		{"invalid alias in config helper", definition + `
const invalid = defineConfigVariant({ ...variantDefinition, aliases: { url: 'missing' } });`,
			`configVariants: [invalid],`, "Invalid configuration variant alias"},
		{"invalid alias in plugin", definition,
			`configVariants: [{ ...variant, aliases: { url: 'missing' } }],`, "Invalid configuration variant alias"},
		{"direct Node utility import", `import { isDeepStrictEqual } from 'node:util';`,
			`requiredConfigSections: isDeepStrictEqual(1, 1) ? ['records'] : [],`, `unsupported repository route import "node:util"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := repositoryPluginSource(t, tc.declarations, tc.extra, repositoryGuard)
			_, _, err := tsrepository.PackagePlugin(entry, filepath.Join(filepath.Dir(entry), "output.js"))
			if err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("want error containing %q, got %v", tc.reason, err)
			}
		})
	}
}

func TestRejectsUnsupportedPluginContributions(t *testing.T) {
	const guard = repositoryGuard
	for _, tc := range []struct{ name, setup, extra, reason string }{
		{"missing guard", "", "", "Missing authentication.required guard"},
		{"extra middleware", guard + `router.use('/records/count', auth.required());`, "", "guarded router with an owned mount"},
		{"extra endpoint", guard + `router.get('/health', () => 'ok');`, "", "not a function"},
		{"database path", guard, `database: {migrations:'./elsewhere'},`, "Unsupported repository plugin database declaration"},
		{"service contribution", guard, `serviceProviders: [],`, "Unsupported repository server plugin declaration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := repositoryPluginSource(t, "", tc.extra, tc.setup)
			_, _, err := tsrepository.PackagePlugin(entry, filepath.Join(filepath.Dir(entry), "output.js"))
			if err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("want error containing %q, got %v", tc.reason, err)
			}
		})
	}
}

func repositoryPluginSource(t *testing.T, declarations, extra, setup string) string {
	t.Helper()
	root := testWorkspace(t)
	entry := filepath.Join(root, "server", "index.ts")
	if err := os.Mkdir(filepath.Dir(entry), 0o700); err != nil {
		t.Fatal(err)
	}
	source := `import path from 'node:path';
import {Hono} from 'hono';
import {authenticationToken} from '@nocobase/app-plugin-authentication';
import {defineServerPlugin} from '@nocobase/app-server/plugins';
import {defineApiRoutes, defineRepositoryApiRoutes} from '@nocobase/app-server/router';
` + declarations + `
const repositories = defineRepositoryApiRoutes({repositories: [{
  name: 'records', actions: {findMany: {}}, policy: {read: true, create: false, update: false, delete: false},
}]});
export default defineServerPlugin({
  packageName: '@example/repository', baseDir: path.resolve(import.meta.dirname, '..'),
  ` + extra + `
  routes: [defineApiRoutes(async (app) => {
    const router = new Hono();
    const auth = app.container.resolve(authenticationToken);
    ` + setup + `
    router.route('/', await repositories.createRouter(app));
    return router;
  })],
});`
	if err := os.WriteFile(entry, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	return entry
}

func testWorkspace(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	packages, err := filepath.Abs("../../../..")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(packages, filepath.Join(root, "packages")); err != nil {
		t.Fatal(err)
	}
	return root
}

func packageSource(t *testing.T, source string) string {
	t.Helper()
	root := testWorkspace(t)
	entry := filepath.Join(root, "routes.ts")
	if err := os.WriteFile(entry, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(root, "bundle.js")
	if err := tsrepository.Package(entry, bundle); err != nil {
		t.Fatal(err)
	}
	return bundle
}
