package runs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
)

func TestPostgresClaimFit(t *testing.T) {
	ctx, db := t.Context(), testDB(t, true)
	exec := func(query string, args ...any) { t.Helper(); workspaceExec(t, db, query, args...) }
	root := t.TempDir()
	const deployment = `{"agents":{"runWorkspaces":{"ticket":{"42":{"actorUserIds":["alice"],"dirs":[{"kind":"directory","runnerId":"runner","path":"/offline/runner","scopeId":"local-only"},{"kind":"repo","url":"git@Example.test:staff/project.git","path":"source","branch":"work","defaultBranch":"main"}]}}}}}`
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(deployment), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	h := &host.Host{DB: db, Config: cfg}
	at := database.UTCDateTime(instant())
	exec(`INSERT INTO "user" (id,name,email,created_at,updated_at) VALUES ('alice','alice','alice@example.test',?,?)`, at, at)
	exec(`INSERT INTO ag_agents(id,name,owner_user_id,tool,model_entries,created_at,updated_at) VALUES('agent','Local Agent','alice','claude',?,?,?)`, `[{"tool":"claude","model":"first","effort":"high"},{"tool":"codex","model":"second","effort":"medium"}]`, at, at)
	const tools = `[{"kind":"claude","authenticated":true,"models":[{"id":"first-20261001"}]},{"kind":"codex","authenticated":true,"status":"ready","models":[{"id":"second-latest"}]}]`
	exec(`INSERT INTO ag_runners(id,name,hostname,os,arch,version,protocol_version,tools,features,trust,owner_user_id,accept_jobs,created_at,updated_at) VALUES ('runner','Runner','local','linux','x64','1',18,?,?,'ownerOnly','alice',TRUE,?,?)`, tools, `["checkout","jobs.build"]`, at, at)
	in := EnqueueInput{AgentID: "agent", ActorUserID: "alice", SubjectKind: "ticket", SubjectID: "42", Text: "local only"}
	id, err := EnqueueForHost(ctx, h, in)
	if err != nil {
		t.Fatal(err)
	}
	free := 1
	take := func(room map[string]int) object {
		t.Helper()
		offer, err := claim(ctx, h, "runner", claimRequest{Free: &free, Tools: room})
		if err != nil {
			t.Fatal(err)
		}
		return offer
	}
	none := func(room map[string]int) {
		t.Helper()
		if offer := take(room); len(offer["runs"].([]object)) != 0 || offer["jobs"] != nil {
			t.Fatal("dispatched restricted work")
		}
	}
	none(nil)
	exec(`UPDATE ag_runners SET features='["checkout","jobs.build","directories"]'`)
	exec(`INSERT INTO ag_runners(id,name,hostname,os,arch,version,protocol_version,tools,features,trust,owner_user_id,created_at,updated_at) SELECT 'elsewhere',name,hostname,os,arch,version,protocol_version,tools,features,trust,owner_user_id,created_at,updated_at FROM ag_runners WHERE id='runner'`)
	if wrong, err := claim(ctx, h, "elsewhere", claimRequest{Free: &free}); err != nil || len(wrong["runs"].([]object)) != 0 {
		t.Fatal("other machine received pinned work", err)
	}
	exec(`UPDATE ag_runners SET status='revoked' WHERE id='elsewhere'`)
	exec(`INSERT INTO ag_jobs(id,kind,executor,actor_user_id,via,spec,created_at,updated_at) VALUES ('job','build','build','alice','runner',?,?,?)`, `{"kind":"build","repo":{"url":"https://example.test/other/project.git"}}`, at, at)
	for _, policy := range []string{`{"agents":[],"repos":["example.test/staff/*"]}`, `{"subjects":["ticket:4"],"repos":["example.test/staff/*"]}`, `{"repos":[]}`, `{"repos":["example.test/Staff/*"]}`} {
		exec(`UPDATE ag_runners SET policy=?`, policy)
		none(nil)
	}
	exec(`UPDATE ag_runners SET policy=?`, `{"agents":["Local *"],"subjects":["ticket:4*"],"repos":["https://EXAMPLE.test:443/staff/*"]}`)
	for _, status := range []string{"failed", "checking", "needsLogin", "notInstalled"} {
		exec(`UPDATE ag_runners SET tools=jsonb_set(tools::jsonb,'{0,status}',to_jsonb(?::text))::json`, status)
		none(map[string]int{"codex": 0})
	}
	exec(`UPDATE ag_runners SET tools=?,unavailable_models=?`, tools, `[{"tool":"claude","model":"first","reason":"modelUnavailable"}]`)
	none(map[string]int{"codex": 0})
	exec(`UPDATE ag_runners SET tools=?,unavailable_models=NULL`, `[{"kind":"claude","authenticated":true,"models":[]}]`)
	none(nil)
	exec(`UPDATE ag_runners SET tools=?`, tools)
	none(map[string]int{"claude": 0, "codex": 0})
	var untouched bool
	if err := db.QueryRowContext(ctx, `SELECT status='queued' AND claim_failures=0 AND NOT EXISTS(SELECT 1 FROM ag_run_tokens WHERE run_id=?) FROM ag_runs WHERE id=?`, id, id).Scan(&untouched); err != nil || !untouched {
		t.Fatal("ineligible poll consumed the setup budget or issued credentials", err)
	}
	exec(`UPDATE ag_runs SET runner_pin_id='runner',tool='claude',model='first' WHERE id=?`, id)
	none(map[string]int{"claude": 0})
	exec(`UPDATE ag_runs SET fresh_session=TRUE WHERE id=?`, id)
	offer := take(map[string]int{"claude": 0})
	if rows := offer["runs"].([]object); len(rows) != 1 || obj(rows[0]["run"])["id"] != id {
		t.Fatal("unreported tool was suppressed or repository alias was not recognized")
	}
	row, err := lookup(ctx, db, `"ag_runs"`, id, "Run")
	if err != nil || row["tool"] != "codex" || row["model"] != "second" || row["effort"] != "medium" {
		t.Fatal("fallback mixed model settings", err)
	}
}

