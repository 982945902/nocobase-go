package parity

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/application"
	"nocobase.local/server/internal/config"
)

type testApp struct {
	url    string
	client *http.Client
}
type record = map[string]any

func newTestApp(t *testing.T, url string) testApp {
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	t.Cleanup(client.CloseIdleConnections)
	return testApp{url, client}
}

func (app testApp) post(t *testing.T, path string, input record, key string, expected int) record {
	t.Helper()
	data, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), "POST", app.url+"/main/api/"+path, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", app.url)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Request-Id", "parity-repository")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	res, err := app.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var body record
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		t.Fatal(path, err)
	}
	if res.StatusCode != expected {
		problem, _ := body["error"].(record)
		t.Fatalf("%s %s responded %d (%v), expected %d", app.url, path, res.StatusCode, problem["reason"], expected)
	}
	return body
}

func originalExample(t *testing.T, dist, password, secret string, dbConfig record) testApp {
	return originalExampleWithConfig(t, dist, password, secret, dbConfig, nil, "")
}

func originalExampleWithConfig(t *testing.T, dist, password, secret string, dbConfig, settings record, secretsKeys string) testApp {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "config.json")
	if dbConfig == nil {
		dbConfig = record{"dialect": "sqlite", "filename": filepath.Join(root, "reference.sqlite")}
	}
	settings = maps.Clone(settings)
	if settings == nil {
		settings = make(record)
	}
	settings["database"] = record{"default": "main", "connections": record{"main": dbConfig}}
	writeParityConfig(t, path, settings)
	socket, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := socket.Addr().(*net.TCPAddr)
	socket.Close()
	app := newTestApp(t, "http://"+address.String())
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	t.Cleanup(cancel)
	command := func(script string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, "node", append([]string{filepath.Join(dist, script)}, args...)...)
		cmd.Dir = root
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "APP_SERVER_HOST=127.0.0.1", "APP_SERVER_PORT=" + strconv.Itoa(address.Port), "APP_CONFIG_FILE=" + path, "APP_STORAGE_DIR=" + filepath.Join(root, "storage"), "AUTH_SECRET=" + secret, "INITIAL_ADMIN_USERNAME=parityroot", "INITIAL_ADMIN_PASSWORD=" + password}
		if secretsKeys != "" {
			cmd.Env = append(cmd.Env, "SECRETS_KEYS="+secretsKeys)
		}
		return cmd
	}
	if err := command("cli/index.js", "db", "apply", "--json").Run(); err != nil {
		t.Fatal("original db apply", err)
	}
	cmd := command("server/standalone.js")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	for {
		if res, err := app.client.Get(app.url + "/main/api/healthz"); err == nil {
			res.Body.Close()
			if res.StatusCode == 200 {
				return app
			}
		}
		select {
		case <-done:
			t.Fatal("original server failed to start")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func writeParityConfig(t *testing.T, path string, settings record) {
	t.Helper()
	data, err := json.Marshal(settings)
	if err != nil || os.WriteFile(path, data, 0600) != nil {
		t.Fatal("could not write temporary parity configuration")
	}
}

func TestRepositoryExampleParity(t *testing.T) {
	exerciseRepositoryParity(t, os.Getenv("NB_EXTENSION_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_DIST"), nil, nil)
}

func TestPostgresRepositoryExampleParity(t *testing.T) {
	upstream, packaged := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	host, username := os.Getenv("NB_DATABASE_TEST_PG_HOST"), os.Getenv("NB_DATABASE_TEST_PG_USERNAME")
	if upstream == "" || packaged == "" || host == "" || username == "" {
		t.Skip("requires PostgreSQL builds of the original and native examples and a private test cluster")
	}
	requirePairedPlugin(t, upstream, packaged, "@nocobase/app-plugin-repository-example")
	admin, err := sql.Open("pgx", "host="+host+" user="+username+" dbname=postgres sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	create := func() string {
		t.Helper()
		name := "nb_repo_" + strings.ToLower(rand.Text())
		if _, err := admin.ExecContext(t.Context(), `CREATE DATABASE `+name+` TEMPLATE template0`); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := admin.ExecContext(ctx, `DROP DATABASE `+name); err != nil {
				t.Error(err)
			}
		})
		return name
	}
	ref := record{"dialect": "postgres", "database": create(), "username": username, "host": host, "port": 5432, "ssl": false}
	env := map[string]string{"DB_DIALECT": "postgres", "DB_DATABASE": create(), "DB_USERNAME": username, "DB_HOST": host, "DB_PORT": "5432", "DB_SSL": "false"}
	exerciseRepositoryParity(t, upstream, packaged, ref, env)
}

