package runners

import (
	"bytes"
	"compress/gzip"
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

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/stockdb"
)

func RunnerTestDB(t *testing.T, postgres bool) *sql.DB {
	t.Helper()
	cfg := config.Database{Dialect: "sqlite", Filename: filepath.Join(t.TempDir(), "runners.sqlite")}
	if postgres {
		socket := os.Getenv("NB_DATABASE_TEST_PG_HOST")
		if socket == "" {
			t.Skip("requires isolated PostgreSQL")
		}
		cfg = config.Database{Dialect: "postgres", Host: socket, Port: 5432, Username: os.Getenv("NB_DATABASE_TEST_PG_USERNAME"), Database: "postgres"}
		manager, err := database.NewManager(cfg, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = manager.Close() })
		admin, err := manager.Open(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		cfg.Database = "runner_test_" + strings.ToLower(hash(id())[:20])
		if _, err = admin.ExecContext(t.Context(), "CREATE DATABASE "+cfg.Database+" TEMPLATE nocobase_reference"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := admin.ExecContext(context.Background(), "DROP DATABASE "+cfg.Database); err != nil {
				t.Error(err)
			}
		})
	}
	manager, err := database.NewManager(cfg, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	db, err := manager.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if !postgres {
		if _, err = stockdb.Install(t.Context(), db); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func TestRunnerSessionLifecycle(t *testing.T) {
	for _, dialect := range []string{"SQLite", "Postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db := RunnerTestDB(t, dialect == "Postgres")
			now := nowText()
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(t.Context(), q, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`INSERT INTO "user" (id,name,email,created_at,updated_at) VALUES ('runner-owner','Runner Owner','runner-owner@example.invalid',?,?),('runner-other','Runner Other','runner-other@example.invalid',?,?)`, now, now, now, now)
			detectedAgentID := "runner-codex-" + hash("codex\x00gpt-4o")[:20]
			exec(`INSERT INTO ag_agents (id,name,source,owner_user_id,created_at,updated_at) VALUES (?,?,'runner',?,?,?)`, detectedAgentID, "Detected model", "runner-owner", now, now)
			az := authorization.New(db)
			principal := func(req *http.Request) (authorization.Principal, error) {
				id := req.Header.Get("X-Test-Actor")
				if id == "" {
					id = "runner-owner"
				}
				return authorization.Principal{Type: authorization.UserPrincipal, ID: id}, nil
			}
			h := &host.Host{DB: db, Authz: az, Principal: principal, Permissions: func(r *http.Request) (*authorization.Permissions, error) {
				p, e := principal(r)
				if e != nil {
					return nil, e
				}
				return az.Resolve(r.Context(), p)
			}}
			h.Events = &host.EventBus{}
			notices := make(chan host.Event, 20)
			h.Events.OnAny(func(e host.Event) {
				if e.Notice != nil {
					notices <- e
				}
			})
			expectNotice := func(kind, typ, id, key string) *host.Notice {
				t.Helper()
				select {
				case e := <-notices:
					n := e.Notice
					if e.Type != kind || n.Type != typ || n.Subject["id"] != id || n.Key != key || kind == "notice" && (len(n.UserIDs) != 1 || n.UserIDs[0] != "runner-owner") {
						t.Fatal("wrong notice type, subject, key or owner", e.Type, n.Type)
					}
					return n
				default:
					t.Fatal("missing notice", typ)
					return nil
				}
			}
			mux := http.NewServeMux()
			if err := Register(mux, h); err != nil {
				t.Fatal(err)
			}
			request := func(method, url, body, key, actor string, status int) object {
				t.Helper()
				req := httptest.NewRequest(method, url, strings.NewReader(body))
				req.Header.Set("x-nocobase-runner-key", key)
				req.Header.Set("X-Test-Actor", actor)
				res := httptest.NewRecorder()
				mux.ServeHTTP(res, req)
				if res.Code != status {
					t.Fatalf("%s %s returned %d, expected %d", method, url, res.Code, status)
				}
				if res.Code >= 400 || res.Code == 204 {
					return nil
				}
				var out object
				if err := json.Unmarshal(res.Body.Bytes(), &out); err != nil {
					t.Fatal(err)
				}
				return out
			}
			base := "/api/me/agents/runners"
			runnerBase := "/api/agents/runners"
			token := mapping(request("POST", base+"/registrationTokens", `{"slots":4}`, "", "", 201)["data"])
			tokens := request("GET", base+"/registrationTokens", ``, "", "", 200)
			if entries := array(tokens["data"]); len(entries) != 1 || mapping(entries[0])["token"] != nil {
				t.Fatal("token listing must omit the credential")
			}
			registration := `{"registrationToken":"` + text(token["token"]) + `","name":"Runner","hostname":"example.invalid","os":"linux","arch":"x64","version":"1.0.0","protocolVersion":18,"features":["diagnostics"],"tools":[{"kind":"codex","version":"1.0.0","authenticated":true,"models":[{"id":"gpt-4o","name":"GPT-4o"}]}]}`
			reg := mapping(request("POST", runnerBase+"/register", registration, "", "", 200)["data"])
			runnerID, key := text(reg["runnerId"]), text(reg["runnerKey"])
			if runnerID == "" || key == "" || reg["slots"] != float64(4) {
				t.Fatal("registration must return runner credentials and configured capacity")
			}
			var reportedAt sql.NullString
			if err := db.QueryRowContext(t.Context(), `SELECT last_reported_at FROM ag_agents WHERE id=?`, detectedAgentID).Scan(&reportedAt); err != nil || !reportedAt.Valid {
				t.Fatal("registration did not refresh the reported model's agent", err)
			}
			request("POST", runnerBase+"/register", registration, "", "", 401)
			req := httptest.NewRequest("GET", runnerBase+"/runs/anything", nil)
			req.Header.Set("x-nocobase-runner-key", key)
			if got, err := Authenticate(t.Context(), h, req, runnerID); err != nil || got != runnerID {
				t.Fatal("registered runner credential was rejected", err)
			}
			heartbeat := `{"version":"1.0.0","features":["diagnostics"],"tools":[],"load":{"slots":4,"free":3},"active":[{"runId":"unknown"}],"disk":{"freeBytes":100,"totalBytes":200}}`
			legacy := httptest.NewRequest("POST", runnerBase+"/heartbeat", strings.NewReader(`{"active":[{"runId":"unknown"}],"features":["a-future-feature"]}`))
			legacy.Header.Set("x-nocobase-runner-key", key)
			legacy.Header.Set("x-nocobase-protocol", "99")
			legacyResponse := httptest.NewRecorder()
			mux.ServeHTTP(legacyResponse, legacy)
			var legacyResult object
			if legacyResponse.Code != http.StatusOK || json.Unmarshal(legacyResponse.Body.Bytes(), &legacyResult) != nil || mapping(mapping(legacyResult["data"])["compatibility"])["runnerProtocolVersion"] != float64(99) {
				t.Fatal("unsupported runner must receive compatibility guidance")
			}
			up := expectNotice("notice", "runner_upgrade_required", runnerID, "runners:runner-upgrade-required:"+runnerID+":99")
			if up.Params["protocolVersion"] != 99 || up.Params["maxProtocolVersion"] != 18 || !strings.Contains(up.Body, "newer than this application") {
				t.Fatal("wrong upgrade direction")
			}
			renew := func(version string) {
				t.Helper()
				done := make(chan error, 6)
				for range cap(done) {
					go func() {
						req := httptest.NewRequest("POST", runnerBase+"/claim", nil)
						req.Header.Set("x-nocobase-runner-key", key)
						req.Header.Set("x-nocobase-protocol", version)
						_, _, err := AuthenticateClaim(t.Context(), h, req, true)
						done <- err
					}()
				}
				for range cap(done) {
					if err := <-done; err != nil {
						t.Fatal(err)
					}
				}
			}
			renew("99")
			renew("18")
			expectNotice("notice.cleared", "runner_upgrade_required", runnerID, "")
			if len(notices) != 0 {
				t.Fatal("concurrent protocol reports emitted repeated notices")
			}
			beat := mapping(request("POST", runnerBase+"/heartbeat", heartbeat, key, "", 200)["data"])
			if len(array(beat["release"])) != 1 || beat["gzipRequests"] != true {
				t.Fatal("heartbeat must release stale runs and announce compression")
			}
			testDiagnostics(t, h, mux, runnerID, key, heartbeat, request)
			url := base + "/" + runnerID
			request("GET", url, "", "", "runner-other", 404)
			request("PATCH", url, `{"enabledTools":["codex","pi"],"acceptJobs":true}`, "", "", 200)
			beat = mapping(request("POST", runnerBase+"/heartbeat", heartbeat, key, "", 200)["data"])
			if beat["detectTools"] != true {
				t.Fatal("newly enabled tools did not trigger redetection")
			}
			request("POST", runnerBase+"/workspaces", `{"reportId":"report","workspaces":[],"directories":[{"runId":"unknown","subjectKey":"unknown","workDir":"/runner/work","lastUsedAt":"2026-01-01T00:00:00.000Z","unpushed":false}]}`, key, "", 200)
			page := request("GET", url+"/workspaces?status=retained", "", "", "", 200)
			if len(array(page["data"])) != 1 || mapping(mapping(page["meta"])["usage"])["disk"] == nil {
				t.Fatal("workspace query must retain unknown work and preserve the heartbeat disk sample")
			}
			request("GET", url+"/work", "", "", "", 200)
			exec(`UPDATE ag_runners SET unavailable_models=?,quota_usage=? WHERE id=?`, `[{"tool":"codex","reason":"toolQuota","model":"m"},{"tool":"codex","reason":"modelUnavailable","model":"m"}]`, `[{"tool":"codex","scope":"model","target":"m","window":"account"},{"tool":"pi","scope":"model","target":"m","window":"account"}]`, runnerID)
			request("POST", url+"/quota/clear", `{"tool":"codex","scope":"model","target":"m","window":"account"}`, "", "", 204)
			updated := mapping(request("GET", url, "", "", "", 200)["data"])
			marks, usage := array(updated["unavailableModels"]), array(updated["quotaUsage"])
			if len(marks) != 1 || mapping(marks[0])["reason"] != "modelUnavailable" || len(usage) != 1 || mapping(usage[0])["tool"] != "pi" {
				t.Fatal("quota clear must remove only the specified quota marks and usage")
			}
			expectNotice("notice.cleared", "runner_quota", runnerID, `["codex","model","m","account"]`)
			request("POST", url+"/revoke", `{}`, "", "", 200)
			request("POST", runnerBase+"/heartbeat", heartbeat, key, "", 401)
			request("DELETE", url, "", "", "", 204)
			if len(notices) != 0 {
				t.Fatal("owner notified about self-revocation")
			}
			next := mapping(request("POST", base+"/registrationTokens", `{}`, "", "", 201)["data"])
			old := strings.Replace(strings.Replace(registration, text(token["token"]), text(next["token"]), 1), `"protocolVersion":18`, `"protocolVersion":2`, 1)
			id := text(mapping(request("POST", runnerBase+"/register", old, "", "", 200)["data"])["runnerId"])
			outdated := expectNotice("notice", "runner_upgrade_required", id, "runners:runner-upgrade-required:"+id+":2")
			if outdated.Params["minProtocolVersion"] != 3 || !strings.Contains(outdated.Body, "Update the runner") {
				t.Fatal("missing runner upgrade instructions")
			}
			saved, err := getRunner(t.Context(), db, id)
			if err != nil {
				t.Fatal(err)
			}
			if err := (&service{h: h}).revokeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", base+"/"+id+"/revoke", nil), saved, access{manager: true, user: "runner-other"}); err != nil {
				t.Fatal(err)
			}
			gone := expectNotice("notice", "runner_revoked", id, "runners:runner-revoked:"+id)
			if gone.Params["revokedByUserId"] != "runner-other" || gone.Params["revokedByName"] != "Runner Other" || !strings.Contains(gone.Body, "Runner Other revoked your runner Runner") {
				t.Fatal("missing manager identity")
			}
		})
	}
}