func TestSubjectResourceBoundary(t *testing.T) {
	root := t.TempDir()
	const deployment = `{"agents":{"runWorkspaces":{"ticket":{"42":{"actorUserIds":["alice"],"allowedScopes":[{"scope":"team","scopeId":"a"}],"dirs":[{"kind":"directory","runnerId":"runner","path":"/offline","scopeId":"local"}]}}}}}`
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(deployment), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	h := &host.Host{Config: cfg, Subjects: map[string]host.SubjectBinding{"ticket": {RequireResourceGrant: true}}}
	run := object{"subject_kind": "ticket", "subject_id": "42", "actor_user_id": "alice"}
	spec := host.SubjectBrief{Dirs: []host.SubjectDir{{RunnerID: "runner", ScopeID: "local", Repository: host.Repository{Kind: "directory", Path: "/offline"}}}, Scopes: []host.SubjectScope{{Scope: "team", ScopeID: "a"}}}
	w, err := subjectWorkspace(h, run, spec)
	if err != nil {
		t.Fatal(err)
	}
	targets := w.variableTargets("agent", "")
	if len(targets) != 4 || targets[1].ScopeID != "a" || targets[2].ScopeID != "local" || targets[3].Scope != "agent" {
		t.Fatal("scope priority changed")
	}
	denied := func() {
		t.Helper()
		if _, err := subjectWorkspace(h, run, spec); err == nil {
			t.Fatal("unapproved resources accepted")
		}
	}
	run["actor_user_id"] = "bob"
	denied()
	run["actor_user_id"] = "alice"
	spec.Scopes[0].ScopeID = "b"
	denied()
	spec.Scopes[0].ScopeID = "a"
	spec.Dirs[0].ScopeID = "other"
	denied()
	spec.Dirs[0].ScopeID = "local"
	spec.Dirs[0].RunnerID = "other"
	denied()
	spec.Dirs[0].RunnerID = "runner"
	spec.Dirs[0].Path = "/" + strings.Repeat("𠀀", 511) + "x"
	if err := (&configuredWorkspace{Dirs: spec.Dirs}).initDirs(); err != nil {
		t.Fatal(err)
	}
	spec.Dirs[0].Path += "x"
	if err := (&configuredWorkspace{Dirs: spec.Dirs}).initDirs(); err == nil {
		t.Fatal("accepted oversized UTF-16 path")
	}
}

func TestStrictContinuationTool(t *testing.T) {
	agent := object{"model_entries": `[{"tool":"codex","model":"one"},{"tool":"codex","model":"two"}]`}
	runner := object{"tools": `[{"kind":"codex","authenticated":true,"models":[{"id":"one"},{"id":"two"}]}]`}
	run := object{"runner_pin_id": "local", "tool": "codex", "model": "one", "execution_history": `[{"tool":"codex","model":"two"}]`}
	now := time.Now()
	if got := chooseTool(runner, agent, run, nil, nil, now); got["model"] != "two" {
		t.Fatal("resumed on the wrong model")
	}
	runner["tool_slots"] = `{"codex":1}`
	if chooseTool(runner, agent, run, nil, map[string]int{"codex": 1}, now) != nil {
		t.Fatal("overbooked a full tool")
	}
	runner["enabled_tools"] = `[]`
	if chooseTool(runner, agent, run, nil, nil, now) != nil {
		t.Fatal("ignored explicit empty tool list")
	}
}
