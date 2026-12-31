package parity

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/knowledge"
	"nocobase.local/server/internal/provider"
)

func TestPostgresKnowledgeMutationParity(t *testing.T) {
	runKnowledgeParity(t, false)
}

func runKnowledgeParity(t *testing.T, vectors bool) {
	upstream, packaged := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	host, username := os.Getenv("NB_DATABASE_TEST_PG_HOST"), os.Getenv("NB_DATABASE_TEST_PG_USERNAME")
	if upstream == "" || packaged == "" || host == "" || username == "" {
		t.Skip("requires original and native extended distributions and a private PostgreSQL Unix socket")
	}
	requirePairedPlugin(t, upstream, packaged, "@nocobase/app-plugin-knowledge")
	if !filepath.IsAbs(host) {
		t.Fatal("PostgreSQL host must be an absolute Unix socket directory")
	}
	if info, err := os.Stat(filepath.Join(host, ".s.PGSQL.5432")); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatal("private PostgreSQL Unix socket unavailable")
	}
	open := func(t *testing.T, name string) *sql.DB {
		t.Helper()
		dsn := url.URL{Scheme: "postgresql", User: url.User(username), Path: "/" + name, RawQuery: url.Values{
			"host": {host}, "port": {"5432"}, "sslmode": {"disable"},
		}.Encode()}
		db, err := sql.Open("pgx", dsn.String())
		if err != nil {
			t.Fatal("could not configure PostgreSQL fixture connection")
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	admin := open(t, "postgres")
	create := func(t *testing.T) (string, *sql.DB) {
		t.Helper()
		name := "nb_kb_" + strings.ToLower(rand.Text())
		if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+name+" TEMPLATE template0"); err != nil {
			t.Fatal("could not create knowledge fixture database")
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := admin.ExecContext(ctx, "DROP DATABASE "+name); err != nil {
				t.Error("could not drop knowledge fixture database")
			}
		})
		return name, open(t, name)
	}
	vectorConfig := func(t *testing.T, db *sql.DB, name string) record {
		t.Helper()
		if !vectors {
			return nil
		}
		if _, err := db.ExecContext(t.Context(), "CREATE EXTENSION vector"); err != nil {
			t.Fatal("could not enable pgvector in the private knowledge database")
		}
		return record{"indexing": record{"local": record{"name": "Local vectors", "type": "pgvector", "host": host, "port": 5432, "database": name, "user": username, "ssl": false}}}
	}
	password, secret := rand.Text(), rand.Text()+rand.Text()
	var original, native map[string]record
	originalOK := t.Run("original", func(t *testing.T) {
		name, db := create(t)
		database := record{"dialect": "postgres", "database": name, "username": username, "host": host, "port": 5432, "ssl": false}
		if !t.Run("unbound", func(t *testing.T) {
			app := originalExample(t, upstream, password, secret, database)
			original = exerciseUnboundKnowledge(t, app, db, password)
		}) {
			return
		}
		identities := knowledgeFixtureIdentities(t, db)
		settings := vectorConfig(t, db, name)
		start := func(t *testing.T) testApp {
			return startBoundOriginalKnowledge(t, upstream, password, secret, database, identities, settings)
		}
		if vectors {
			original = exerciseKnowledgeVectors(t, db, password, identities, start)
			return
		}
		if t.Run("bound", func(t *testing.T) {
			maps.Copy(original, exerciseKnowledgeArticle(t, start(t), db, password, identities))
		}) {
			t.Run("recovery", func(t *testing.T) {
				original["recovered chunking"] = exerciseRechunkRestart(t, db, password, start)
			})
		}
	})
	nativeOK := t.Run("native", func(t *testing.T) {
		name, db := create(t)
		root := t.TempDir()
		env := map[string]string{
			"DB_DIALECT": "postgres", "DB_DATABASE": name, "DB_USERNAME": username, "DB_HOST": host, "DB_PORT": "5432", "DB_SSL": "false",
			"AUTH_SECRET": secret, "INITIAL_ADMIN_USERNAME": "parityroot", "INITIAL_ADMIN_PASSWORD": password,
		}
		cfg, err := config.Load(config.Options{Root: root, CodeDir: packaged, BaseEnv: env})
		if err != nil {
			t.Fatal("could not load native knowledge configuration")
		}
		if !t.Run("unbound", func(t *testing.T) {
			native = exerciseUnboundKnowledge(t, startNativeKnowledge(t, cfg), db, password)
		}) {
			return
		}
		identities := knowledgeFixtureIdentities(t, db)
		if settings := vectorConfig(t, db, name); settings != nil {
			data, err := json.Marshal(record{"knowledge": settings})
			env["APP_CONFIG_FILE"] = filepath.Join(root, "vector.json")
			if err != nil || os.WriteFile(env["APP_CONFIG_FILE"], data, 0600) != nil {
				t.Fatal("could not prepare vector settings")
			}
			cfg, err = config.Load(config.Options{Root: root, CodeDir: packaged, BaseEnv: env})
			if err != nil {
				t.Fatal("could not load vector settings")
			}
		}
		start := func(t *testing.T) testApp {
			policy := provider.Provider{Name: "knowledge-fixture-spaces", Register: func(_ context.Context, scope *provider.Scope) error {
				return provider.Instance(scope, application.KnowledgeAccess, knowledge.AccessProvider(knowledgeFixtureSpaces{identities.Admin.ID}))
			}}
			return startNativeKnowledge(t, cfg, policy)
		}
		if vectors {
			native = exerciseKnowledgeVectors(t, db, password, identities, start)
			return
		}
		if t.Run("bound", func(t *testing.T) {
			maps.Copy(native, exerciseKnowledgeArticle(t, start(t), db, password, identities))
		}) {
			t.Run("recovery", func(t *testing.T) {
				native["recovered chunking"] = exerciseRechunkRestart(t, db, password, start)
			})
		}
	})
	if originalOK && nativeOK {
		for step, want := range original {
			for field, value := range want {
				if got, ok := native[step][field]; !ok || !reflect.DeepEqual(value, got) {
					t.Errorf("%s: native %s differs from original", step, field)
				}
			}
			if len(native[step]) != len(want) {
				t.Errorf("%s: native field count differs from original", step)
			}
		}
	}
}

func startNativeKnowledge(t *testing.T, cfg config.Config, extensions ...provider.Provider) testApp {
	t.Helper()
	app, err := application.Start(t.Context(), cfg, extensions...)
	if err != nil {
		t.Fatalf("could not start native knowledge application: %v", err)
	}
	t.Cleanup(func() {
		if err := app.Close(); err != nil {
			t.Error("could not close native knowledge application")
		}
	})
	server := httptest.NewServer(app)
	t.Cleanup(server.Close)
	return newTestApp(t, server.URL)
}

const knowledgeFixtureReader = "parityreader"

type knowledgeFixtureUser struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type knowledgeFixturePeople struct {
	Admin  knowledgeFixtureUser `json:"admin"`
	Reader knowledgeFixtureUser `json:"reader"`
}

func knowledgeFixtureIdentities(t *testing.T, db *sql.DB) knowledgeFixturePeople {
	t.Helper()
	var people knowledgeFixturePeople
	for username, user := range map[string]*knowledgeFixtureUser{"parityroot": &people.Admin, knowledgeFixtureReader: &people.Reader} {
		if err := db.QueryRowContext(t.Context(), `SELECT id, name FROM "user" WHERE username=$1`, username).Scan(&user.ID, &user.Name); err != nil {
			t.Fatal("could not resolve persisted fixture identity")
		}
	}
	return people
}

type knowledgeFixtureSpaces struct{ admin string }

func (knowledgeFixtureSpaces) ResolveSpace(_ context.Context, ref knowledge.Space) (knowledge.Space, bool, error) {
	return ref, ref == (knowledge.Space{Scope: "default"}), nil
}
func (s knowledgeFixtureSpaces) SpaceAccess(_ context.Context, p *authorization.Permissions, _ knowledge.Space) (knowledge.Level, error) {
	if p.Principal().ID == s.admin {
		return knowledge.Manage, nil
	}
	return knowledge.NoAccess, nil
}
func (knowledgeFixtureSpaces) InheritedSpaces(context.Context, knowledge.Space) ([]knowledge.Space, error) {
	return nil, nil
}
func (knowledgeFixtureSpaces) SpaceTitle(context.Context, knowledge.Space) (any, error) {
	return "Fixture library", nil
}

// The default TypeScript template leaves the resolver unbound. Install the app-level
// policy on the same deployed runtime and use its unmodified routes and services.
const boundKnowledgeOriginal = `
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';
const standalone = pathToFileURL(join(process.env.PARITY_KNOWLEDGE_DIST, 'server/standalone.js')).href;
const load = (name) => import(import.meta.resolve(name, standalone));
const { createStandaloneServer } = await import(standalone);
const { startNodeAppServer } = await load('@nocobase/app-server/node');
const { knowledgeAccessToken, knowledgeToken } = await load('@nocobase/app-plugin-knowledge/server');
const { admin, reader } = JSON.parse(process.env.PARITY_KNOWLEDGE_IDENTITIES);
const users = [admin, reader];
const server = await createStandaloneServer();
const { container } = server.application;
if (container.has(knowledgeAccessToken)) throw Error('expected unbound Knowledge');
container.instance(knowledgeAccessToken, {
  space: (ref) => ref.scope === 'default' && !ref.scopeId ? ref : null,
  inherits: () => [],
  title: async () => 'Fixture library',
  names: async () => new Map(users.map(({id, name}) => ['user:' + id, name])),
  forReader: ({userId}) => ({access: async () => {
    const manage = userId === admin.id;
    return {read: manage, propose: manage, edit: manage, manage};
  }}),
});
const subjects = users.map(({id, name}) => ({type: 'user', id, label: name}));
container.resolve(knowledgeToken).registerSubjectProvider({
  type: 'user', title: 'People', icon: 'user',
  search: async (q, {limit}) => subjects.filter((subject) => subject.label.includes(q)).slice(0, limit),
  describe: async (ids) => subjects.filter((subject) => ids.includes(subject.id)),
  subjectsOf: async ({kind, id}) => kind === 'user' ? [id] : [],
});
await startNodeAppServer(server, {...server.listenOptions, ...server.shutdownOptions});
`

func startBoundOriginalKnowledge(t *testing.T, dist, password, secret string, database record, people knowledgeFixturePeople, settings record) testApp {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "config.json")
	deployment := record{"database": record{"default": "main", "connections": record{"main": database}}}
	if settings != nil {
		deployment["knowledge"] = settings
	}
	configuration, err := json.Marshal(deployment)
	if err != nil || os.WriteFile(path, configuration, 0600) != nil {
		t.Fatal("could not write reference knowledge fixture configuration")
	}
	javascript := filepath.Join(root, "knowledge-host.mjs")
	if err := os.WriteFile(javascript, []byte(boundKnowledgeOriginal), 0600); err != nil {
		t.Fatal("could not write reference knowledge fixture host")
	}
	identities, err := json.Marshal(people)
	if err != nil {
		t.Fatal("could not encode reference knowledge fixture user directory")
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal("could not reserve reference knowledge loopback address")
	}
	address := listener.Addr().(*net.TCPAddr)
	listener.Close()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	server := exec.CommandContext(ctx, "node", "--experimental-import-meta-resolve", javascript)
	server.Dir = root
	server.Env = []string{
		"PATH=" + os.Getenv("PATH"), "APP_SERVER_HOST=127.0.0.1", "APP_SERVER_PORT=" + strconv.Itoa(address.Port),
		"APP_CONFIG_FILE=" + path, "APP_STORAGE_DIR=" + filepath.Join(root, "storage"),
		"AUTH_SECRET=" + secret, "INITIAL_ADMIN_USERNAME=parityroot", "INITIAL_ADMIN_PASSWORD=" + password,
		"PARITY_KNOWLEDGE_DIST=" + dist, "PARITY_KNOWLEDGE_IDENTITIES=" + string(identities),
	}
	if err := server.Start(); err != nil {
		t.Fatal("could not start reference knowledge fixture host")
	}
	done := make(chan struct{})
	go func() { server.Wait(); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	app := newTestApp(t, "http://"+address.String())
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-done:
			t.Fatal("reference knowledge fixture host exited during startup")
		case <-deadline.C:
			t.Fatal("reference knowledge fixture host did not become healthy")
		case <-tick.C:
			if res, err := app.client.Get(app.url + "/main/api/healthz"); err == nil {
				res.Body.Close()
				if res.StatusCode == http.StatusOK {
					return app
				}
			}
		}
	}
}

func knowledgeLogin(t *testing.T, client testApp, username, password string) {
	t.Helper()
	mutationRequest(t, client, "sign in "+username, http.MethodPost, "auth/sign-in/username",
		record{"username": username, "password": password}, "", "", 200)
}

