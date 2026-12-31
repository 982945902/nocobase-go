package chat

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/models"
	"nocobase.local/server/internal/agents/roster"
	"nocobase.local/server/internal/agents/skills"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
)

func TestOracleStockConversations(t *testing.T) {
	dir := os.Getenv("NB_AGENTS_TEST_ORACLE_ROOT")
	if dir == "" {
		t.Skip("requires an installed private Oracle stock fixture")
	}
	ctx := t.Context()
	cfg, err := config.Load(config.Options{Root: dir, BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal("loading Oracle fixture config")
	}
	manager, err := database.NewManager(cfg.Database, cfg.Paths.Storage)
	if err != nil {
		t.Fatal("configuring Oracle fixture")
	}
	defer manager.Close()
	db, err := manager.Open(ctx, "")
	if err != nil || !database.IsOracle(db) {
		t.Fatal("opening Oracle fixture")
	}
	var owner string
	if err := db.QueryRowContext(ctx, `SELECT "id" FROM "user" WHERE "username"='parityroot'`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	at := database.UTCDateTime("2025-01-01T00:00:00.000Z")
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	var assigned bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM "authorization_permission_set_assignments" WHERE "subject_type"='user' AND "subject_id"=? AND "permission_set_key"='root')`, owner).Scan(&assigned); err != nil {
		t.Fatal(err)
	}
	if !assigned {
		id := uuid.NewString()
		exec(`INSERT INTO "authorization_permission_set_assignments" ("id","subject_type","subject_id","permission_set_key","created_at","updated_at") VALUES (?,'user',?,'root',?,?)`, id, owner, at, at)
		defer exec(`DELETE FROM "authorization_permission_set_assignments" WHERE "id"=?`, id)
	}
	provider := "chat-oracle-" + uuid.NewString()
	interrupted, recovered := uuid.NewString(), uuid.NewString()
	var created string
	defer func() {
		for _, id := range []string{interrupted, created} {
			exec(`DELETE FROM "ag_conversation_messages" WHERE "conversation_id"=?`, id)
			exec(`DELETE FROM "ag_conversations" WHERE "id"=?`, id)
		}
		exec(`DELETE FROM "ag_model_services" WHERE "name"=?`, provider)
	}()
	exec(`INSERT INTO "ag_model_services" ("name","title","provider","models","sort","created_at","updated_at") VALUES (?,?,?,?,?,?,?)`, provider, "Oracle fixture", "openai", `[{"kind":"chat","value":"model","label":"Model"}]`, -1, at, at)
	metadata := encode(object{"onlineAgent": object{"version": 1, "kind": "realtime", "config": object{}, "call": object{"executionId": interrupted, "messageId": recovered, "revision": 1, "state": "running", "effects": object{"fixture-tool": "bash"}}}})
	exec(`INSERT INTO "ag_conversations" ("id","user_id","agent_id","mode","category","source","title_source","last_message_at","created_at","updated_at","metadata") VALUES (?,?,?,?,?,?,?,?,?,?,?)`, interrupted, owner, "0", "online", "chat", "panel", "auto", at, at, at, metadata)
	mux := http.NewServeMux()
	h := &host.Host{DB: db, Config: cfg, Authz: authorization.New(db), Principal: func(*http.Request) (authorization.Principal, error) {
		return authorization.Principal{Type: authorization.UserPrincipal, ID: owner}, nil
	}}
	h.Permissions = h.Person
	for _, resource := range []string{"agents.agents", "agents.prices", "agents.skills"} {
		if err := h.Authz.Register(authorization.ActionAccess(resource, "read"), authorization.ActionOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := Register(mux, h); err != nil {
		t.Fatalf("recovering online turns: %v", err)
	}
	c, err := findConversation(ctx, db, interrupted)
	if err != nil {
		t.Fatal(err)
	}
	_, _, call := onlineMetadata(c)
	if call["state"] != "idle" || call["outcome"] != "failed" {
		t.Fatalf("persisted turn state: %v", call)
	}
	m, err := findMessage(ctx, db, interrupted, recovered)
	if err != nil || !strings.Contains(m.content.String, "Tool result unknown") {
		t.Fatalf("persisted recovery message: %s, %v", m.content.String, err)
	}
	request := func(method, path, body string, status int) object {
		t.Helper()
		if !strings.HasPrefix(path, "/api/") {
			path = "/api/agents" + path
		}
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
		var result object
		if w.Body.Len() != 0 {
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
		}
		return result
	}
	result := obj(request("POST", "/conversations", `{"title":"Oracle conversation"}`, 201)["data"])
	created = text(result["id"])
	if created == "" || result["mode"] != "online" {
		t.Fatalf("created conversation: %v", result)
	}
	path := "/conversations/" + created
	request("GET", "/conversations?q=Oracle", "", 200)
	request("GET", path, "", 200)
	request("GET", path+"/messages", "", 200)
	request("PATCH", path, `{"title":"Renamed Oracle conversation"}`, 200)
	request("POST", path+"/markSeen", `{"seq":0}`, 200)
	request("GET", path+"/usage", "", 200)
	request("GET", "/conversationAttention", "", 200)
	var previousEffort sql.NullString
	var previousPreferenceAt database.UTCDateTime
	err = db.QueryRowContext(ctx, `SELECT "effort","updated_at" FROM "ag_chat_preferences" WHERE "user_id"=?`, owner).Scan(&previousEffort, &previousPreferenceAt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		defer exec(`DELETE FROM "ag_chat_preferences" WHERE "user_id"=?`, owner)
	case err != nil:
		t.Fatal(err)
	default:
		defer exec(`UPDATE "ag_chat_preferences" SET "effort"=?,"updated_at"=? WHERE "user_id"=?`, previousEffort, previousPreferenceAt, owner)
	}
	request("PATCH", "/chatPreferences", `{"effort":"high"}`, 200)
	if prefs := obj(request("GET", "/chatPreferences", "", 200)["data"]); prefs["effort"] != "high" {
		t.Fatalf("chat preference was not persisted: %v", prefs)
	}
	request("DELETE", path, "", 204)
	request("GET", path, "", 404)
	agentID, runnerID := uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO "ag_agents" ("id","name","owner_user_id","source","access","model_entries","created_at","updated_at") VALUES (?,?,?,'runner','everyone',?,?,?)`, agentID, "Oracle runner agent", owner, `[{"tool":"codex","model":"fixture"}]`, at, at)
	defer exec(`DELETE FROM "ag_agents" WHERE "id"=?`, agentID)
	exec(`INSERT INTO "ag_runners" ("id","name","hostname","os","arch","version","protocol_version","trust","owner_user_id","tools","created_at","updated_at") VALUES (?,?,'fixture','linux','x64','1',1,'ownerOnly',?,?,?,?)`, runnerID, "Oracle runner", owner, `[{"kind":"codex","authenticated":true,"models":[{"id":"fixture"}]}]`, at, at)
	defer exec(`DELETE FROM "ag_runners" WHERE "id"=?`, runnerID)
	runnerConversation := obj(request("POST", "/conversations", encode(object{"agentId": agentID}), 201)["data"])
	runnerConversationID := text(runnerConversation["id"])
	if runnerConversationID == "" || runnerConversation["mode"] != "runner" {
		t.Fatalf("created runner conversation: %v", runnerConversation)
	}
	defer exec(`DELETE FROM "ag_conversations" WHERE "id"=?`, runnerConversationID)
	defer exec(`DELETE FROM "ag_conversation_messages" WHERE "conversation_id"=?`, runnerConversationID)
	runID := uuid.NewString()
	exec(`INSERT INTO "ag_runs" ("id","agent_id","runner_id","status","subject_kind","subject_id","thread_scope","actor_user_id","created_at","updated_at") VALUES (?,?,?,'completed','conversation',?,?,?,?,?)`, runID, agentID, runnerID, runnerConversationID, runnerConversationID, owner, at, at)
	defer exec(`DELETE FROM "ag_runs" WHERE "id"=?`, runID)
	exec(`INSERT INTO "ag_run_events" ("id","run_id","seq","at","type","content","created_at") VALUES (?,?,1,?,'text',?,?)`, uuid.NewString(), runID, at, "Oracle runner result", at)
	defer exec(`DELETE FROM "ag_run_events" WHERE "run_id"=?`, runID)
	messagesPath := "/conversations/" + runnerConversationID + "/messages"
	messages := encode(request("GET", messagesPath, "", 200))
	if !strings.Contains(messages, "Oracle runner result") || !strings.Contains(messages, "runner:"+runID+":finish") {
		t.Fatalf("runner output and terminal message were not projected: %s", messages)
	}
	groups := []struct {
		register func(*http.ServeMux, *host.Host) error
		paths []string
	}{
		{roster.Register, []string{"/api/agents", "/available", "/chatAgents", "/chatRoles", "/users", "/api/settings/agents", "/api/me/agents/agentNames", "/api/settings/agents/agentNames"}},
		{models.Register, []string{"/availableModels", "/prices"}},
		{skills.Register, []string{"/skills"}},
	}
	for _, group := range groups {
		mux = http.NewServeMux()
		if err := group.register(mux, h); err != nil {
			t.Fatal(err)
		}
		for _, path := range group.paths {
			request("GET", path, "", 200)
		}
	}
}
