package runs

import (
	"context"
	"database/sql"
	"errors"
	"maps"

	"slices"
	"time"
	"unicode/utf8"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/gittool"
)

type preparedAccess struct {
	request   host.RepoRequest
	revision  int
	values    []any
	providers []host.RepoProvider
}

// External preparation must finish before taking runner, agent or run locks.
func (s *claimScan) claimCandidate(ctx context.Context, h *host.Host, runner, selected object, request claimRequest) (object, error) {
	runnerID := text(runner["id"])
	providers := h.Access.Repos()
	if len(providers) == 0 {
		return s.locked(ctx, h, runnerID, request, selected, nil)
	}
	empty := object{"runs": []object{}}
	run, err := one(ctx, h.DB, `SELECT * FROM ag_runs WHERE id=? AND status='queued' AND (available_at IS NULL OR available_at<=?)`, selected["id"], database.UTCDateTime(instant()))
	if errors.Is(err, sql.ErrNoRows) {
		return empty, nil
	}
	if err != nil {
		return nil, err
	}
	owner, err := responsibility(ctx, h.DB, h, text(run["subject_kind"]), text(run["subject_id"]))
	if err != nil {
		return empty, ctx.Err()
	}
	access := &preparedAccess{providers: providers, revision: number(run["revision"]), request: host.RepoRequest{RunnerID: runnerID, ResponsibleUserID: owner.UserID, Run: runView(run), OnDemand: covers(runner, []string{"gitCredentials"}), Tools: covers(runner, []string{"gitTools"})}, values: make([]any, len(providers))}
	for i, p := range providers {
		if ctx.Err() != nil {
			break
		}
		if p.Prepare != nil {
			value, err := p.Prepare(ctx, access.request)
			if err == nil {
				access.values[i] = value
			}
		}
	}
	result, err := s.locked(ctx, h, runnerID, request, selected, access)
	if err != nil || len(result["runs"].([]object)) == 0 {
		for i, p := range providers {
			if p.Discard != nil && access.values[i] != nil {
				p.Discard(context.WithoutCancel(ctx), access.values[i])
			}
		}
	}
	return result, err
}

func (a *preparedAccess) forRun(ctx context.Context, tx *sql.Tx, workspace *configuredWorkspace, runner, run object, readOnly bool, pending []object) (*host.RunGit, error) {
	if a == nil || workspace == nil || len(workspace.Repos) == 0 {
		return nil, nil
	}
	req := a.request
	if req.OnDemand != covers(runner, []string{"gitCredentials"}) || req.Tools != covers(runner, []string{"gitTools"}) {
		return nil, errClaimChanged
	}
	req.Run = runView(run)
	req.ReadOnly = readOnly
	req.Inputs = briefInputs(pending)
	req.Repos = slices.Clone(workspace.Repos)
	allowed := make(map[string]bool, len(req.Repos))
	for _, repo := range req.Repos {
		allowed[repo.URL] = true
	}
	var git host.RunGit
	for i, p := range a.providers {
		given, err := p.ForRun(ctx, tx, req, a.values[i])
		if err != nil {
			return nil, err
		}
		if given == nil {
			continue
		}
		if git.Author == nil {
			git.Author = given.Author
		}
		for _, line := range given.Trailers {
			if !slices.Contains(git.Trailers, line) {
				git.Trailers = append(git.Trailers, line)
			}
		}
		for _, v := range given.Credentials {
			if allowed[v.URL] && !slices.ContainsFunc(git.Credentials, func(c host.RepoCredential) bool { return c.URL == v.URL }) {
				git.Credentials = append(git.Credentials, v)
			}
		}
		for _, v := range given.SSH {
			if allowed[v.URL] && !slices.ContainsFunc(git.SSH, func(c host.RepoSSH) bool { return c.URL == v.URL }) {
				git.SSH = append(git.SSH, v)
			}
		}
		if req.OnDemand {
			for _, url := range given.OnDemand {
				if allowed[url] && !slices.Contains(git.OnDemand, url) {
					git.OnDemand = append(git.OnDemand, url)
				}
			}
		}
		if req.Tools {
			for _, v := range given.Tools {
				if !slices.ContainsFunc(git.Tools, func(t host.GitTool) bool { return t.Bin == v.Bin }) {
					git.Tools = append(git.Tools, v)
				}
			}
		}
	}
	git.Credentials = slices.DeleteFunc(git.Credentials, func(c host.RepoCredential) bool { return slices.Contains(git.OnDemand, c.URL) })
	git.Tools = slices.DeleteFunc(git.Tools, func(t host.GitTool) bool {
		return !slices.Contains(git.OnDemand, t.URL) && !slices.ContainsFunc(git.Credentials, func(c host.RepoCredential) bool { return c.URL == t.URL })
	})
	if git.Author == nil && len(git.Trailers)+len(git.Credentials)+len(git.SSH)+len(git.OnDemand) == 0 {
		return nil, nil
	}
	if len(git.SSH) > 0 && !covers(runner, []string{"gitSsh"}) {
		return nil, errClaimChanged
	}
	for _, key := range git.SSH {
		if key.PrivateKey == "" || key.KnownHosts == "" || utf8.RuneCountInString(key.PrivateKey) > 32768 || utf8.RuneCountInString(key.KnownHosts) > 65536 {
			return nil, errors.New("invalid repository SSH material")
		}
	}
	for _, v := range git.Credentials {
		expires, err := time.Parse(time.RFC3339Nano, v.ExpiresAt)
		if err != nil || !expires.After(time.Now()) || v.Username == "" || v.Password == "" {
			return nil, &host.RepoAccessError{Message: "The application issued a credential that is incomplete or already expired."}
		}
	}
	if git.Author != nil && (git.Author.Name == "" || utf8.RuneCountInString(git.Author.Name) > 255 || utf8.RuneCountInString(git.Author.Email) < 3 || utf8.RuneCountInString(git.Author.Email) > 255) {
		return nil, errors.New("invalid Git author")
	}
	if len(git.Trailers) > 20 || slices.ContainsFunc(git.Trailers, func(v string) bool { return v == "" || utf8.RuneCountInString(v) > 500 }) {
		return nil, errors.New("invalid Git trailers")
	}
	if len(git.Tools) > 8 || slices.ContainsFunc(git.Tools, func(t host.GitTool) bool { return !gittool.Valid(t.Bin, t.Env) }) {
		return nil, errors.New("invalid Git tool")
	}
	return &git, nil
}