func testDiagnostics(t *testing.T, h *host.Host, mux *http.ServeMux, runnerID, key, heartbeat string, request func(string, string, string, string, string, int) object) {
	t.Helper()
	const requestID = "309d37a1-9ef3-489a-ac25-8861a21dd846"
	var collected bytes.Buffer
	window := DiagnosticsWindow{Since: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Until: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)}
	item := &diagnosticRequest{id: requestID, expires: time.Now().Add(time.Minute), window: window, maxBytes: 128 << 10, done: make(chan error, 1), ctx: t.Context(), sink: func(_ context.Context, _ string, line []byte) error { _, err := collected.Write(line); return err }}
	pendingKey := diagnosticKey{h, runnerID}
	diagnostics.mu.Lock()
	if diagnostics.pending == nil {
		diagnostics.pending = map[diagnosticKey]*diagnosticRequest{}
	}
	diagnostics.pending[pendingKey] = item
	diagnostics.mu.Unlock()
	t.Cleanup(func() { diagnostics.mu.Lock(); delete(diagnostics.pending, pendingKey); diagnostics.mu.Unlock() })
	var upload bytes.Buffer
	zip := gzip.NewWriter(&upload)
	payload := `{"type":"environment","version":"1","os":"linux","release":"1","arch":"x64","node":"1","tools":[]}` + "\n" + `{"type":"log","file":"runner.2026-01-01.1.log","entry":{"time":"now","level":"info","msg":"password=example-password"}}` + "\n" + `{"type":"manifest","files":[{"file":"runner.2026-01-01.1.log","dates":["2026-01-01"],"bytes":30,"omittedLines":0,"truncated":false}],"truncated":false}` + "\n"
	if _, err := zip.Write([]byte(payload)); err != nil {
		t.Fatal(err)
	}
	if err := zip.Close(); err != nil {
		t.Fatal(err)
	}
	post := func() int {
		req := httptest.NewRequest("POST", "/api/agents/runners/diagnostics/"+requestID, bytes.NewReader(upload.Bytes()))
		req.Header.Set("Content-Type", "application/gzip")
		req.Header.Set("x-nocobase-runner-key", key)
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		return res.Code
	}
	if code := post(); code != http.StatusForbidden {
		t.Fatalf("upload before delivery returned %d", code)
	}
	beat := mapping(request("POST", "/api/agents/runners/heartbeat", heartbeat, key, "", 200)["data"])
	if mapping(beat["diagnostics"])["requestId"] != requestID {
		t.Fatal("heartbeat did not deliver the pending collection")
	}
	if code := post(); code != http.StatusOK {
		t.Fatalf("diagnostics upload returned %d", code)
	}
	if err := <-item.done; err != nil {
		t.Fatal(err)
	}
	if strings.Contains(collected.String(), "example-password") || !strings.Contains(collected.String(), "[redacted]") {
		t.Fatal("diagnostics consumer received an unredacted credential")
	}
	if code := post(); code != http.StatusForbidden {
		t.Fatalf("duplicate upload returned %d", code)
	}
}
