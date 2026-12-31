package parity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/json"

	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/application"
	"nocobase.local/server/internal/provider"
)

//go:embed testdata/ticket.ts
var ticketSource string

//go:embed testdata/agent-grants-original.mjs
var originalAgentGrants []byte

const offlineRepository = "https://example.test/local/project.git"

func TestPostgresAgentAccessParity(t *testing.T) {
	dist := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST")
	if dist == "" {
		t.Skip("requires original agent distribution")
	}
	packaged := os.Getenv("NB_EXTENSION_PG_DIST")
	if packaged == "" {
		t.Skip("requires native agent distribution")
	}
	ticket := providerFixture{"@local/app-plugin-ticket", ticketSource}
	dist = originalProviderFixtures(t, dist, ticket)
	overlay := originalServerOverlay(t, dist, originalAgentGrants)
	t.Setenv("NB_EXTENSION_PG_DIST", packageProviderFixture(t, packaged, ticket.name, ticket.source, "app-plugin-agents"))
	t.Setenv("NB_EXTENSION_PG_REFERENCE_DIST", overlay)
	var mu sync.Mutex
	var nativeNotices []host.Event
	readNotices := func(t *testing.T) []host.Event {
		t.Helper()
		file, err := os.Open(filepath.Join(overlay, "server", "notices.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		var events []host.Event
		dec := json.NewDecoder(file)
		for {
			var e host.Event
			if err := dec.Decode(&e); err == io.EOF {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			events = append(events, e)
		}
		return events
	}
	settings := record{"pluginAgentSubjectGrants": record{ticket.name: []string{"ticket"}}, "agents": record{"runWorkspaces": record{"ticket": record{"42": record{"allowedScopes": []record{{"scope": "team", "scopeId": "offline"}}, "actorUserIds": []string{"91001"}, "dirs": []record{{"kind": "directory", "runnerId": "91003", "scopeId": "resource-local", "path": "/offline/sample", "initPrompt": "Local setup"}, {"kind": "repo", "url": offlineRepository, "path": "source", "branch": "work", "defaultBranch": "main"}}}}}}}
	access := provider.Provider{Name: "parity-run-access", Boot: func(_ context.Context, scope *provider.Scope) error {

		bus, err := provider.Resolve(scope, application.AgentEvents)
		if err != nil {
			return err
		}
		bus.OnAny(func(e host.Event) {
			if e.Notice != nil && (e.Notice.Type == "runner_quota" || e.Notice.Type == "runner_upgrade_required") {
				mu.Lock()
				defer mu.Unlock()
				nativeNotices = append(nativeNotices, e)
			}
		})
		registry, err := provider.Resolve(scope, application.AgentAccess)
		if err != nil {
			return err
		}
		if err = registry.RegisterRepo(host.RepoProvider{Key: "offline", ForRun: func(_ context.Context, _ host.SubjectConnection, r host.RepoRequest, _ any) (*host.RunGit, error) {
			if !r.OnDemand || len(r.Repos) != 1 || r.Repos[0].URL != offlineRepository {
				return nil, nil
			}
			return &host.RunGit{OnDemand: []string{offlineRepository, "https://example.test/outside.git"}, Trailers: []string{"Offline: yes"}}, nil
		}, Issue: func(_ context.Context, r host.GitRequest) (*host.GitGrant, error) {
			if r.URL != offlineRepository {
				return nil, nil
			}
			name := "first"
			if r.Refresh {
				name = "renewed"
			}
			return &host.GitGrant{Username: name, Password: uuid.NewString(), ExpiresAt: time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)}, nil
		}}); err != nil {
			return err
		}
		return registry.RegisterNPM(host.NPMProvider{Key: "offline", Issue: func(_ context.Context, r host.NPMRequest) (string, error) {
			if r.Reason == "notFound" && r.Package == "@nocobase/offline" {
				return uuid.NewString(), nil
			}
			return "", nil
		}})
	}}
	original, native, _, dbs := postgresPairSettings(t, nil, settings, "", access)
	var want map[string]record
	for i, app := range []testApp{original, native} {
		if !t.Run([]string{"original", "native"}[i], func(t *testing.T) {
			if i != 0 {
				readNotices = func(*testing.T) []host.Event { mu.Lock(); defer mu.Unlock(); return nativeNotices }
			}
			got := exerciseAgentGrants(t, app, dbs[i].String(), readNotices)
			if i == 0 {
				want = got
				return
			}
			for step, expected := range want {
				if !reflect.DeepEqual(expected, got[step]) {
					for field, v := range expected {
						if !reflect.DeepEqual(v, got[step][field]) {
							t.Errorf("%s differs in %s", step, field)
						}
					}
					if len(got[step]) != len(expected) {
						t.Errorf("%s field count differs", step)
					}
				}
			}
		}) {
			return
		}
	}
}

func exerciseAgentGrants(t *testing.T, app testApp, dsn string, received func(*testing.T) []host.Event) map[string]record {
	t.Helper()
	ctx := t.Context()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal("opening isolated grant database")
	}
	defer db.Close()
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	key := rand.Text()
	digest := sha256.Sum256([]byte(key))
	exec(`INSERT INTO "user"(id,name,email,created_at,updated_at) VALUES ('91001','Offline','offline-grant@example.test',now(),now())`)
	exec(`INSERT INTO ag_agents(id,name,owner_user_id,tool,model_entries,created_at,updated_at) VALUES ('91002','Local','91001','codex','[{"tool":"codex","model":null}]',now(),now())`)
	exec(`INSERT INTO ag_runners(id,name,hostname,os,arch,version,protocol_version,tools,features,trust,owner_user_id,last_seen_at,created_at,updated_at) VALUES ('91003','Local','local','linux','x64','1.0.0',18,'[{"kind":"codex","authenticated":true}]','["input","checkout","secrets","gitCredentials","npmCredentials","skills","attachments","directories"]','team','91001',now(),now(),now())`)
	exec(`INSERT INTO ag_runner_credentials(id,runner_id,key_hash,key_prefix,created_at) VALUES ('91004','91003',$1,$2,now())`, hex.EncodeToString(digest[:]), key[:12])
	exec(`INSERT INTO ag_runs(id,agent_id,subject_kind,subject_id,thread_scope,actor_user_id,requested_by_user_id,requires,created_at,updated_at) VALUES ('91005','91002','ticket','42','work','91001','91001','[]',now(),now())`)
	exec(`INSERT INTO ag_run_inputs(id,run_id,type,actor_kind,actor_id,actor_name,text,created_at) VALUES ('91006','91005','comment','user','91001','Offline','Local grant check',now())`)
	exec(`UPDATE ag_agents SET instructions='  Review carefully.  ' WHERE id='91002'`)
	app.client.Transport = runHeaders{"X-Nocobase-Runner-Key": {key}, "X-Nocobase-Protocol": {"18"}}
	observed := map[string]record{}
	post := func(step, action string, body record, status int) record {
		t.Helper()
		path := "agents/runners/"
		if action != "claim" {
			path += "runs/91005/"
		}
		response := mutationRequest(t, app, step, http.MethodPost, path+action, body, "", "", status)
		if status != 200 {
			observed[step] = mutationObject(t, response, "error")
			return observed[step]
		}
		return mutationObject(t, response, "data")
	}
	offers := post("claim", "claim", record{"free": 1}, 200)["runs"].([]any)
	if len(offers) != 1 {
		var status string
		var reason sql.NullString
		var attempts int
		err := db.QueryRowContext(ctx, `SELECT status,failure_reason,claim_failures FROM ag_runs WHERE id='91005'`).Scan(&status, &reason, &attempts)
		t.Fatalf("no offer: status=%s reason=%s setup failures=%d err=%v", status, reason.String, attempts, err)
	}
	observeBrief := func(id string, offer record) {
		t.Helper()
		prompt := mutationObject(t, offer, "prompt")
		var system, task, contextLayer, agent, turn, wire, hash string
		err := db.QueryRowContext(ctx, `SELECT b.system,b.task,b.context,b.agent,b.turn,b.prompt,r.payload_fingerprint FROM ag_run_briefs b JOIN ag_runs r ON r.id=b.run_id WHERE r.id=$1`, id).Scan(&system, &task, &contextLayer, &agent, &turn, &wire, &hash)
		if err != nil || wire != prompt["system"] || turn != prompt["turn"] || !strings.Contains(system, "Report a missing dependency.") || !strings.Contains(agent, "Review carefully.") {
			t.Fatal("inconsistent subject layers", id, err)
		}
		switch id {
		case "91005":
			if !strings.HasPrefix(wire, "The following") || !strings.Contains(wire, "This run works on ticket ticket:42.") || strings.Contains(system, "Subject rules:") {
				t.Fatal("stable layout changed canonical layers")
			}
		case "91007":
			if prompt["resumeSessionId"] != "local-session" || prompt["recoveryContext"] != "Complete ticket history" || contextLayer != "Session: local-session" || !strings.HasSuffix(turn, "Continue.") {
				t.Fatal("missing resumed context or fresh fallback")
			}
		case "91009":
			if prompt["session"] != "fresh" || prompt["resumeSessionId"] != nil || contextLayer != "Complete ticket history" || !strings.HasSuffix(turn, "Read first.") {
				t.Fatal("policy did not reassemble fresh history")
			}
		}
		observed["brief "+id] = record{"system": system, "task": task, "context": contextLayer, "agent": agent, "turn": turn, "prompt": prompt, "fingerprint": hash}
		observed["subject "+id] = mutationObject(t, offer, "subject")
	}
	observeBrief("91005", offers[0].(record))
	workspace := mutationObject(t, offers[0].(record), "workspace")
	dirs := workspace["dirs"].([]any)
	if len(dirs) != 2 || !reflect.DeepEqual(dirs[0], record{"kind": "directory", "path": "/offline/sample", "initPrompt": "Local setup"}) {
		t.Fatal("directory projection exposed private pin or scope")
	}
	var dirKey string
	if err := db.QueryRowContext(ctx, `SELECT directory_key FROM ag_runs WHERE id='91005'`).Scan(&dirKey); err != nil || dirKey != "91003:/offline/sample" {
		t.Fatal("directory ownership not recorded", err)
	}
	observed["directory dispatch"] = record{"dirs": dirs, "directoryKey": dirKey, "requires": offers[0].(record)["run"].(record)["requires"]}
	git := mutationObject(t, workspace, "git")
	if !reflect.DeepEqual(git["onDemand"], []any{offlineRepository}) || git["credentials"] != nil {
		t.Fatal("claim did not restrict the URL to the workspace")
	}
	observed["git"] = git
	const gitPath = "gitCredentials"
	const npmPath = "npmCredentials"
	ask := record{"attempt": 1, "url": offlineRepository}
	post("other URL", gitPath, record{"attempt": 1, "url": offlineRepository + "/"}, 400)
	post("other attempt", gitPath, record{"attempt": 2, "url": offlineRepository}, 409)
	none := post("unconfigured", npmPath, record{"attempt": 1, "reason": "declared"}, 200)
	if v, ok := none["token"]; !ok || v != nil {
		t.Fatal("unconfigured registry grant")
	}
	observed["unconfigured"] = none
	var values []string
	for i, name := range []string{"first", "renewed"} {
		ask["refresh"] = i == 1
		grant := post(name, gitPath, ask, 200)
		expires, err := time.Parse(time.RFC3339Nano, mutationString(t, grant, "expiresAt"))
		if len(grant) != 3 || grant["username"] != name || err != nil || !expires.After(time.Now()) {
			t.Fatal("invalid or stale Git grant")
		}
		values = append(values, mutationString(t, grant, "password"))
	}
	if values[0] == values[1] {
		t.Fatal("refresh reused old material")
	}
	registry := post("registry", npmPath, record{"attempt": 1, "reason": "notFound", "package": "@nocobase/offline"}, 200)
	values = append(values, mutationString(t, registry, "token"))
	exec(`UPDATE ag_runs SET lease_expires_at=now()-interval '1 second' WHERE id='91005'`)
	post("expired lease", npmPath, record{"attempt": 1, "reason": "declared"}, 409)
	exec(`UPDATE ag_runs SET lease_expires_at=now()+interval '1 minute' WHERE id='91005'`)
	post("start", "start", record{"adapter": record{"kind": "codex"}, "workDir": "/offline", "acceptsInput": true}, 200)
	credential := mutationObject(t, mutationObject(t, mutationObject(t, offers[0].(record), "cli"), "credential"), "content")
	actor := newTestApp(t, app.url)
	actor.client.Transport = runHeaders{"X-Nocobase-Run-Token": {mutationString(t, credential, "token")}}
	contextView := func(count int) {
		t.Helper()
		data := mutationObject(t, mutationRequest(t, actor, "live ticket context", http.MethodGet, "agents/runs/current/context", nil, "", "", 200), "data")
		if !reflect.DeepEqual(data, record{"ticketId": "42", "status": "running", "count": float64(count)}) {
			t.Fatal("live subject context not projected from the active run")
		}
		observed["ticket context "+strconv.Itoa(count)] = data
	}
	contextView(1)
	if denied := post("non-conversation preview", "events", record{"events": []record{{"seq": 1, "at": time.Now().UTC().Format(time.RFC3339Nano), "type": "text", "content": "untrusted", "meta": record{"output": record{"blockId": "invalid", "phase": "delta"}}}}}, 403); denied["reason"] != "RUN_NOT_OWNED" {
		t.Fatal("non-conversation received preview access")
	}
	reportWork := func(step string, active bool) {
		t.Helper()
		dirs := []record{}
		add := func(path, key, run string) {
			row := record{"workDir": "/offline/" + path, "subjectKey": key, "lastUsedAt": "2026-10-01T00:00:00.000Z", "unpushed": true}
			if run != "" {
				row["runId"] = run
			}
			dirs = append(dirs, row)
		}
		add("known", "ambiguous", "91005")
		add("legacy", "ticket-42", "")
		add("ambiguous", "ambiguous", "")
		add("missing", "missing", "gone")
		add("stale", "ticket-42", "stale")
		for n := range 201 {
			v := strconv.Itoa(1000 + n)
			add(v, "ticket-"+v, v)
		}
		reply := mutationRequest(t, app, step, http.MethodPost, "agents/runners/workspaces", record{"reportId": step, "workspaces": []record{}, "directories": dirs}, "", "", 200)
		data := mutationObject(t, reply, "data")
		decisions := data["decisions"].([]any)
		if len(decisions) != len(dirs) {
			t.Fatal("incomplete workspace decisions")
		}
		for i, d := range decisions {
			decision := d.(record)
			want := "settled"
			if i == 2 {
				want = "ambiguousSubject"
			} else if i == 3 {
				want = "subjectUnknown"
			} else if active && i < 5 {
				want = "active"
			}
			if decision["reason"] != want || decision["workDir"] != dirs[i]["workDir"] || decision["subjectId"] != nil || decision["subjectKind"] != nil {
				t.Fatal("incorrect workspace decision", i, decision["reason"], want)
			}
		}
		observed[step] = data
	}
	reportWork("workspace-active", true)
	for i, exhausted := range []bool{true, true, false} {
		window := record{"scope": "tool", "window": "offline<&>", "exhausted": exhausted, "resetsAt": nil}
		batch := record{"events": []record{{"seq": i + 1, "type": "status", "at": time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), "meta": record{"quota": record{"windows": []record{window}}}}}}
		if i == 0 {
			exec(`CREATE FUNCTION parity_abort_quota() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'local quota rollback'; END $$`)
			exec(`CREATE CONSTRAINT TRIGGER parity_abort_quota AFTER UPDATE ON ag_runners DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.quota_revision<>OLD.quota_revision) EXECUTE FUNCTION parity_abort_quota()`)
			mutationRequest(t, app, "reject quota commit", http.MethodPost, "agents/runners/runs/91005/events", batch, "", "", 500)
			exec(`DROP TRIGGER parity_abort_quota ON ag_runners`)
			exec(`DROP FUNCTION parity_abort_quota()`)
			var count int
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ag_run_events WHERE run_id='91005'`).Scan(&count); err != nil || count != 0 {
				t.Fatal("quota event escaped rollback", err)
			}
		}
		if post("quota update", "events", batch, 200)["accepted"] != float64(1) {
			t.Fatal("quota event was not accepted")
		}
	}
	notices := received(t)
	if len(notices) != 2 || notices[0].Type != "notice" || notices[1].Type != "notice.cleared" {
		t.Fatal("quota event count or order after rollback, renewal and clear", len(notices))
	}
	const identity = `["codex","tool","","offline<&>"]`
	n, c := notices[0].Notice, notices[1].Notice
	prefix := "runners:quota:91003:" + identity + ":"
	if n == nil || c == nil || !strings.HasPrefix(n.Key, prefix) || n.Params["quotaKey"] != identity || n.Params["runId"] != "91005" || n.Params["agentId"] != "91002" || !reflect.DeepEqual(n.UserIDs, []string{"91001"}) || c.Key != identity || !reflect.DeepEqual(n.Subject, c.Subject) || c.Subject["id"] != "91003" || n.Title != "Codex quota exhausted on Local" {
		t.Fatal("quota event identity or recipients")
	}
	if _, err := time.Parse(time.RFC3339Nano, strings.TrimPrefix(n.Key, prefix)); err != nil {
		t.Fatal("missing quota observation timestamp")
	}
	copyNotice := *n
	n = &copyNotice
	n.Key = prefix
	observed["quota events"] = record{"notice": n, "cleared": c}
	exec(`INSERT INTO ag_run_inputs(id,run_id,type,actor_kind,actor_id,actor_name,text,created_at) VALUES ('91211','91005','comment','user','91001','Offline','More detail',now())`)
	contextView(2)
	exec(`UPDATE ag_run_inputs SET handled_at=now() WHERE id='91211'`)
	contextView(1)
	post("complete", "complete", record{"summary": strings.Join(values, " "), "handledInputIds": []string{"91006"}, "sessionId": "local-session"}, 200)
	var summary string
	if err := db.QueryRowContext(ctx, `SELECT summary FROM ag_runs WHERE id='91005'`).Scan(&summary); err != nil || summary != "[REDACTED] [REDACTED] [REDACTED]" {
		t.Fatal("issued values not redacted from persisted summary", err)
	}
	post("ended", gitPath, ask, 400)
	reportWork("workspace-ended", false)
	for _, next := range []struct{ id, input, body string }{{"91007", "91008", "Follow up"}, {"91009", "91010", "Start over"}} {
		exec(`INSERT INTO ag_runs(id,agent_id,subject_kind,subject_id,thread_scope,actor_user_id,requested_by_user_id,requires,created_at,updated_at) VALUES ($1,'91002','ticket','42','work','91001','91001','[]',now(),now())`, next.id)
		exec(`INSERT INTO ag_run_inputs(id,run_id,type,actor_kind,actor_id,actor_name,text,created_at) VALUES ($1,$2,'comment','user','91001','Offline',$3,now())`, next.input, next.id, next.body)
		offered := post("session claim", "claim", record{"free": 1}, 200)["runs"].([]any)
		if len(offered) != 1 {
			t.Fatal("missing session claim", next.id)
		}
		observeBrief(next.id, offered[0].(record))
		path := "agents/runners/runs/" + next.id + "/"
		mutationRequest(t, app, "session start", http.MethodPost, path+"start", record{"adapter": record{"kind": "codex"}, "workDir": "/offline", "acceptsInput": true}, "", "", 200)
		mutationRequest(t, app, "session complete", http.MethodPost, path+"complete", record{"handledInputIds": []string{next.input}, "sessionId": "follow-up", "summary": "done"}, "", "", 200)
	}
	for _, version := range []string{"2", "2", "18", "19", "18"} {
		app.client.Transport = runHeaders{"X-Nocobase-Runner-Key": {key}, "X-Nocobase-Protocol": {version}}
		beat := record{"version": "1.0.0", "features": []string{"input"}, "tools": []any{}, "active": []any{}, "load": record{"slots": 1, "free": 1}}
		mutationRequest(t, app, "protocol transition", http.MethodPost, "agents/runners/heartbeat", beat, "", "", 200)
	}
	events := received(t)
	if len(events) != 6 {
		t.Fatal("expected two protocol transitions with one clear each", len(events))
	}
	for i, label := range []string{"2", "19"} {
		upgrade, clear := events[2+2*i], events[3+2*i]
		if upgrade.Type != "notice" || clear.Type != "notice.cleared" || upgrade.Notice.Key != "runners:runner-upgrade-required:91003:"+label || clear.Notice.Key != "" || !reflect.DeepEqual(upgrade.Notice.Subject, clear.Notice.Subject) || !reflect.DeepEqual(upgrade.Notice.UserIDs, []string{"91001"}) {
			t.Fatal("unexpected upgrade lifecycle", label)
		}
		raw, err := json.Marshal([]host.Event{upgrade, clear})
		if err != nil {
			t.Fatal(err)
		}
		observed["protocol "+label] = record{"events": string(raw)}
	}
	return observed
}
