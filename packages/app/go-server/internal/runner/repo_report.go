package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

var errGitMetadata = errors.New("The checkout's Git metadata no longer belongs to the workspace.")

func (g gitClient) checkMetadata(ctx context.Context, dir string) error {
	dot := filepath.Join(dir, ".git")
	if info, err := os.Lstat(dot); err != nil || !info.IsDir() {
		return errGitMetadata
	}
	if _, err := os.Lstat(filepath.Join(dot, "commondir")); !errors.Is(err, os.ErrNotExist) {
		return errGitMetadata
	}
	for _, file := range []string{"config", "config.worktree"} {
		name := filepath.Join(dot, file)
		info, err := os.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			return errGitMetadata
		}
		worktree, err := g.run(ctx, dir, nil, "config", "--file", name, "--no-includes", "--get", "core.worktree")
		if err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() == 1 {
				continue
			}
			return errGitMetadata
		}
		if worktree == "" {
			continue
		}
		if !filepath.IsAbs(worktree) {
			worktree = filepath.Join(dot, worktree)
		}
		resolved, err := filepath.EvalSymlinks(worktree)
		if err != nil || !within(dir, resolved) {
			return errGitMetadata
		}
	}
	return nil
}

func reportFailure(err error) fields {
	reason, message := "error", "The repository state could not be verified."
	var sshErr sshFailure
	var exit *exec.ExitError
	switch {
	case errors.As(err, &sshErr):
		switch sshErr {
		case sshAuth:
			reason = "sshAuthFailed"
		case sshPin:
			reason = "sshHostKeyMismatch"
		case sshConnect:
			reason = "sshUnreachable"
		case sshPush:
			reason = "sshPushRejected"
		}
		message = sshErr.Error()
	case errors.Is(err, errReleased):
		reason, message = "leaseLost", "The run ended before querying the remote."
	case errors.Is(err, errRepoDenied):
		reason, message = "credentialDenied", errRepoDenied.Error()
	case errors.Is(err, errRepoUnavailable):
		reason, message = "credentialUnavailable", errRepoUnavailable.Error()
	case errors.Is(err, errGitMetadata):
		message = errGitMetadata.Error()
	case errors.As(err, &exit) && strings.Contains(string(exit.Stderr), "Authentication failed"):
		reason, message = "authFailed", "Git authentication failed."
	}
	return fields{"reason": reason, "message": message}
}

func (g gitClient) reportRepo(ctx context.Context, repo checkedRepo) (fields, error) {
	if err := g.checkMetadata(ctx, repo.path); err != nil {
		return nil, err
	}
	sha, err := g.run(ctx, repo.path, nil, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return nil, err
	}
	branch, err := g.run(ctx, repo.path, nil, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		branch = "detached HEAD"
	}
	dirty, err := g.run(ctx, repo.path, nil, "status", "--porcelain")
	if err != nil {
		return nil, err
	}
	target, err := g.run(ctx, repo.path, nil, "ls-remote", "--get-url", "--", repo.repo.URL)
	if err != nil || target != repo.repo.URL {
		return nil, errGitMetadata
	}
	if _, err = g.network(ctx, repo.path, repo.repo, "fetch", "--quiet", "--prune", "--no-tags", "--no-recurse-submodules", "--", repo.repo.URL, "+refs/heads/*:refs/remotes/origin/*"); err != nil {
		return nil, err
	}
	refs, err := g.run(ctx, repo.path, nil, "for-each-ref", "--contains", sha, "--count=1", "--format=%(refname)", "refs/remotes/origin/")
	if err != nil {
		return nil, err
	}
	return fields{"url": repo.rawURL, "branch": branch, "localBranch": branch, "targetBranch": repo.branch, "headSha": sha, "pushed": dirty == "" && refs != ""}, nil
}

func (w *workspace) reportRepos(ctx context.Context) []fields {
	repos := make([]fields, 0, len(w.repos))
	for _, repo := range w.repos {
		entry, err := w.git.reportRepo(ctx, repo)
		if err != nil {
			entry = fields{"url": repo.rawURL, "branch": repo.branch, "pushed": false, "headSha": "", "failure": reportFailure(err)}
		}
		repos = append(repos, entry)
	}
	return repos
}
