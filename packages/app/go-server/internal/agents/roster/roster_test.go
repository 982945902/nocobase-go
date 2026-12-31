package roster

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/stockdb"
)

func rosterDB(t *testing.T, pg bool) *sql.DB {
	t.Helper()
	open := func(cfg config.Database) *sql.DB {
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
	if !pg {
		db := open(config.Database{Dialect: "sqlite", Filename: filepath.Join(t.TempDir(), "roster.sqlite")})
		if _, err := stockdb.Install(t.Context(), db); err != nil {
			t.Fatal(err)
		}
		return db
	}
	socket := os.Getenv("NB_DATABASE_TEST_PG_HOST")
	if socket == "" {
		t.Skip("requires isolated PostgreSQL")
	}
	cfg := config.Database{Dialect: "postgres", Host: socket, Port: 5432, Username: os.Getenv("NB_DATABASE_TEST_PG_USERNAME"), Database: "postgres"}
	admin := open(cfg)
	cfg.Database = "roster_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+cfg.Database+" TEMPLATE nocobase_reference"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.ExecContext(context.Background(), "DROP DATABASE "+cfg.Database); err != nil {
			t.Error(err)
		}
	})
	return open(cfg)
}

func TestRosterRoutes(t *testing.T) {
	for _, backend := range []string{"SQLite", "PostgreSQL"} {
		t.Run(backend, func(t *testing.T) { testRosterRoutes(t, rosterDB(t, backend == "PostgreSQL")) })
	}
}

