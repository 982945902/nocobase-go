package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

type workspaceDir struct {
	Kind              string `json:"kind"`
	URL               string `json:"url"`
	Path              string `json:"path"`
	Name              string `json:"name"`
	InitPrompt        string `json:"initPrompt"`
	Branch            string `json:"branch"`
	DefaultBranch     string `json:"defaultBranch"`
	Initial           bool   `json:"initial"`
	InitializeIfEmpty bool   `json:"initializeIfEmpty"`
}

type checkoutGit struct {
	Author *struct {
		Name  string `json:"name"`
		Email string `json:"email"`
	} `json:"author"`
	Trailers    []string `json:"trailers"`
	Credentials []struct {
		URL      string `json:"url"`
		Username string `json:"username"`
		Password string `json:"password"`
	} `json:"credentials"`
	SSH []struct {
		URL string `json:"url"`
		repoSSH
	} `json:"ssh"`
	OnDemand []string   `json:"onDemand"`
	Tools    []hostTool `json:"tools"`
}

type checkedRepo struct {
	rawURL, path, branch, localBranch string
	initializing                      bool
	repo                              repository
}

func (w *workspace) checkouts(ctx context.Context, settings Settings, policy policyRule, o offer, api apiClient, lost context.CancelCauseFunc) error {
	defer w.finishSetup()
	if len(o.Workspace.Dirs) == 0 {
		return nil
	}
	if err := w.checkDirectories(); err != nil {
		return err
	}
	if len(w.localDirs) > 0 && !settings.Trusted {
		return errPolicyRefused
	}
	if len(w.localDirs) == len(o.Workspace.Dirs) {
		for _, item := range o.Workspace.Dirs {
			if err := w.trackPreparation(item.Path, item.InitPrompt); err != nil {
				return err
			}
		}
		return nil
	}
	if !settings.AllowCheckout {
		return errPolicyRefused
	}
	git, err := localGit(settings)
	if err != nil {
		return err
	}
	var contract checkoutGit
	if len(o.Workspace.Git) != 0 {
		if err := json.Unmarshal(o.Workspace.Git, &contract); err != nil {
			return err
		}
	}

	if len(contract.OnDemand)+len(contract.Credentials)+len(contract.Tools)+len(contract.SSH) > 0 {
		git.broker, err = newGitBroker(api, o, contract, lost)
		if err != nil {
			return err
		}
	}
	w.git = git
	checkoutCtx, cancel := context.WithDeadline(ctx, o.Run.Lease)
	defer cancel()
	root, err := os.OpenRoot(w.path)
	if err != nil {
		return err
	}
	defer root.Close()
	var configs [][2]string
	configs = append(configs, [2]string{"http.followRedirects", "false"}, [2]string{"credential.helper", ""}, [2]string{"submodule.recurse", "false"})
	if git.broker != nil {
		for _, credential := range contract.SSH {
			if !slices.ContainsFunc(o.Workspace.Dirs, func(item workspaceDir) bool { return item.Kind == "repo" && item.URL == credential.URL }) {
				return sshAuth
			}
			if err := git.broker.addSSH(credential.URL, credential.repoSSH, o.Workspace.ReadOnly); err != nil {
				return err
			}
		}
		helper, err := os.Executable()
		if err != nil {
			return err
		}
		command, err := w.serveGit(ctx, helper)
		if err != nil {
			return err
		}
		git = w.git
		if len(git.broker.entries) > 0 {
			configs = append(configs, [2]string{"credential.useHttpPath", "true"}, [2]string{"credential.helper", command})
		}
	}
	if contract.Author != nil {
		for _, activity := range []string{"GIT_AUTHOR_", "GIT_COMMITTER_"} {
			w.env = append(w.env, activity+"NAME="+contract.Author.Name, activity+"EMAIL="+contract.Author.Email)
		}
	}
	if len(contract.Trailers) != 0 {
		for i, line := range contract.Trailers {
			contract.Trailers[i] = trailerNewlines.ReplaceAllString(line, " ")
		}
		w.env = append(w.env, "NOCOBASE_RUNNER_COMMIT_TRAILERS="+strings.Join(contract.Trailers, "\n"))
	}
	for _, item := range o.Workspace.Dirs {
		if item.Kind == "directory" {
			if err := w.trackPreparation(item.Path, item.InitPrompt); err != nil {
				return err
			}
			continue
		}
		if item.Kind != "repo" || !cleanRef(item.Branch) || !cleanRef(item.DefaultBranch) || strings.HasPrefix(item.Branch, "refs/") || strings.HasPrefix(item.DefaultBranch, "refs/") || (item.Branch == item.DefaultBranch && !item.Initial) {
			return errors.New("invalid repository workspace entry")
		}
		if err := w.reservePath(item.Path, true); err != nil {
			return err
		}
		remote, key, err := git.remote(item.URL)
		if err != nil {
			return err
		}
		if !matches(policy.Repos, key) {
			return errPolicyRefused
		}
		repo := repository{URL: remote}
		if target, ok := sshAddress(item.URL); ok && (git.broker == nil || git.broker.ssh[target] == nil) {
			return sshAuth
		}
		path, err := safeWorkDir(root, item.Path)
		if err != nil {
			return err
		}
		branch, fresh, err := w.checkout(checkoutCtx, git, path, item, repo)
		if err != nil {
			return err
		}
		local := branch
		if !fresh {
			if current, err := git.run(checkoutCtx, path, nil, "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil {
				local = current
			} else {
				local = "detached HEAD"
			}
		}
		initializing := fresh && (item.Initial || item.InitializeIfEmpty && branch == item.DefaultBranch)
		w.repos = append(w.repos, checkedRepo{rawURL: item.URL, path: path, branch: branch, localBranch: local, initializing: initializing, repo: repo})
		if err := w.trackPreparation(path, item.InitPrompt); err != nil {
			return err
		}
	}

	if os.PathSeparator == '/' {
		hooks := filepath.Join(w.temp, "git-hooks")
		if err := os.Mkdir(hooks, 0700); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(hooks, "prepare-commit-msg"), []byte(prepareCommit), 0700); err != nil {
			return err
		}
		if o.Workspace.ReadOnly {
			if err := os.WriteFile(filepath.Join(hooks, "pre-push"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
				return err
			}
		}
		configs = append(configs, [2]string{"core.hooksPath", hooks})
	}
	w.env = append(w.env, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(configs)))
	for i, pair := range configs {
		w.env = append(w.env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, pair[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, pair[1]))
	}
	return nil
}

