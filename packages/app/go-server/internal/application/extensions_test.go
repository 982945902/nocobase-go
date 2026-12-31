package application

import (
	"crypto/rand"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"nocobase.local/server/internal/config"
)

func TestPackagedExtensions(t *testing.T) {
	exercisePackagedExtensions(t, os.Getenv("NB_EXTENSION_DIST"), nil)
}

func TestPackagedPostgresExtensions(t *testing.T) {
	dir := os.Getenv("NB_EXTENSION_PG_DIST")
	if dir == "" {
		t.Skip("requires example plugins packaged for PostgreSQL")
	}
	exercisePackagedExtensions(t, dir, postgresEnv(t))
}

func exercisePackagedExtensions(t *testing.T, dir string, database map[string]string) {
	if dir == "" {
		t.Skip("requires a packaged application with the routes and repository examples")
	}
	root := t.TempDir()
	password := rand.Text()
	env := map[string]string{"AUTH_SECRET": rand.Text() + rand.Text(), "APP_BASE_PATH": "/suite/demo", "INITIAL_ADMIN_USERNAME": "testroot", "INITIAL_ADMIN_PASSWORD": password}
	maps.Copy(env, database)
	cfg, err := config.Load(config.Options{Root: root, CodeDir: dir, BaseEnv: env})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"routes-example", "repository-example"} {
		if !cfg.HasPlugin(name) {
			t.Fatalf("missing %s", name)
		}
	}
	for range 2 {
		if err := Provision(t.Context(), cfg); err != nil {
			t.Fatal(err)
		}
	}
	state, err := PreviewUpgrade(t.Context(), cfg)
	if err != nil || len(state.Changes) != 0 || state.Pending != 0 {
		t.Fatal(state, err)
	}
	t.Setenv("PATH", filepath.Join(root, "absent"))
	app, err := Start(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := app.Close(); err != nil {
			t.Error(err)
		}
	}()
	const origin = "http://localhost:13000"
	var cookies []*http.Cookie
	send := func(path, body string, want int, key ...string) *httptest.ResponseRecorder {
		t.Helper()
		method := "GET"
		if body != "" {
			method = "POST"
		}
		r := httptest.NewRequest(method, origin+"/suite/demo"+path, strings.NewReader(body))
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/json")
		if len(key) > 0 {
			r.Header.Set("Idempotency-Key", key[0])
		}
		for _, cookie := range cookies {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		if w.Code != want {
			var msg struct{ Error struct{ Reason string } }
			json.Unmarshal(w.Body.Bytes(), &msg)
			t.Fatalf("%s: got %d, want %d (%s)", path, w.Code, want, msg.Error.Reason)
		}
		return w
	}
	const find = "/api/repositoryExampleFindManyRecords/findMany"
	const rootPath = "/routes-example/root"
	const apiPath = "/api/routesExample"
	send(rootPath, "", 401)
	send(apiPath, "", 401)
	send(find, `{}`, 401)
	cookies = send("/api/auth/sign-in/username", `{"username":"testroot","password":"`+password+`"}`, 200).Result().Cookies()
	for path, scope := range map[string]string{rootPath: "root", apiPath: "api"} {
		var value map[string]any
		if err := json.Unmarshal(send(path, "", 200).Body.Bytes(), &value); err != nil {
			t.Fatal(err)
		}
		if scope == "api" {
			value, _ = value["data"].(map[string]any)
		}
		if value["scope"] != scope || value["plugin"] != "@nocobase/app-plugin-routes-example" {
			t.Errorf("unexpected %s response", scope)
		}
	}
	const create = "/api/repositoryExampleAtomicCounters/createOne"
	const payload = `{"values":{"id":"points","name":"Points","value":1}}`
	send(create, payload, 400)
	key := strconv.FormatInt(time.Now().UnixMilli(), 10) + "." + uuid.NewString()
	created := send(create, payload, 200, key)
	replayed := send(create, payload, 200, key)
	if replayed.Header().Get("Idempotency-Replayed") != "true" || created.Body.String() != replayed.Body.String() {
		t.Fatal("write did not replay the original result")
	}
	send(create, strings.Replace(payload, "Points", "Other", 1), 409, key)
	send(find, `{"limit":101}`, 400)
	var list struct{ Data []json.RawMessage }
	if err := json.Unmarshal(send(find, `{"limit":100}`, 200).Body.Bytes(), &list); err != nil || len(list.Data) != 24 {
		t.Fatalf("seeded records=%d: %v", len(list.Data), err)
	}
}