func repoParams(failure *host.RepoAccessError) object {
	params := maps.Clone(failure.Params)
	if params == nil {
		params = object{}
	}
	if failure.Code != "" {
		params["code"] = failure.Code
	}
	if !failure.RetryAt.IsZero() {
		params["retryAt"] = timestamp(failure.RetryAt)
	}
	return params
}
func repoBudget(run object) any {
	previous := obj(run["failure_params"])
	if number(previous["repoFailures"]) == 0 {
		return nil
	}
	access := previous["repoAccess"]
	if access == nil {
		access = previous
	}
	return jsonValue(object{"repoFailures": previous["repoFailures"], "repoFirstFailureAt": previous["repoFirstFailureAt"], "repoAccess": access})
}
func repoFailure(ctx context.Context, tx *sql.Tx, run object, failure *host.RepoAccessError, now time.Time) error {
	previous := obj(run["failure_params"])
	n := number(previous["repoFailures"]) + 1
	first, err := time.Parse(time.RFC3339Nano, text(previous["repoFirstFailureAt"]))
	if err != nil {
		first = now
	}
	params := repoParams(failure)
	params["repoFailures"] = n
	params["repoFirstFailureAt"] = timestamp(first)
	reason := "repoAccessUnavailable"
	if failure.Denied {
		reason = "repoAccessDenied"
	}
	delay := [...]time.Duration{1, 2, 4, 8, 15}
	next := now.Add(delay[min(n, 5)-1] * time.Minute)
	if retry, err := time.Parse(time.RFC3339Nano, text(params["retryAt"])); err == nil && retry.After(next) {
		next = retry
	}
	if failure.Denied || n >= 6 || next.After(first.Add(time.Hour)) {
		if _, err = tx.ExecContext(ctx, `UPDATE ag_runs SET failure_params=? WHERE id=?`, jsonValue(params), run["id"]); err != nil {
			return err
		}
		_, err = runWork.finish(ctx, tx, run, "failed", reason, failure.Message, now, false)
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE ag_runs SET available_at=?, failure_reason=?,failure_detail=?,failure_params=?,updated_at=?,revision=revision+1 WHERE id=?`, database.UTCDateTime(timestamp(next)), reason, failure.Message, jsonValue(params), database.UTCDateTime(timestamp(now)), run["id"])
	return err
}