func safeWorkDir(root *os.Root, rel string) (string, error) {
	if rel == "." {
		return filepath.EvalSymlinks(root.Name())
	}
	for prefix := rel; prefix != "."; prefix = filepath.Dir(prefix) {
		if info, err := root.Lstat(prefix); err == nil {
			if !info.IsDir() {
				return "", errors.New("workspace path is not a managed directory")
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	if err := root.MkdirAll(rel, 0700); err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(filepath.Join(root.Name(), rel))
}

func (w *workspace) reservePath(path string, allowRoot bool) error {
	if path != "." || !allowRoot {
		if !validRelative(path) {
			return errors.New("invalid workspace entry path")
		}
		for _, part := range strings.Split(path, "/") {
			if strings.HasPrefix(part, ".") {
				return errors.New("workspace entry uses a reserved path")
			}
		}
	}
	for _, previous := range w.reserved {
		if path == "." || previous == "." || path == previous || strings.HasPrefix(path, previous+"/") || strings.HasPrefix(previous, path+"/") {
			return errors.New("workspace entries overlap")
		}
	}
	w.reserved = append(w.reserved, path)
	return nil
}

func (w *workspace) checkout(ctx context.Context, git gitClient, dir string, item workspaceDir, repo repository) (string, bool, error) {
	if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
		if err := git.checkMetadata(ctx, dir); err != nil {
			return "", false, err
		}
		current, err := git.run(ctx, dir, nil, "remote", "get-url", "origin")
		if err != nil || current != repo.URL && !gitTransportSwitch(current, repo.URL) {
			return "", false, errors.New("existing checkout has a different repository")
		}
		branch := item.Branch
		if item.InitializeIfEmpty {
			if currentBranch, err := git.run(ctx, dir, nil, "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil && currentBranch == item.DefaultBranch {
				branch = currentBranch
			}
		}
		if current != repo.URL {
			if _, err = git.run(ctx, dir, nil, "remote", "set-url", "origin", repo.URL); err != nil {
				return "", false, err
			}
		}
		return branch, false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", false, err
	}
	branch := item.Branch
	refs, err := git.network(ctx, dir, repo, "ls-remote", "--heads", "--", repo.URL)
	if err != nil {
		return "", false, err
	}
	empty := refs == ""
	if empty && item.InitializeIfEmpty {
		branch = item.DefaultBranch
	}
	if empty && !item.Initial && !item.InitializeIfEmpty || !empty && item.Initial {
		return "", false, errors.New("repository initial state does not match the claim")
	}
	if err := os.Remove(w.store.preparationPath(dir)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", false, err
	}
	if _, err := git.run(ctx, dir, nil, "init", "--quiet", "--initial-branch", branch); err != nil {
		return "", false, err
	}
	failed := true
	defer func() {
		if failed {
			os.RemoveAll(filepath.Join(dir, ".git"))
		}
	}()
	if _, err := git.run(ctx, dir, nil, "remote", "add", "origin", repo.URL); err != nil {
		return "", false, err
	}
	if !empty {
		ref := "refs/heads/" + item.DefaultBranch
		if strings.Contains(refs, "\trefs/heads/"+branch+"\n") || strings.HasSuffix(refs, "\trefs/heads/"+branch) {
			ref = "refs/heads/" + branch
		}
		if err := git.fetch(ctx, dir, repo, ref+":refs/remotes/origin/"+strings.TrimPrefix(ref, "refs/heads/")); err != nil {
			return "", false, err
		}
		if _, err := git.run(ctx, dir, nil, "checkout", "--quiet", "-b", branch, "FETCH_HEAD"); err != nil {
			return "", false, err
		}
	}

	failed = false
	return branch, true, nil
}

var trailerNewlines = regexp.MustCompile(`[\r\n]+`)

const prepareCommit = `#!/bin/sh
[ -n "$NOCOBASE_RUNNER_COMMIT_TRAILERS" ] || exit 0
printf '%s\n' "$NOCOBASE_RUNNER_COMMIT_TRAILERS" | while IFS= read -r trailer; do
  [ -n "$trailer" ] || continue
  git interpret-trailers --in-place --if-exists addIfDifferent --trailer "$trailer" "$1" || exit 1
done
`
