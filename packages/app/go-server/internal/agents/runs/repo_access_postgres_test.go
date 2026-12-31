package runs

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
)

const accessRepo = "https://example.test/team/project.git"
const accessSSH = "git@example.test:team/extra.git"

func accessFixture(t *testing.T) (*host.Host, string, string) {
	t.Helper()
	ctx, db := t.Context(), testDB(t, true)
	root := t.TempDir()
	data := `{"agents":{"runWorkspaces":{"ticket":{"42":{"actorUserIds":["alice"],"readOnly":true,"repos":[{"url":"` + accessRepo + `","path":"project","branch":"work","defaultBranch":"main"},{"url":"` + accessSSH + `","path":"extra","branch":"fix","defaultBranch":"main"}]}}}}}`
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	h := &host.Host{DB: db, Config: cfg, Access: &host.AccessProviders{}}
	at := database.UTCDateTime(instant())
	workspaceExec(t, db, `INSERT INTO "user"(id,name,email,created_at,updated_at) VALUES ('alice','Alice','alice@example.test',?,?)`, at, at)
	workspaceExec(t, db, `INSERT INTO ag_agents(id,name,owner_user_id,tool,created_at,updated_at) VALUES('agent','Local','alice','codex',?,?)`, at, at)
	for _, runner := range []string{"first", "second"} {
		workspaceExec(t, db, `INSERT INTO ag_runners(id,name,hostname,os,arch,version,protocol_version,tools,features,trust,owner_user_id,created_at,updated_at) VALUES(?,?,'local','linux','x64','1',18,'[{"kind":"codex","authenticated":true}]','["checkout","gitCredentials","gitTools","gitSsh","npmCredentials"]','team','alice',?,?)`, runner, runner, at, at)
	}
	key := rand.Text()
	workspaceExec(t, db, `INSERT INTO ag_runner_credentials(id,runner_id,key_hash,key_prefix,created_at) VALUES('cred','first',?,?,?)`, tokenHash(key), key[:12], at)
	id, err := EnqueueForHost(ctx, h, EnqueueInput{AgentID: "agent", ActorUserID: "alice", SubjectKind: "ticket", SubjectID: "42", Text: "offline only"})
	if err != nil {
		t.Fatal(err)
	}
	return h, id, key
}

