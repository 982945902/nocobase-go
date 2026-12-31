package knowledge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/online"
	"nocobase.local/server/internal/agents/runs"
	"nocobase.local/server/internal/authorization"
)

type credentialTestSpaces struct{ fixtureSpaceAccess }

func (credentialTestSpaces) ResolveSpace(_ context.Context, ref Space) (Space, bool, error) {
	return ref, ref.Scope == "team" && (ref.ScopeID == "related" || ref.ScopeID == "other"), nil
}

func (credentialTestSpaces) RelatedSpace(_ context.Context, p authorization.Principal, ref Space, _ Level) (bool, error) {
	return p.ID == "kb-owner" && ref.ScopeID == "related", nil
}

func credentialFixture(t *testing.T) (*host.Host, *http.ServeMux, func(string, ...any)) {
	t.Helper()
	db := knowledgeDB(t, os.Getenv("NOCOBASE_KNOWLEDGE_PG_SOCKET") != "")
	h := knowledgeHost(t, db)
	mux := http.NewServeMux()
	if err := RegisterWithOptions(mux, h, Options{Access: credentialTestSpaces{}}); err != nil {
		t.Fatal(err)
	}
	return h, mux, func(statement string, values ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), statement, values...); err != nil {
			t.Fatal(err)
		}
	}
}

