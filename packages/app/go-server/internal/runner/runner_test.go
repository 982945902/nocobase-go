package runner

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nocobase.local/server/internal/agentprotocol"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/runners"
	"nocobase.local/server/internal/agents/runs"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/secrets"
	"nocobase.local/server/internal/stockdb"
)

func TestLoopbackRunLifecycle(t *testing.T) {
	loopbackRunLifecycle(t, false)
}

func TestPostgresLoopbackRunLifecycle(t *testing.T) {
	loopbackRunLifecycle(t, true)
}

func loopbackRunLifecycle(t *testing.T, postgres bool) {
	temp := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	open := func(cfg config.Database) *sql.DB {
		manager, err := database.NewManager(cfg, temp)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { manager.Close() })
		db, err := manager.Open(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	var db *sql.DB
	if postgres {
		socket := os.Getenv("NB_DATABASE_TEST_PG_HOST")
		if socket == "" {
			t.Skip("requires isolated PostgreSQL")
		}
		cfg := config.Database{Dialect: "postgres", Host: socket, Port: 5432, Username: os.Getenv("NB_DATABASE_TEST_PG_USERNAME"), Database: "postgres"}
		admin := open(cfg)
		cfg.Database = "runner_loop_" + strings.ToLower(rand.Text())
		if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+cfg.Database+" TEMPLATE nocobase_reference"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := admin.ExecContext(context.Background(), "DROP DATABASE "+cfg.Database); err != nil {
				t.Error(err)
			}
		})
		db = open(cfg)
	} else {
		db = open(config.Database{Dialect: "sqlite", Filename: filepath.Join(temp, "runner.sqlite")})
		if _, err := stockdb.Install(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	now := stamp()
	const token = "registration-secret"
	exec(`INSERT INTO "user" (id,name,email,created_at,updated_at) VALUES ('actor','actor','actor@example.test',?,?)`, now, now)
	exec(`INSERT INTO ag_registration_tokens (id,token_hash,created_by_id,trust,enabled_tools,slots,expires_at,created_at) VALUES('t',?,'actor','team','["codex"]',1,?,?)`, fmt.Sprintf("%x", sha256.Sum256([]byte(token))), time.Now().UTC().Add(time.Hour).Format(time.RFC3339), now)
	exec(`INSERT INTO ag_agents(id,name,access,owner_user_id,tool,created_at,updated_at) VALUES('runner-agent','Probe','ownerOnly','actor','codex',?,?)`, now, now)
	exec(`INSERT INTO ag_conversations(id,user_id,agent_id,title_source,category,source,last_message_at,created_at,updated_at) VALUES('runner-subject','actor','runner-agent','agent','chat','panel',?,?,?)`, now, now, now)
	exec(`INSERT INTO ag_skills(id,slug,name,description,current_version,created_at,updated_at) VALUES('runner-skill','test-skill','test-skill','Test skill',1,?,?)`, now, now)
	exec(`INSERT INTO ag_skill_versions(id,skill_id,version,name,description,content,manifest,content_hash,created_at) VALUES('runner-skill-v1','runner-skill',1,'test-skill','Test skill','Skill test body','[]','runner-test-content-hash',?)`, now)
	exec(`INSERT INTO ag_skill_attachments(id,skill_id,scope,scope_id,created_at) VALUES('runner-skill-a1','runner-skill','global','default',?)`, now)
	origin, sha := localRepository(t)
	keys := []config.SecretKey{{Version: 1, Key: strings.Repeat("ab", 32)}}
	workspace := fields{"actorUserIds": []string{"actor"}, "repos": []fields{{"url": origin, "path": "source", "branch": "agent/test", "defaultBranch": "main"}}, "mounts": []fields{{"name": "materials", "target": "materials", "files": []fields{{"path": "README.md", "content": "configured mount"}}}}}
	var access *host.AccessProviders
	var checkRemote func(string)
	if postgres {
		access, checkRemote = localGrantRepo(t, origin, workspace)
	}
	deployment, err := json.Marshal(fields{"agents": fields{"runWorkspaces": fields{"conversation": fields{"runner-subject": workspace}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(temp, "config.json"), deployment, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{Root: temp, BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	cfg.App = config.App{Name: "nocobase", PublicAPIURL: "/api"}
	cfg.SecretKeys = keys
	h := &host.Host{DB: db, Config: cfg, Access: access, Subjects: map[string]host.SubjectBinding{"conversation": {QuotaWait: true}}}
	mux := http.NewServeMux()
	if err := runners.Register(mux, h, runs.RevokeRunner); err != nil {
		t.Fatal(err)
	}
	if err := runs.Register(mux, h); err != nil {
		t.Fatal(err)
	}
	var dropped, heartbeat, renewal, cancelAck, uploads atomic.Int32
	var lateMode, lateReports atomic.Int32
	var inventoryReports atomic.Int32
	renewed := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == runnerRoute+"/workspaces" {
			inventoryReports.Add(1)
		}
		if r.URL.Path == "/upload-build" {
			body, err := io.ReadAll(r.Body)
			if err != nil || string(body) != "test content\n" || r.Method != http.MethodPut || r.Header.Get("X-Build-Ticket") != "upload-secret" || r.Header.Get("x-nocobase-runner-key") != "" {
				t.Error("build output upload did not match its contract")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			uploads.Add(1)
			_, _ = io.WriteString(w, `{"stored":true}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/complete") && lateMode.Load() != 0 {
			mode := lateMode.Load()
			id := strings.TrimSuffix(r.URL.Path, "/complete")
			id = id[strings.LastIndexByte(id, '/')+1:]
			n := lateReports.Add(1)
			if n == 1 {
				merged, err := runs.EnqueueForHost(ctx, h, runs.EnqueueInput{AgentID: "runner-agent", SubjectID: "runner-subject", ActorUserID: "actor", Text: "new comment", MaxAttempts: 1})
				if err != nil || merged != id {
					t.Error("late input did not merge", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
			}
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, r)
			if n == 1 {
				if response.Code != 400 || !strings.Contains(response.Body.String(), "RUN_INPUT_PENDING") {
					t.Errorf("late comment was not deferred: %d", response.Code)
				}
				if mode == 2 {
					changed, err := db.ExecContext(ctx, `UPDATE ag_run_inputs SET handled_at=? WHERE run_id=? AND handled_at IS NULL AND delivered_at IS NULL`, stamp(), id)
					if err != nil {
						t.Error(err)
					} else if rows, _ := changed.RowsAffected(); rows != 1 {
						t.Error("withdrew unexpected inputs", rows)
					}
				}
			} else if n != 2 || response.Code != 200 {
				t.Errorf("unexpected completion %d: HTTP %d", n, response.Code)
			}
			w.WriteHeader(response.Code)
			_, _ = w.Write(response.Body.Bytes())
			return
		}
		if strings.HasSuffix(r.URL.Path, "/events") && dropped.CompareAndSwap(0, 1) {
			original := httptest.NewRecorder()
			mux.ServeHTTP(original, r)
			if original.Code != http.StatusOK {
				t.Errorf("first event request: HTTP %d", original.Code)
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/heartbeat") {
			heartbeat.Add(1)
		}
		if strings.HasSuffix(r.URL.Path, "/lease") && renewal.Add(1) == 1 {
			close(renewed)
		}
		if strings.HasSuffix(r.URL.Path, "/cancelAck") {
			cancelAck.Add(1)
		}
		mux.ServeHTTP(w, r)
	}))
	defer server.Close()
	store, err := NewStore(filepath.Join(temp, "state"), filepath.Join(temp, "work"))
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	settings := Settings{Name: "Go Integration", Slots: 1, Trusted: true, AllowSkills: true, AllowBuildJobs: true, AllowLocalRepos: true, AllowCheckout: true, AllowMounts: true, Plugins: map[string]Plugin{"codex": {Path: exe, Args: []string{"-test.run=^TestPluginProcess$"}}}}
	registration, err := store.Register(ctx, settings, RegisterOptions{Server: server.URL, Token: token, CLI: map[string]string{"nocobase": exe}})
	if err != nil {
		t.Fatal(err)
	}
	c, err := store.connect(registration)
	if err != nil || c.RunnerKey == "" {
		t.Fatalf("missing registration credential: %v", err)
	}
	untrusted := settings
	untrusted.Trusted = false
	if err := store.Run(ctx, untrusted, nil); err == nil {
		t.Fatal("runner started without explicit trust")
	}
	other, err := NewStore(filepath.Join(temp, "other-state"), filepath.Join(temp, "other-work"))
	if err != nil {
		t.Fatal(err)
	}
	const otherToken = "second-registration-secret"
	exec(`INSERT INTO ag_registration_tokens (id,token_hash,created_by_id,trust,enabled_tools,slots,expires_at,created_at) VALUES('other-t',?,'actor','team','["codex"]',1,?,?)`, fmt.Sprintf("%x", sha256.Sum256([]byte(otherToken))), time.Now().UTC().Add(time.Hour).Format(time.RFC3339), now)
	otherRegistration, err := other.Register(ctx, settings, RegisterOptions{Server: server.URL, Token: otherToken, Name: "another runner"})
	if err != nil {
		t.Fatal(err)
	}
	otherConnection, err := other.connect(otherRegistration)
	if err != nil {
		t.Fatal(err)
	}
	leasedMount := func(runID, key, name string, want int) []byte {
		t.Helper()
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+runnerRoute+"/runs/"+runID+"/mounts/"+name, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("x-nocobase-runner-key", key)
		r.Header.Set("x-nocobase-protocol", protocolVersion)
		response, err := server.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if response.StatusCode != want || err != nil {
			t.Fatalf("mount %s: HTTP %d, want %d: %s (%v)", name, response.StatusCode, want, body, err)
		}
		return body
	}
	registration.HeartbeatMS = 1000
	registration.LeaseMS = 1000
	if postgres {
		existing, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err = writeJSON(filepath.Join(store.Home, "policy.json"), fields{"apps": fields{registration.Key: fields{"directories": directoryGrant{RunnerID: registration.RunnerID, Paths: []string{existing}}}}}); err != nil {
			t.Fatal(err)
		}
		repos := workspace["repos"].([]fields)
		for _, r := range repos {
			r["kind"] = "repo"
		}
		workspace["dirs"] = append(repos, fields{"kind": "directory", "name": "Offline workspace", "runnerId": registration.RunnerID, "scopeId": "local-work", "path": existing})
		delete(workspace, "repos")
		if err = writeJSON(filepath.Join(temp, "config.json"), fields{"agents": fields{"runWorkspaces": fields{"conversation": fields{"runner-subject": workspace}}}}); err != nil {
			t.Fatal(err)
		}
		local, err := config.Load(config.Options{Root: temp, BaseEnv: map[string]string{}})
		if err != nil {
			t.Fatal(err)
		}
		local.App = cfg.App
		local.SecretKeys = keys
		h.Config = local
		exec(`UPDATE ag_skill_attachments SET scope='workdir',scope_id='local-work' WHERE id='runner-skill-a1'`)
		exec(`INSERT INTO ag_runner_variables(id,scope,scope_id,name,created_by_id,updated_by_id,created_at,updated_at) VALUES ('local-var','workdir','local-work','LOCAL_FIXTURE','actor','actor',?,?)`, now, now)
		registration.Variables["LOCAL_FIXTURE"] = "workdir-only"
	}
	if err := store.saveRegistration(registration); err != nil {
		t.Fatal(err)
	}
	var runErr error
	stopped := make(chan struct{})
	daemonCtx, stopDaemon := context.WithCancel(ctx)
	defer func() { stopDaemon(); <-stopped }()
	go func() {
		runErr = store.Run(daemonCtx, settings, slog.New(slog.NewTextHandler(io.Discard, nil)))
		close(stopped)
	}()
	enqueue := func(text string) string {
		t.Helper()
		id, err := runs.EnqueueForHost(ctx, h, runs.EnqueueInput{AgentID: "runner-agent", SubjectID: "runner-subject", ActorUserID: "actor", Text: text, MaxAttempts: 1})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	first := enqueue("initial")
	waitStatus(t, ctx, db, first, "running")
	if body := leasedMount(first, c.RunnerKey, "materials", http.StatusOK); !strings.Contains(string(body), "configured mount") {
		t.Fatal("held mount body missing")
	}
	leasedMount(first, "", "materials", http.StatusUnauthorized)
	leasedMount(first, otherConnection.RunnerKey, "materials", http.StatusForbidden)
	leasedMount(first, c.RunnerKey, "other", http.StatusNotFound)
	select {
	case <-renewed:
	case <-ctx.Done():
		t.Fatal("runner did not renew its lease")
	}
	if merged := enqueue("follow-up"); merged != first {
		t.Fatal("follow-up should reach the held run")
	}
	dir := waitStatus(t, ctx, db, first, "completed")
	assertUsage := func(id string, rows, tokens int) {
		t.Helper()
		var count, input, output, read, write, reasoning int
		err := db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(input_tokens),0),COALESCE(SUM(output_tokens),0),COALESCE(SUM(cache_read_tokens),0),COALESCE(SUM(cache_write_tokens),0),COALESCE(SUM(reasoning_tokens),0) FROM ag_run_usage WHERE run_id=?`, id).Scan(&count, &input, &output, &read, &write, &reasoning)
		if err != nil || count != rows || input != tokens || output != rows*4 || read != rows*2 || write != rows*3 || reasoning != rows {
			t.Fatalf("usage rows=%d input=%d output=%d read=%d write=%d reasoning=%d err=%v", count, input, output, read, write, reasoning, err)
		}
	}
	assertUsage(first, 1, 23)
	var observed string
	if err := db.QueryRowContext(ctx, `SELECT execution_history FROM ag_runs WHERE id=?`, first).Scan(&observed); err != nil {
		t.Fatal(err)
	}
	var entries []struct {
		ActualModels                     []string
		ActualEffort, ActualEffortSource string
	}
	if err := json.Unmarshal([]byte(observed), &entries); err != nil || len(entries) != 1 || strings.Join(entries[0].ActualModels, ",") != "observed,final" || entries[0].ActualEffort != "high" || entries[0].ActualEffortSource != "plugin" {
		t.Fatal("execution history did not preserve observed and terminal models and effort", err)
	}
	if checkRemote != nil {
		checkRemote(dir)
		var verified int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM ag_run_repos WHERE run_id=? AND pushed AND head_sha=? AND failure_reason IS NULL`, first, sha).Scan(&verified); err != nil || verified != 3 {
			t.Fatalf("expected three clean checkouts reachable on the remote, got %d: %v", verified, err)
		}
	}
	if body := leasedMount(first, c.RunnerKey, "materials", http.StatusBadRequest); !strings.Contains(string(body), `"reason":"RUN_NOT_ACTIVE"`) {
		t.Fatal("completed run retained its mount lease")
	}
	if gitFile, err := os.ReadFile(filepath.Join(dir, "source", "input.txt")); err != nil || string(gitFile) != "test content\n" {
		t.Fatalf("repository checkout missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "materials")); !os.IsNotExist(err) {
		t.Fatal("private mount in shared checkout", err)
	}
	if heartbeat.Load() < 1 || renewal.Load() < 1 || dropped.Load() != 1 {
		t.Fatal("heartbeat, lease renewal and event retry must all run")
	}
	var count, handled int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ag_run_events WHERE run_id=? AND type IN ('input','text')`, first).Scan(&count); err != nil || count != 4 {
		t.Fatalf("event retransmission produced %d records, want 4: %v", count, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ag_run_inputs WHERE run_id=? AND handled_at IS NOT NULL`, first).Scan(&handled); err != nil || handled != 2 {
		t.Fatalf("handled input count %d: %v", handled, err)
	}
	var text string
	if err := db.QueryRowContext(ctx, `SELECT content FROM ag_run_events WHERE run_id=? AND type='text' ORDER BY seq LIMIT 1`, first).Scan(&text); err != nil || text != "handled initial: [redacted]" {
		t.Fatalf("run credential escaped redaction: %q, %v", text, err)
	}
	waitCleanup := func() {
		t.Helper()
		deadline := time.NewTimer(5 * time.Second)
		defer deadline.Stop()
		for {
			pending, err := os.ReadDir(filepath.Join(store.Home, "runs", "pending"))
			if err != nil {
				t.Fatal(err)
			}
			if len(pending) == 0 {
				break
			}
			select {
			case <-deadline.C:
				t.Fatal("runner did not settle the completion receipt")
			case <-time.After(10 * time.Millisecond):
			}
		}
		if files, err := os.ReadDir(filepath.Join(store.Home, "runs", "private")); err != nil || len(files) != 0 {
			t.Fatalf("private run files survived completion: %v", err)
		}
	}
	waitCleanup()
	for _, mode := range []int32{1, 2} {
		lateReports.Store(0)
		lateMode.Store(mode)
		id := enqueue("first turn")
		if waitStatus(t, ctx, db, id, "completed") != dir || lateReports.Load() != 2 {
			t.Fatal("late input changed workspace or completion count")
		}
		waitCleanup()
		lateMode.Store(0)
		var attempts, inputs, events, turns int
		var summary, session string
		err := db.QueryRowContext(ctx, `SELECT attempt,summary,session_id,(SELECT COUNT(*) FROM ag_run_inputs WHERE run_id=r.id AND handled_at IS NOT NULL),(SELECT COUNT(*) FROM ag_run_events WHERE run_id=r.id AND type='input'),(SELECT COUNT(*) FROM ag_run_events WHERE run_id=r.id AND type='text') FROM ag_runs r WHERE id=?`, id).Scan(&attempts, &summary, &session, &inputs, &events, &turns)
		if err != nil || attempts != 1 || inputs != 2 || session != "late-session" {
			t.Fatal("late delivery lost inputs or session", err, attempts, inputs)
		}
		if mode == 1 {
			if events != 2 || turns != 2 || summary != "new comment" {
				t.Fatal("late turn was not delivered exactly once", events, turns)
			}
			assertUsage(id, 2, 14)
		} else {
			if events != 1 || turns != 1 || summary != "first turn" {
				t.Fatal("withdrawal launched a spurious turn", events, turns)
			}
			assertUsage(id, 1, 5)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "old-work"), []byte("prior contents"), 0600); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO ag_conversation_messages(id,conversation_id,seq,role,content,search_text,created_at,updated_at) VALUES ('previous','runner-subject',1,'assistant','{"type":"text","content":"prior conversation"}','prior conversation',?,?)`, stamp(), stamp())
	quotaID := enqueue("resume after quota")
	if resumed := waitStatus(t, ctx, db, quotaID, "completed"); resumed != dir {
		t.Fatal("quota continuation changed working directory")
	}
	waitCleanup()
	assertUsage(quotaID, 2, 18)
	var prep struct{ Hash string }
	if err := readJSON(store.preparationPath(filepath.Join(dir, "source")), &prep); err != nil || prep.Hash == "" {
		t.Fatal("successful run did not confirm preparation", err)
	}
	var attempt int
	var saved, history string
	if err := db.QueryRowContext(ctx, `SELECT attempt,session_id,execution_history FROM ag_runs WHERE id=?`, quotaID).Scan(&attempt, &saved, &history); err != nil || attempt != 2 || saved != "quota-session" {
		t.Fatal("quota continuation did not retain session", err)
	}
	var samples, exhausted int
	if err := db.QueryRowContext(ctx, `SELECT jsonb_array_length(quota_usage::jsonb), jsonb_array_length(unavailable_models::jsonb) FROM ag_runners WHERE id=?`, registration.RunnerID).Scan(&samples, &exhausted); err != nil || samples != 2 || exhausted != 1 {
		t.Fatal("live quota did not preserve both samples and exactly one mark", err, samples, exhausted)
	}
	var executions []struct {
		FailureReason string
		Quota         agentprotocol.QuotaReport
	}
	if err := json.Unmarshal([]byte(history), &executions); err != nil || len(executions) != 2 || executions[0].FailureReason != "toolQuota" || len(executions[0].Quota.Windows) != 1 || executions[0].Quota.Windows[0].Target != "codex" {
		t.Fatal("quota history did not retain only the exhausted window", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "source", "continued")); err != nil {
		t.Fatal("strict continuation did not see local progress", err)
	}
	for _, pinned := range []string{"", "expected-session"} {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		id, err := runs.EnqueueTxForHost(ctx, tx, h, runs.EnqueueInput{AgentID: "runner-agent", SubjectID: "runner-subject", ActorUserID: "actor", Text: "strict check", MaxAttempts: 1, Requires: []string{"strictSession"}})
		if err == nil {
			_, err = tx.ExecContext(ctx, `UPDATE ag_runs SET runner_pin_id=?, session_id=NULLIF(?,''),fresh_session=FALSE WHERE id=?`, registration.RunnerID, pinned, id)
		}
		if err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err = tx.Commit(); err != nil {
			t.Fatal(err)
		}
		h.Work.Notify()
		waitStatus(t, ctx, db, id, "failed")
		var reason, actual string
		if err := db.QueryRowContext(ctx, `SELECT failure_reason,COALESCE(session_id,'') FROM ag_runs WHERE id=?`, id).Scan(&reason, &actual); err != nil || reason != "sessionUnavailable" || actual != pinned {
			t.Fatal("strict session failure changed identity or reason", err, reason)
		}
		_, err = os.Stat(filepath.Join(dir, "strict-plugin-started"))
		if pinned == "" && !os.IsNotExist(err) || pinned != "" && err != nil {
			t.Fatal("strict plugin execution guard", err)
		}
	}
	exec(`INSERT INTO ag_workspace_resets (id,subject_kind,subject_id,requested_by_id,requested_at) VALUES('reset','conversation','runner-subject','actor',?)`, stamp())
	second := enqueue("wait for cancellation")
	if secondDir := waitStatus(t, ctx, db, second, "running"); secondDir != dir {
		t.Fatal("reset must reuse the managed workspace path")
	}
	if _, err := os.Stat(filepath.Join(dir, "old-work")); !os.IsNotExist(err) {
		t.Fatalf("workspace reset retained old work: %v", err)
	}
	started := time.NewTicker(20 * time.Millisecond)
	defer started.Stop()
waitForPlugin:
	for {
		if _, err := os.Stat(filepath.Join(dir, "plugin-waiting")); err == nil {
			break waitForPlugin
		}
		select {
		case <-started.C:
		case <-ctx.Done():
			t.Fatal("cancellation plugin did not start")
		}
	}
	exec(`UPDATE ag_runs SET cancel_requested_at=? WHERE id=?`, stamp(), second)
	waitStatus(t, ctx, db, second, "cancelled")
	assertUsage(second, 1, 8)
	if _, err := os.Stat(store.preparationPath(filepath.Join(dir, "source"))); !os.IsNotExist(err) {
		t.Fatal("cleaned and cancelled checkout retained a preparation marker", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT session_id FROM ag_runs WHERE id=?`, second).Scan(&saved); err != nil || saved != "cancellation-session" {
		t.Fatal("cancel did not preserve confirmed session", err)
	}
	if cancelAck.Load() != 1 {
		t.Fatalf("expected one cancellation acknowledgment, got %d", cancelAck.Load())
	}
	if files, err := os.ReadDir(filepath.Join(store.Home, "runs", "private")); err != nil || len(files) != 0 {
		t.Fatalf("private run files survived cancellation: %v", err)
	}
	box, err := secrets.New(keys, "@nocobase/app-plugin-agents/variables")
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := box.Seal("job-specific-secret", "team", "", "BUILD_SECRET")
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO ag_secrets(id, scope, scope_id, name, value_encrypted, team_runners_only, created_at, updated_at) VALUES ('runner-job-secret','team','','BUILD_SECRET',?,TRUE,?,?)`, sealed, stamp(), stamp())
	exec(`UPDATE ag_runners SET accept_jobs=TRUE WHERE id=?`, registration.RunnerID)
	build := fields{"kind": "build", "repo": fields{"url": origin, "sha": sha, "ref": "main"}, "timeoutSec": 10, "command": fields{"shell": `printf '%s\n' "$BUILD_SECRET"; cp input.txt output.txt`}, "env": []fields{{"name": "BUILD_SECRET", "secret": fields{"scope": "team", "scopeId": "", "name": "BUILD_SECRET"}}}, "outputs": []fields{{"path": "output.txt", "maxBytes": 1000, "upload": fields{"url": "/upload-build", "method": "PUT", "headers": fields{"X-Build-Ticket": "upload-secret"}}}}}
	spec, err := json.Marshal(build)
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO ag_jobs(id,kind,executor,actor_user_id,via,spec,created_at,updated_at) VALUES('runner-job','build','build','actor','runner',?,?,?)`, string(spec), stamp(), stamp())
	h.Work.Notify()
	waitJob(t, ctx, db, "runner-job", "completed")
	var builtSHA, logBody string
	if err := db.QueryRowContext(ctx, `SELECT sha FROM ag_jobs WHERE id='runner-job'`).Scan(&builtSHA); err != nil || builtSHA != sha || uploads.Load() != 1 {
		t.Fatalf("build result or upload incomplete: sha=%s, %v", builtSHA, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT content FROM ag_job_events WHERE job_id='runner-job' AND stream='stdout'`).Scan(&logBody); err != nil || logBody != "[redacted]" {
		t.Fatalf("build log was not redacted: %q %v", logBody, err)
	}
	if err := store.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	<-stopped
	if runErr != nil {
		t.Fatal(runErr)
	}
	if postgres {
		if inventoryReports.Load() != 2 {
			t.Fatal("initial directory report and confirmation missing", inventoryReports.Load())
		}
		testPGInventory(t, store, c, db, dir, second)
		exerciseRecovery(t, ctx, store, settings, c, db, enqueue, string(spec))
	}
}

func waitJob(t *testing.T, ctx context.Context, db *sql.DB, id, want string) {
	t.Helper()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		var status string
		var reason sql.NullString
		if err := db.QueryRowContext(ctx, `SELECT status,failure_reason FROM ag_jobs WHERE id=?`, id).Scan(&status, &reason); err != nil {
			t.Fatal(err)
		}
		if status == want {
			return
		}
		if status == "failed" || status == "cancelled" || status == "completed" {
			t.Fatalf("job reached %s (%s), wanted %s", status, reason.String, want)
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("job stuck in %s", status)
		}
	}
}

func waitStatus(t *testing.T, ctx context.Context, db *sql.DB, id, want string) string {
	t.Helper()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		var status string
		var dir, reason sql.NullString
		err := db.QueryRowContext(ctx, `SELECT status,work_dir,failure_reason FROM ag_runs WHERE id=?`, id).Scan(&status, &dir, &reason)
		if err != nil {
			t.Fatal(err)
		}
		if status == want {
			return dir.String
		}
		if status == "failed" || status == "cancelled" || status == "completed" {
			t.Fatalf("run %s reached %s (%s), wanted %s", id, status, reason.String, want)
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("run %s stuck in %s, wanted %s", id, status, want)
		}
	}
}

func TestPluginProcess(t *testing.T) {
	if len(os.Args) != 2 || os.Args[1] != "-test.run=^TestPluginProcess$" {
		return
	}
	decode := json.NewDecoder(os.Stdin)
	encode := json.NewEncoder(os.Stdout)
	var command pluginCommand
	if err := decode.Decode(&command); err != nil || command.Type != "start" || command.Prompt == nil || len(command.Inputs) == 0 {
		os.Exit(1)
	}
	root := filepath.Dir(command.WorkDir)
	private := filepath.Dir(filepath.Dir(command.CredentialFile))
	material := filepath.Join(private, "materials")
	continuation := command.Inputs[0].Text == "new comment"
	if data, err := os.ReadFile(filepath.Join(material, "README.md")); err != nil || string(data) != "configured mount" || within(root, private) || !continuation && !strings.Contains(command.Prompt.Turn, material) || os.Getenv("AGENT_RUN_CREDENTIALS") != "" {
		os.Exit(22)
	}
	cwd, err := os.Getwd()
	if err != nil || cwd != command.WorkDir || filepath.Base(cwd) != "source" || strings.Contains(command.Prompt.System, notesPlaceholder) || strings.Contains(command.Prompt.System, cwd) || !continuation && (!strings.Contains(command.Prompt.Turn, "You start in "+cwd) || !strings.Contains(command.Prompt.Turn, command.SkillsDir)) {
		os.Exit(21)
	}
	if _, err := os.Stat(filepath.Join(root, "private")); err == nil && (os.Getenv("LOCAL_FIXTURE") != "workdir-only" || !continuation && !strings.Contains(command.Prompt.Turn, "(Offline workspace): a directory used in place")) {
		os.Exit(28)
	}
	document, err := os.ReadFile(filepath.Join(command.SkillsDir, "test-skill", "SKILL.md"))
	if err != nil || !strings.Contains(string(document), "Skill test body") {
		os.Exit(1)
	}
	usage := func(model string, n int) []any {
		return []any{fields{"tool": "codex", "model": model, "inputTokens": n, "outputTokens": 4, "reasoningTokens": 1, "cacheReadTokens": 2, "cacheWriteTokens": 3}}
	}
	snapshot := func(model string, n int) {
		if encode.Encode(pluginMessage{Type: "event", Event: &event{Type: "usage", Meta: fields{"usage": usage(model, n)}}}) != nil {
			os.Exit(23)
		}
	}
	status := func(content string, meta fields) {
		if encode.Encode(pluginMessage{Type: "event", Event: &event{Type: "status", Content: content, Meta: meta}}) != nil {
			os.Exit(10)
		}
	}
	if text := command.Inputs[0].Text; text == "first turn" || text == "new comment" {
		if len(command.Inputs) != 1 {
			os.Exit(25)
		}
		tokens := 5
		if text == "new comment" {
			if command.Prompt.Turn != "" || command.Prompt.Session != "resume" || command.Prompt.ResumeSessionID != "late-session" {
				os.Exit(26)
			}
			tokens = 9
		}
		if encode.Encode(pluginMessage{Type: "event", Event: &event{Type: "text", Content: text}}) != nil || encode.Encode(pluginMessage{Type: "handled", InputIDs: []string{command.Inputs[0].ID}}) != nil || encode.Encode(pluginMessage{Type: "complete", Summary: text, SessionID: "late-session", Usage: usage("turn", tokens)}) != nil {
			os.Exit(27)
		}
		os.Exit(0)
	}
	if command.Inputs[0].Text == "resume after quota" {
		progress := filepath.Join(command.WorkDir, "progress")
		if !command.StrictSession {
			if command.Prompt.ResumeSessionID != "late-session" || !strings.Contains(command.Prompt.RecoveryContext, "prior conversation") {
				os.Exit(11)
			}
			if os.WriteFile(progress, []byte("dirty"), 0600) != nil {
				os.Exit(12)
			}
			status("sessionRecovery", nil)
			status("started", fields{"sessionId": "quota-session"})
			reset := time.Now().UTC().Add(2 * time.Second).Format(time.RFC3339Nano)
			status("quota", fields{"quota": fields{"windows": []fields{{"scope": "tool", "window": "daily", "target": "codex", "exhausted": true, "resetsAt": reset}, {"scope": "tool", "window": "weekly", "exhausted": false, "resetsAt": nil}}}})
			if encode.Encode(pluginMessage{Type: "fail", Reason: "toolQuota", Summary: "local quota", Usage: usage("before-quota", 7)}) != nil {
				os.Exit(13)
			}
			os.Exit(0)
		}
		if command.Prompt.Session != "resume" || command.Prompt.ResumeSessionID != "quota-session" || command.Prompt.RecoveryContext != "" {
			os.Exit(14)
		}
		if data, err := os.ReadFile(progress); err != nil || string(data) != "dirty" {
			os.Exit(15)
		}
		status("started", fields{"sessionId": "quota-session"})
		snapshot("after-quota", 11)
		if os.WriteFile(filepath.Join(command.WorkDir, "continued"), nil, 0600) != nil {
			os.Exit(16)
		}
		if encode.Encode(pluginMessage{Type: "handled", InputIDs: []string{command.Inputs[0].ID}}) != nil || encode.Encode(pluginMessage{Type: "complete", Summary: "continued"}) != nil {
			os.Exit(17)
		}
		os.Exit(0)
	}
	if command.Inputs[0].Text == "strict check" {
		if !command.StrictSession || os.WriteFile(filepath.Join(root, "strict-plugin-started"), nil, 0600) != nil {
			os.Exit(18)
		}
		if encode.Encode(pluginMessage{Type: "handled", InputIDs: []string{command.Inputs[0].ID}}) != nil || encode.Encode(pluginMessage{Type: "complete", SessionID: "other-session"}) != nil {
			os.Exit(19)
		}
		os.Exit(0)
	}
	if command.Inputs[0].Text == "wait for cancellation" {
		if command.Prompt.Session != "fresh" {
			os.Exit(2)
		}
		status("started", fields{"sessionId": "cancellation-session"})
		snapshot("cancelled", 8)
		if os.WriteFile(filepath.Join(root, "plugin-waiting"), nil, 0600) != nil {
			os.Exit(2)
		}
		// Stay alive until the parent cancels and terminates the plugin.
		_ = decode.Decode(new(pluginCommand))
		os.Exit(3)
	}
	var credential struct {
		Token string `json:"token"`
	}
	if command.CredentialFile != filepath.Join(private, ".nocobase", "run.json") || readJSON(command.CredentialFile, &credential) != nil || credential.Token == "" {
		os.Exit(4)
	}
	snapshot("observed", 5)
	snapshot("observed", 19)
	if encode.Encode(pluginMessage{Type: "event", Event: &event{Type: "status", Tool: "codex", Meta: fields{"execution": fields{"effort": "high", "source": "plugin"}}}}) != nil {
		os.Exit(24)
	}
	if _, err := os.Stat(filepath.Join(root, "private")); err == nil && !checkPluginGit(root) {
		os.Exit(20)
	}
	for _, wanted := range []string{"initial", "follow-up"} {
		if len(command.Inputs) == 0 {
			if err := decode.Decode(&command); err != nil {
				os.Exit(5)
			}
		}
		if len(command.Inputs) != 1 || command.Inputs[0].Text != wanted {
			os.Exit(6)
		}
		if encode.Encode(pluginMessage{Type: "handled", InputIDs: []string{command.Inputs[0].ID}}) != nil {
			os.Exit(7)
		}
		if encode.Encode(pluginMessage{Type: "event", Event: &event{Type: "text", Content: "handled " + wanted + ": " + credential.Token}}) != nil {
			os.Exit(8)
		}
		command = pluginCommand{}
	}
	if encode.Encode(pluginMessage{Type: "complete", Summary: "done", SessionID: "session-1", Usage: usage("final", 23)}) != nil {
		os.Exit(9)
	}
	os.Exit(0)
}
