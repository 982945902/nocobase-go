package runners_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/runners"
	"nocobase.local/server/internal/agents/runs"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
)

func TestRunnerClaimProtocolAndReplacementPostgres(t *testing.T) {
	db := runners.RunnerTestDB(t, true)
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	stamp := database.UTCDateTime(time.Now().UTC().Format(time.RFC3339Nano))
	exec(`INSERT INTO "user"(id,name,email,created_at,updated_at) VALUES
		('claim-owner','Claim Owner','claim-owner@example.invalid',?,?),
		('claim-other','Claim Other','claim-other@example.invalid',?,?)`, stamp, stamp, stamp, stamp)
	az := authorization.New(db)
	principal := func(r *http.Request) (authorization.Principal, error) {
		return authorization.Principal{Type: authorization.UserPrincipal, ID: r.Header.Get("X-Test-Actor")}, nil
	}
	h := &host.Host{DB: db, Authz: az, Principal: principal}
	h.Permissions = func(r *http.Request) (*authorization.Permissions, error) {
		p, err := principal(r)
		if err != nil {
			return nil, err
		}
		return az.Resolve(r.Context(), p)
	}
	var immediatelyRevoked []string
	mux := http.NewServeMux()
	if err := runners.Register(mux, h, func(_ context.Context, callbackHost *host.Host, runnerID string) error {
		if callbackHost != h {
			return fmt.Errorf("revoke callback received a different host")
		}
		immediatelyRevoked = append(immediatelyRevoked, runnerID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := runs.Register(mux, h); err != nil {
		t.Fatal(err)
	}
	const personal = "/api/me/agents/runners/"
	const protocol = "/api/agents/runners/"
	request := func(requestCtx context.Context, method, path, body, key, version, actor string, want int, wantReason string) json.RawMessage {
		t.Helper()
		req := httptest.NewRequestWithContext(requestCtx, method, path, strings.NewReader(body))
		req.Header.Set("x-nocobase-runner-key", key)
		req.Header.Set("x-nocobase-protocol", version)
		req.Header.Set("X-Test-Actor", actor)
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		var envelope struct {
			Data  json.RawMessage
			Error struct{ Reason string }
		}
		if err := json.Unmarshal(res.Body.Bytes(), &envelope); err != nil {
			t.Fatalf("%s %s returned %d and an invalid response: %v", method, path, res.Code, err)
		}
		if res.Code != want || envelope.Error.Reason != wantReason {
			t.Fatalf("%s %s returned %d %q, want %d %q", method, path, res.Code, envelope.Error.Reason, want, wantReason)
		}
		return envelope.Data
	}
	register := func(actor string) (string, string) {
		t.Helper()
		var token struct{ Token string }
		payload := request(ctx, http.MethodPost, personal+"registrationTokens", `{}`, "", "", actor, http.StatusCreated, "")
		if err := json.Unmarshal(payload, &token); err != nil || token.Token == "" {
			t.Fatalf("missing registration token: %v", err)
		}
		body := fmt.Sprintf(`{"registrationToken":%q,"name":"Runner","hostname":"claim.example.invalid","os":"linux","arch":"x64","version":"1.0.0","protocolVersion":18,"features":["jobs.build"],"tools":[]}`, token.Token)
		var runner struct{ RunnerID, RunnerKey string }
		payload = request(ctx, http.MethodPost, protocol+"register", body, "", "", "", http.StatusOK, "")
		if err := json.Unmarshal(payload, &runner); err != nil || runner.RunnerID == "" || runner.RunnerKey == "" {
			t.Fatalf("missing runner credentials: %v", err)
		}
		return runner.RunnerID, runner.RunnerKey
	}
	emptyClaim := func(requestCtx context.Context, query, body, key, version string) {
		t.Helper()
		payload := request(requestCtx, http.MethodPost, protocol+"claim"+query, body, key, version, "", http.StatusOK, "")
		if string(payload) != `{"runs":[]}` {
			t.Fatalf("expected an empty claim, got %s", payload)
		}
	}

	id, key := register("claim-owner")
	exec(`UPDATE ag_runners SET accept_jobs=TRUE WHERE id=?`, id)
	exec(`INSERT INTO ag_jobs(id,kind,executor,actor_user_id,via,spec,created_at,updated_at)
		VALUES ('claim-job','build','build','claim-owner','runner',?,?,?)`, `{"kind":"build"}`, stamp, stamp)

	for _, version := range []string{"2", "19", "invalid", "99999999999999"} {
		emptyClaim(ctx, "", `{"free":1}`, key, version)
	}
	emptyClaim(ctx, "", `not JSON`, key, "")
	exec(`UPDATE ag_runners SET protocol_version=18 WHERE id=?`, id)
	emptyClaim(ctx, "", `not JSON`, key, "")
	pollCtx, cancelPoll := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancelPoll()
	emptyClaim(pollCtx, "?wait=true", `{"free":0}`, key, "")
	if pollCtx.Err() != context.DeadlineExceeded {
		t.Fatal("the incompatible runner's long poll returned before its client canceled")
	}
	for _, path := range []string{"runs/missing/lease", "jobs/claim-job/lease"} {
		request(ctx, http.MethodPost, protocol+path, `{}`, key, "19", "", http.StatusBadRequest, "PROTOCOL_UNSUPPORTED")
	}
	request(ctx, http.MethodGet, protocol+"jobs/claim-job/status", "", key, "18", "", http.StatusBadRequest, "PROTOCOL_UNSUPPORTED")
	request(ctx, http.MethodPost, protocol+"claim", `not JSON`, "wrong-key", "19", "", http.StatusUnauthorized, "RUNNER_KEY_INVALID")
	for _, column := range []string{"disabled_at", "deleted_at"} {
		exec(`UPDATE "user" SET `+column+`=? WHERE id='claim-owner'`, stamp)
		request(ctx, http.MethodPost, protocol+"claim?wait=true", `not JSON`, key, "19", "", http.StatusUnauthorized, "RUNNER_OWNER_DISABLED")
		exec(`UPDATE "user" SET ` + column + `=NULL WHERE id='claim-owner'`)
	}

	_, otherKey := register("claim-other")
	request(ctx, http.MethodPost, protocol+"claim", `not JSON`, key, "3", "", http.StatusBadRequest, "INVALID_INPUT")
	payload := request(ctx, http.MethodPost, protocol+"claim", `{"free":1}`, key, "18", "", http.StatusOK, "")
	var claim struct {
		Jobs []struct {
			Job struct{ ID string }
		}
	}
	if err := json.Unmarshal(payload, &claim); err != nil || len(claim.Jobs) != 1 || claim.Jobs[0].Job.ID != "claim-job" {
		t.Fatalf("the compatible runner should receive the queued job; response %s, error %v", payload, err)
	}
	request(ctx, http.MethodPost, protocol+"jobs/claim-job/lease", `{}`, otherKey, "18", "", http.StatusForbidden, "RUN_NOT_OWNED")
	request(ctx, http.MethodPost, protocol+"jobs/claim-job/lease", `{}`, key, "18", "", http.StatusOK, "")

	replacementID, replacementKey := register("claim-owner")
	if replacementID == id || len(immediatelyRevoked) != 0 {
		t.Fatal("registration must replace credentials and leave work recovery to the scheduled sweep")
	}
	var holder, status string
	if err := db.QueryRowContext(ctx, `SELECT runner_id,status FROM ag_jobs WHERE id='claim-job'`).Scan(&holder, &status); err != nil || holder != id || status != "dispatched" {
		t.Fatalf("the replaced runner's job must remain dispatched until the sweep: %s, %v", status, err)
	}
	request(ctx, http.MethodPost, protocol+"claim?wait=true", `not JSON`, key, "19", "", http.StatusUnauthorized, "RUNNER_REVOKED")
	request(ctx, http.MethodPost, protocol+"jobs/claim-job/lease", `{}`, key, "18", "", http.StatusUnauthorized, "RUNNER_REVOKED")
	emptyClaim(ctx, "", `{"free":0}`, otherKey, "18")
	emptyClaim(ctx, "", `{"free":0}`, replacementKey, "18")
	request(ctx, http.MethodPost, personal+replacementID+"/revoke", `{}`, "", "", "claim-owner", http.StatusOK, "")
	if len(immediatelyRevoked) != 1 || immediatelyRevoked[0] != replacementID {
		t.Fatal("explicit revocation must still request immediate work recovery")
	}

	t.Run("long poll", func(t *testing.T) {
		id, key := register("claim-owner")
		exec(`INSERT INTO ag_agents(id,name,owner_user_id,tool,created_at,updated_at) VALUES('wait-agent','Wait','claim-owner','codex',?,?)`, stamp, stamp)
		exec(`UPDATE ag_runners SET enabled_tools='["codex"]' WHERE id=?`, id)
		beat := func(slots, free int, bytes int64, changed bool) {
			t.Helper()
			watch := h.Work.Subscribe()
			body := fmt.Sprintf(`{"version":"1.0.0","features":[],"tools":[{"kind":"codex","authenticated":true}],"active":[],"load":{"slots":3,"free":%d,"tools":{"codex":{"slots":%d,"free":%d}}},"disk":{"freeBytes":%d,"totalBytes":8589934592,"minFreeBytes":1073741824}}`, free, slots, free, bytes)
			request(ctx, http.MethodPost, protocol+"heartbeat", body, key, "18", "", 200, "")
			select {
			case <-watch:
				if !changed {
					t.Fatal("routine heartbeat interrupted the claim")
				}
			default:
				if changed {
					t.Fatal("capacity or disk change did not wake a claim")
				}
			}
		}
		beat(2, 2, 1<<30, true)
		beat(2, 1, 1<<30+512, false)
		beat(2, 2, 1<<30-1, true)
		beat(2, 1, 1<<30, true)
		beat(2, 1, 2<<30, true)
		beat(3, 1, 2<<30, true)
		type reply struct {
			status      int
			reason, run string
		}
		poll := func() (context.CancelFunc, func() reply) {
			t.Helper()
			pollCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			t.Cleanup(cancel)
			ch := make(chan reply, 1)
			go func() {
				req := httptest.NewRequestWithContext(pollCtx, http.MethodPost, protocol+"claim?wait=true", strings.NewReader(`{"free":1}`))
				req.Header.Set("x-nocobase-runner-key", key)
				req.Header.Set("x-nocobase-protocol", "18")
				res := httptest.NewRecorder()
				mux.ServeHTTP(res, req)
				var v struct {
					Error struct{ Reason string }
					Data  struct {
						Runs []struct{ Run struct{ ID string } }
					}
				}
				r := reply{status: res.Code}
				if json.Unmarshal(res.Body.Bytes(), &v) == nil {
					r.reason = v.Error.Reason
					if len(v.Data.Runs) == 1 {
						r.run = v.Data.Runs[0].Run.ID
					}
				}
				ch <- r
			}()
			tick := time.NewTicker(time.Millisecond)
			defer tick.Stop()
			for h.Work.Waiting() == 0 {
				select {
				case r := <-ch:
					t.Fatalf("poll returned before waiting: %d %s", r.status, r.reason)
				case <-pollCtx.Done():
					t.Fatal("poll did not subscribe")
				case <-tick.C:
				}
			}
			return cancel, func() reply {
				t.Helper()
				select {
				case r := <-ch:
					if h.Work.Waiting() != 0 {
						t.Fatal("claim left a waiter")
					}
					return r
				case <-time.After(4 * time.Second):
					t.Fatal("poll missed notification")
					return reply{}
				}
			}
		}
		cancel, done := poll()
		cancel()
		done()
		_, done = poll()
		exec(`UPDATE ag_runners SET last_seen_at='2001-01-01' WHERE id=?`, id)
		exec(`UPDATE ag_runner_credentials SET last_used_at='2001-01-01' WHERE runner_id=?`, id)
		h.Work.Notify()
		if r := done(); r != (reply{status: 200}) {
			t.Fatal("empty notification", r)
		}
		var unchanged bool
		if err := db.QueryRowContext(ctx, `SELECT last_seen_at='2001-01-01' AND last_used_at='2001-01-01' FROM ag_runners r JOIN ag_runner_credentials c ON c.runner_id=r.id WHERE r.id=?`, id).Scan(&unchanged); err != nil || !unchanged {
			t.Fatal("recheck wrote timestamps", err)
		}
		_, done = poll()
		exec(`UPDATE "user" SET disabled_at=? WHERE id='claim-owner'`, stamp)
		h.Work.Notify()
		if r := done(); r.status != 401 || r.reason != "RUNNER_OWNER_DISABLED" {
			t.Fatal("disabled user was not revalidated", r)
		}
		exec(`UPDATE "user" SET disabled_at=NULL WHERE id='claim-owner'`)
		in := runs.EnqueueInput{AgentID: "wait-agent", ActorUserID: "claim-owner", SubjectKind: "ticket", Text: "claim work"}
		for _, mode := range []string{"immediate", "backoff", "restart"} {
			in.SubjectID = mode
			in.AvailableAt = ""
			if mode != "restart" {
				_, done = poll()
			}
			if mode != "immediate" {
				in.AvailableAt = time.Now().UTC().Add(300 * time.Millisecond).Format(time.RFC3339Nano)
			}
			runID, err := runs.EnqueueForHost(ctx, h, in)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "restart" {
				_, done = poll()
			}
			if r := done(); r.status != 200 || r.run != runID {
				t.Fatal(mode, "failed to claim committed work", r)
			}
			exec(`UPDATE ag_runs SET status='completed' WHERE id=?`, runID)
		}
		_, done = poll()
		request(ctx, http.MethodPost, personal+id+"/revoke", `{}`, "", "", "claim-owner", 200, "")
		if r := done(); r.status != 401 || r.reason != "RUNNER_REVOKED" {
			t.Fatal("revocation not observed after wake", r)
		}
	})
}