func exerciseRepositoryParity(t *testing.T, upstream, packaged string, ref record, database map[string]string) {
	if upstream == "" || packaged == "" {
		t.Skip("requires both original and native builds with repository-example")
	}
	password, secret := rand.Text(), rand.Text()+rand.Text()
	original := originalExample(t, upstream, password, secret, ref)
	env := map[string]string{"AUTH_SECRET": secret, "INITIAL_ADMIN_USERNAME": "parityroot", "INITIAL_ADMIN_PASSWORD": password}
	maps.Copy(env, database)
	cfg, err := config.Load(config.Options{Root: t.TempDir(), CodeDir: packaged, BaseEnv: env})
	if err != nil {
		t.Fatal(err)
	}
	app, err := application.Start(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := app.Close(); err != nil {
			t.Error(err)
		}
	})
	srv := httptest.NewServer(app)
	t.Cleanup(srv.Close)
	candidate := newTestApp(t, srv.URL)
	for _, client := range []testApp{original, candidate} {
		client.post(t, "auth/sign-in/username", record{"username": "parityroot", "password": password}, "", 200)
	}
	seen := map[string]bool{}
	compare := func(collection, action string, input record, key string, want int) record {
		t.Helper()
		path := "repositoryExample" + collection + "/" + action
		a, b := original.post(t, path, input, key, want), candidate.post(t, path, input, key, want)
		if !reflect.DeepEqual(a, b) {
			t.Fatalf("%s differs (HTTP %d): original %v, Go %v", path, want, a, b)
		}
		if want == 200 {
			seen["/api/"+path] = true
		}
		return a
	}
	collections := []string{"Customers", "Contacts", "Products", "Orders", "OrderItems", "AtomicCounters", "RelationUsers", "RelationTags", "RelationProjects", "RelationProjectProfiles", "RelationTasks", "RelationProjectTags", "FindManyRecords"}
	rows := map[string]record{}
	identity := func(row record) record {
		if id, ok := row["id"]; ok {
			return record{"id": id}
		}
		return record{"projectId": row["projectId"], "tagId": row["tagId"]}
	}
	agg := record{"kind": "aggregate", "version": 1, "items": []record{{"kind": "count", "alias": "total"}}}
	for i, c := range collections {
		data := compare(c, "findMany", record{"limit": 100}, "", 200)["data"].([]any)
		if len(data) == 0 {
			t.Fatalf("%s is unseeded", c)
		}
		if c == "FindManyRecords" {
			continue
		}
		row := maps.Clone(data[0].(record))
		rows[c] = row
		filter := record{"filter": identity(row)}
		compare(c, "findOne", filter, "", 200)
		if i < 6 {
			compare(c, "exists", filter, "", 200)
			compare(c, "count", filter, "", 200)
			compare(c, "groupBy", record{"by": []string{"id"}, "aggregate": agg}, "", 200)
			compare(c, "aggregate", record{"aggregate": agg}, "", 200)
		}
	}
	key := func() string { return fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString()) }
	write := func(c, op string, body record) {
		compare(c, op, body, "", 400)
		id := key()
		first := compare(c, op, body, id, 200)
		if replay := compare(c, op, body, id, 200); !reflect.DeepEqual(first, replay) {
			t.Fatalf("%s/%s replay changed", c, op)
		}
	}
	targets := map[string]string{"customerId": "Customers", "orderId": "Orders", "productId": "Products", "ownerId": "RelationUsers", "assigneeId": "RelationUsers", "tagId": "RelationTags", "projectId": "RelationProjects"}
	for _, c := range collections[:12] {
		r := rows[c]
		delete(r, "version")
		if _, ok := r["id"]; ok {
			r["id"] = "parity-" + c
		}
		for field, target := range targets {
			if _, ok := r[field]; !ok {
				continue
			}
			if c == "RelationProjectTags" {
				r[field] = rows[target]["id"]
				continue
			}
			delete(r, field)
			if field != "projectId" {
				r[strings.TrimSuffix(field, "Id")] = record{"connect": identity(rows[target])}
			}
		}
		if _, ok := r["email"]; ok {
			r["email"] = c + "@parity.example"
		}
		for _, field := range []string{"name", "title", "label", "sku", "number"} {
			if text, ok := r[field].(string); ok {
				r[field] = text + "-parity"
			}
		}
		write(c, "createOne", record{"values": r})
	}
	for _, c := range collections[:12] {
		r := rows[c]
		update := record{"filter": identity(r)}
		for _, field := range []string{"name", "number", "quantity", "summary", "title", "label", "role"} {
			v, ok := r[field]
			if !ok {
				continue
			}
			var changed any
			if n, ok := v.(float64); ok {
				changed = n + 3
			} else {
				changed = v.(string) + "X"
			}
			update["values"] = record{field: changed}
			break
		}
		if c == "Orders" {
			update["ifVersion"] = 1
		}
		write(c, "updateOne", update)
	}
	for _, c := range []string{"OrderItems", "Orders", "Contacts", "Customers", "Products", "AtomicCounters"} {
		body := record{"filter": identity(rows[c])}
		if c == "Orders" {
			body["ifVersion"] = 2
		}
		write(c, "deleteOne", body)
	}
	spec, err := os.ReadFile(filepath.Join(packaged, "openapi.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct{ Paths map[string]json.RawMessage }
	if err := json.Unmarshal(spec, &doc); err != nil {
		t.Fatal(err)
	}
	for path := range doc.Paths {
		if strings.HasPrefix(path, "/api/repositoryExample") && !seen[path] {
			t.Errorf("unexercised route %s", path)
		}
	}
	t.Logf("%d distinct successful repository operations", len(seen))
}