func knowledgeCredentialRequest(t *testing.T, mux *http.ServeMux, method, path, token, body string, status int) record {
	t.Helper()
	request := httptest.NewRequest(method, "/api/knowledge"+path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	if token == "" {
		request.Header.Set("X-Actor", "kb-owner")
	} else {
		request.Header.Set(runTokenHeader, token)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, request)
	if w.Code != status {
		t.Fatalf("%s %s: got %d, want %d: %s", method, path, w.Code, status, w.Body.String())
	}
	var response record
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	data, _ := response["data"].(map[string]any)
	return data
}

func TestOnlineKnowledgeCredential(t *testing.T) {
	h, mux, exec := credentialFixture(t)
	exec(`INSERT INTO ag_agents (id,name,owner_user_id,type,source,status,action_scope,actions,created_at,updated_at) VALUES ('online-def','Agent','kb-owner','online','service','enabled','explicit','["kb.knowledge/edit.related"]',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)
	service := online.New(h, online.Options{})
	h.ResolveOnline = func(r *http.Request, accept bool) (*host.OnlineIdentity, error) {
		id, err := service.Admit(r, online.RoutePolicy{Accept: accept})
		if err != nil || id == nil {
			return nil, err
		}
		return &host.OnlineIdentity{ExecutionID: id.ExecutionID, Permissions: id.Permissions}, nil
	}
	first, err := service.Begin(t.Context(), online.Start{UserID: "kb-owner", ExecutionID: "knowledge-turn", AgentID: "online-def"})
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := service.Begin(t.Context(), online.Start{UserID: "kb-owner", ExecutionID: "another-turn"})
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	person := func(method, path, body string, status int) record {
		t.Helper()
		return knowledgeCredentialRequest(t, mux, method, path, "", body, status)
	}
	call := func(e *online.Execution, method, path, body string, status int) record {
		t.Helper()
		var data record
		_, err := e.Call(t.Context(), online.Tool{Name: "knowledge_route", Execute: func(ctx context.Context, _ map[string]any) (any, error) {
			raw, code, err := online.Dispatch(ctx, mux, method, "/api/knowledge"+path, []byte(body))
			if err != nil {
				t.Error(err)
			}
			if code != status {
				t.Errorf("%s %s: got %d, want %d: %s", method, path, code, status, raw)
			}
			var response record
			if err := json.Unmarshal(raw, &response); err != nil {
				return nil, err
			}
			data, _ = response["data"].(map[string]any)
			return nil, nil
		}}, `{}`)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	related := str(person("POST", "/docs", `{"scope":"team","scopeId":"related","title":"Related","content":"initial"}`, 201)["id"])
	other := str(person("POST", "/docs", `{"scope":"team","scopeId":"other","title":"Other","content":"initial"}`, 201)["id"])
	call(first, "PATCH", "/docs/"+other, `{"expectedVersion":1,"content":"outside grant"}`, 403)
	call(first, "PATCH", "/docs/"+related, `{"expectedVersion":1,"content":"edited by the turn"}`, 200)
	version := call(first, "GET", "/docs/"+related+"/versions/2", "", 200)
	if author, _ := version["author"].(map[string]any); author["id"] != "knowledge-turn" || author["kind"] != "online-agent" || version["runId"] != nil {
		t.Fatalf("wrong version attribution: %+v", version)
	}
	exec(`UPDATE ag_agents SET actions='[]' WHERE id='online-def'`)
	call(first, "PATCH", "/docs/"+related, `{"expectedVersion":2,"content":"revoked edit"}`, 403)
	proposal := call(first, "POST", "/proposals", `{"kind":"update","docId":"`+related+`","reason":"fix wording","content":"proposed"}`, 201)
	if actor, _ := proposal["proposer"].(map[string]any); actor["id"] != "knowledge-turn" || actor["kind"] != "online-agent" || proposal["runId"] != nil {
		t.Fatalf("wrong proposal attribution: %+v", proposal)
	}
	path := "/proposals/" + str(proposal["id"])
	call(second, "POST", path+"/withdraw", `{}`, 403)
	call(first, "POST", path+"/withdraw", `{}`, 200)
	call(first, "POST", "/tickets/unrelated/redeem", `{}`, 401)
	person("PUT", "/docs/"+related+"/permissions", `{"mode":"custom","entries":[{"subject":{"type":"user","id":"kb-owner"},"level":"manage"}]}`, 200)
	call(first, "GET", "/docs/"+related, "", 404)
	person("GET", "/docs/"+related, "", 200)
	exec(`DELETE FROM authorization_permission_set_assignments WHERE id='knowledge-owner'`)
	call(first, "GET", "/docs/"+other, "", 404)
	knowledgeCredentialRequest(t, mux, "GET", "/docs/"+related, "fgo_invalid", "", 401)
}

func TestRunnerKnowledgeCredential(t *testing.T) {
	h, mux, exec := credentialFixture(t)
	h.ResolveRun = func(r *http.Request) (string, authorization.Principal, []string, error) {
		return runs.ResolveRun(r, h)
	}
	exec(`INSERT INTO ag_agents(id,name,owner_user_id,tool,action_scope,actions,created_at,updated_at) VALUES ('runner-agent','Agent','kb-owner','codex','explicit','["kb.knowledge/read.related","kb.knowledge/propose.related","kb.knowledge/edit.related"]',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)
	exec(`INSERT INTO ag_runners(id,name,hostname,os,arch,version,protocol_version,created_at,updated_at) VALUES ('kb-runner','Runner','local','linux','x64','1',1,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)
	for _, fixture := range []struct {
		id     string
		parent any
	}{{"parent", nil}, {"child", "parent"}} {
		exec(`INSERT INTO ag_runs(id,agent_id,runner_id,status,parent_run_id,subject_kind,subject_id,thread_scope,actor_user_id,created_at,updated_at) VALUES (?,'runner-agent','kb-runner','running',?,'conversation','local','main','kb-owner',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, fixture.id, fixture.parent)
		exec(`INSERT INTO ag_run_tokens(id,token_hash,run_id,runner_id,agent_id,actor_user_id,expires_at,created_at) VALUES (?,?,?,'kb-runner','runner-agent','kb-owner',?,CURRENT_TIMESTAMP)`, fixture.id, checksum("fgr_"+fixture.id), fixture.id, iso(time.Now().Add(time.Hour)))
	}
	call := func(method, path, token, body string, status int) record {
		t.Helper()
		return knowledgeCredentialRequest(t, mux, method, path, token, body, status)
	}
	id := str(call("POST", "/docs", "", `{"scope":"team","scopeId":"related","title":"Related","content":"initial"}`, 201)["id"])
	other := str(call("POST", "/docs", "", `{"scope":"team","scopeId":"other","title":"Other","content":"initial"}`, 201)["id"])
	call("GET", "/docs/"+id, "fgr_parent", "", 200)
	call("GET", "/docs/"+other, "fgr_parent", "", 404)
	call("GET", "/docs/"+id, "fgr_child", "", 403)
	call("GET", "/docs/"+other, "fgr_child", "", 403)
	call("PATCH", "/docs/"+id, "fgr_child", `{"expectedVersion":1,"content":"child edit"}`, 403)
	proposalBody := `{"kind":"update","docId":"` + id + `","reason":"fix wording","content":"proposed"}`
	call("POST", "/proposals", "fgr_child", proposalBody, 403)
	proposal := call("POST", "/proposals", "fgr_parent", proposalBody, 201)
	if actor, _ := proposal["proposer"].(map[string]any); actor["id"] != "runner-agent" || actor["kind"] != "agent" || proposal["runId"] != "parent" {
		t.Fatalf("wrong runner attribution: %+v", proposal)
	}
	call("PATCH", "/docs/"+other, "fgr_parent", `{"expectedVersion":1,"content":"outside grant"}`, 403)
	call("PATCH", "/docs/"+id, "fgr_parent", `{"expectedVersion":1,"content":"parent edit"}`, 200)
	call("GET", "/docs/"+id+"/versions/2", "fgr_child", "", 403)
	version := call("GET", "/docs/"+id+"/versions/2", "fgr_parent", "", 200)
	if actor, _ := version["author"].(map[string]any); actor["id"] != "runner-agent" || actor["kind"] != "agent" || version["runId"] != "parent" {
		t.Fatalf("wrong runner version attribution: %+v", version)
	}
	call("GET", "/docs/"+id+"/permissions", "fgr_parent", "", 403)
	exec(`UPDATE ag_agents SET actions='["kb.knowledge/read.related"]' WHERE id='runner-agent'`)
	call("PATCH", "/docs/"+id, "fgr_parent", `{"expectedVersion":2,"content":"revoked edit"}`, 403)
	exec(`UPDATE ag_run_tokens SET revoked_at=CURRENT_TIMESTAMP WHERE id='child'`)
	call("GET", "/docs/"+id, "fgr_child", "", 401)
}