func TestPostgresAccessGrants(t *testing.T) {
	ctx := t.Context()
	h, id, key := accessFixture(t)
	exec := func(stmt string, args ...any) { t.Helper(); workspaceExec(t, h.DB, stmt, args...) }
	expiry := timestamp(time.Now().Add(time.Hour))
	legacy, ssh, npm, refreshed, initial := rand.Text(), rand.Text(), rand.Text(), rand.Text(), rand.Text()
	const outside = "https://example.test/another.git"
	owner := "alice"
	h.Subjects = map[string]host.SubjectBinding{"ticket": {Responsibility: func(context.Context, host.SubjectConnection, string) (host.Responsibility, error) {
		return host.Responsibility{UserID: owner, AssignmentKey: "responsible"}, nil
	}}}
	calls := 0
	gitMode, npmMode := "", ""
	p := host.RepoProvider{Key: "local", ForRun: func(_ context.Context, _ host.SubjectConnection, r host.RepoRequest, _ any) (*host.RunGit, error) {
		if r.ResponsibleUserID != "alice" || !r.OnDemand || !r.Tools || !r.ReadOnly || len(r.Repos) != 2 {
			return nil, errors.New("unexpected provider scope")
		}
		return &host.RunGit{Author: &host.GitAuthor{Name: "Local", Email: "local@example.test"}, Trailers: []string{"Local: yes"}, Credentials: []host.RepoCredential{{URL: accessRepo, GitGrant: host.GitGrant{Username: "local", Password: legacy, ExpiresAt: expiry}}, {URL: outside, GitGrant: host.GitGrant{Username: "local", Password: legacy, ExpiresAt: expiry}}}, SSH: []host.RepoSSH{{URL: accessSSH, PrivateKey: ssh, KnownHosts: "offline"}, {URL: outside, PrivateKey: ssh, KnownHosts: "offline"}}, Tools: []host.GitTool{{Bin: "local", URL: accessRepo, Env: object{"LOCAL_AUTH": object{"credential": "password"}}}, {Bin: "outside", URL: outside, Env: object{}}}}, nil
	}, Issue: func(ctx context.Context, r host.GitRequest) (*host.GitGrant, error) {
		calls++
		if r.ResponsibleUserID != "bob" || r.URL != accessRepo || r.Attempt != 1 || r.RunnerID != "first" || r.Run["id"] != id {
			return nil, errors.New("wrong grant scope")
		}
		grant := &host.GitGrant{Username: "local", Password: initial, ExpiresAt: expiry}
		if r.Refresh {
			grant.Password = refreshed
		}
		switch gitMode {
		case "expired":
			grant.ExpiresAt = timestamp(time.Now().Add(-time.Minute))
		case "denied":
			return nil, &host.RepoAccessError{Denied: true, Code: "notMember", Message: "Access refused."}
		case "private":
			return nil, errors.New(legacy)
		case "removed":
			_, err := h.DB.ExecContext(ctx, `UPDATE ag_runs SET git_credential_urls=NULL WHERE id=?`, id)
			if err != nil {
				return nil, err
			}
		case "revoked":
			_, err := h.DB.ExecContext(ctx, `UPDATE ag_runner_credentials SET revoked_at=? WHERE runner_id='first'`, database.UTCDateTime(instant()))
			if err != nil {
				return nil, err
			}
		}
		return grant, nil
	}}
	if err := h.Access.RegisterRepo(p); err != nil {
		t.Fatal(err)
	}
	if h.Access.RegisterRepo(p) == nil {
		t.Fatal("duplicate access provider accepted")
	}
	if err := h.Access.RegisterRepo(host.RepoProvider{Key: "demand", ForRun: func(context.Context, host.SubjectConnection, host.RepoRequest, any) (*host.RunGit, error) {
		return &host.RunGit{Author: &host.GitAuthor{Name: "Second", Email: "second@example.test"}, Trailers: []string{"Local: yes", "Second: yes"}, OnDemand: []string{accessRepo, accessRepo, outside}}, nil
	}}); err != nil {
		t.Fatal(err)
	}
	if err := h.Access.RegisterNPM(host.NPMProvider{Key: "offline", Issue: func(ctx context.Context, r host.NPMRequest) (string, error) {
		if r.Reason != "notFound" || r.Package != "@nocobase/offline" || r.Run["id"] != id || r.Attempt != 1 {
			return "", errors.New("wrong npm scope")
		}
		switch npmMode {
		case "unconfigured":
			return "", nil
		case "private":
			return "", errors.New(npm)
		case "moved":
			_, err := h.DB.ExecContext(ctx, `UPDATE ag_runs SET attempt=2 WHERE id=?`, id)
			return npm, err
		}
		return npm, nil
	}}); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	if err := Register(mux, h); err != nil {
		t.Fatal(err)
	}
	call := func(path string, body object, status int, reason string) object {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, "POST", "/api/agents/runners/"+path, strings.NewReader(text(jsonValue(body))))
		req.Header.Set("x-nocobase-runner-key", key)
		req.Header.Set("x-nocobase-protocol", "18")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		var env object
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
			t.Fatal("invalid JSON response", w.Code)
		}
		got := text(obj(env["error"])["reason"])
		if w.Code != status || got != reason {
			t.Fatalf("%s: expected %d %s, got %d %s", path, status, reason, w.Code, got)
		}
		if status >= 400 {
			for _, v := range []string{initial, refreshed, legacy, ssh, npm} {
				if strings.Contains(w.Body.String(), v) {
					t.Fatal("error returned provider material")
				}
			}
		}
		return obj(env["data"])
	}
	exec(`UPDATE ag_runners SET features='["checkout","gitTools","gitCredentials"]' WHERE id='first'`)
	if len(call("claim", object{"free": 1}, 200, "")["runs"].([]any)) != 0 {
		t.Fatal("SSH material sent to incompatible runner")
	}
	exec(`UPDATE ag_runners SET features='["checkout","gitTools","gitCredentials","gitSsh","npmCredentials"]' WHERE id='first'`)
	offers := call("claim", object{"free": 1}, 200, "")["runs"].([]any)
	if len(offers) != 1 {
		t.Fatal("no authorized offer")
	}
	run := obj(offers[0])
	git := obj(obj(run["workspace"])["git"])
	if git["credentials"] != nil || obj(git["author"])["name"] != "Local" || !slices.Equal(strs(git["trailers"]), []string{"Local: yes", "Second: yes"}) || !slices.Equal(strs(git["onDemand"]), []string{accessRepo}) || len(git["ssh"].([]any)) != 1 || len(git["tools"].([]any)) != 1 || !slices.Contains(strs(obj(run["run"])["requires"]), "gitSsh") || strings.Contains(text(jsonValue(git)), outside) {
		t.Fatal("Git provider precedence, capabilities or URL ownership violated")
	}
	owner = "bob"
	prefix := "runs/" + id + "/"
	gitPath, npmPath := prefix+"gitCredentials", prefix+"npmCredentials"
	body := object{"url": accessRepo, "attempt": 1}
	np := object{"reason": "notFound", "package": "@nocobase/offline", "attempt": 1}
	call(gitPath, object{"attempt": 1, "url": outside}, 400, "INVALID_REQUEST")
	call(gitPath, object{"attempt": 2, "url": accessRepo}, 409, "LEASE_LOST")
	if calls != 0 {
		t.Fatal("asked provider for an invalid grant")
	}
	if call(gitPath, body, 200, "")["password"] != initial {
		t.Fatal("missing first credential")
	}
	body["refresh"] = true
	if call(gitPath, body, 200, "")["password"] != refreshed {
		t.Fatal("did not refresh credential")
	}
	gitMode = "denied"
	call(gitPath, body, 403, "REPO_ACCESS_DENIED")
	row, err := lookup(ctx, h.DB, `"ag_runs"`, id, "Run")
	if err != nil || obj(row["failure_params"])["code"] != "notMember" {
		t.Fatal("missing denial code", err)
	}
	for _, gitMode = range []string{"expired", "private"} {
		call(gitPath, body, 503, "REPO_ACCESS_UNAVAILABLE")
	}
	gitMode = "removed"
	call(gitPath, body, 400, "INVALID_REQUEST")
	exec(`UPDATE ag_runs SET git_credential_urls=? WHERE id=?`, jsonValue([]string{accessRepo}), id)
	npmMode = "unconfigured"
	if token, ok := call(npmPath, np, 200, "")["token"]; !ok || token != nil {
		t.Fatal("unconfigured npm must respond with null")
	}
	npmMode = "private"
	call(npmPath, np, 500, "INTERNAL_ERROR")
	npmMode = "moved"
	call(npmPath, np, 409, "LEASE_LOST")
	exec(`UPDATE ag_runs SET attempt=1 WHERE id=?`, id)
	npmMode = ""
	if call(npmPath, np, 200, "")["token"] != npm {
		t.Fatal("missing registry token")
	}
	gitMode = "revoked"
	call(gitPath, body, 401, "RUNNER_REVOKED")
	exec(`UPDATE ag_runner_credentials SET revoked_at=NULL WHERE runner_id='first'`)
	call(prefix+"start", object{"workDir": "/offline", "adapter": object{"kind": "codex"}}, 200, "")
	input := obj(run["inputs"].([]any)[0])
	call(prefix+"complete", object{"summary": strings.Join([]string{ssh, initial, refreshed, npm}, " "), "handledInputIds": []any{input["id"]}}, 200, "")
	row, err = lookup(ctx, h.DB, `"ag_runs"`, id, "Run")
	if err != nil || row["summary"] != "[REDACTED] [REDACTED] [REDACTED] [REDACTED]" {
		t.Fatal("report leaked issued credentials", err)
	}
	call(npmPath, np, 400, "RUN_NOT_ACTIVE")
}