func exerciseUnboundKnowledge(t *testing.T, admin testApp, db *sql.DB, password string) map[string]record {
	t.Helper()
	knowledgeLogin(t, admin, "parityroot", password)
	results := map[string]record{"unbound capabilities": mutationRequest(t, admin, "unbound capabilities", http.MethodGet,
		"knowledge/capabilities", nil, "", "", 200)}
	for _, route := range []struct {
		step, method, path string
		body               record
	}{
		{"unbound spaces", http.MethodGet, "knowledge/spaces?scope=default", nil},
		{"unbound create", http.MethodPost, "knowledge/docs", record{"scope": "default", "title": "Unbound article", "content": "Text only."}},
	} {
		response := mutationRequest(t, admin, route.step, route.method, route.path, route.body, "", "", http.StatusBadRequest)
		problem := mutationObject(t, response, "error")
		if problem["reason"] != "INVALID_SCOPE" || problem["domain"] != "knowledge" {
			t.Fatalf("%s: expected a structured unknown-scope refusal", route.step)
		}
		results[route.step] = problem
	}
	var docs int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM kb_docs`).Scan(&docs); err != nil || docs != 0 {
		t.Fatal("unbound creation must leave PostgreSQL empty")
	}
	key := strconv.FormatInt(time.Now().UnixMilli(), 10) + "." + uuid.NewString()
	mutationRequest(t, admin, "create reader", http.MethodPost, "users", record{
		"username": knowledgeFixtureReader, "name": "Parity Reader", "email": knowledgeFixtureReader + "@example.test", "password": password,
	}, key, "", 201)
	return results
}

func exerciseKnowledgeArticle(t *testing.T, admin testApp, db *sql.DB, password string, people knowledgeFixturePeople) map[string]record {
	t.Helper()
	results := make(map[string]record)
	request := func(client testApp, step, method, path string, body record, status int) record {
		t.Helper()
		return mutationRequest(t, client, step, method, "knowledge/docs"+path, body, "", "", status)
	}
	assert := func(step string, actual, want record) {
		t.Helper()
		for field, value := range want {
			if got, exists := actual[field]; !exists || !reflect.DeepEqual(got, value) {
				t.Fatalf("%s: unexpected %s", step, field)
			}
		}
	}
	capture := func(step string, actual record, fields ...string) {
		t.Helper()
		view := make(record, len(fields))
		for _, field := range fields {
			value, ok := actual[field]
			if !ok {
				t.Fatalf("%s: missing %s", step, field)
			}
			view[field] = value
		}
		results[step] = view
	}
	knowledgeLogin(t, admin, "parityroot", password)
	readerID := people.Reader.ID
	reader := newTestApp(t, admin.url)
	knowledgeLogin(t, reader, knowledgeFixtureReader, password)
	indexRead := func(step, route string) record {
		t.Helper()
		return mutationRequest(t, admin, step, "GET", "knowledge/"+route, nil, "", "", 200)
	}
	for _, route := range []string{"indexingSettings", "indexingSettings/status", "indexingInstances", "embeddingModels"} {
		step := "no access " + route
		mutationRequest(t, reader, step, "GET", "knowledge/"+route, nil, "", "", 403)
	}
	settingsRead := mutationObject(t, indexRead("settings read", "indexingSettings"), "data")
	assert("settings read", settingsRead, record{"config": nil, "capabilities": record{"configure": true, "rebuild": true}})
	capture("index settings", settingsRead, "config", "revision", "capabilities")
	for _, route := range []string{"indexingInstances", "embeddingModels"} {
		response := indexRead("directory "+route, route)
		items, ok := response["data"].([]any)
		if !ok {
			t.Fatal("missing indexing directory")
		}
		assert(route, mutationObject(t, response, "meta"), record{"total": float64(len(items))})
		capture("directory "+route, response, "data", "meta")
	}
	indexState := mutationObject(t, indexRead("disabled index", "indexingSettings/status"), "data")
	assert("disabled index", indexState, record{"availability": "disabled", "enabled": false, "target": nil, "serving": nil, "reason": nil})
	if _, err := time.Parse(time.RFC3339Nano, mutationString(t, indexState, "observedAt")); err != nil {
		t.Fatal("index observation has invalid time")
	}
	delete(indexState, "observedAt")
	results["index status"] = indexState
	writeIndex := func(client testApp, step, action string, body record, status int) record {
		t.Helper()
		method, route := "PUT", "knowledge/indexingSettings"
		if action != "save" {
			method = "POST"
			route += "/" + action
		}
		return mutationRequest(t, client, step, method, route, body, "", "", status)
	}
	expectIndexError := func(step, action string, body record, status int, reason string) {
		t.Helper()
		fault := mutationObject(t, writeIndex(admin, step, action, body, status), "error")
		assert(step, fault, record{"reason": reason})
		capture(step, fault, "reason", "status", "code", "message")
	}
	rev := mutationString(t, settingsRead, "revision")
	indexInput := func(revision string) record {
		return record{"requestId": uuid.NewString(), "expectedRevision": revision, "acknowledgeFullRebuild": true}
	}
	disable := indexInput(rev)
	disable["config"] = nil
	build := indexInput(rev)
	retry := indexInput(rev)
	retry["generationId"] = uuid.NewString()
	for action, body := range map[string]record{"save": disable, "rebuild": build, "retry": retry} {
		writeIndex(reader, "deny "+action, action, body, 403)
	}
	expectIndexError("disabled rebuild", "rebuild", build, 400, "INDEXING_DISABLED")
	expectIndexError("unavailable retry", "retry", retry, 400, "INDEXING_UNAVAILABLE")
	indexReceipt := mutationObject(t, writeIndex(admin, "save disabled", "save", disable, 200), "data")
	assert("disabled receipt", indexReceipt, record{"requestId": disable["requestId"], "revision": rev, "changed": false, "enabled": false, "generationId": nil})
	if !reflect.DeepEqual(indexReceipt, mutationObject(t, writeIndex(admin, "save replay", "save", disable, 200), "data")) {
		t.Fatal("index replay changed its receipt")
	}

	conflicting := maps.Clone(disable)
	conflicting["acknowledgeFullRebuild"] = false
	expectIndexError("same id different input", "save", conflicting, 409, "INDEXING_REQUEST_CONFLICT")
	sameOperationID := maps.Clone(build)
	sameOperationID["requestId"] = disable["requestId"]
	expectIndexError("same id different operation", "rebuild", sameOperationID, 409, "INDEXING_REQUEST_CONFLICT")
	invalidPlan := indexInput(rev)
	invalidPlan["config"] = record{"version": 1, "key": "unknown", "options": record{}}
	invalidPlan["acknowledgeFullRebuild"] = false
	expectIndexError("unacknowledged configuration", "save", invalidPlan, 400, "INVALID_INPUT")
	invalidPlan["acknowledgeFullRebuild"] = true
	expectIndexError("unknown instance", "save", invalidPlan, 400, "INDEXING_INSTANCE_UNKNOWN")
	for _, n := range []int{32768, 32769} {
		limitBody := indexInput(rev)
		padding := record{"text": ""}
		limitBody["config"] = record{"version": 1, "key": "unknown", "options": padding}
		encoded, err := json.Marshal(limitBody)
		if err != nil {
			t.Fatal(err)
		}
		padding["text"] = strings.Repeat("x", n-len(encoded))
		if n == 32768 {
			expectIndexError("body limit", "save", limitBody, 400, "INDEXING_INSTANCE_UNKNOWN")
		} else {
			expectIndexError("body too large", "save", limitBody, 413, "BODY_TOO_LARGE")
		}
	}

	generation := uuid.NewString()
	const largeRevision = "9007199254740993"
	if _, err := db.ExecContext(t.Context(), `INSERT INTO kb_index_generations (id,config_revision,instance_key,type,contract_version,config,config_hash,resource_hash,target,state,scan_complete,created_at,updated_at) VALUES ($1,$2,'offline','local',1,'{"key":"offline","version":1,"options":{}}','config','resource','{}','failed',true,NOW(),NOW())`, generation, largeRevision); err != nil {
		t.Fatalf("seed generation: %T", err)
	}
	for i, state := range []string{"done", "pending", "failed"} {
		if _, err := db.ExecContext(t.Context(), `INSERT INTO kb_index_work(id,generation_id,doc_id,wanted_revision,state,total_chunks,prepared_chunks,error_reason,created_at,updated_at) VALUES ($1,$2,$3,1,$4,$5,$6,$7,NOW(),NOW())`, uuid.NewString(), generation, uuid.NewString(), state, i+2, 2, []any{nil, nil, "INDEXING_MODEL_CHANGED"}[i]); err != nil {
			t.Fatalf("seed index work: %T", err)
		}
	}
	if _, err := db.ExecContext(t.Context(), "UPDATE kb_indexing_settings SET building_generation_id=$1 WHERE id='global'", generation); err != nil {
		t.Fatal("cannot target generation")
	}
	progress := mutationObject(t, mutationObject(t, indexRead("generation report", "indexingSettings/status"), "data"), "target")
	assert("generation report", progress, record{"id": generation, "configRevision": largeRevision, "documents": record{"total": float64(3), "done": float64(1), "pending": float64(1), "failed": float64(1)}, "chunks": record{"total": float64(9), "prepared": float64(6), "committed": float64(2)}})
	capture("failed generation", progress, "state", "type", "instanceKey", "documents", "chunks", "configRevision", "scanComplete", "error", "retryPolicy")
	if _, err := db.ExecContext(t.Context(), `UPDATE kb_indexing_settings SET revision=$1,config=(SELECT config FROM kb_index_generations WHERE id=$2),config_hash='config' WHERE id='global'`, largeRevision, generation); err != nil {
		t.Fatal("cannot seed stale index")
	}
	late := indexInput(rev)
	late["config"] = nil
	expectIndexError("stale settings", "save", late, 409, "INDEXING_REVISION_CONFLICT")
	turnOff := indexInput(largeRevision)
	turnOff["config"] = nil
	turnOff["acknowledgeFullRebuild"] = false
	if _, err := db.ExecContext(t.Context(), "ALTER TABLE kb_index_requests ADD CONSTRAINT reject_index_request CHECK (operation <> 'save') NOT VALID"); err != nil {
		t.Fatal("inject receipt failure")
	}
	writeIndex(admin, "receipt failure", "save", turnOff, 500)
	if _, err := db.ExecContext(t.Context(), "ALTER TABLE kb_index_requests DROP CONSTRAINT reject_index_request"); err != nil {
		t.Fatal("remove receipt failure")
	}
	var leftIntact bool
	if err := db.QueryRowContext(t.Context(), `SELECT revision=$1 AND s.config IS NOT NULL AND building_generation_id=$2 AND g.state='failed' AND g.retired_at IS NULL AND NOT EXISTS(SELECT 1 FROM kb_index_requests WHERE request_id=$3) FROM kb_indexing_settings s JOIN kb_index_generations g ON g.id=s.building_generation_id WHERE s.id='global'`, largeRevision, generation, turnOff["requestId"]).Scan(&leftIntact); err != nil || !leftIntact {
		t.Fatal("failed receipt altered indexing state")
	}
	disabled := mutationObject(t, writeIndex(admin, "disable failed generation", "save", turnOff, 200), "data")
	assert("disabled generation", disabled, record{"revision": "9007199254740994", "changed": true, "enabled": false, "generationId": nil})
	capture("disabled generation", disabled, "revision", "changed", "enabled", "generationId")
	if !reflect.DeepEqual(disabled, mutationObject(t, writeIndex(admin, "replay disable", "save", turnOff, 200), "data")) {
		t.Fatal("disabling twice changed receipt")
	}
	if !reflect.DeepEqual(indexReceipt, mutationObject(t, writeIndex(admin, "replay old revision", "save", disable, 200), "data")) {
		t.Fatal("stale replay changed receipt")
	}
	writeIndex(reader, "denied replay", "save", turnOff, 403)
	if err := db.QueryRowContext(t.Context(), `SELECT g.state='superseded' AND g.cleanup_after-g.retired_at=interval '1 day' AND q.expires_at-q.created_at=interval '7 days' AND s.config IS NULL AND s.building_generation_id IS NULL AND s.updated_by_id=$3 FROM kb_indexing_settings s,kb_index_generations g,kb_index_requests q WHERE s.id='global' AND g.id=$1 AND q.request_id=$2`, generation, turnOff["requestId"], people.Admin.ID).Scan(&leftIntact); err != nil || !leftIntact {
		t.Fatal("invalid generation supersession or receipt lifetime")
	}
	for _, stmt := range []string{"UPDATE kb_indexing_settings SET building_generation_id=NULL WHERE building_generation_id=$1", "DELETE FROM kb_index_work WHERE generation_id=$1", "DELETE FROM kb_index_generations WHERE id=$1"} {
		if _, err := db.ExecContext(t.Context(), stmt, generation); err != nil {
			t.Fatal("remove parity generation")
		}
	}

	const title1 = "Offline packing guide"
	const title2 = "Offline packing checklist"
	const slug = "offline-packing-guide"
	const summary = "Packing supplies for the archive."
	const text1 = "# Supplies\n\nKeep archival tissue nearby."
	const text2 = "# Checklist\n\nWrap books in archival tissue."
	const note = "Clarify the packing steps."
	hash := func(text string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(text))) }
	socket := paritySocket{t}
	subscribe := record{"type": "subscribe", "id": "kb", "topic": "knowledge"}
	guest := socket.dial(newTestApp(t, admin.url), admin.url, http.StatusSwitchingProtocols)
	assert("anonymous knowledge topic", socket.frame(guest, subscribe, "error"), record{"code": "AUTHENTICATION_REQUIRED"})
	guest.CloseNow()
	watch := func() func(...string) {
		t.Helper()
		watcher := socket.dial(reader, admin.url, http.StatusSwitchingProtocols)
		ack := socket.frame(watcher, subscribe, "subscribed")
		assert("authenticated knowledge topic", ack, record{"topic": "knowledge"})
		mutationString(t, ack, "subscriptionId")
		return func(ids ...string) {
			t.Helper()
			defer watcher.CloseNow()
			for _, id := range ids {
				event := socket.frame(watcher, nil, "event")
				if event["topic"] != "knowledge" || !reflect.DeepEqual(event["payload"], record{"kind": "knowledge.changed", "docId": id}) {
					t.Fatal("expected only the changed knowledge document id")
				}
			}
			socket.frame(watcher, record{"type": "ping", "id": "barrier"}, "pong")
		}
	}
	rollbackEvent := watch()
	if _, err := db.ExecContext(t.Context(), `ALTER TABLE kb_chunks ADD CONSTRAINT parity_reject_first_chunk CHECK (ordinal<>0) NOT VALID`); err != nil {
		t.Fatal("cannot install first chunk failure")
	}
	request(admin, "rollback first space", "POST", "", record{"scope": "default", "title": title1, "content": text1}, 500)
	rollbackEvent()
	if _, err := db.ExecContext(t.Context(), `ALTER TABLE kb_chunks DROP CONSTRAINT parity_reject_first_chunk`); err != nil {
		t.Fatal("cannot clear first chunk failure")
	}
	var empty bool
	if err := db.QueryRowContext(t.Context(), `SELECT NOT EXISTS (SELECT FROM kb_spaces) AND NOT EXISTS (SELECT FROM kb_docs) AND NOT EXISTS (SELECT FROM kb_doc_versions) AND NOT EXISTS (SELECT FROM kb_chunks)`).Scan(&empty); err != nil || !empty {
		t.Fatal("first document rollback left a space, document, version or chunk")
	}
	created := mutationObject(t, request(admin, "create article", http.MethodPost, "", record{
		"scope": "default", "kind": "article", "title": title1, "slug": slug, "summary": summary, "content": text1,
	}, 201), "data")
	docID := mutationString(t, created, "id")
	path := "/" + url.PathEscape(docID)
	spaceID := mutationString(t, created, "spaceId")
	author := mutationObject(t, created, "updatedBy")
	authorID := mutationString(t, author, "id")
	capture("article author", author, "kind", "name")
	assert("article author", author, record{"id": people.Admin.ID, "name": people.Admin.Name, "kind": "user"})
	checkDoc := func(step string, doc record, version int, title, text, mode string, entries int, archived bool, edit bool) {
		t.Helper()
		assert(step, doc, record{
			"id": docID, "spaceId": spaceID, "kind": "article", "scope": "default", "slug": slug, "title": title,
			"summary": summary, "version": float64(version), "content": text, "contentHash": hash(text),
			"accessMode": mode, "accessEntries": float64(entries), "file": nil, "parentId": nil,
		})
		assert(step, mutationObject(t, doc, "access"), record{"read": true, "propose": edit, "edit": edit, "manage": edit})
		assert(step, mutationObject(t, doc, "updatedBy"), record{"id": authorID, "kind": "user"})
		if archived {
			if _, err := time.Parse(time.RFC3339Nano, mutationString(t, doc, "archivedAt")); err != nil {
				t.Fatalf("%s: expected a valid archive timestamp", step)
			}
		} else {
			assert(step, doc, record{"archivedAt": nil})
		}
		capture(step, doc, "kind", "scope", "scopeId", "sortOrder", "slug", "title", "summary", "version", "content", "contentHash", "access", "accessMode", "accessEntries", "childCount", "pendingProposals", "file", "parentId")
	}
	problem := func(step string, body record, code int, reason string) record {
		t.Helper()
		value := mutationObject(t, body, "error")
		assert(step, value, record{"code": float64(code), "reason": reason, "requestId": mutationRequestID})
		results[step] = value
		return value
	}
	checkStoredDoc := func(step string, archived bool, mode string, version int, title, content string) {
		t.Helper()
		var gotArchived bool
		var gotMode, gotTitle, gotSummary, gotHash, gotAuthor, creator string
		var gotVersion int
		if err := db.QueryRowContext(t.Context(), `SELECT archived_at IS NOT NULL, access_mode, current_version, title,
			summary, content_hash, updated_by_id, created_by_id FROM kb_docs WHERE id=$1`, docID).Scan(
			&gotArchived, &gotMode, &gotVersion, &gotTitle, &gotSummary, &gotHash, &gotAuthor, &creator); err != nil {
			t.Fatalf("%s: could not read persisted article", step)
		}
		assert(step, record{"archived": gotArchived, "mode": gotMode, "version": gotVersion, "title": gotTitle,
			"summary": gotSummary, "hash": gotHash, "author": gotAuthor, "creator": creator}, record{
			"archived": archived, "mode": mode, "version": version, "title": title, "summary": summary,
			"hash": hash(content), "author": authorID, "creator": authorID,
		})
	}
	checkDoc("create article", created, 1, title1, text1, "inherit", 0, false, true)
	checkStoredDoc("persist creation", false, "inherit", 1, title1, text1)
	revisionState := func() string {
		t.Helper()
		var state string
		if err := db.QueryRowContext(t.Context(), `SELECT jsonb_build_array(d.current_version,d.title,d.content_hash,d.updated_at,s.source_seq,src.revision,
(SELECT jsonb_agg(v.id ORDER BY v.version) FROM kb_doc_versions v WHERE v.doc_id=d.id),
(SELECT jsonb_agg(jsonb_build_array(c.id,c.hash,c.version) ORDER BY c.ordinal) FROM kb_chunks c WHERE c.doc_id=d.id))::text
FROM kb_docs d CROSS JOIN kb_indexing_settings s LEFT JOIN kb_index_sources src ON src.doc_id=d.id WHERE d.id=$1 AND s.id='global'`, docID).Scan(&state); err != nil {
			t.Fatal("cannot snapshot revision")
		}
		return state
	}
	firstState := revisionState()
	if _, err := db.ExecContext(t.Context(), `ALTER TABLE kb_chunks ADD CONSTRAINT parity_reject_second_chunk CHECK (ordinal<>1) NOT VALID`); err != nil {
		t.Fatal("could not install chunk write failure")
	}
	request(admin, "second chunk rejected", http.MethodPatch, path, record{"expectedVersion": 1, "title": "Aborted edit", "content": "# First\n\nOne\n\n## Second\n\nTwo"}, 500)
	if _, err := db.ExecContext(t.Context(), `ALTER TABLE kb_chunks DROP CONSTRAINT parity_reject_second_chunk`); err != nil {
		t.Fatal("could not clear chunk write failure")
	}
	if firstState != revisionState() {
		t.Fatal("partial document, version, chunk or index persisted after failure")
	}
	updated := mutationObject(t, request(admin, "update article", http.MethodPatch, path, record{
		"expectedVersion": 1, "title": title2, "content": text2, "note": note,
	}, 200), "data")
	checkDoc("update article", updated, 2, title2, text2, "inherit", 0, false, true)
	secondState := revisionState()
	noChange := mutationObject(t, request(admin, "normalized edit", http.MethodPatch, path, record{"expectedVersion": 2, "title": " " + title2 + " ", "summary": " " + summary + " ", "content": strings.ReplaceAll(text2, "\n", "\r\n"), "note": "not a version"}, 200), "data")
	checkDoc("normalized edit", noChange, 2, title2, text2, "inherit", 0, false, true)
	problem("stale unchanged edit", request(admin, "stale unchanged edit", http.MethodPatch, path, record{"expectedVersion": 1, "content": text2}, 409), 409, "KNOWLEDGE_VERSION_CONFLICT")
	if revisionState() != secondState {
		t.Fatal("no-op or stale edit mutated history, chunks or index")
	}
	stale := problem("stale update", request(admin, "stale update", http.MethodPatch, path, record{
		"expectedVersion": 1, "content": "This stale write must never persist.",
	}, 409), 409, "KNOWLEDGE_VERSION_CONFLICT")
	assert("stale update", mutationObject(t, stale, "metadata"), record{"expectedVersion": float64(1), "currentVersion": float64(2)})
	checkDoc("read after stale update", mutationObject(t, request(admin, "read updated article", http.MethodGet, path, nil, 200), "data"),
		2, title2, text2, "inherit", 0, false, true)
	checkStoredDoc("persist update after stale conflict", false, "inherit", 2, title2, text2)

	permission := func(step string, entries []record) {
		t.Helper()
		view := mutationObject(t, request(admin, step, http.MethodPut, path+"/permissions", record{"mode": "custom", "entries": entries}, 200), "data")
		assert(step, view, record{"docId": docID, "mode": "custom"})
		grants, ok := view["entries"].([]any)
		if !ok || len(grants) != len(entries) {
			t.Fatalf("%s: unexpected grant count", step)
		}
	}

	grant := func(id, level string) record {
		return record{"subject": record{"type": "user", "id": id}, "level": level}
	}
	grants := func(mode string, entries ...record) record {
		if entries == nil {
			entries = []record{}
		}
		return record{"mode": mode, "entries": entries}
	}
	const grantSeed = `INSERT INTO kb_doc_access (id,doc_id,space_id,subject_type,subject_id,level,created_by_id,created_at)
SELECT 'fixture-'||n,$1,$2,'user','removed-'||n,'read',$3,now() FROM generate_series(1,200) AS n`
	if _, err := db.ExecContext(t.Context(), grantSeed, docID, spaceID, authorID); err != nil {
		t.Fatal("could not seed former grant subjects")
	}
	historic := make([]record, 200)
	for i := range historic {
		historic[i] = grant(fmt.Sprintf("removed-%d", i+1), "propose")
	}
	permission("retain 200 former subjects", historic)
	request(admin, "reject 201 subjects", "PUT", path+"/permissions", grants("inherit", append(historic, grant(readerID, "read"))...), 400)
	problem("unknown subject", request(admin, "unknown subject", "PUT", path+"/permissions", grants("custom", grant("not-listed", "read")), 400), 400, "INVALID_SUBJECT")
	problem("duplicate subject", request(admin, "duplicate subject", "PUT", path+"/permissions", grants("custom", grant("removed-1", "edit"), grant("removed-1", "read")), 400), 400, "DUPLICATE_SUBJECT")
	var retained int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM kb_doc_access WHERE doc_id=$1 AND level='propose' AND subject_id LIKE 'removed-%' AND created_by_id=$2`, docID, authorID).Scan(&retained); err != nil || retained != 200 {
		t.Fatal("rejected changes did not preserve the 200 grants")
	}
	permission("grant reader access", []record{{"subject": record{"type": "user", "id": readerID}, "level": "read"}})
	var subjectType, subjectID, level string
	if err := db.QueryRowContext(t.Context(), `SELECT subject_type, subject_id, level FROM kb_doc_access WHERE doc_id=$1`, docID).
		Scan(&subjectType, &subjectID, &level); err != nil || subjectType != "user" || subjectID != readerID || level != "read" {
		t.Fatal("expected persisted reader grant")
	}
	checkDoc("reader sees article", mutationObject(t, request(reader, "reader sees article", http.MethodGet, path, nil, 200), "data"),
		2, title2, text2, "custom", 1, false, false)
	rights := mutationObject(t, request(reader, "read own permission source", "GET", path+"/access", nil, 200), "data")
	assert("reader access", rights, record{"docId": docID, "level": "read", "mode": "custom", "entryCount": float64(1)})
	sourceInfo := mutationObject(t, rights, "source")
	assert("source of read grant", sourceInfo, record{"kind": "entry", "docId": docID, "docTitle": title2})
	checkReader := func(step string, subject record) {
		t.Helper()
		assert(step, subject, record{"type": "user", "id": readerID, "label": people.Reader.Name, "known": true})
		capture(step, subject, "type", "label", "known")
	}
	checkReader("effective subject", mutationObject(t, sourceInfo, "subject"))
	capture("own access", rights, "level", "access", "mode", "entryCount")
	problem("reader cannot manage grants", request(reader, "reader grant list", "GET", path+"/permissions", nil, 403), 403, "FORBIDDEN")
	problem("reader cannot replace grants", request(reader, "reader replaces grants", "PUT", path+"/permissions", grants("custom", grant(readerID, "manage")), 403), 403, "FORBIDDEN")
	listed := mutationObject(t, request(admin, "list direct grants", "GET", path+"/permissions", nil, 200), "data")
	own := listed["entries"].([]any)
	if len(own) != 1 || len(listed["inherited"].([]any)) != 0 {
		t.Fatal("wrong direct grants")
	}
	checkReader("permission subject", mutationObject(t, own[0].(record), "subject"))
	pickPath := "knowledge/subjects?scope=default&type=user&q=Parity%20Reader&pageSize=1"
	picked := mutationRequest(t, admin, "search grant subjects", "GET", pickPath, nil, "", "", 200)["data"].([]any)
	if len(picked) != 1 {
		t.Fatal("grant search returned wrong number of users")
	}
	checkReader("matching user", picked[0].(record))
	problem("reader cannot search grants", mutationRequest(t, reader, "reader grant search", "GET", pickPath, nil, "", "", 403), 403, "FORBIDDEN")
	loadTree := func(client testApp, label string, status int) record {
		t.Helper()
		return mutationRequest(t, client, label, "GET", "knowledge/spaces?scope=default", nil, "", "", status)
	}
	treeItems := func(client testApp, label string) []any {
		t.Helper()
		tree := loadTree(client, label, 200)
		spaces, ok := tree["data"].([]any)
		if !ok || len(spaces) != 1 {
			t.Fatal(label, "invalid visible spaces")
		}
		section := spaces[0].(record)
		space := mutationObject(t, section, "space")
		capture(label, space, "scope", "scopeId", "title", "access", "inherited")
		return section["docs"].([]any)
	}
	visible := treeItems(reader, "one readable grant")
	if len(visible) != 1 || visible[0].(record)["id"] != docID {
		t.Fatal("document grant did not open the expected tree")
	}
	capture("granted document", visible[0].(record), "kind", "title", "access", "accessMode", "childCount", "pendingProposals", "accessEntries")
	search := func(client testApp, step, q, options string, count int) []any {
		t.Helper()
		result := mutationRequest(t, client, step, "GET", "knowledge/search?q="+url.QueryEscape(q)+options, nil, "", "", 200)
		hits, ok := result["data"].([]any)
		if !ok || len(hits) != count || len(mutationObject(t, result, "meta")) != 0 {
			t.Fatalf("%s: expected %d results with empty meta, got %d", step, count, len(hits))
		}
		return hits
	}
	checkHit := func(client testApp, step, q, options string, title, explain bool) {
		t.Helper()
		item := search(client, step, q, options, 1)[0].(record)
		assert(step, item, record{"docId": docID, "version": float64(2), "title": title2, "titleMatch": title, "inherited": false, "scope": "default"})
		if _, ok := item["explain"]; ok != explain {
			t.Fatalf("%s: wrong diagnostics access", step)
		}
		capture(step, item, "kind", "slug", "title", "version", "scope", "scopeId", "inherited", "folderPath", "spaceTitle", "headingPath", "anchor", "lines", "excerpt", "titleMatch", "score", "providers", "reranked")
		if explain {
			results[step]["explain"] = item["explain"]
		}
	}
	checkHit(reader, "reader keyword search", "ARCHIVAL archival tissue", "&scope=default&pageSize=1", false, false)
	checkHit(reader, "reader title match", "offline", "&scope=default&explain=true", true, false)
	checkHit(admin, "manager search diagnostics", "offline", "&scope=default&explain=true", true, true)
	checkHit(reader, "search all spaces", "books", "", false, false)

	search(admin, "empty search", "  ", "", 0)
	search(admin, "literal wildcard", "%_", "", 0)
	mutationRequest(t, admin, "oversized page", "GET", "knowledge/search?scope=default&q=offline&pageSize=101", nil, "", "", 400)
	if res, err := db.ExecContext(t.Context(), `UPDATE kb_chunks SET version=1 WHERE doc_id=$1 AND version=2`, docID); err != nil {
		t.Fatal("cannot stage obsolete section")
	} else if n, _ := res.RowsAffected(); n != 1 {
		t.Fatal("expected one obsolete section")
	}
	search(reader, "obsolete version", "archival", "&scope=default", 0)
	if _, err := db.ExecContext(t.Context(), `UPDATE kb_chunks SET version=2 WHERE doc_id=$1`, docID); err != nil {
		t.Fatal("cannot restore current section")
	}
	indexReply := request(reader, "reader sees index", http.MethodGet, path+"/index", nil, 200)
	index := mutationObject(t, indexReply, "data")
	assert("index owner", index, record{"docId": docID, "version": float64(2)})
	capture("document index", index, "enabled", "total", "indexed", "pending", "failed", "state", "chunks")
	results["index notifications"] = mutationObject(t, indexReply, "meta")
	unfinished := func(step string, client testApp) {
		t.Helper()
		res := mutationRequest(t, client, step, "GET", "knowledge/indexing?scope=default", nil, "", "", 200)
		assert(step, res, record{"data": []any{}})
		results[step] = mutationObject(t, res, "meta")
	}
	unfinished("reader unindexed sections", reader)
	chunkGet := func(client testApp, step string) record {
		t.Helper()
		return mutationObject(t, mutationRequest(t, client, step, "GET", "knowledge/chunking?scope=default", nil, "", "", 200), "data")
	}
	chunkSet := func(client testApp, step string, override any, status int) record {
		t.Helper()
		return mutationRequest(t, client, step, "PUT", "knowledge/chunking", record{"scope": "default", "override": override}, "", "", status)
	}
	shape := func(depth, target, limit int) record {
		return record{"headingDepth": float64(depth), "target": float64(target), "max": float64(limit)}
	}
	readerShape := chunkGet(reader, "reader chunk settings")
	assert("reader chunk settings", readerShape, record{"canManage": false, "override": nil})
	results["reader chunk settings"] = readerShape
	chunkSet(reader, "reader changes chunking", shape(1, 200, 200), 403)
	for i, bad := range []record{shape(0, 200, 200), shape(4, 200, 200), shape(2, 199, 200), shape(2, 202, 201), shape(2, 200, 8001)} {
		step := fmt.Sprintf("invalid chunk settings %d", i)
		problem(step, chunkSet(admin, step, bad, 400), 400, "INVALID_CHUNKING")
	}
	request(reader, "reader cannot reindex", "POST", path+"/reindex", nil, 403)
	checkReindex := func(step, docPath string) {
		t.Helper()
		before := revisionState()
		reindexEvent := watch()
		reply := request(admin, step, "POST", docPath+"/reindex", nil, 200)
		stage := mutationObject(t, reply, "data")
		capture(step, stage, "version", "enabled", "total", "indexed", "pending", "failed", "state", "chunks")
		results[step+" meta"] = mutationObject(t, reply, "meta")
		if revisionState() != before {
			t.Fatalf("%s changed a source with indexing off", step)
		}
		id := mutationString(t, stage, "docId")
		reindexEvent(id, id)
	}
	checkReindex("reindex while disabled", path)
	page := request(reader, "reader history page", http.MethodGet, path+"/versions?page=2&pageSize=1", nil, 200)
	items, ok := page["data"].([]any)
	if !ok || len(items) != 1 || items[0].(record)["version"] != float64(1) { t.Fatal("history page did not isolate version one") }
	results["reader page"] = mutationObject(t, page, "meta")
	problem("reader cannot edit", request(reader, "reader cannot edit", http.MethodPatch, path, record{"expectedVersion": 2, "title": "Unauthorized edit"}, 403), 403, "FORBIDDEN")
	for _, action := range []string{"verify", "archive", "restore"} {
		request(reader, "reader cannot "+action, "POST", path+"/"+action, nil, 403)
	}
	proposal := func(client testApp, step, method, path string, body record, status int) record {
		t.Helper()
		return mutationRequest(t, client, step, method, "knowledge/proposals"+path, body, "", "", status)
	}
	offer := func(client testApp, step string, input record, status int) record {
		t.Helper()
		return proposal(client, step, "POST", "", input, status)
	}
	verifyInput := record{"kind": "verify", "docId": docID, "reason": "Check version"}
	offer(reader, "read is insufficient to propose", verifyInput, 403)
	problem("proposal on future version", offer(admin, "proposal on future version", record{"kind": "update", "docId": docID, "baseVersion": 3, "reason": "Future", "content": "body"}, 400), 400, "INVALID_BASE_VERSION")
	problem("blank proposal", offer(admin, "blank proposal", record{"kind": "update", "docId": docID, "reason": "Empty", "content": "  "}, 400), 400, "EMPTY_CONTENT")
	if _, err := db.ExecContext(t.Context(), `ALTER TABLE kb_proposals ADD CONSTRAINT parity_reject_submission CHECK (kind <> 'verify') NOT VALID`); err != nil {
		t.Fatal("cannot inject submission failure")
	}
	offer(admin, "failed proposal write", verifyInput, 500)
	if _, err := db.ExecContext(t.Context(), "ALTER TABLE kb_proposals DROP CONSTRAINT parity_reject_submission"); err != nil {
		t.Fatal("cannot remove submission failure")
	}
	submitted := mutationObject(t, proposal(admin, "submit stale proposal", "POST", "", record{"kind": "update", "docId": docID, "baseVersion": 1, "content": "Replacement text", "reason": "Update the packing instructions"}, 201), "data")
	proposalID := mutationString(t, submitted, "id")
	proposalPath := "/" + proposalID
	for _, subject := range []struct {
		client testApp
		name   string
		decide bool
	}{{admin, "manager", true}, {reader, "reader", false}} {
		step := subject.name + " proposal diff"
		item := mutationObject(t, proposal(subject.client, step, "GET", proposalPath, nil, 200), "data")
		assert(step, item, record{"id": proposalID, "docId": docID, "baseContent": text1, "currentContent": text2, "stale": true, "canDecide": subject.decide, "content": "Replacement text"})
		capture(step, item, "docTitle", "docSlug", "kind", "status", "stale", "baseVersion", "currentVersion", "baseContent", "currentContent", "spaceTitle", "canDecide", "reason", "summary", "title", "source")
	}
	proposalList := func(client testApp, step, filter string, total, count int) []any {
		t.Helper()
		result := proposal(client, step, "GET", filter, nil, 200)
		rows, ok := result["data"].([]any)
		meta := mutationObject(t, result, "meta")
		if !ok || len(rows) != count || meta["total"] != float64(total) {
			t.Fatalf("%s: wrong visible count or total", step)
		}
		results[step] = meta
		return rows
	}
	visibleProposal := proposalList(reader, "reader sees proposal", "?scope=default&docId="+docID, 1, 1)[0].(record)
	assert("reader proposal", visibleProposal, record{"id": proposalID, "canDecide": false, "stale": true})
	if _, leaks := visibleProposal["baseContent"]; leaks {
		t.Fatal("list leaked diff contents")
	}
	proposalList(reader, "reader cannot decide", "?decidable=true", 0, 0)
	proposalList(admin, "manager can decide", "?decidable=true", 1, 1)
	proposal(admin, "invalid proposal status", "GET", "?status=invalid", nil, 400)
	if _, err := db.ExecContext(t.Context(), `INSERT INTO kb_proposals SELECT (jsonb_populate_record(NULL::kb_proposals, to_jsonb(p) || jsonb_build_object('id', 'history-'||lpad(n::text,3,'0'),'status','rejected','decided_at',p.created_at,'decided_by_id',p.authorized_by_id))).* FROM kb_proposals p CROSS JOIN generate_series(1,101) n WHERE p.id=$1`, proposalID); err != nil {
		t.Fatal("cannot seed proposal history")
	}
	lastProposal := proposalList(reader, "reader proposal history", "?status=rejected&pageSize=100&page=2", 101, 1)[0].(record)
	assert("proposal history cursor", lastProposal, record{"id": "history-001", "canDecide": false, "status": "rejected"})
	dup := mutationObject(t, offer(admin, "same source conflict", verifyInput, 409), "error")
	assert("same source conflict", dup, record{"reason": "KNOWLEDGE_PROPOSAL_PENDING"})
	createChange := record{"kind": "create", "scope": "default", "parentId": docID, "title": " Café guide ", "summary": " Notes ", "reason": " Why ", "content": "First\r\nSecond"}
	newOffer := mutationObject(t, offer(admin, "create under article", createChange, 201), "data")
	assert("new proposal", newOffer, record{"parentId": docID, "slug": "cafe-guide", "summary": "Notes", "reason": "Why", "content": "First\nSecond", "baseVersion": nil, "canDecide": true})
	capture("new proposal", newOffer, "kind", "slug", "summary", "title", "content", "reason", "status", "stale", "baseVersion", "currentVersion")
	permission("grant propose", []record{grant(readerID, "propose")})
	verifyOffer := mutationObject(t, offer(reader, "verify from different proposer", verifyInput, 201), "data")
	assert("verify offer", verifyOffer, record{"docId": docID, "kind": "verify", "content": nil, "baseVersion": float64(2), "canDecide": false})
	verifyPath := "/" + mutationString(t, verifyOffer, "id")
	problem("reader cannot reject", proposal(reader, "reader cannot reject", "POST", proposalPath+"/reject", record{}, 403), 403, "FORBIDDEN")
	problem("reader cannot accept", proposal(reader, "reader cannot accept", "POST", proposalPath+"/accept", record{"confirmStale": true}, 403), 403, "FORBIDDEN")
	problem("another user cannot withdraw", proposal(admin, "another user cannot withdraw", "POST", verifyPath+"/withdraw", nil, 403), 403, "FORBIDDEN")
	staleOffer := problem("stale approval", proposal(admin, "stale approval", "POST", proposalPath+"/accept", record{}, 409), 409, "KNOWLEDGE_PROPOSAL_STALE")
	assert("stale offer versions", mutationObject(t, staleOffer, "metadata"), record{"baseVersion": float64(1), "currentVersion": float64(2)})
	permission("revoke reader access", []record{})
	mutationRequest(t, reader, "revoked unfinished list", "GET", "knowledge/indexing?scope=default", nil, "", "", 404)
	problem("revoked tree", loadTree(reader, "revoked tree", 404), 404, "SPACE_NOT_FOUND")
	proposalList(reader, "revoked proposal history", "?status=rejected", 0, 0)
	problem("revoked proposal", proposal(reader, "revoked proposal", "GET", proposalPath, nil, 404), 404, "PROPOSAL_NOT_FOUND")
	ownAfterRevoke := mutationObject(t, proposal(reader, "own after revoke", "GET", verifyPath, nil, 200), "data")
	assert("own after revoke", ownAfterRevoke, record{"canDecide": false, "currentContent": text2, "baseContent": text2})
	proposalList(reader, "only own proposal remains", "", 1, 1)
	withdrawn := mutationObject(t, proposal(reader, "withdraw after revocation", "POST", verifyPath+"/withdraw", nil, 200), "data")
	assert("withdrawn", withdrawn, record{"status": "withdrawn", "decidedAt": nil, "decidedBy": nil, "comment": nil, "canDecide": false, "appliedVersion": nil})
	problem("withdraw twice", proposal(reader, "withdraw twice", "POST", verifyPath+"/withdraw", nil, 400), 400, "KNOWLEDGE_PROPOSAL_DECIDED")
	rejectPath := "/" + mutationString(t, newOffer, "id") + "/reject"
	blockDecision := func(block bool) {
		t.Helper()
		stmt := "ALTER TABLE kb_proposals DROP CONSTRAINT parity_pending_only"
		if block {
			stmt = "ALTER TABLE kb_proposals ADD CONSTRAINT parity_pending_only CHECK (status='pending') NOT VALID"
		}
		if _, err := db.ExecContext(t.Context(), stmt); err != nil {
			t.Fatal("decision fault setup failed")
		}
	}
	blockDecision(true)
	proposal(admin, "reject rollback", "POST", rejectPath, record{}, 500)
	blockDecision(false)
	assert("reject rolled back", mutationObject(t, proposal(admin, "pending after failure", "GET", "/"+mutationString(t, newOffer, "id"), nil, 200), "data"), record{"status": "pending", "decidedBy": nil, "comment": nil})
	rejected := mutationObject(t, proposal(admin, "reject new document", "POST", rejectPath, record{"comment": "  Needs work  "}, 200), "data")
	assert("reject", rejected, record{"status": "rejected", "comment": "Needs work", "canDecide": false, "appliedVersion": nil})
	assert("reviewer", mutationObject(t, rejected, "decidedBy"), record{"id": authorID, "kind": "user"})
	problem("reject twice", proposal(admin, "reject twice", "POST", rejectPath, record{}, 400), 400, "KNOWLEDGE_PROPOSAL_DECIDED")
	beforeDecision := revisionState()
	blockDecision(true)
	proposal(admin, "approval rollback", "POST", proposalPath+"/accept", record{"confirmStale": true}, 500)
	blockDecision(false)
	if revisionState() != beforeDecision {
		t.Fatal("failed approval modified document, versions, sections or index")
	}
	assert("pending after approval failure", mutationObject(t, proposal(admin, "pending after approval failure", "GET", proposalPath, nil, 200), "data"), record{"status": "pending", "decidedAt": nil, "appliedVersion": nil, "currentVersion": float64(2)})
	conflict := mutationObject(t, offer(admin, "same content rejected", createChange, 400), "error")
	assert("same content rejected", conflict, record{"code": float64(400), "status": "FAILED_PRECONDITION", "reason": "KNOWLEDGE_PROPOSAL_REJECTED"})
	assert("rejected proposal reference", mutationObject(t, conflict, "metadata"), record{"proposalId": newOffer["id"]})
	search(reader, "revoked global search", "offline", "", 0)
	problem("revoked scoped search", mutationRequest(t, reader, "revoked search", "GET", "knowledge/search?q=offline&scope=default", nil, "", "", 404), 404, "SPACE_NOT_FOUND")
	problem("revoked reader cannot read", request(reader, "revoked reader cannot read", http.MethodGet, path, nil, 404), 404, "DOC_NOT_FOUND")
	problem("revoked reader cannot read history", request(reader, "revoked reader cannot read history", http.MethodGet, path+"/versions", nil, 404), 404, "DOC_NOT_FOUND")
	problem("revoked index", request(reader, "revoked index", http.MethodGet, path+"/index", nil, 404), 404, "DOC_NOT_FOUND")
	problem("revoked source", request(reader, "revoked source", http.MethodGet, path+"/access", nil, 404), 404, "DOC_NOT_FOUND")
	problem("revoked version", request(reader, "revoked version", http.MethodGet, path+"/versions/1", nil, 404), 404, "DOC_NOT_FOUND")
	problem("missing version", request(admin, "missing version", http.MethodGet, path+"/versions/99", nil, 404), 404, "VERSION_NOT_FOUND")
	var grantCount int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM kb_doc_access WHERE doc_id=$1`, docID).Scan(&grantCount); err != nil || grantCount != 0 {
		t.Fatal("expected the reader grant to be removed from PostgreSQL")
	}


	verified := mutationObject(t, request(admin, "verify article", "POST", path+"/verify", nil, 200), "data")
	checkDoc("verified article", verified, 2, title2, text2, "custom", 0, false, true)
	assert("verifier", mutationObject(t, verified, "verifiedBy"), record{"id": authorID, "name": people.Admin.Name, "kind": "user"})
	if _, err := time.Parse(time.RFC3339Nano, mutationString(t, verified, "verifiedAt")); err != nil {
		t.Fatal("missing verification time")
	}
	var saved bool
	if err := db.QueryRowContext(t.Context(), `SELECT verified_at IS NOT NULL AND verified_by_id=$2 FROM kb_docs WHERE id=$1`, docID, authorID).Scan(&saved); err != nil || !saved {
		t.Fatal("verification not persisted")
	}
	archived := mutationObject(t, request(admin, "archive article", http.MethodPost, path+"/archive", nil, 200), "data")
	checkDoc("archive article", archived, 2, title2, text2, "custom", 0, true, true)
	checkStoredDoc("persist archive", true, "custom", 2, title2, text2)
	checkReindex("reindex archived", path)
	search(admin, "archived section", "books", "&scope=default", 0)

	again := mutationObject(t, request(admin, "repeat archive", "POST", path+"/archive", nil, 200), "data")
	assert("stable archive", again, record{"archivedAt": archived["archivedAt"], "verifiedAt": verified["verifiedAt"]})
	problem("verify archived", request(admin, "verify archived", "POST", path+"/verify", nil, 400), 400, "KNOWLEDGE_ARCHIVED")
	problem("archived article cannot be edited", request(admin, "archived article cannot be edited", http.MethodPatch, path,
		record{"expectedVersion": 2, "title": "Archived edit"}, 400), 400, "KNOWLEDGE_ARCHIVED")
	restored := mutationObject(t, request(admin, "restore article", http.MethodPost, path+"/restore", nil, 200), "data")
	checkDoc("restore article", restored, 2, title2, text2, "custom", 0, false, true)
	checkStoredDoc("persist restore", false, "custom", 2, title2, text2)
	secondRestore := mutationObject(t, request(admin, "repeat restore", "POST", path+"/restore", nil, 200), "data")
	assert("stable restore", secondRestore, record{"archivedAt": nil, "verifiedAt": verified["verifiedAt"]})

	history := request(admin, "list article versions", http.MethodGet, path+"/versions?page=1&pageSize=10", nil, 200)
	meta := mutationObject(t, history, "meta")
	assert("history pagination", meta, record{"page": float64(1), "pageSize": float64(10), "total": float64(2)})
	capture("history pagination", meta, "page", "pageSize", "total")
	versions, ok := history["data"].([]any)
	if !ok || len(versions) != 2 {
		t.Fatal("expected exactly two persisted article versions")
	}
	for i, expected := range []struct {
		title, content string
		note           any
	}{{title2, text2, note}, {title1, text1, nil}} {
		version := 2 - i
		step := "article version " + strconv.Itoa(version)
		entry, ok := versions[i].(record)
		if !ok {
			t.Fatalf("%s: expected a history entry", step)
		}
		if _, hasContent := entry["content"]; hasContent {
			t.Fatalf("%s: history list included full content", step)
		}
		want := record{"docId": docID, "version": float64(version), "title": expected.title, "summary": summary,
			"contentHash": hash(expected.content), "note": expected.note, "file": nil}
		assert(step+" summary", entry, want)
		assert(step+" summary author", mutationObject(t, entry, "author"), record{"id": authorID, "kind": "user"})
		capture(step+" summary", entry, "version", "title", "summary", "contentHash", "note", "file", "source", "proposalId", "runId", "approvedBy")
		view := mutationObject(t, request(admin, step, http.MethodGet, path+"/versions/"+strconv.Itoa(version), nil, 200), "data")
		want["content"] = expected.content
		assert(step+" detail", view, want)
		assert(step+" detail author", mutationObject(t, view, "author"), record{"id": authorID, "kind": "user"})
		capture(step+" detail", view, "version", "title", "summary", "content", "contentHash", "note", "file", "source", "proposalId", "runId", "approvedBy")
		var storedTitle, storedSummary, storedContent, storedHash, storedAuthor string
		var storedNote sql.NullString
		if err := db.QueryRowContext(t.Context(), `SELECT title, summary, content, content_hash, author_id, note
			FROM kb_doc_versions WHERE doc_id=$1 AND version=$2`, docID, version).
			Scan(&storedTitle, &storedSummary, &storedContent, &storedHash, &storedAuthor, &storedNote); err != nil {
			t.Fatalf("%s: could not read persisted article version", step)
		}
		var persistedNote any
		if storedNote.Valid {
			persistedNote = storedNote.String
		}
		assert(step+" persistence", record{"title": storedTitle, "summary": storedSummary, "content": storedContent, "hash": storedHash,
			"author": storedAuthor, "note": persistedNote}, record{"title": expected.title, "summary": summary, "content": expected.content,
			"hash": hash(expected.content), "author": authorID, "note": expected.note})
	}
	var versionCount int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM kb_doc_versions WHERE doc_id=$1`, docID).Scan(&versionCount); err != nil || versionCount != 2 {
		t.Fatal("expected exactly two PostgreSQL versions after rejected updates, archive and restore")
	}
	folderEvent := watch()
	folder := mutationObject(t, request(admin, "create folder", http.MethodPost, "", record{"scope": "default", "kind": "folder", "title": "Archive checklist"}, 201), "data")
	parent := mutationString(t, folder, "id")
	folderEvent(parent)
	renamed := mutationObject(t, request(admin, "rename folder", "PATCH", "/"+parent, record{"expectedVersion": 0, "title": "  Guides  "}, 200), "data")
	assert("folder rename", renamed, record{"title": "Guides", "version": float64(0), "content": ""})
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM kb_doc_versions WHERE doc_id=$1", parent).Scan(&versionCount); err != nil || versionCount != 0 {
		t.Fatal("folder rename created a version")
	}
	child := mutationObject(t, request(admin, "create child", http.MethodPost, "", record{"scope": "default", "parentId": parent, "kind": "article", "title": "Child note", "content": "Body"}, 201), "data")
	leaf := mutationObject(t, request(admin, "read child", http.MethodGet, "/"+mutationString(t, child, "id"), nil, 200), "data")
	trail, ok := leaf["breadcrumbs"].([]any)
	if !ok || len(trail) != 1 || trail[0].(record)["id"] != parent {
		t.Fatal("wrong visible parent")
	}
	capture("child breadcrumb", trail[0].(record), "slug", "title")
	parentView := mutationObject(t, request(admin, "read folder", http.MethodGet, "/"+parent, nil, 200), "data")
	checkReindex("reindex folder", "/"+parent)
	assert("parent count", parentView, record{"kind": "folder", "childCount": float64(1)})
	capture("parent detail", parentView, "childCount", "content", "contentHash", "access")
	if len(treeItems(admin, "manager tree")) != 3 {
		t.Fatal("manager tree omitted entries")
	}
	childPath := "/" + mutationString(t, child, "id")
	chainView := mutationObject(t, request(admin, "read inherited grants", "GET", childPath+"/permissions", nil, 200), "data")
	capture("inherited grants", chainView, "mode", "entries", "inherited")
	problem("verify folder", request(admin, "verify folder", "POST", "/"+parent+"/verify", nil, 400), 400, "INVALID_KIND")
	problem("archive nonempty folder", request(admin, "archive nonempty folder", "POST", "/"+parent+"/archive", nil, 400), 400, "KNOWLEDGE_HAS_CHILDREN")

	parentPath := "/" + parent + "/permissions"
	childID := mutationString(t, child, "id")
	request(admin, "grant parent", "PUT", parentPath, grants("custom", grant(readerID, "read")), 200)
	checkInherited := func(step string) string {
		t.Helper()
		var snapshot string
		err := db.QueryRowContext(t.Context(), `SELECT jsonb_build_array(a.id, s.source_seq, src.revision, count(c.id))::text
 FROM kb_docs p JOIN kb_doc_access a ON a.doc_id=p.id
 JOIN kb_docs d ON d.parent_id=p.id JOIN kb_chunks c ON c.doc_id=d.id
 CROSS JOIN kb_indexing_settings s LEFT JOIN kb_index_sources src ON src.doc_id=d.id
 WHERE p.id=$1 AND d.id=$2 AND a.subject_id=$3 AND a.level='read' AND s.id='global'
 AND p.access_mode='custom' AND d.access_mode='inherit' AND p.acl_key=p.id AND d.acl_key=p.id
 GROUP BY a.id,s.source_seq,src.revision,p.id HAVING bool_and(c.acl_key IS NOT DISTINCT FROM p.id)`, parent, childID, readerID).Scan(&snapshot)
		if err != nil {
			t.Fatalf("%s: missing inherited document or chunk grant: %v", step, err)
		}
		request(reader, step, "GET", childPath, nil, 200)
		return snapshot
	}
	before := checkInherited("inherited access before failure")
	if _, err := db.ExecContext(t.Context(), `ALTER TABLE kb_chunks ADD CONSTRAINT parity_refuse_revoke CHECK (acl_key IS NOT NULL) NOT VALID`); err != nil {
		t.Fatal("could not install chunk failure")
	}
	request(admin, "reject chunk update", "PUT", parentPath, grants("inherit"), 500)
	if _, err := db.ExecContext(t.Context(), `ALTER TABLE kb_chunks DROP CONSTRAINT parity_refuse_revoke`); err != nil {
		t.Fatal("could not remove chunk failure")
	}
	if before != checkInherited("inherited access after failure") {
		t.Fatal("grant identity or index changed after rollback")
	}
	request(admin, "revoke parent", "PUT", parentPath, grants("inherit"), 200)
	request(reader, "child hidden after revoke", "GET", childPath, nil, 404)
	var cleared bool
	if err := db.QueryRowContext(t.Context(), `SELECT p.acl_key IS NULL AND p.access_mode='inherit' AND d.acl_key IS NULL AND NOT EXISTS(SELECT FROM kb_doc_access WHERE doc_id=p.id) AND NOT EXISTS(SELECT FROM kb_chunks WHERE doc_id=d.id AND acl_key IS NOT NULL) FROM kb_docs p JOIN kb_docs d ON d.parent_id=p.id WHERE p.id=$1 AND d.id=$2`, parent, childID).Scan(&cleared); err != nil || !cleared {
		t.Fatal("revoke left a document or chunk grant")
	}
	request(admin, "grant child", http.MethodPut, childPath+"/permissions", record{"mode": "custom", "entries": []record{{"subject": record{"type": "user", "id": readerID}, "level": "read"}}}, 200)
	orphan := treeItems(reader, "hidden parent")
	if len(orphan) != 1 || orphan[0].(record)["id"] != child["id"] || orphan[0].(record)["parentId"] != nil {
		t.Fatal("tree exposed the private parent or dropped its visible child")
	}
	capture("promoted child", orphan[0].(record), "title", "parentId", "access", "childCount")
	hiddenHit := search(reader, "hidden parent search", "Body", "", 1)[0].(record)
	assert("hidden parent search", hiddenHit, record{"folderPath": []any{}, "docId": childID})
	request(admin, "inherit from parent", "PUT", childPath+"/permissions", grants("inherit"), 200)
	request(admin, "grant visible parent", "PUT", parentPath, grants("custom", grant(readerID, "read")), 200)
	checkInherited("before archival")
	request(admin, "archive child", "POST", childPath+"/archive", nil, 200)
	request(admin, "archive parent", "POST", "/"+parent+"/archive", nil, 200)
	rootChild := mutationObject(t, request(admin, "restore underneath archived parent", "POST", childPath+"/restore", nil, 200), "data")
	assert("detached child", rootChild, record{"parentId": nil, "archivedAt": nil, "breadcrumbs": []any{}})
	request(reader, "lost inherited access", "GET", childPath, nil, 404)
	if err := db.QueryRowContext(t.Context(), `SELECT parent_id IS NULL AND acl_key IS NULL AND archived_at IS NULL AND (SELECT bool_and(acl_key IS NULL) FROM kb_chunks WHERE doc_id=$1) FROM kb_docs WHERE id=$1`, childID).Scan(&cleared); err != nil || !cleared {
		t.Fatal("restored child kept archived parent's ACL")
	}
	move := func(step, src string, dest any, status int) record {
		t.Helper()
		return request(admin, step, "POST", src+"/move", record{"parentId": dest}, status)
	}
	problem("archived destination", move("archived destination", childPath, parent, 400), 400, "KNOWLEDGE_ARCHIVED")
	problem("missing destination", move("missing destination", childPath, "missing-parent", 400), 400, "INVALID_PARENT")
	problem("cannot nest under self", move("cannot nest under self", childPath, childID, 400), 400, "KNOWLEDGE_INVALID_MOVE")
	request(admin, "fractional order", "POST", childPath+"/move", record{"parentId": docID, "sortOrder": 0.5}, 400)
	request(admin, "restore folder", "POST", "/"+parent+"/restore", nil, 200)
	move("under folder", childPath, parent, 200)
	checkInherited("moved into granted folder")
	problem("cannot nest under child", move("cannot nest under child", "/"+parent, childID, 400), 400, "KNOWLEDGE_INVALID_MOVE")
	request(reader, "cannot move readable document", "POST", childPath+"/move", record{"parentId": nil}, 403)
	request(admin, "allow editing child", "PUT", childPath+"/permissions", grants("custom", grant(readerID, "edit")), 200)
	problem("hidden target", request(reader, "move under hidden article", "POST", childPath+"/move", record{"parentId": docID}, 400), 400, "INVALID_PARENT")
	request(reader, "read-only target", "POST", childPath+"/move", record{"parentId": parent}, 403)
	request(reader, "root needs edit", "POST", childPath+"/move", record{"parentId": nil}, 403)
	request(reader, "create at unauthorized root", "POST", "", record{"scope": "default", "title": "Denied"}, 403)
	request(reader, "create under read-only folder", "POST", "", record{"scope": "default", "parentId": parent, "title": "Denied"}, 403)
	problem("create under hidden article", request(reader, "create under hidden article", "POST", "", record{"scope": "default", "parentId": docID, "title": "Denied"}, 400), 400, "INVALID_PARENT")
	request(admin, "restore inheritance", "PUT", childPath+"/permissions", grants("inherit"), 200)
	checkInherited("unchanged after denied moves")
	moved := mutationObject(t, request(admin, "under article", "POST", childPath+"/move", record{"parentId": docID, "sortOrder": -4}, 200), "data")
	assert("under article", moved, record{"parentId": docID, "sortOrder": float64(-4), "version": float64(1)})
	request(reader, "moved away from reader", "GET", childPath, nil, 404)

	unchanged := mutationObject(t, move("retain sibling order", childPath, docID, 200), "data")
	assert("retain sibling order", unchanged, record{"sortOrder": float64(-4)})
	if err := db.QueryRowContext(t.Context(), `SELECT d.parent_id=$2 AND d.sort_order=-4 AND d.acl_key=$2 AND bool_and(c.acl_key=$2) FROM kb_docs d JOIN kb_chunks c ON c.doc_id=d.id WHERE d.id=$1 GROUP BY d.id`, childID, docID).Scan(&cleared); err != nil || !cleared {
		t.Fatal("move did not update inherited keys or order")
	}
	move("level three", "/"+parent, childID, 200)
	newFolder := func(title string) string {
		t.Helper()
		return mutationString(t, mutationObject(t, request(admin, title, "POST", "", record{"scope": "default", "kind": "folder", "title": title}, 201), "data"), "id")
	}
	leafID := newFolder("Fourth level")
	move("level four", "/"+leafID, parent, 200)
	extra := newFolder("Depth check")
	problem("level five", move("level five", "/"+extra, leafID, 400), 400, "KNOWLEDGE_DEPTH_EXCEEDED")
	problem("create at level five", request(admin, "create at level five", "POST", "", record{"scope": "default", "parentId": leafID, "title": "Too deep"}, 400), 400, "KNOWLEDGE_DEPTH_EXCEEDED")
	problem("excess subtree height", move("excess subtree height", path, extra, 400), 400, "KNOWLEDGE_DEPTH_EXCEEDED")
	last := mutationObject(t, move("return subtree to root", childPath, nil, 200), "data")
	assert("root after move", last, record{"parentId": nil})
	capture("next sibling", last, "sortOrder", "accessMode", "childCount", "version")
	richText := "# Packing\n\nFirst paragraph.\n\n## 清单\n\nUse 𠮷.\n\n~~~md\n# Inside code\n~~~"
	rich := mutationObject(t, request(admin, "nested headings", "PATCH", path, record{"expectedVersion": 2, "content": strings.ReplaceAll(richText, "\n", "\r\n"), "note": "  Markdown  "}, 200), "data")
	assert("nested headings", rich, record{"version": float64(3), "content": richText, "contentHash": hash(richText)})
	var sections string
	if err := db.QueryRowContext(t.Context(), `SELECT jsonb_agg(jsonb_build_array(ordinal,heading_path,anchor,line_start,line_end,text,char_count,hash) ORDER BY ordinal)::text FROM kb_chunks WHERE doc_id=$1 HAVING count(*)=2 AND bool_and(version=3 AND acl_key=$1)`, docID).Scan(&sections); err != nil {
		t.Fatal("invalid persisted Markdown sections")
	}
	results["Markdown sections"] = record{"sections": sections}
	unicodeHit := search(admin, "unicode section", "𠮷", "&scope=default", 1)[0].(record)
	capture("unicode section", unicodeHit, "version", "headingPath", "anchor", "lines", "excerpt", "providers")
	problem("duplicate explicit slug", request(admin, "duplicate explicit slug", "POST", "", record{"scope": "default", "title": "Another", "slug": slug}, 409), 409, "KNOWLEDGE_SLUG_TAKEN")
	for i, wantSlug := range []string{"cafe", "cafe-2"} {
		step := "automatic slug " + strconv.Itoa(i)
		entry := mutationObject(t, request(admin, step, "POST", "", record{"scope": "default", "parentId": docID, "title": " Café ", "summary": " Brief ", "content": "First\r\nSecond"}, 201), "data")
		assert(step, entry, record{"parentId": docID, "title": "Café", "slug": wantSlug, "summary": "Brief", "content": "First\nSecond", "version": float64(1)})
		capture(step, entry, "slug", "sortOrder", "accessMode", "contentHash", "access")
		if err := db.QueryRowContext(t.Context(), `SELECT d.acl_key=$2 AND d.created_by_id=$3 AND c.acl_key=$2 AND c.version=1 FROM kb_docs d JOIN kb_chunks c ON c.doc_id=d.id WHERE d.id=$1`, entry["id"], docID, authorID).Scan(&saved); err != nil || !saved {
			t.Fatal("created article did not inherit parent access")
		}
	}
	awaitChunking := func(step string, want any, count int) {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for {
			var n int
			var running bool
			var retained bool
			err := db.QueryRowContext(t.Context(), `SELECT COALESCE((s.settings::jsonb->>'rechunk')::boolean,false),count(c.id),bool_and(c.version=3 AND c.acl_key=$1) FROM kb_spaces s JOIN kb_chunks c ON s.id=c.space_id WHERE s.id=$2 AND c.doc_id=$1 GROUP BY s.id`, docID, spaceID).Scan(&running, &n, &retained)
			if err != nil {
				t.Fatal("cannot query rechunking progress")
			}
			if !running {
				if n != count || !retained {
					t.Fatalf("%s: wrong section count or ownership, got %d sections", step, n)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: rechunking not completed", step)
			}
			select {
			case <-t.Context().Done():
				t.Fatal(t.Context().Err())
			case <-time.After(30 * time.Millisecond):
			}
		}
		got := chunkGet(admin, step)
		assert(step, got, record{"override": want, "canManage": true, "rechunking": false})
		results[step] = got
	}
	small := shape(1, 200, 200)
	chunkSet(admin, "cut by first heading", small, 200)
	awaitChunking("first heading settings", small, 1)
	unchangedChunks := revisionState()
	chunkSet(admin, "unchanged settings", small, 200)
	awaitChunking("unchanged sections", small, 1)
	if unchangedChunks != revisionState() {
		t.Fatal("unchanged settings replaced sections or advanced the index")
	}
	large := shape(3, 8000, 8000)
	chunkSet(admin, "allow deepest headings", large, 200)
	awaitChunking("deepest headings", large, 2)
	offerPath := func(client testApp, step string, input record) string {
		t.Helper()
		return "/" + mutationString(t, mutationObject(t, offer(client, step, input, 201), "data"), "id")
	}
	approve := func(step, proposalPath string, input record) record {
		t.Helper()
		return mutationObject(t, proposal(admin, step, "POST", proposalPath+"/accept", input, 200), "data")
	}
	reviewFolder := newFolder("Review folder")
	request(admin, "grant proposal under folder", "PUT", "/"+reviewFolder+"/permissions", grants("custom", grant(readerID, "propose")), 200)
	reviewPath := offerPath(reader, "suggest guide", record{"scope": "default", "parentId": reviewFolder, "kind": "create", "title": "Dispatch guide", "content": "Original instructions", "reason": "New instructions"})
	request(admin, "archive proposed parent", "POST", "/"+reviewFolder+"/archive", nil, 200)
	request(admin, "claim suggested slug", "POST", "", record{"scope": "default", "title": "Dispatch guide", "content": "Other instructions"}, 201)
	applied := approve("accept at root", reviewPath, record{"comment": "  Checked  "})
	reviewID := mutationString(t, applied, "docId")
	assert("root fallback", applied, record{"status": "accepted", "docSlug": "dispatch-guide-2", "comment": "Checked The proposed parent document is no longer available; the document was filed at the root.", "appliedVersion": float64(1), "currentContent": "Original instructions", "canDecide": false})
	capture("root fallback", applied, "docSlug", "docTitle", "status", "comment", "appliedVersion", "baseContent", "currentContent")
	var provenance bool
	if err := db.QueryRowContext(t.Context(), `SELECT d.parent_id IS NULL AND d.created_by_id=$2 AND d.updated_by_id=$3 AND v.author_id=$3 AND v.approved_by_id=$2 AND v.proposal_id=$4 AND v.note='Checked' FROM kb_docs d JOIN kb_doc_versions v ON v.doc_id=d.id WHERE d.id=$1 AND v.version=1`, reviewID, authorID, readerID, reviewPath[1:]).Scan(&provenance); err != nil || !provenance {
		t.Fatal("incorrect proposal authorship or parent")
	}

	problem("accept twice", proposal(admin, "accept twice", "POST", reviewPath+"/accept", record{}, 400), 400, "KNOWLEDGE_PROPOSAL_DECIDED")
	changePath := offerPath(admin, "propose new instructions", record{"kind": "update", "docId": reviewID, "content": "Final instructions", "reason": "Clarification"})
	request(admin, "edit before approval", "PATCH", "/"+reviewID, record{"expectedVersion": 1, "content": "Interim instructions"}, 200)
	updatedOffer := approve("accept stale with consent", changePath, record{"confirmStale": true, "comment": "Ready"})
	assert("confirmed stale", updatedOffer, record{"currentVersion": float64(3), "appliedVersion": float64(3), "stale": false, "baseContent": "Original instructions", "currentContent": "Final instructions"})
	capture("confirmed stale", updatedOffer, "currentVersion", "appliedVersion", "baseVersion", "stale", "baseContent", "currentContent")
	verifyApproved := offerPath(admin, "propose verification", record{"kind": "verify", "docId": reviewID, "reason": "Verify instructions"})
	assert("approved verification", approve("approve verification", verifyApproved, record{}), record{"appliedVersion": float64(3), "status": "accepted"})
	if err := db.QueryRowContext(t.Context(), `SELECT d.verified_at IS NOT NULL AND d.verified_by_id=$2 AND d.current_version=3 AND (SELECT count(*) FROM kb_doc_versions WHERE doc_id=d.id)=3 AND (SELECT count(*) FROM kb_chunks WHERE doc_id=d.id AND version=3 AND text='Final instructions')=1 FROM kb_docs d WHERE d.id=$1`, reviewID, authorID).Scan(&provenance); err != nil || !provenance {
		t.Fatal("verification changed versions or chunks")
	}
	identicalPath := offerPath(admin, "propose equivalent content", record{"kind": "update", "docId": reviewID, "content": "Final instructions", "reason": "Recheck"})
	assert("equivalent approval", approve("approve equivalent", identicalPath, record{}), record{"appliedVersion": float64(3), "status": "accepted"})
	upload := func(step, route, name, media string, data []byte, fields map[string]string) record {
		t.Helper()
		res := multipartFieldsRequest(t, admin, "knowledge/"+route, name, media, data, fields)
		defer res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatalf("%s: upload HTTP %d", step, res.StatusCode)
		}
		var response record
		if json.NewDecoder(res.Body).Decode(&response) != nil {
			t.Fatalf("%s: invalid upload reply", step)
		}
		return mutationObject(t, response, "data")
	}
	fetchFile := func(client testApp, step, route string, expected []byte, media, disposition string) {
		t.Helper()
		res, err := client.client.Get(client.url + "/main/api/knowledge/" + route)
		if err != nil {
			t.Fatalf("%s: download failed", step)
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatalf("%s: download HTTP %d", step, res.StatusCode)
		}
		got, err := io.ReadAll(io.LimitReader(res.Body, int64(len(expected))+1))
		if err != nil || !bytes.Equal(got, expected) {
			t.Fatalf("%s: incorrect file bytes", step)
		}
		headers := record{}
		for _, key := range []string{"Content-Type", "Content-Disposition", "Content-Length", "Content-Security-Policy", "Cache-Control", "X-Content-Type-Options"} {
			headers[key] = res.Header.Get(key)
		}
		assert(step, headers, record{"Content-Type": media, "Content-Length": strconv.Itoa(len(expected)), "Content-Security-Policy": "sandbox; default-src 'none'", "Cache-Control": "private, no-store", "X-Content-Type-Options": "nosniff"})
		if !strings.HasPrefix(res.Header.Get("Content-Disposition"), disposition+"; filename=") || !strings.Contains(res.Header.Get("Content-Disposition"), "filename*=UTF-8''") {
			t.Fatalf("%s: incorrect disposition", step)
		}
		results[step] = headers
	}
	firstBlob := bytes.Repeat([]byte{0, 1, 255, 128}, (17<<20)/4)
	fileEntry := upload("upload diagram", "docs/upload", "验收 (A)'*.png", "image/png", firstBlob, map[string]string{"scope": "default", "title": "Dispatch diagram"})
	fileDoc := "/" + mutationString(t, fileEntry, "id")
	fileRoute := "docs" + fileDoc + "/file"
	fetchFile(admin, "large diagram", fileRoute, firstBlob, "image/png", "inline")
	request(reader, "deny file access", "GET", fileDoc+"/file", nil, 404)
	request(admin, "grant file access", "PUT", fileDoc+"/permissions", grants("custom", grant(readerID, "read")), 200)
	nextBlob := []byte("<svg xmlns='http://www.w3.org/2000/svg'/>")
	upload("replace diagram", "docs"+fileDoc+"/replaceFile", "updated.svg", "image/svg+xml", nextBlob, map[string]string{"expectedVersion": "1"})
	fetchFile(reader, "safe attachment", fileRoute, nextBlob, "image/svg+xml", "attachment")
	fetchFile(reader, "previous diagram", fileRoute+"?version=1&download=true", firstBlob, "image/png", "attachment")
	request(admin, "revoke file access", "PUT", fileDoc+"/permissions", grants("custom"), 200)
	request(reader, "deny past version", "GET", fileDoc+"/file?version=1", nil, 404)
	request(admin, "unknown version", "GET", fileDoc+"/file?version=3", nil, 404)
	request(admin, "invalid version", "GET", fileDoc+"/file?version=0", nil, 400)
	request(admin, "article without file", "GET", path+"/file", nil, 404)
	failedUpload := func(step, route string, fields map[string]string, status int, reason string) {
		t.Helper()
		res := multipartFieldsRequest(t, admin, "knowledge/"+route, "rollback.png", "image/png", firstBlob[:64], fields)
		defer res.Body.Close()
		var reply record
		if res.StatusCode != status || json.NewDecoder(res.Body).Decode(&reply) != nil {
			t.Fatalf("%s: upload HTTP %d", step, res.StatusCode)
		}
		if reason != "" {
			assert(step, mutationObject(t, reply, "error"), record{"reason": reason})
		}
		var count int
		if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM kb_files WHERE filename='rollback.png'").Scan(&count); err != nil || count != 0 {
			t.Fatalf("%s: unexpected file left behind", step)
		}
	}
	replaceRoute := "docs" + fileDoc + "/replaceFile"
	failedUpload("stale file", replaceRoute, map[string]string{"expectedVersion": "1"}, 409, "KNOWLEDGE_VERSION_CONFLICT")
	failedUpload("invalid file fields", replaceRoute, map[string]string{"expectedVersion": "0"}, 400, "INVALID_INPUT")
	failedUpload("claim existing slug", "docs/upload", map[string]string{"scope": "default", "slug": "offline-packing-guide"}, 409, "KNOWLEDGE_SLUG_TAKEN")
	failedUpload("article replacement", "docs"+path+"/replaceFile", nil, 400, "INVALID_KIND")
	if _, err := db.ExecContext(t.Context(), "ALTER TABLE kb_doc_versions ADD CONSTRAINT parity_no_png CHECK (file_id IS NULL) NOT VALID"); err != nil {
		t.Fatal("cannot inject version failure")
	}
	failedUpload("version failure", replaceRoute, nil, 500, "")
	if _, err := db.ExecContext(t.Context(), "ALTER TABLE kb_doc_versions DROP CONSTRAINT parity_no_png"); err != nil {
		t.Fatal("cannot clear version failure")
	}
	fetchFile(admin, "version after failed replace", fileRoute, nextBlob, "image/svg+xml", "attachment")
	repeated := upload("identical replacement", replaceRoute, "updated.svg", "image/svg+xml", nextBlob, map[string]string{"note": "  new edition  "})
	assert("replacement version", repeated, record{"version": float64(3), "kind": "file"})
	var validUpload bool
	if err := db.QueryRowContext(t.Context(), `SELECT (SELECT count(DISTINCT file_id) FROM kb_doc_versions WHERE doc_id=$1)=3 AND EXISTS(SELECT 1 FROM kb_doc_versions WHERE doc_id=$1 AND version=3 AND note='new edition')`, fileDoc[1:]).Scan(&validUpload); err != nil || !validUpload {
		t.Fatal("replacement did not preserve versions")
	}
	offerBlob := func(title string) string {
		t.Helper()
		offered := upload(title, "proposals/upload", "sample.png", "image/png", firstBlob[:128], map[string]string{"scope": "default", "kind": "create", "title": title, "reason": "File review"})
		return "/" + mutationString(t, offered, "id")
	}
	rejectFile := offerBlob("Rejected diagram")
	proposal(reader, "deny proposal file", "GET", rejectFile+"/file", nil, 404)
	blockDecision(true)
	proposal(admin, "reject file rollback", "POST", rejectFile+"/reject", record{}, 500)
	blockDecision(false)
	fetchFile(admin, "file after rollback", "proposals"+rejectFile+"/file", firstBlob[:128], "image/png", "inline")
	fileRejected := mutationObject(t, proposal(admin, "reject diagram", "POST", rejectFile+"/reject", record{}, 200), "data")
	assert("rejected attachment", fileRejected, record{"file": nil})
	proposal(admin, "discarded attachment", "GET", rejectFile+"/file", nil, 404)
	withdrawFile := offerBlob("Withdrawn diagram")
	fileWithdrawn := mutationObject(t, proposal(admin, "withdraw diagram", "POST", withdrawFile+"/withdraw", nil, 200), "data")
	assert("withdrawn attachment", fileWithdrawn, record{"file": nil})
	proposal(admin, "withdrawn bytes", "GET", withdrawFile+"/file", nil, 404)
	var leftovers int
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM kb_files WHERE filename='sample.png'").Scan(&leftovers); err != nil || leftovers != 0 {
		t.Fatal("discarded file metadata remains")
	}
	keepFile := offerBlob("Accepted diagram")
	approvedFile := approve("accept diagram", keepFile, record{})
	fetchFile(admin, "accepted attachment", "proposals"+keepFile+"/file?download=true", firstBlob[:128], "image/png", "attachment")
	fetchFile(admin, "published diagram", "docs/"+mutationString(t, approvedFile, "docId")+"/file", firstBlob[:128], "image/png", "inline")
	parsedUpload := upload("upload readable text", "docs/upload", "instructions.txt", "text/plain", []byte("Polar travel"), map[string]string{"scope": "default"})
	assert("filename default", parsedUpload, record{"title": "instructions.txt", "version": float64(1)})
	waitForKnowledgeState(t, db, "parse upload", `SELECT EXISTS(SELECT 1 FROM kb_docs d JOIN kb_doc_versions v ON v.doc_id=d.id JOIN kb_chunks c ON c.doc_id=d.id WHERE d.title='instructions.txt' AND v.parse_status='ready' AND v.content='Polar travel' AND c.text='Polar travel' AND c.version=d.current_version)`)
	fileUpdate := upload("propose replacement", "proposals/upload", "replacement.png", "image/png", firstBlob[:64], map[string]string{"kind": "update", "reason": "Update drawing", "docId": fileDoc[1:], "baseVersion": "3"})
	fileDecision := approve("approve replacement", "/"+mutationString(t, fileUpdate, "id"), record{})
	assert("approved replacement", fileDecision, record{"status": "accepted", "appliedVersion": float64(4)})
	fetchFile(admin, "approved file bytes", fileRoute, firstBlob[:64], "image/png", "inline")
	textID := mutationString(t, parsedUpload, "id")
	textPath := "/" + textID
	retryText := textPath + "/reparse"
	problem("no retry when ready", request(admin, "no retry when ready", "POST", retryText, record{}, 400), 400, "KNOWLEDGE_NOT_FAILED")
	problem("retry missing file", request(admin, "retry missing file", "POST", retryText, record{"version": 4}, 404), 404, "FILE_NOT_FOUND")
	request(reader, "private retry", "POST", retryText, record{}, 404)
	markFailed := func() {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), "UPDATE kb_doc_versions SET parse_status='failed',parse_error='interrupted',content='' WHERE doc_id=$1 AND version=1", textID); err != nil {
			t.Fatal("cannot mark failed version")
		}
	}
	markFailed()
	if _, err := db.ExecContext(t.Context(), "ALTER TABLE kb_doc_versions ADD CONSTRAINT parity_retry CHECK (parse_status <> 'parsing') NOT VALID"); err != nil {
		t.Fatal("cannot inject retry failure")
	}
	request(admin, "retry rollback", "POST", retryText, record{}, 500)
	if _, err := db.ExecContext(t.Context(), "ALTER TABLE kb_doc_versions DROP CONSTRAINT parity_retry"); err != nil {
		t.Fatal("cannot clear retry failure")
	}
	request(admin, "retry current", "POST", retryText, record{}, 200)
	waitForKnowledgeState(t, db, "current retry", `SELECT EXISTS(SELECT 1 FROM kb_docs d JOIN kb_doc_versions v ON v.doc_id=d.id JOIN kb_chunks c ON c.doc_id=d.id WHERE d.title='instructions.txt' AND v.parse_status='ready' AND v.content='Polar travel' AND c.text='Polar travel' AND c.version=d.current_version)`)
	upload("replace extracted document", "docs"+textPath+"/replaceFile", "second.txt", "text/plain", []byte("Arctic road"), nil)
	waitForKnowledgeState(t, db, "new text indexed", `SELECT EXISTS(SELECT 1 FROM kb_docs d JOIN kb_chunks c ON c.doc_id=d.id WHERE d.title='instructions.txt' AND c.version=2 AND c.text='Arctic road')`)
	activeIndex := func() string {
		t.Helper()
		var snapshot string
		if err := db.QueryRowContext(t.Context(), `SELECT jsonb_build_array(c.id,c.version,c.hash,c.text,s.revision,d.current_version)::text FROM kb_chunks c JOIN kb_docs d ON d.id=c.doc_id LEFT JOIN kb_index_sources s ON s.doc_id=c.doc_id WHERE c.doc_id=$1`, textID).Scan(&snapshot); err != nil {
			t.Fatal("cannot read indexed version")
		}
		return snapshot
	}
	beforeRetry := activeIndex()
	markFailed()
	request(admin, "retry history", "POST", retryText, record{"version": 1}, 200)
	waitForKnowledgeState(t, db, "retry old version", `SELECT EXISTS(SELECT 1 FROM kb_docs d JOIN kb_doc_versions v ON v.doc_id=d.id WHERE d.title='instructions.txt' AND d.current_version=2 AND v.version=1 AND v.parse_status='ready' AND v.content='Polar travel' AND v.parse_error IS NULL)`)
	if activeIndex() != beforeRetry {
		t.Fatal("retrying a historical file changed current chunks or index revision")
	}
	type uploadPass struct{ id, bearer string }
	issuePass := func(owner string, body record, ttl time.Duration) uploadPass {
		t.Helper()
		pass := uploadPass{uuid.NewString(), uuid.NewString()}
		payload, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(), `INSERT INTO kb_upload_tickets (id,token_hash,user_id,request,expires_at,created_at) VALUES ($1,$2,$3,$4,$5,$6)`, pass.id, hash(pass.bearer), owner, string(payload), time.Now().Add(ttl), time.Now()); err != nil {
			t.Fatal("could not seed signed upload ticket")
		}
		return pass
	}
	type redemption struct {
		status int
		reply  record
	}
	exchange := func(pass uploadPass) redemption {
		req, err := http.NewRequestWithContext(t.Context(), "POST", admin.url+"/main/api/knowledge/tickets/"+pass.id+"/redeem", bytes.NewReader(firstBlob[:128]))
		if err != nil {
			return redemption{}
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("Content-Disposition", "attachment; filename=plain.png; filename*=UTF-8''%E7%8C%AB.png")
		if pass.bearer != "" {
			req.Header.Set("Authorization", "Bearer "+pass.bearer)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return redemption{}
		}
		defer res.Body.Close()
		var reply record
		if json.NewDecoder(res.Body).Decode(&reply) != nil {
			return redemption{status: res.StatusCode}
		}
		return redemption{res.StatusCode, reply}
	}
	redeem := func(step string, pass uploadPass, status int, reason string) record {
		t.Helper()
		res := exchange(pass)
		if res.status != status {
			t.Fatalf("%s: got HTTP %d, expected %d", step, res.status, status)
		}
		if reason != "" {
			assert(step, mutationObject(t, res.reply, "error"), record{"reason": reason})
		}
		return res.reply
	}
	ticketSource := record{"kind": "ticket", "id": "shipping", "title": "Shipping review", "url": "/tickets/shipping"}
	ticketBody := record{"kind": "create", "space": record{"scope": "default", "scopeId": ""}, "reason": "Labels", "title": "Parcel label", "filename": "bound.png", "source": ticketSource}
	pass := issuePass(authorID, ticketBody, time.Hour)
	redeem("missing ticket bearer", uploadPass{pass.id, ""}, 401, "INVALID_TICKET")
	redeem("wrong ticket bearer", uploadPass{pass.id, uuid.NewString()}, 401, "INVALID_TICKET")
	redeem("expired upload ticket", issuePass(authorID, ticketBody, -time.Minute), 401, "INVALID_TICKET")
	redeem("unknown upload ticket", uploadPass{uuid.NewString(), pass.bearer}, 401, "INVALID_TICKET")
	ticketOffer := mutationObject(t, redeem("upload by ticket", pass, 200, ""), "data")
	assert("authorized ticket", mutationObject(t, ticketOffer, "authorizedBy"), record{"id": authorID, "kind": "user"})
	assert("signed name", mutationObject(t, ticketOffer, "file"), record{"filename": "bound.png", "size": float64(128)})
	assert("ticket metadata", ticketOffer, record{"status": "pending", "source": ticketSource, "title": "Parcel label"})
	capture("signed ticket", ticketOffer, "status", "title", "reason", "source", "kind", "slug")
	fetchFile(admin, "ticket bytes", "proposals/"+mutationString(t, ticketOffer, "id")+"/file", firstBlob[:128], "image/png", "inline")
	redeem("spent ticket", pass, 401, "INVALID_TICKET")
	duplicatePass := issuePass(authorID, ticketBody, time.Hour)
	redeem("same source duplicate", duplicatePass, 409, "KNOWLEDGE_PROPOSAL_PENDING")
	redeem("spent despite conflict", duplicatePass, 401, "INVALID_TICKET")
	revokedPass := issuePass(readerID, ticketBody, time.Hour)
	redeem("no proposal grant", revokedPass, 403, "FORBIDDEN")
	redeem("spent despite revoked grant", revokedPass, 401, "INVALID_TICKET")
	raceBody := maps.Clone(ticketBody)
	delete(raceBody, "filename")
	raceBody["title"] = "Concurrent redemption"
	racePass := issuePass(authorID, raceBody, time.Hour)
	claims := make(chan redemption, 2)
	for range 2 {
		go func() { claims <- exchange(racePass) }()
	}
	won, lost := <-claims, <-claims
	if won.status == 401 {
		won, lost = lost, won
	}
	if won.status != 200 || lost.status != 401 {
		t.Fatalf("ticket race HTTP %d / %d", won.status, lost.status)
	}
	assert("race loser", mutationObject(t, lost.reply, "error"), record{"reason": "INVALID_TICKET"})
	assert("extended filename", mutationObject(t, mutationObject(t, won.reply, "data"), "file"), record{"filename": "猫.png"})
	var claimedOnce bool
	if err := db.QueryRowContext(t.Context(), `SELECT count(*)=1 FROM kb_proposals WHERE title='Concurrent redemption'`).Scan(&claimedOnce); err != nil || !claimedOnce {
		t.Fatal("ticket consumed more than once")
	}
	failedBody := maps.Clone(ticketBody)
	failedBody["title"] = "Failed redemption"
	failedBody["filename"] = "failed-redemption.png"
	failedPass := issuePass(authorID, failedBody, time.Hour)
	if _, err := db.ExecContext(t.Context(), "ALTER TABLE kb_proposals ADD CONSTRAINT parity_redeem_write CHECK (title <> 'Failed redemption') NOT VALID"); err != nil {
		t.Fatal("could not inject ticket failure")
	}
	redeem("failed proposal after claim", failedPass, 500, "")
	if _, err := db.ExecContext(t.Context(), "ALTER TABLE kb_proposals DROP CONSTRAINT parity_redeem_write"); err != nil {
		t.Fatal("could not remove ticket failure")
	}
	redeem("spent despite rollback", failedPass, 401, "INVALID_TICKET")
	if err := db.QueryRowContext(t.Context(), `SELECT used_at IS NOT NULL AND NOT EXISTS(SELECT 1 FROM kb_files WHERE filename='failed-redemption.png') AND NOT EXISTS(SELECT 1 FROM kb_proposals WHERE title='Failed redemption') FROM kb_upload_tickets WHERE id=$1`, failedPass.id).Scan(&claimedOnce); err != nil || !claimedOnce {
		t.Fatal("failed redemption leaked attachment or restored ticket")
	}
	restoredSections := revisionState()
	chunkSet(admin, "use default settings", nil, 200)
	awaitChunking("restored settings", nil, 2)
	if restoredSections != revisionState() {
		t.Fatal("equivalent sections were rewritten after reset")
	}
	for _, stmt := range []string{
		"CREATE SEQUENCE parity_rechunk_attempt",
		`CREATE FUNCTION reject_rechunk() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  PERFORM nextval('parity_rechunk_attempt');
  RAISE EXCEPTION 'reject rechunk';
END; $$`,
		`CREATE TRIGGER reject_rechunk BEFORE INSERT ON kb_chunks FOR EACH ROW WHEN (NEW.version=3) EXECUTE FUNCTION reject_rechunk()`,
	} {
		if _, err := db.ExecContext(t.Context(), stmt); err != nil {
			t.Fatal("cannot install rechunk failure")
		}
	}
	chunkSet(admin, "save settings before interruption", small, 200)
	waitForKnowledgeState(t, db, "failed re-cut", `SELECT is_called FROM parity_rechunk_attempt`)
	if revisionState() != restoredSections {
		t.Fatal("failed rechunk replaced a version, section or index")
	}
	return results
}

