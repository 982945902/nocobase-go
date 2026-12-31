package runs

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"time"
	"unicode/utf8"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/runners"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/database"
)

var npmPackagePattern = regexp.MustCompile(`^[\x21-\x7e][\x20-\x7e]{0,213}$`)

func issueWithin[T any](ctx context.Context, issue func(context.Context) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	type answer struct {
		value T
		err   error
	}
	answerCh := make(chan answer, 1)
	go func() { v, err := issue(ctx); answerCh <- answer{v, err} }()
	var zero T
	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case result := <-answerCh:
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		return result.value, result.err
	}
}

func heldAttempt(ctx context.Context, h *host.Host, id, runner string) (object, error) {
	row, err := runWork.held(ctx, h.DB, id, runner, false)
	if err != nil {
		return nil, err
	}
	expires, err := time.Parse(time.RFC3339Nano, text(row["lease_expires_at"]))
	if err != nil || !expires.After(time.Now()) {
		return nil, lostGrantLease(row, "The run’s lease ran out.")
	}
	return row, nil
}

func lostGrantLease(row object, message string) error {
	return apierror.New(apierror.Options{Status: apierror.Aborted, Domain: "agents", Reason: "LEASE_LOST", Message: message, Metadata: object{"status": row["status"]}})
}

func lostGrantAttempt(row object, attempt int) error {
	return lostGrantLease(row, fmt.Sprintf("Attempt %d of the run is over; it is on attempt %d.", attempt, number(row["attempt"])))
}

func (r *reportRedactions) issue(req *http.Request, h *host.Host, row, body object, runner, action string) (any, error) {
	ctx := req.Context()
	id := text(row["id"])
	attempt, ok := body["attempt"].(float64)
	if !ok || attempt < 1 || math.Trunc(attempt) != attempt {
		return nil, invalid("The attempt is required.")
	}
	if int(attempt) != number(row["attempt"]) {
		return nil, lostGrantAttempt(row, int(attempt))
	}
	var secret string
	var answer any
	var grant *host.GitGrant
	var url string
	if action == "npmCredentials" {
		reason, pkg := text(body["reason"]), text(body["package"])
		if reason != "declared" && reason != "notFound" && reason != "unauthorized" {
			return nil, invalid("A valid reason is required.")
		}
		if _, present := body["package"]; present && !npmPackagePattern.MatchString(pkg) {
			return nil, invalid("Invalid npm package.")
		}
		for key := range body {
			if key != "attempt" && key != "reason" && key != "package" {
				return nil, invalid("Unexpected credential field.")
			}
		}
		request := host.NPMRequest{Run: runView(row), RunnerID: runner, Attempt: int(attempt), Reason: reason, Package: pkg}
		for _, p := range h.Access.NPM() {
			value, err := issueWithin(ctx, func(ctx context.Context) (string, error) { return p.Issue(ctx, request) })
			if err != nil {
				return nil, failure(apierror.Internal, "INTERNAL_ERROR", "The application could not give the npm registry token just now.")
			}
			if value != "" {
				secret = value
				break
			}
		}
		answer = object{"token": nullable(secret)}
	} else {
		url = text(body["url"])
		if url == "" || utf8.RuneCountInString(url) > 500 {
			return nil, invalid("The repository URL is required.")
		}
		refresh, valid := body["refresh"].(bool)
		if _, present := body["refresh"]; present && !valid {
			return nil, invalid("Invalid refresh flag.")
		}
		for key := range body {
			if key != "attempt" && key != "url" && key != "refresh" {
				return nil, invalid("Unexpected credential field.")
			}
		}
		if !slices.Contains(strs(row["git_credential_urls"]), url) {
			return nil, unlistedRepo(url)
		}
		var err error
		grant, err = issueGit(ctx, h, row, runner, url, refresh)
		if err != nil {
			return nil, err
		}
		secret, answer = grant.Password, grant
	}
	if _, err := runners.Authenticate(ctx, h, req, runner); err != nil {
		return nil, err
	}
	current, err := heldAttempt(ctx, h, id, runner)
	if err != nil {
		return nil, err
	}
	if number(current["attempt"]) != int(attempt) {
		return nil, lostGrantAttempt(current, int(attempt))
	}
	if current["actor_user_id"] != row["actor_user_id"] {
		return nil, lostGrantLease(current, "The run moved on; stop it.")
	}
	if grant != nil {
		if !slices.Contains(strs(current["git_credential_urls"]), url) {
			return nil, unlistedRepo(url)
		}
		expires, err := time.Parse(time.RFC3339Nano, grant.ExpiresAt)
		if err != nil || !expires.After(time.Now()) || grant.Username == "" || grant.Password == "" {
			return nil, repoRefusal(url, false, "The application issued a credential that is incomplete or already expired.")
		}
	}
	if secret != "" {
		r.rememberIssued(id, secret)
	}
	return answer, nil
}

func unlistedRepo(url string) error {
	return apierror.New(apierror.Options{Status: apierror.InvalidArgument, Domain: "agents", Reason: "INVALID_REQUEST", Message: "This repository is not one the run asks credentials for on demand.", Metadata: object{"url": url}})
}
func repoRefusal(url string, denied bool, message string) error {
	status, reason := apierror.Unavailable, "REPO_ACCESS_UNAVAILABLE"
	if denied {
		status, reason = apierror.PermissionDenied, "REPO_ACCESS_DENIED"
	}
	return apierror.New(apierror.Options{Status: status, Domain: "agents", Reason: reason, Message: message, Metadata: object{"url": url}})
}
func issueGit(ctx context.Context, h *host.Host, row object, runner, url string, refresh bool) (*host.GitGrant, error) {
	owner, err := responsibility(ctx, h.DB, h, text(row["subject_kind"]), text(row["subject_id"]))
	if err != nil {
		return nil, repoRefusal(url, false, "The application could not tell whose credential to issue just now.")
	}
	request := host.GitRequest{Run: runView(row), RunnerID: runner, Attempt: number(row["attempt"]), URL: url, Refresh: refresh, ResponsibleUserID: owner.UserID}
	for _, p := range h.Access.Repos() {
		if p.Issue == nil {
			continue
		}
		grant, err := issueWithin(ctx, func(ctx context.Context) (*host.GitGrant, error) { return p.Issue(ctx, request) })
		if err != nil {
			var reason *host.RepoAccessError
			if errors.As(err, &reason) {
				params := repoParams(reason)
				if reason.Denied && text(params["code"]) != "" {
					_, _ = h.DB.ExecContext(ctx, `UPDATE ag_runs SET failure_params=? WHERE id=? AND runner_id=? AND attempt=? AND actor_user_id=? AND status IN ('running','dispatched') AND lease_expires_at>?`, jsonValue(params), row["id"], runner, row["attempt"], row["actor_user_id"], database.UTCDateTime(instant()))
				}
				return nil, repoRefusal(url, reason.Denied, reason.Message)
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, repoRefusal(url, false, "The application did not issue a credential in time.")
			}
			return nil, repoRefusal(url, false, "The application could not issue a credential for this repository.")
		}
		if grant != nil {
			return grant, nil
		}
	}
	return nil, repoRefusal(url, true, "The application issues no credential for this repository.")
}
