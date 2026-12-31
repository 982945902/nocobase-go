package runner

import (
	"path/filepath"
	"slices"
	"strings"
)

type directoryGrant struct {
	RunnerID string   `json:"runnerId"`
	Paths    []string `json:"paths"`
}

func (s Store) localIdentity(path string) (string, error) {
	if !filepath.IsAbs(path) || path != filepath.Clean(path) || strings.ContainsAny(path, "*?[]\r\n\x00") {
		return "", errPolicyRefused
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != path {
		return "", errPolicyRefused
	}
	for _, state := range []string{s.Home, s.Work} {
		base, err := filepath.EvalSymlinks(state)
		if err != nil || within(base, path) || within(path, base) {
			return "", errPolicyRefused
		}
	}
	id, err := directoryIdentity(path)
	if err != nil {
		return "", errPolicyRefused
	}
	return id, nil
}

func (s Store) runFeatures(settings Settings, policy policyRule, runnerID string) []string {
	features := settings.advertisedFeatures()
	grant := policy.Directories
	if settings.Trusted && grant != nil && runnerID != "" && grant.RunnerID == runnerID {
		for _, path := range grant.Paths {
			if _, err := s.localIdentity(path); err == nil {
				return append(features, "directories")
			}
		}
	}
	return features
}

// Check every grant before a clean can remove the managed task checkout.
func (w *workspace) authorizeDirectories(app Registration, dirs []workspaceDir) error {
	if len(dirs) > 30 {
		return errPolicyRefused
	}
	var grant *directoryGrant
	for i, dir := range dirs {
		if dir.Kind == "repo" {
			continue
		}
		if dir.Kind != "directory" || dir.URL != "" || dir.Branch != "" || dir.DefaultBranch != "" || dir.Initial || dir.InitializeIfEmpty {
			return errPolicyRefused
		}
		if grant == nil {
			policy, err := w.store.policy(app.Key)
			grant = policy.Directories
			if err != nil || grant == nil || app.RunnerID == "" || grant.RunnerID != app.RunnerID {
				return errPolicyRefused
			}
			w.localDirs = map[string]string{}
		}
		if !slices.Contains(grant.Paths, dir.Path) {
			return errPolicyRefused
		}
		id, err := w.store.localIdentity(dir.Path)
		if err != nil {
			return err
		}
		if _, duplicate := w.localDirs[dir.Path]; duplicate {
			return errPolicyRefused
		}
		w.localDirs[dir.Path] = id
		if i == 0 {
			w.primary = dir.Path
		}
	}
	return nil
}

func (w *workspace) checkDirectories() error {
	for path, id := range w.localDirs {
		current, err := w.store.localIdentity(path)
		if err != nil || id != current {
			return errPolicyRefused
		}
	}
	return nil
}
