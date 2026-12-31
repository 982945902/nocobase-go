package runs

import (
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apikeys"
	"nocobase.local/server/internal/authorization"
)

func workspaceExec(t *testing.T, db *sql.DB, stmt string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), stmt, args...); err != nil {
		t.Fatal(err)
	}
}

func workspaceEnqueue(t *testing.T, db *sql.DB, subject, actor, owner, previous string) string {
	t.Helper()
	id, err := Enqueue(t.Context(), db, EnqueueInput{AgentID: "workspace-agent", SubjectKind: "sample", SubjectID: subject, ActorUserID: actor, OwnerUserID: owner, RetryOfRunID: previous, Text: "work"})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestWorkspaceResetRoutes(t *testing.T) {
	for _, backend := range []string{"SQLite", "Postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			db := testDB(t, backend == "Postgres")
			now := instant()
			for _, user := range []string{"workspace-actor", "workspace-owner", "workspace-admin"} {
				workspaceExec(t, db, `INSERT INTO "user" (id,name,email,created_at,updated_at) VALUES (?,?,?,?,?)`, user, user, user+"@example.invalid", now, now)
			}
			workspaceExec(t, db, `INSERT INTO authorization_permission_sets (id,key,title,grants,created_at,updated_at) VALUES ('workspace-root','root','Root','[]',?,?) ON CONFLICT (key) DO NOTHING`, now, now)
			workspaceExec(t, db, `INSERT INTO authorization_permission_set_assignments (id,subject_type,subject_id,permission_set_key,created_at,updated_at) VALUES ('workspace-assignment','user','workspace-admin','root',?,?)`, now, now)
			workspaceExec(t, db, `INSERT INTO ag_agents(id,name,access,owner_user_id,tool,actions,created_at,updated_at) VALUES('workspace-agent','Workspace','ownerOnly','workspace-admin','codex','["agents.agents/manage"]',?,?)`, now, now)
			workspaceExec(t, db, `INSERT INTO ag_runners(id,name,hostname,os,arch,version,protocol_version,tools,features,trust,owner_user_id,created_at,updated_at) VALUES('workspace-runner','Runner','local','linux','x64','1',18,'[{"kind":"codex","authenticated":true}]','[]','team','workspace-admin',?,?)`, now, now)
			authz := authorization.New(db)
			manage := authorization.ActionAccess("agents.agents", "manage")
			if err := authz.Register(manage, authorization.ActionOptions{CredentialAllowed: true}); err != nil {
				t.Fatal(err)
			}
			principal := func(r *http.Request) (authorization.Principal, error) {
				return authorization.Principal{Type: authorization.UserPrincipal, ID: r.Header.Get("test-person")}, nil
			}
			h := &host.Host{DB: db, Authz: authz, Principal: principal}
			h.Permissions = func(r *http.Request) (*authorization.Permissions, error) {
				actor, err := principal(r)
				if err != nil {
					return nil, err
				}
				if key := r.Header.Get(apikeys.Header); key != "" {
					return authz.ResolveCredential(r.Context(), actor, authorization.CredentialScope{
						FollowsPerson: key == "personal-key",
						Allows: func(check authorization.Check) bool {
							return key == "personal-key" || key == "manage-scope" && check == manage
						},
					})
				}
				return authz.Resolve(r.Context(), actor)
			}
			h.ResolveRun = func(r *http.Request) (string, authorization.Principal, []string, error) { return ResolveRun(r, h) }
			mux := http.NewServeMux()
			if err := RegisterWorkspace(mux, h); err != nil {
				t.Fatal(err)
			}
			call := func(prefix, subject, user, runToken string, status int, body string) {
				t.Helper()
				r := httptest.NewRequest(http.MethodPost, "/api/"+prefix+"/agents/workspaces/sample/"+subject+"/reset", nil)
				r.Header.Set("test-person", user)
				r.Header.Set("x-nocobase-run-token", runToken)
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, r)
				if w.Code != status || status == http.StatusNoContent && w.Body.Len() != 0 || !strings.Contains(w.Body.String(), body) {
					t.Fatalf("%s reset %s as %s: got HTTP %d %s, want HTTP %d containing %q", prefix, subject, user, w.Code, w.Body.String(), status, body)
				}
			}
			// Claim the admin's run so the settings endpoint also exercises real run credentials.
			credentialRun := workspaceEnqueue(t, db, "credential", "workspace-admin", "", "")
			free := 1
			offer, err := claim(ctx, h, "workspace-runner", claimRequest{Free: &free})
			if err != nil {
				t.Fatal(err)
			}
			runs := offer["runs"].([]object)
			if len(runs) != 1 {
				t.Fatalf("credential run was not dispatched: %v", offer)
			}
			credential := obj(obj(obj(runs[0]["cli"])["credential"])["content"])
			runToken := text(credential["token"])
			parent := workspaceEnqueue(t, db, "target", "workspace-actor", "workspace-owner", "")
			online := workspaceEnqueue(t, db, "online-only", "workspace-admin", "", "")
			workspaceExec(t, db, `UPDATE ag_runs SET agent_type='online' WHERE id=?`, online)
			call("me", "target", "", "", 401, "UNAUTHENTICATED")
			call("me", "target", "workspace-admin", "", 403, "Only someone who started work on it")
			call("me", "online-only", "workspace-admin", "", 403, "Only someone who started work on it")
			call("me", "credential", "", runToken, 403, "CREDENTIAL_NOT_ACCEPTED")
			call("me", "credential", "workspace-admin", "fgr_invalid", 401, "RUN_TOKEN_INVALID")
			call("settings", "target", "workspace-actor", "", 403, "This needs agents.agents manage permission.")
			call("settings", strings.Repeat("x", 201), "workspace-admin", "", 400, "subjectId")
			call("me", "target", "workspace-owner", "", 204, "")
			call("me", "target", "workspace-actor", "", 204, "")
			call("settings", "unseen", "workspace-admin", "", 204, "")
			call("settings", "target", "", runToken, 204, "")
			workspaceExec(t, db, `UPDATE ag_agents SET actions='[]' WHERE id='workspace-agent'`)
			call("settings", "target", "", runToken, 403, "CREDENTIAL_NOT_ACCEPTED")
			for _, tc := range []struct {
				prefix, key, user string
				status            int
				body              string
			}{
				{"me", "manage-scope", "workspace-actor", 403, "SCOPED_KEY_FORBIDDEN"},
				{"me", "personal-key", "workspace-actor", 403, "Sign in to change personal settings."},
				{"settings", "read-scope", "workspace-admin", 403, "FORBIDDEN"},
				{"settings", "manage-scope", "workspace-admin", 204, ""},
			} {
				r := httptest.NewRequest(http.MethodPost, "/api/"+tc.prefix+"/agents/workspaces/sample/key-target/reset", nil)
				r.Header.Set("test-person", tc.user)
				r.Header.Set(apikeys.Header, tc.key)
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, r)
				if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.body) {
					t.Fatalf("%s reset with %s: got HTTP %d %s, want HTTP %d containing %q", tc.prefix, tc.key, w.Code, w.Body.String(), tc.status, tc.body)
				}
			}
			rows, err := query(ctx, db, `SELECT subject_id,requested_by_id FROM ag_workspace_resets ORDER BY subject_id,requested_by_id`)
			if err != nil {
				t.Fatal(err)
			}
			want := [][2]string{{"key-target", "workspace-admin"}, {"target", "workspace-actor"}, {"target", "workspace-admin"}, {"target", "workspace-owner"}, {"unseen", "workspace-admin"}}
			if len(rows) != len(want) {
				t.Fatalf("reset audit rows: %v", rows)
			}
			for i, row := range rows {
				if got := [2]string{text(row["subject_id"]), text(row["requested_by_id"])}; got != want[i] {
					t.Fatalf("reset audit row %d = %v, want %v", i, got, want[i])
				}
			}
			for check, options := range map[authorization.Check]authorization.ActionOptions{
				authorization.ActionAccess("shipping", "read"):             {Surface: "settings"},
				authorization.ActionAccess("shipping", "view"):             {Section: "administration"},
				authorization.ActionAccess("orders", "read-private"):       {HumanOnly: true},
				authorization.ActionAccess("orders", "publish"):            {CatalogRisk: "high"},
				authorization.ActionAccess("orders", "write"):              {},
				authorization.ActionAccess("orders", "read"):               {},
				authorization.ActionAccess("agents.parcels", "read-label"): {Surface: "app"},
				authorization.ActionAccess("kb.knowledge", "read.all"):     {},
				authorization.ActionAccess("kb.knowledge", "read.related"): {},
			} {
				options.CredentialAllowed = true
				if err := authz.Register(check, options); err != nil {
					t.Fatal(err)
				}
			}
			assertActions := func(want ...string) {
				t.Helper()
				r := httptest.NewRequest(http.MethodGet, "/api/cli/manifest", nil)
				r.Header.Set("x-nocobase-run-token", runToken)
				id, actor, actions, err := h.ResolveRun(r)
				want = append(want, "agents.agents/view", "agents.runs/self")
				slices.Sort(want)
				if err != nil || id != credentialRun || actor.ID != "workspace-admin" || !slices.Equal(actions, want) {
					t.Fatalf("live credential actions %v, want %v: %v", actions, want, err)
				}
			}
			workspaceExec(t, db, `UPDATE ag_agents SET action_scope='caller_business' WHERE id='workspace-agent'`)
			call("settings", "target", "", runToken, 403, "CREDENTIAL_NOT_ACCEPTED")
			assertActions("agents.parcels/read-label", "kb.knowledge/read.all", "kb.knowledge/read.related", "orders/read", "orders/write")
			workspaceExec(t, db, `UPDATE ag_runs SET parent_run_id=? WHERE id=?`, parent, credentialRun)
			assertActions("agents.parcels/read-label", "orders/read")
			workspaceExec(t, db, `UPDATE ag_agents SET action_scope='explicit',actions='["shipping/read","orders/write","orders/read-private","kb.knowledge/read.all"]' WHERE id='workspace-agent'`)
			assertActions("shipping/read")
			workspaceExec(t, db, `DELETE FROM authorization_permission_set_assignments WHERE id='workspace-assignment'`)
			assertActions()
		})
	}
}