func waitForKnowledgeState(t *testing.T, db *sql.DB, step, query string, args ...any) {
	t.Helper()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(30 * time.Millisecond)
	defer poll.Stop()
	for {
		var ready bool
		if err := db.QueryRowContext(t.Context(), query, args...).Scan(&ready); err != nil {
			t.Fatalf("%s: could not read database state", step)
		}
		if ready {
			return
		}
		select {
		case <-poll.C:
		case <-deadline.C:
			t.Fatalf("%s: timed out", step)
		case <-t.Context().Done():
			t.Fatal(t.Context().Err())
		}
	}
}

func exerciseRechunkRestart(t *testing.T, db *sql.DB, password string, start func(*testing.T) testApp) record {
	t.Helper()
	var pending bool
	if err := db.QueryRowContext(t.Context(), `SELECT (s.settings::jsonb->>'rechunk')::boolean AND count(*)=2 AND bool_and(c.version=d.current_version AND c.acl_key=d.id) FROM kb_spaces s JOIN kb_docs d ON s.id=d.space_id JOIN kb_chunks c ON c.doc_id=d.id WHERE d.slug='offline-packing-guide' GROUP BY s.id`).Scan(&pending); err != nil || !pending {
		t.Fatal("interrupted rechunk did not preserve its durable mark and both original sections")
	}
	if _, err := db.ExecContext(t.Context(), "DROP TRIGGER reject_rechunk ON kb_chunks"); err != nil {
		t.Fatal("could not remove injected failure")
	}
	app := start(t)
	waitForKnowledgeState(t, db, "resume pending rechunk", `SELECT NOT COALESCE((s.settings::jsonb->>'rechunk')::boolean,false) AND count(*)=1 AND bool_and(c.version=3 AND d.current_version=3 AND c.acl_key=d.id AND c.ordinal=0 AND c.text LIKE '%清单%') FROM kb_spaces s JOIN kb_docs d ON s.id=d.space_id JOIN kb_chunks c ON c.doc_id=d.id WHERE d.slug='offline-packing-guide' GROUP BY s.id`)
	knowledgeLogin(t, app, "parityroot", password)
	return mutationObject(t, mutationRequest(t, app, "resumed settings", "GET", "knowledge/chunking?scope=default", nil, "", "", 200), "data")
}