func TestPostgresRepoPreparation(t *testing.T) {
	ctx := t.Context()
	for _, scenario := range []string{"retry", "denied", "timeout", "setup", "cancel", "race", "recover"} {
		t.Run(scenario, func(t *testing.T) {
			h, id, _ := accessFixture(t)
			exec := func(stmt string, args ...any) { t.Helper(); workspaceExec(t, h.DB, stmt, args...) }
			read := func() object {
				t.Helper()
				v, e := lookup(ctx, h.DB, `"ag_runs"`, id, "Run")
				if e != nil {
					t.Fatal(e)
				}
				return v
			}
			failure := &host.RepoAccessError{Code: "remoteUnavailable", Message: "Repository unavailable."}
			var refuse error = failure
			var arrived, discarded = make(chan string, 10), make(chan string, 10)
			release := make(chan struct{})
			if err := h.Access.RegisterRepo(host.RepoProvider{Key: "access", Prepare: func(ctx context.Context, request host.RepoRequest) (any, error) {
				// A second transaction must be able to change the candidate while preparation waits.
				if scenario == "race" {
					arrived <- request.RunnerID
					select {
					case <-release:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				if scenario == "cancel" {
					exec(`UPDATE ag_runs SET status='cancelled',revision=revision+1 WHERE id=?`, id)
				}
				return request.RunnerID, nil
			}, Discard: func(_ context.Context, value any) { discarded <- value.(string) }, ForRun: func(_ context.Context, _ host.SubjectConnection, r host.RepoRequest, v any) (*host.RunGit, error) {
				if v != r.RunnerID || !r.ReadOnly || len(r.Repos) != 2 || len(r.Inputs) != 1 || r.Inputs[0].Text != "offline only" {
					return nil, errors.New("bad preparation context")
				}
				return nil, refuse
			}}); err != nil {
				t.Fatal(err)
			}
			free := 1
			take := func() []object {
				t.Helper()
				result, e := claim(ctx, h, "first", claimRequest{Free: &free})
				if e != nil {
					t.Fatal(e)
				}
				return result["runs"].([]object)
			}
			no := func() {
				t.Helper()
				if len(take()) != 0 {
					t.Fatal("unexpected repository dispatch")
				}
			}
			resume := func() { exec(`UPDATE ag_runs SET available_at=NULL WHERE id=?`, id) }
			switch scenario {
			case "race":
				raceCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				results := make(chan error, 2)
				for _, runner := range []string{"first", "second"} {
					go func() { _, e := claim(raceCtx, h, runner, claimRequest{Free: &free}); results <- e }()
				}
				for range 2 {
					select {
					case <-arrived:
					case <-raceCtx.Done():
						t.Fatal("preparations did not overlap")
					}
				}
				close(release)
				for range 2 {
					if e := <-results; e != nil {
						t.Fatal(e)
					}
				}
				row := read()
				if number(obj(row["failure_params"])["repoFailures"]) != 1 || len(discarded) != 2 {
					t.Fatal("concurrent failures must only consume one retry and release both reservations")
				}
			case "cancel":
				no()
				row := read()
				if row["status"] != "cancelled" || row["failure_params"] != nil || len(discarded) != 1 {
					t.Fatal("preparation overwrote cancellation or leaked a reservation")
				}
			case "denied", "timeout":
				failure.Denied = scenario == "denied"
				failure.RetryAt = time.Now().Add(2 * time.Hour)
				no()
				row := read()
				reason := "repoAccessUnavailable"
				if failure.Denied {
					reason = "repoAccessDenied"
				}
				if row["status"] != "failed" || row["failure_reason"] != reason || obj(row["failure_params"])["code"] != failure.Code || row["available_at"] != nil {
					t.Fatal("wrong terminal repository failure")
				}
			case "retry":
				for i, minutes := range []int{1, 2, 4, 8, 15} {
					before := time.Now()
					no()
					row := read()
					at, e := time.Parse(time.RFC3339Nano, text(row["available_at"]))
					delay := time.Duration(minutes) * time.Minute
					if e != nil || at.Before(before.Add(delay-time.Second)) || at.After(time.Now().Add(delay+time.Second)) || number(obj(row["failure_params"])["repoFailures"]) != i+1 || number(row["claim_failures"]) != 0 || row["status"] != "queued" {
						t.Fatalf("incorrect retry %d", i+1)
					}
					no()
					resume()
				}
				no()
				row := read()
				if row["status"] != "failed" || number(obj(row["failure_params"])["repoFailures"]) != 6 || len(discarded) != 6 {
					t.Fatal("sixth repository failure did not exhaust its own budget")
				}
			case "setup", "recover":
				failure.RetryAt = time.Now().Add(10 * time.Minute)
				no()
				row := read()
				if text(row["available_at"]) != timestamp(failure.RetryAt) {
					t.Fatal("provider retry time ignored")
				}
				resume()
				refuse = errors.New("provider-private detail")
				no()
				row = read()
				params := obj(row["failure_params"])
				if number(row["claim_failures"]) != 1 || number(params["repoFailures"]) != 1 || obj(params["repoAccess"])["code"] != failure.Code || strings.Contains(text(row["failure_detail"]), "private") {
					t.Fatal("setup failures must preserve the repository clock without disclosing internal errors")
				}
				if scenario == "setup" {
					no()
					no()
					row = read()
					if row["status"] != "failed" || row["failure_reason"] != "setupFailed" {
						t.Fatal("ordinary retry count")
					}
				} else {
					refuse = nil
					offered := take()
					row = read()
					if len(offered) != 1 || len(offered[0]["inputs"].([]object)) != 1 || row["failure_params"] != nil || row["failure_reason"] != nil || len(discarded) != 2 {
						t.Fatal("recovery must clear failure state and deliver once")
					}
					return
				}
			}
			var tokens, delivered, briefs int
			err := h.DB.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM ag_run_tokens WHERE run_id=?),(SELECT count(*) FROM ag_run_inputs WHERE run_id=? AND delivered_at IS NOT NULL),(SELECT count(*) FROM ag_run_briefs WHERE run_id=?)`, id, id, id).Scan(&tokens, &delivered, &briefs)
			if err != nil || tokens+delivered+briefs != 0 || number(read()["attempt"]) != 1 {
				t.Fatal("failed preparation leaked dispatch state", err)
			}
		})
	}
}