func TestWorkspaceResetClaim(t *testing.T) {
	for _, backend := range []string{"SQLite", "Postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			db := testDB(t, backend == "Postgres")
			now := instant()
			h := &host.Host{DB: db}
			workspaceExec(t, db, `INSERT INTO ag_agents(id,name,access,owner_user_id,tool,max_concurrent_runs,created_at,updated_at) VALUES('workspace-agent','Workspace','ownerOnly','actor','codex',3,?,?)`, now, now)
			workspaceExec(t, db, `INSERT INTO ag_runners(id,name,hostname,os,arch,version,protocol_version,tools,features,trust,owner_user_id,slots,created_at,updated_at) VALUES('workspace-runner','Runner','local','linux','x64','1',18,'[{"kind":"codex","authenticated":true}]','[]','team','actor',3,?,?)`, now, now)
			for _, subject := range []string{"target", "unrelated"} {
				workspaceExec(t, db, `INSERT INTO ag_sessions(id,agent_id,runner_id,subject_kind,subject_id,thread_scope,session_id,updated_at) VALUES(?,'workspace-agent','workspace-runner','sample',?,?,'old-session',?)`, subject, subject, subject, now)
			}
			claimNext := func() []object {
				t.Helper()
				free := 1
				out, err := claim(ctx, h, "workspace-runner", claimRequest{Free: &free})
				if err != nil {
					t.Fatal(err)
				}
				return out["runs"].([]object)
			}
			active := workspaceEnqueue(t, db, "target", "actor", "", "")
			if runs := claimNext(); len(runs) != 1 || obj(runs[0]["run"])["id"] != active {
				t.Fatalf("failed to dispatch first run: %v", runs)
			}
			for range 2 {
				if err := transact(ctx, db, func(tx *sql.Tx) error {
					return requestWorkspaceReset(ctx, tx, "sample", "target", "actor", now)
				}); err != nil {
					t.Fatal(err)
				}
			}
			rows, err := query(ctx, db, `SELECT id,poisoned FROM ag_sessions ORDER BY id`)
			if err != nil || len(rows) != 2 || !truth(rows[0]["poisoned"]) || truth(rows[1]["poisoned"]) {
				t.Fatalf("only the target subject’s sessions should be poisoned: %v, %v", rows, err)
			}
			next := workspaceEnqueue(t, db, "target", "actor", "", active)
			if runs := claimNext(); len(runs) != 0 {
				t.Fatalf("dispatched a second run while the subject was active: %v", runs)
			}
			// A conflicting dispatch that rolls back must leave both requests pending.
			conflict := errors.New("dispatch conflict")
			err = transact(ctx, db, func(tx *sql.Tx) error {
				clean, err := consumeWorkspaceResets(ctx, tx, "sample", "target", next, now)
				if err != nil || !clean {
					t.Fatalf("the blocked claim lost the pending resets: clean=%v, err=%v", clean, err)
				}
				return conflict
			})
			if !errors.Is(err, conflict) {
				t.Fatalf("expected dispatch conflict, got %v", err)
			}
			workspaceExec(t, db, `UPDATE ag_runs SET status='completed',session_id='old-session' WHERE id=?`, active)
			// An earlier run can finish after reset and leave a new resumable session.
			workspaceExec(t, db, `UPDATE ag_sessions SET poisoned=FALSE WHERE id='target'`)
			runs := claimNext()
			if len(runs) != 1 || obj(runs[0]["run"])["id"] != next || obj(runs[0]["workspace"])["clean"] != true || obj(runs[0]["prompt"])["session"] != "fresh" {
				t.Fatalf("the successful claim should reset the workspace and start a fresh session: %v", runs)
			}
			rows, err = query(ctx, db, `SELECT consumed_by_run_id,consumed_at FROM ag_workspace_resets`)
			if err != nil || len(rows) != 2 {
				t.Fatalf("expected both reset requests: %v, %v", rows, err)
			}
			for _, row := range rows {
				if row["consumed_by_run_id"] != next || row["consumed_at"] == nil {
					t.Fatalf("reset request was not consumed by the successful claim: %v", row)
				}
			}
			workspaceExec(t, db, `UPDATE ag_runs SET status='completed' WHERE id=?`, next)
			last := workspaceEnqueue(t, db, "target", "actor", "", next)
			runs = claimNext()
			if len(runs) != 1 || obj(runs[0]["run"])["id"] != last || obj(runs[0]["workspace"])["clean"] != nil {
				t.Fatalf("the following run should reuse its workspace: %v", runs)
			}
		})
	}
}
