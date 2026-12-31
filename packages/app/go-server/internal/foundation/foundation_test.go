package foundation

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/testpg"
	"nocobase.local/server/internal/tsroutes"
)

type pluginView struct {
	pluginMetadata
	PackageName         string    `json:"packageName"`
	Name                string    `json:"name"`
	Source              string    `json:"source"`
	DependencyField     string    `json:"dependencyField,omitempty"`
	Enabled             bool      `json:"enabled"`
	State               string    `json:"state"`
	SkillsOnly          bool      `json:"skillsOnly"`
	RegistrationUnknown bool      `json:"registrationUnknown"`
	Issues              []string  `json:"issues"`
	UnregisteredEntries []surface `json:"unregisteredEntries"`
	MissingRequires     []string  `json:"missingRequires"`
	ReferencedBy        []string  `json:"referencedBy"`
}

type listMeta struct {
	Total          int    `json:"total"`
	Deployed       bool   `json:"deployed"`
	PackageManager string `json:"packageManager"`
}

type listResponse struct {
	Data []pluginView `json:"data"`
	Meta listMeta     `json:"meta"`
}

func TestPackagedCatalogRoute(t *testing.T) {
	workspace := t.TempDir()
	dist := t.TempDir()
	app := filepath.Join(workspace, defaultTemplate)
	writeFixture(t, app, "server/plugins.ts", `
		import unused from '@nocobase/app-plugin-unused/server';
		import plugin from '@nocobase/app-plugin-zebra/server';
		import { defineServerPlugins as define } from '@nocobase/app-server/plugins';
		const unusedComposition = define([unused]);
		const plugins = define([plugin]);
		export default plugins;
	`)
	writeFixture(t, app, "cli/plugins.ts", `
		import cli from '@nocobase/app-plugin-cli/cli';
		import { defineCliPlugins } from '@nocobase/app-cli';
		const plugins = defineCliPlugins([cli]);
		export default plugins;
	`)
	writeFixture(t, dist, "package.json", `{
		"packageManager":"yarn@4",
		"dependencies":{"@nocobase/app-plugin-cli":"file:vendor/cli","@nocobase/app-plugin-zebra":"file:vendor/zebra"},
		"nocobase":{"builtAt":"2026-01-01","pluginSources":{"@nocobase/app-plugin-zebra":"official"},
			"developmentPlugins":{"@nocobase/app-plugin-alpha":{"version":"1.0.0","exports":{"./client":true}}}}
	}`)
	writeFixture(t, dist, "vendor/cli/package.json", `{"name":"@nocobase/app-plugin-cli","version":"1.0.0","exports":{"./cli":true}}`)
	writeFixture(t, workspace, "packages/plugins/app-plugin-zebra/package.json", `{
		"name":"@nocobase/app-plugin-zebra","version":"2.0.0",
		"exports":{"./client":"./source.ts","./server":"./source.ts","./cli":"./source.ts"},
		"publishConfig":{"exports":{"./client":"./client.js","./server":"./server.js"}},
		"dependencies":{"@nocobase/app-plugin-required":"workspace:*"},
		"peerDependencies":{"@nocobase/app-plugin-required":"workspace:*","@nocobase/app-plugin-optional":"workspace:*"},
		"peerDependenciesMeta":{"@nocobase/app-plugin-required":{"optional":true},"@nocobase/app-plugin-optional":{"optional":true}},
		"nocobase":{"title":{"en-US":"Zebra","zh-CN":"斑马","empty":""},"description":"A plugin",
			"docs":{"en-US":"https://example.com/zebra","unsafe":"file:///private"},"edition":"pro","pluginPolicy":"preinstall-and-enable"}
	}`)
	if err := PackageDistribution(workspace, dist); err != nil {
		t.Fatal(err)
	}

	db := testpg.Open(t)
	ctx := t.Context()
	for _, stmt := range []string{
		`INSERT INTO "user" (id,name,email,created_at,updated_at) VALUES ('reader','reader','reader@example.test',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP),('member','member','member@example.test',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
		`INSERT INTO authorization_permission_sets (id,"key",title,grants,created_at,updated_at) VALUES ('readers','readers','"Readers"','[{"resource":{"type":"settings","id":"foundation.plugins"},"actions":[{"action":"read"}]}]',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
		`INSERT INTO authorization_permission_set_assignments (id,subject_type,subject_id,permission_set_key,created_at,updated_at) VALUES ('assignment','user','reader','readers',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	entry := filepath.Join(dist, "routes.js")
	if err := tsroutes.Package("../../../../plugins/app-plugin-foundation/server/index.ts", entry); err != nil {
		t.Fatal(err)
	}
	cfg, err := PluginConfig(dist)
	if err != nil {
		t.Fatal(err)
	}
	acl := authorization.New(db)
	prepared, err := tsroutes.Prepare(ctx, tsroutes.Options{
		Entry: entry, Compiler: moe.Compiler{}, Config: cfg,
		AuthenticateUser: func(r *http.Request) (string, error) { return r.Header.Get("X-Test-User"), nil },
		Authorization: &tsroutes.AuthorizationBinding{
			Service: acl, Resources: []string{"foundation.plugins", "settings.plugins"},
			Permissions: func(r *http.Request) (*authorization.Permissions, error) {
				return acl.Resolve(r.Context(), authorization.Principal{Type: authorization.UserPrincipal, ID: r.Header.Get("X-Test-User")})
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := prepared.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	mux := http.NewServeMux()
	if err := prepared.Boot(ctx); err != nil {
		t.Fatal(err)
	}
	if err := prepared.Register(mux, nil); err != nil {
		t.Fatal(err)
	}
	if err := prepared.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := prepared.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	get := func(user, query string, status int) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest("GET", "/api/foundation/plugins"+query, nil)
		request.Header.Set("X-Test-User", user)
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		if response.Code != status {
			t.Fatalf("%s %q: got %d, want %d (%s)", user, query, response.Code, status, response.Body)
		}
		return response
	}
	get("", "?client=", 401)
	get("member", "?client=", 403)
	get("reader", "?client=", 400)
	get("reader", "?other=x", 400)
	get("reader", "?client="+strings.Repeat("a", 215), 400)
	get("reader", "?"+strings.Repeat("client=a&", 501), 400)
	decode := func(response *httptest.ResponseRecorder) listResponse {
		t.Helper()
		if got := response.Header().Get("Cache-Control"); got != "private, no-store" {
			t.Fatalf("Cache-Control = %q", got)
		}
		var result listResponse
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	result := decode(get("reader", "", 200))
	if result.Meta != (listMeta{Total: 3, Deployed: true, PackageManager: "yarn"}) {
		t.Fatalf("meta = %+v", result.Meta)
	}
	zebra, alpha, cli := result.Data[0], result.Data[1], result.Data[2]
	if zebra.Name != "zebra" || zebra.Version != "2.0.0" || zebra.State != "registered" || !zebra.Enabled || zebra.Source != "official" || zebra.Edition != "pro" || zebra.Description != "A plugin" || zebra.PluginPolicy != "preinstall-and-enable" || !reflect.DeepEqual(zebra.Title, map[string]any{"en-US": "Zebra", "zh-CN": "斑马"}) || !reflect.DeepEqual(zebra.Docs, map[string]any{"en-US": "https://example.com/zebra"}) {
		t.Fatalf("zebra = %+v", zebra)
	}
	if !reflect.DeepEqual(zebra.MissingRequires, []string{"@nocobase/app-plugin-required"}) || !reflect.DeepEqual(zebra.OptionalRequires, []string{"@nocobase/app-plugin-optional"}) || zebra.ReferencedBy == nil || len(zebra.ReferencedBy) != 0 {
		t.Fatalf("dependencies and references = %+v", zebra)
	}
	if alpha.Name != "alpha" || alpha.State != "preinstalled" || alpha.DependencyField != "devDependencies" || cli.Name != "cli" || cli.Source != "unknown" || cli.State != "registered" {
		t.Fatalf("alpha = %+v, cli = %+v", alpha, cli)
	}
	query := "?client=" + url.QueryEscape(alpha.PackageName) + "&client=" + url.QueryEscape("@nocobase/app-plugin-unused")
	result = decode(get("reader", query, 200))
	zebra, alpha = result.Data[0], result.Data[1]
	if result.Meta.Total != 3 || !zebra.Enabled || zebra.State != "inconsistent" || !reflect.DeepEqual(zebra.UnregisteredEntries, []surface{clientSurface}) || !reflect.DeepEqual(zebra.Issues, []string{"PARTIALLY_REGISTERED"}) || !alpha.Enabled || !reflect.DeepEqual(alpha.Issues, []string{"REGISTERED_DEV_DEPENDENCY"}) {
		t.Fatalf("explicit client registrations = %+v", result.Data)
	}
}

func writeFixture(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
