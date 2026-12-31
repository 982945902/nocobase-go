package runs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/stockdb"
)

func testDB(t *testing.T, postgres bool) *sql.DB {
	t.Helper()
	cfg := config.Database{Dialect: "sqlite", Filename: filepath.Join(t.TempDir(), "runs.sqlite")}
	open := func(cfg config.Database) *sql.DB {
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
	if postgres {
		socket := os.Getenv("NB_DATABASE_TEST_PG_HOST")
		if socket == "" {
			t.Skip("requires isolated PostgreSQL")
		}
		cfg = config.Database{Dialect: "postgres", Host: socket, Port: 5432, Username: os.Getenv("NB_DATABASE_TEST_PG_USERNAME"), Database: "postgres"}
		admin := open(cfg)
		cfg.Database = "runs_test_" + newID()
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
	db := open(cfg)
	if _, err := stockdb.Install(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	return db
}

func oracleRunDB(t *testing.T) *sql.DB {
	t.Helper()
	dir := os.Getenv("NB_AGENTS_TEST_ORACLE_ROOT")
	if dir == "" {
		t.Skip("requires an installed private Oracle stock fixture")
	}
	cfg, err := config.Load(config.Options{Root: dir, BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal("loading Oracle fixture config")
	}
	manager, err := database.NewManager(cfg.Database, cfg.Paths.Storage)
	if err != nil {
		t.Fatal("configuring Oracle fixture")
	}
	t.Cleanup(func() { _ = manager.Close() })
	db, err := manager.Open(t.Context(), "")
	if err != nil || !database.IsOracle(db) {
		t.Fatal("opening Oracle fixture")
	}
	t.Cleanup(func() {
		ctx := context.Background()
		for _, table := range []string{`"ag_run_events"`, `"ag_run_briefs"`, `"ag_run_usage"`, `"ag_run_inputs"`, `"ag_run_tokens"`, `"ag_run_repos"`} {
			if _, err := db.ExecContext(ctx, `DELETE FROM `+table+` WHERE "run_id" IN (SELECT "id" FROM "ag_runs" WHERE "agent_id"='probe-agent')`); err != nil {
				t.Error(err)
			}
		}
		for _, table := range []string{`"ag_sessions"`, `"ag_run_requests"`, `"ag_runs"`} {
			if _, err := db.ExecContext(ctx, `DELETE FROM `+table+` WHERE "agent_id"='probe-agent'`); err != nil {
				t.Error(err)
			}
		}
		for table, id := range map[string]string{`"ag_conversations"`: "probe-subject", `"ag_jobs"`: "probe-job", `"ag_runners"`: "probe-runner", `"ag_agents"`: "probe-agent"} {
			if _, err := db.ExecContext(ctx, `DELETE FROM `+table+` WHERE "id"=?`, id); err != nil {
				t.Error(err)
			}
		}
	})
	return db
}

func TestRunDispatchLifecycle(t *testing.T) {
	for _, dialect := range []string{"SQLite", "Postgres", "Oracle"} {
		t.Run(dialect, func(t *testing.T) {
			var db *sql.DB
			if dialect == "Oracle" {
				db = oracleRunDB(t)
			} else {
				db = testDB(t, dialect == "Postgres")
			}
			ctx := t.Context()
			h := &host.Host{DB: db}
			now := instant()
			stamp := database.UTCDateTime(now)
			exec := func(stmt string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, stmt, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`INSERT INTO "ag_agents"("id","name","access","owner_user_id","tool","created_at","updated_at") VALUES('probe-agent','Probe','ownerOnly','actor','codex',?,?)`, stamp, stamp)
			exec(`INSERT INTO "ag_runners"("id","name","hostname","os","arch","version","protocol_version","tools","features","trust","owner_user_id","accept_jobs","created_at","updated_at") VALUES('probe-runner','Runner','local','linux','x64','1',18,?,?,'team','actor',TRUE,?,?)`, `[{"kind":"codex","authenticated":true}]`, `["jobs.build"]`, stamp, stamp)
			exec(`INSERT INTO "ag_conversations"("id","user_id","agent_id","title_source","category","source","last_message_at","created_at","updated_at") VALUES('probe-subject','actor','probe-agent','agent','chat','panel',?,?,?)`, stamp, stamp, stamp)
			in := EnqueueInput{AgentID: "probe-agent", SubjectKind: "conversation", SubjectID: "probe-subject", ActorUserID: "actor", Text: "hello", MaxAttempts: 2}
			generationErr := errors.New("ID generator failed")
			calls := 0
			if _, err := Enqueue(ctx, db, in, func() (string, error) {
				calls++
				if calls == 1 {
					return "9000000000000000001", nil
				}
				return "", generationErr
			}); !errors.Is(err, generationErr) {
				t.Fatalf("enqueue should return the input ID failure, got %v", err)
			}
			if _, err := one(ctx, db, `SELECT "id" FROM "ag_runs" WHERE "id"='9000000000000000001'`); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("run survived a failed input ID allocation: %v", err)
			}
			in.AvailableAt = timestamp(time.Now().Add(time.Hour))
			id, err := Enqueue(ctx, db, in)
			if err != nil {
				t.Fatal(err)
			}
			in.Text = "second"
			in.AvailableAt = timestamp(time.Now().Add(-time.Hour))
			merged, err := Enqueue(ctx, db, in)
			if err != nil || merged != id {
				t.Fatalf("expected queued merge: %s %v", merged, err)
			}
			free := 1
			offer, err := claim(ctx, h, "probe-runner", claimRequest{Free: &free})
			if err != nil {
				t.Fatal(err)
			}
			offered := offer["runs"].([]object)
			if len(offered) != 1 {
				t.Fatal("claim must dispatch the queued run")
			}
			payload := offered[0]
			if attempt, ok := obj(payload["run"])["attempt"].(int); !ok || attempt != 1 {
				t.Fatalf("first dispatch must report numeric attempt 1: %v", obj(payload["run"])["attempt"])
			}
			brief, err := runBrief(ctx, db, id)
			if err != nil || brief["attempt"] != 1 || !strings.HasPrefix(text(obj(brief["layers"])["task"]), "Conversation chat-probe-subject\n\nactor wrote to you.") || brief["prompt"] != obj(payload["prompt"])["system"] {
				t.Fatalf("run brief did not preserve the conversation task and delivered prompt: %v", err)
			}
			credential := obj(obj(obj(payload["cli"])["credential"])["content"])
			req := httptest.NewRequest("GET", "/api/agents/runs/current", nil)
			req.Header.Set("x-nocobase-run-token", text(credential["token"]))
			verified, actor, _, err := ResolveRun(req, h)
			if err != nil || verified != id || actor.ID != "actor" {
				t.Fatal("claim must mint a valid actor credential", err)
			}
			mux := http.NewServeMux()
			if err = Register(mux, h); err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			var current struct {
				Data struct {
					RunID  string
					Inputs []object
				}
			}
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &current) != nil || current.Data.RunID != id || len(current.Data.Inputs) != 2 {
				t.Fatalf("current run should expose its own pending inputs; HTTP %d", w.Code)
			}
			w = httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest("GET", req.URL.Path, nil))
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("current run without credentials: HTTP %d", w.Code)
			}
			onlineToken := "fgo_" + text(credential["token"])[len("fgr_"):]
			exec(`UPDATE "ag_run_tokens" SET "token_hash"=? WHERE "run_id"=?`, tokenHash(onlineToken), id)
			foreign := httptest.NewRequest("GET", req.URL.Path, nil)
			foreign.Header.Set("x-nocobase-run-token", onlineToken)
			if resolved, _, _, err := ResolveRun(foreign, h); err != nil || resolved != "" {
				t.Fatalf("run resolver recognized the OnlineAgent credential: %q %v", resolved, err)
			}
			w = httptest.NewRecorder()
			mux.ServeHTTP(w, foreign)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("current run accepted an OnlineAgent credential with a matching digest: HTTP %d", w.Code)
			}
			exec(`UPDATE "ag_run_tokens" SET "token_hash"=? WHERE "run_id"=?`, tokenHash(text(credential["token"])), id)
			start, err := runWork.report(ctx, h, "probe-runner", id, "start", object{"acceptsInput": true})
			if err != nil || start["status"] != "running" {
				t.Fatalf("run should start: %v %v", start, err)
			}
			body := object{"events": []any{object{"seq": 1, "at": now, "type": "message", "content": "result"}}}
			event, err := runWork.report(ctx, h, "probe-runner", id, "events", body)
			if err != nil || number(event["accepted"]) != 1 {
				t.Fatalf("event should persist: %v %v", event, err)
			}
			event, err = runWork.report(ctx, h, "probe-runner", id, "events", body, func() (string, error) {
				return "", generationErr
			})
			if err != nil || number(event["duplicates"]) != 1 {
				t.Fatalf("event retry should be idempotent: %v %v", event, err)
			}
			completion := object{"summary": "done", "handledInputIds": []any{}, "sessionId": "probe-session", "repos": []any{object{"url": "https://example.invalid/repo", "branch": "main", "pushed": false}}}
			if _, err = runWork.report(ctx, h, "probe-runner", id, "complete", completion); err == nil {
				t.Fatal("run completed with unhandled inputs")
			}
			handled := []any{}
			for _, input := range payload["inputs"].([]object) {
				handled = append(handled, input["id"])
			}
			completion["handledInputIds"] = handled
			complete, err := runWork.report(ctx, h, "probe-runner", id, "complete", completion)
			if err != nil || complete["status"] != "completed" {
				t.Fatalf("run should complete: %v %v", complete, err)
			}
			if _, _, _, err = ResolveRun(req, h); err == nil {
				t.Fatal("completed run credential was accepted")
			}
			n, err := purge(ctx, db, 14, time.Now().AddDate(0, 0, 15))
			if err != nil || n != 1 {
				t.Fatalf("run data should purge: %d %v", n, err)
			}
			if row, err := lookup(ctx, db, `"ag_runs"`, id, "Run"); err != nil || row["status"] != "completed" {
				t.Fatal("purge removed the run", err)
			}
			resumeID, err := Enqueue(ctx, db, in)
			if err != nil {
				t.Fatal(err)
			}
			offer, err = claim(ctx, h, "probe-runner", claimRequest{Free: &free})
			if err != nil {
				t.Fatal(err)
			}
			offered = offer["runs"].([]object)
			if len(offered) != 1 || obj(offered[0]["prompt"])["resumeSessionId"] != "probe-session" {
				t.Fatal("next dispatch must resume the saved session")
			}
			if _, err := runWork.report(ctx, h, "probe-runner", resumeID, "start", nil); err != nil {
				t.Fatal(err)
			}
			resumeInput := offered[0]["inputs"].([]object)[0]
			completion["handledInputIds"] = []any{resumeInput["id"]}
			completion["sessionId"] = "probe-resumed-session"
			if _, err := runWork.report(ctx, h, "probe-runner", resumeID, "complete", completion); err != nil {
				t.Fatal(err)
			}
			for _, user := range []string{"actor", "requester"} {
				exec(`INSERT INTO "user" ("id","name","email","created_at","updated_at") VALUES (?,?,?,?,?)`, user, user, user+"@example.test", stamp, stamp)
			}
			reqID, err := Enqueue(ctx, db, EnqueueInput{AgentID: in.AgentID, SubjectID: in.SubjectID, ActorUserID: "requester", ResponsibleUserID: "actor", RequireConfirmation: true, Text: "requested"})
			if err != nil {
				t.Fatal(err)
			}
			confirmation, err := mutate(ctx, db, func(tx *sql.Tx) (object, error) {
				return settleRequest(ctx, tx, h, reqID, "actor", "confirm", nil, runIDGenerator(nil))
			})
			if err != nil || obj(confirmation["request"])["status"] != "confirmed" {
				t.Fatalf("request should confirm: %v %v", confirmation, err)
			}
			approvedID := text(obj(confirmation["run"])["runId"])
			cancel, err := mutate(ctx, db, func(tx *sql.Tx) (object, error) { return CancelTx(ctx, tx, approvedID, "actor") })
			if err != nil || cancel["status"] != "cancelled" {
				t.Fatalf("queued run should cancel: %v %v", cancel, err)
			}
			row, err := lookup(ctx, db, `"ag_runs"`, approvedID, "Run")
			if err != nil {
				t.Fatal(err)
			}
			retry, err := mutate(ctx, db, func(tx *sql.Tx) (object, error) { return retryRun(ctx, tx, h, row, "actor", "api") })
			if err != nil || retry["retryOfRunId"] != approvedID {
				t.Fatalf("retry should link the cancelled run: %v %v", retry, err)
			}
			exec(`INSERT INTO "ag_jobs"("id","kind","executor","actor_user_id","via","spec","created_at","updated_at") VALUES('probe-job','build','build','actor','runner',?,?,?)`, `{"kind":"build"}`, stamp, stamp)
			offer, err = claim(ctx, h, "probe-runner", claimRequest{Free: &free})
			if err != nil {
				t.Fatal(err)
			}
			if jobs, ok := offer["jobs"].([]object); !ok || len(jobs) != 1 {
				t.Fatal("build job should claim before queued run")
			}
			if _, err = jobWork.report(ctx, h, "probe-runner", "probe-job", "start", nil); err != nil {
				t.Fatal(err)
			}
			if _, err = jobWork.report(ctx, h, "probe-runner", "probe-job", "complete", object{"result": object{"kind": "build", "exitCode": 0}}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