func testRosterRoutes(t *testing.T, db *sql.DB) {
	ctx := t.Context()
	var stamp any = nowText()
	if database.IsPostgres(db) {
		stamp = time.Now().UTC()
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO "user"(id,name,email,created_at,updated_at) VALUES ('r-admin','Roster Admin','roster-admin@example.invalid',?,?),('r-member','Roster Member','roster-member@example.invalid',?,?)`, stamp, stamp, stamp, stamp)
	exec(`INSERT INTO authorization_permission_sets(id,key,title,grants,created_at,updated_at) VALUES ('r-root','root','Root','[]',?,?) ON CONFLICT(key) DO NOTHING`, stamp, stamp)
	exec(`INSERT INTO authorization_permission_set_assignments(id,subject_type,subject_id,permission_set_key,created_at,updated_at) VALUES ('r-root-assignment','user','r-admin','root',?,?)`, stamp, stamp)
	az := authorization.New(db)
	for _, check := range []authorization.Check{authorization.ActionAccess("agents.agents", "read"), authorization.ActionAccess("agents.agents", "manage"), authorization.ActionAccess("agents.prices", "read"), authorization.ActionAccess("example.widgets", "view")} {
		if err := az.Register(check, authorization.ActionOptions{AgentDefault: check.Resource.ID == "example.widgets"}); err != nil {
			t.Fatal(err)
		}
	}
	principal := func(r *http.Request) (authorization.Principal, error) {
		if r.Header.Get("X-Scoped") != "" {
			return authorization.Principal{}, apierror.New(apierror.Options{Status: apierror.PermissionDenied, Reason: "SCOPED_KEY_FORBIDDEN", Domain: "authentication", Message: "Scoped key forbidden"})
		}
		return authorization.Principal{Type: authorization.UserPrincipal, ID: r.Header.Get("X-Person")}, nil
	}
	h := &host.Host{DB: db, Authz: az, Principal: principal, Permissions: func(r *http.Request) (*authorization.Permissions, error) {
		return az.Resolve(r.Context(), authorization.Principal{Type: authorization.UserPrincipal, ID: r.Header.Get("X-Person")})
	}}
	mux := http.NewServeMux()
	if err := Register(mux, h); err != nil {
		t.Fatal(err)
	}
	request := func(method, path, body, person string, scoped bool, want int) map[string]any {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("X-Person", person)
		if scoped {
			req.Header.Set("X-Scoped", "yes")
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s = %d, want %d: %s", method, path, rec.Code, want, rec.Body.String())
		}
		var reply map[string]any
		if rec.Body.Len() > 0 {
			if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
				t.Fatal(err)
			}
		}
		return reply
	}
	request("GET", "/api/agents", "", "r-member", true, 403)
	request("GET", "/api/settings/agents", "", "r-member", false, 403)
	request("GET", "/api/agents/actions", "", "r-admin", true, 200)
	response := request("POST", "/api/agents/runnerAgents", `{"tool":"codex","model":"gpt-5.4","description":"Coding helper"}`, "r-admin", true, 201)
	data := response["data"].(map[string]any)
	if data["actionScope"] != "caller_business" || jsonValue(data["actions"]) != `["example.widgets/view"]` {
		t.Fatal("missing registered default on new runner agent")
	}
	id := data["id"].(string)
	if id != RunnerAgentID("codex", "gpt-5.4") || data["revision"] != float64(1) {
		t.Fatalf("unexpected coding agent: %v", data)
	}
	path := "/api/agents/" + id
	exec(`UPDATE ag_agents SET last_reported_at=NULL WHERE id=?`, id)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := SyncRunner(ctx, tx, []map[string]any{{"kind": "codex", "authenticated": true, "status": "ready", "models": []any{map[string]any{"id": "gpt-5.4-latest"}}}}); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	available := request("GET", "/api/agents/available", "", "r-member", false, 200)
	if !strings.Contains(jsonValue(available["data"]), id) {
		t.Fatalf("reported agent did not become available: %v", available)
	}
	exec(`INSERT INTO ag_runners(id,name,hostname,os,arch,version,protocol_version,trust,owner_user_id,status,tools,policy,quota_usage,quota_limits,created_at,updated_at) VALUES ('roster-runner','Private laptop','laptop','darwin','arm64','1',1,'personal','r-admin','online',?,?,?,?,?,?)`,
		`[{"kind":"codex","authenticated":true,"models":[{"id":"gpt-5.4"}]}]`, jsonValue(map[string][]string{"agents": {"runner-codex-*"}}), `[{"tool":"codex","scope":"tool","target":"codex","usedPercent":90}]`, `{"codex":80}`, stamp, stamp)
	findAvailable := func(person string) map[string]any {
		t.Helper()
		for _, entry := range request("GET", "/api/agents/available", "", person, false, 200)["data"].([]any) {
			a := entry.(map[string]any)
			if a["id"] == id {
				return a
			}
		}
		t.Fatalf("missing runner agent for %s", person)
		return nil
	}
	if row := findAvailable("r-member"); len(row["quota"].([]any)) != 0 || row["online"] != false {
		t.Fatalf("private runner leaked: %v", row)
	}
	if row := findAvailable("r-admin"); len(row["quota"].([]any)) != 1 || row["online"] != false {
		t.Fatalf("quota did not block own runner: %v", row)
	}
	exec(`UPDATE ag_runners SET quota_limits=NULL WHERE id='roster-runner'`)
	if row := findAvailable("r-admin"); len(row["quota"].([]any)) != 0 || row["online"] != true {
		t.Fatalf("runner did not recover after quota was cleared: %v", row)
	}
	request("GET", path, "", "r-member", false, 200)
	request("GET", "/api/settings/agents/"+id, "", "r-admin", false, 200)
	request("GET", path+"/previewBrief", "", "r-admin", false, 200)
	reach := request("GET", path+"/reach?userId=r-admin", "", "r-admin", false, 200)["data"].(map[string]any)
	if !strings.Contains(jsonValue(reach["actions"]), "example.widgets/view") {
		t.Fatalf("missing reach: %v", reach)
	}
	request("PATCH", path, `{"expectedRevision":1,"description":"Updated helper"}`, "r-admin", false, 200)
	request("PATCH", path, `{"expectedRevision":1,"description":"Stale"}`, "r-admin", false, 409)
	history := request("GET", path+"/history?pageSize=1", "", "r-admin", false, 200)
	token := history["meta"].(map[string]any)["nextPageToken"].(string)
	first := request("GET", path+"/history?pageSize=1&pageToken="+token, "", "r-admin", false, 200)["data"].([]any)
	if len(first) != 1 || first[0].(map[string]any)["action"] != "created" {
		t.Fatalf("unexpected first revision: %v", first)
	}
	request("GET", "/api/agents/users", "", "r-admin", false, 200)
	request("GET", "/api/agents/chatRoles", "", "r-admin", false, 200)
	request("GET", "/api/agents/vocabulary", "", "r-member", false, 200)
	exec(`INSERT INTO ag_runs(id,agent_id,subject_kind,subject_id,thread_scope,actor_user_id,created_at,updated_at) VALUES ('r-run',?,'conversation','r-conversation','main','r-admin',?,?)`, id, nowText(), nowText())
	request("GET", "/api/me/agents/runAgents?subjectKind=conversation&subjectId=r-conversation", "", "r-admin", false, 200)
	request("GET", "/api/me/agents/agentNames", "", "r-admin", false, 200)
	request("PATCH", path, `{"expectedRevision":2,"enabled":false}`, "r-admin", false, 200)
	request("GET", path, "", "r-member", false, 404)
	var status string
	if err := db.QueryRowContext(ctx, `SELECT status FROM ag_runs WHERE id='r-run'`).Scan(&status); err != nil || status != "cancelled" {
		t.Fatalf("queued run after disable = %q, %v", status, err)
	}
	exec(`INSERT INTO ag_model_services(name,title,provider,enabled,models,created_at,updated_at) VALUES ('roster-chat','Local','ollama',TRUE,?,?,?)`, `[{"value":"qwen","kind":"chat","label":"Qwen"}]`, stamp, stamp)
	const createChat = `{"modelService":"roster-chat","agents":[{"model":"qwen","chatRoles":["operations"]}]}`
	chat := request("POST", "/api/agents/chatAgents", createChat, "r-admin", false, 201)
	if agent := chat["data"].([]any)[0].(map[string]any); agent["actionScope"] != "caller_business" || jsonValue(agent["actions"]) != `["example.widgets/view"]` {
		t.Fatal("missing registered default on new chat agent")
	}
	chatID := chat["data"].([]any)[0].(map[string]any)["id"].(string)
	chatPath := "/api/agents/" + chatID
	request("GET", chatPath, "", "r-member", false, 404)
	request("GET", chatPath, "", "r-admin", false, 200)
	request("DELETE", chatPath, "", "r-admin", false, 204)
	request("GET", chatPath, "", "r-admin", false, 404)
	restored := request("POST", "/api/agents/chatAgents", createChat, "r-admin", false, 201)["data"].([]any)[0].(map[string]any)
	if restored["id"] != chatID || restored["revision"] != float64(3) {
		t.Fatalf("incorrect restored agent: %v", restored)
	}
}
